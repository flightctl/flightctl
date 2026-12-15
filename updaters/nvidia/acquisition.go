package nvidia

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/flightctl/flightctl/internal/firmwaretransport"
)

const maxAcquiredObjects = 256
const partialObject = "download.part"

type AcquiredObject struct {
	Kind      string `json:"kind"`
	Component string `json:"component"`
	Role      string `json:"role"`
	Digest    string `json:"digest"`
	Path      string `json:"path"`
	Bytes     int64  `json:"bytes"`
}

type AcquisitionCheckpoint struct {
	SelectionCheckpoint
	SourceIdentityDigest string           `json:"sourceIdentityDigest"`
	Objects              []AcquiredObject `json:"objects"`
}

type acquisitionObject struct {
	artifact Artifact
	member   AcquiredObject
}

// SelectedRepositories returns the exact set of Repository names required by
// the selected payloads and detached sidecars.
func SelectedRepositories(selection Selection) ([]string, error) {
	objects, err := selectedObjects(selection)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(objects))
	for _, item := range objects {
		names = append(names, item.artifact.Source.Repository)
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

func selectedObjects(selection Selection) ([]acquisitionObject, error) {
	var objects []acquisitionObject
	for _, member := range selection.Artifacts {
		for _, item := range []struct {
			artifact *Artifact
			role     string
		}{{member.Artifact, "payload"}, {member.Signature, "signature"}} {
			if item.artifact == nil {
				continue
			}
			artifact := *item.artifact
			if !validArtifact(artifact) || strings.HasPrefix(artifact.Source.Suffix, "/") ||
				slices.Contains(strings.Split(artifact.Source.Suffix, "/"), ".") ||
				len(objects) >= maxAcquiredObjects {
				return nil, acquisitionFailure("SourceRejected")
			}
			objects = append(objects, acquisitionObject{artifact: artifact, member: AcquiredObject{
				Kind: member.Kind, Component: member.Name, Role: item.role, Digest: artifact.Digest, Path: cacheObjectName(artifact.Digest),
			}})
		}
	}
	return objects, nil
}

func acquisitionFailure(reason string) error {
	failure := &SelectionError{Reason: reason}
	if reason == "ResourceLimitExceeded" {
		failure.Limit = "maxScratchBytes"
	}
	return failure
}

func cacheObjectName(digest string) string { return strings.TrimPrefix(digest, "sha256:") }

// AcquireSelectedArtifacts places full, digest-checked objects in the existing
// attempt workspace. The caller supplies the validated dispatch-private input.
func AcquireSelectedArtifacts(ctx context.Context, input firmwaretransport.AcquisitionInput, selection SelectionCheckpoint, workspace string) (AcquisitionCheckpoint, error) {
	digest, err := firmwaretransport.IdentityDigest(input.Binding)
	if err != nil || input.WorkspaceBytes <= 0 || input.WorkspaceBytes >= 1<<62 {
		return AcquisitionCheckpoint{}, acquisitionFailure("SourceRejected")
	}
	objects, err := selectedObjects(selection.Selection)
	if err != nil {
		return AcquisitionCheckpoint{}, err
	}
	clients, err := acquisitionClients(input, objects)
	if err != nil {
		return AcquisitionCheckpoint{}, err
	}
	defer func() {
		for _, repo := range clients {
			repo.client.CloseIdleConnections()
		}
	}()
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return AcquisitionCheckpoint{}, acquisitionFailure("AttemptStateUnavailable")
	}
	// The attempt root is made durable by the explicit syncs on every mutation,
	// so a close error adds no durability signal.
	defer root.Close()
	if err := root.Remove(partialObject); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return AcquisitionCheckpoint{}, acquisitionFailure("AttemptStateUnavailable")
	}
	result := AcquisitionCheckpoint{SelectionCheckpoint: selection, SourceIdentityDigest: digest}
	acquired := make(map[string]int64)
	remaining := input.WorkspaceBytes
	for _, object := range objects {
		member := object.member
		size, found := acquired[member.Digest]
		if !found {
			size, err = acquireObject(ctx, root, clients[object.artifact.Source.Repository], object, remaining)
			if err != nil {
				return AcquisitionCheckpoint{}, err
			}
			remaining -= size
			acquired[member.Digest] = size
		}
		member.Bytes = size
		result.Objects = append(result.Objects, member)
	}
	return result, nil
}

func acquireObject(ctx context.Context, root *os.Root, repo *repositoryClient, object acquisitionObject, remaining int64) (int64, error) {
	member := object.member
	size, found, err := checkCachedObject(root, member, remaining)
	if err != nil {
		return 0, err
	}
	if found {
		// A prior attempt may have failed its directory sync after renaming the
		// object into place. Retry the sync before accepting the cache hit.
		if err := syncAttemptRoot(root); err != nil {
			return 0, acquisitionFailure("AttemptStateUnavailable")
		}
		return size, nil
	}
	response, err := repo.download(ctx, object.artifact.Source.Suffix)
	if err != nil {
		return 0, err
	}
	// The response body is read-only; a close error cannot change the stored
	// object or the acquisition result.
	defer func() { _ = response.Body.Close() }()
	if response.ContentLength > remaining {
		return 0, acquisitionFailure("ResourceLimitExceeded")
	}
	return storeObject(root, member, response.Body, remaining)
}

func checkCachedObject(root *os.Root, object AcquiredObject, remaining int64) (int64, bool, error) {
	info, err := root.Lstat(object.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return 0, false, acquisitionFailure("AttemptStateUnavailable")
	}
	if info.Size() > remaining {
		return 0, false, acquisitionFailure("ResourceLimitExceeded")
	}
	file, err := root.Open(object.Path)
	if err != nil {
		return 0, false, acquisitionFailure("AttemptStateUnavailable")
	}
	hash := sha256.New()
	size, readErr := io.Copy(hash, io.LimitReader(file, remaining+1))
	if errors.Join(readErr, file.Close()) != nil {
		return 0, false, acquisitionFailure("AttemptStateUnavailable")
	}
	if size <= remaining && size > 0 && fmt.Sprintf("sha256:%x", hash.Sum(nil)) == object.Digest {
		return size, true, nil
	}
	if err := root.Remove(object.Path); err != nil {
		return 0, false, acquisitionFailure("AttemptStateUnavailable")
	}
	return 0, false, nil
}

func storeObject(root *os.Root, object AcquiredObject, body io.Reader, remaining int64) (_ int64, reportErr error) {
	file, err := root.OpenFile(partialObject, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, acquisitionFailure("AttemptStateUnavailable")
	}
	defer func() {
		if err := root.Remove(partialObject); err != nil && !errors.Is(err, fs.ErrNotExist) {
			reportErr = acquisitionFailure("AttemptStateUnavailable")
		}
	}()
	defer file.Close()
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(body, remaining+1))
	if err != nil {
		var storageFailure *fs.PathError
		if errors.As(err, &storageFailure) {
			return 0, acquisitionFailure("ResourceLimitExceeded")
		}
		return 0, acquisitionFailure("ArtifactUnavailable")
	}
	if size > remaining {
		return 0, acquisitionFailure("ResourceLimitExceeded")
	}
	if size == 0 || fmt.Sprintf("sha256:%x", hash.Sum(nil)) != object.Digest {
		return 0, acquisitionFailure("ArtifactDigestMismatch")
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return 0, acquisitionFailure("AttemptStateUnavailable")
	}
	if err := root.Rename(partialObject, object.Path); err != nil {
		return 0, acquisitionFailure("AttemptStateUnavailable")
	}
	if err := syncAttemptRoot(root); err != nil {
		return 0, acquisitionFailure("AttemptStateUnavailable")
	}
	return size, nil
}

func syncAttemptRoot(root *os.Root) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
