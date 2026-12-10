package client

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	ref "github.com/distribution/reference"
	"github.com/flightctl/flightctl/api/core/v1beta1"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/flightctl/flightctl/pkg/executer"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/flightctl/flightctl/pkg/poll"
	"github.com/opencontainers/go-digest"
)

const (
	podmanCmd              = "podman"
	defaultPullLogInterval = 30 * time.Second
	// PodmanEventsConfigFilename names the process-scoped containers.conf override.
	PodmanEventsConfigFilename = ".flightctl-podman-events.conf"
	PodmanEventsConfigContents = "[engine]\nevents_container_create_inspect_data = true\n"

	// PodmanImageDigestsListFormat lists registry digests in one Podman invocation.
	PodmanImageDigestsListFormat = `{{printf "%s\t%s" .Digest (json .RepoDigests)}}`
)

const (
	noSuchImageErrorSubstring      = "no such image"
	noSuchArtifactErrorSubstring   = "no such artifact"
	imageNotKnownErrorSubstring    = "image not known"
	artifactNotKnownErrorSubstring = "artifact not known"
)

const (
	PodmanDeltaVolumeApplicationLabel = "io.flightctl.delta.application"
	PodmanDeltaVolumeLifetimeLabel    = "io.flightctl.delta.lifetime"
	PodmanDeltaVolumeReferenceLabel   = "io.flightctl.delta.reference"
	PodmanDeltaVolumeDigestLabel      = "io.flightctl.delta.digest"
	PodmanDeltaVolumeOwnerLabel       = "io.flightctl.delta.owner"
	PodmanDeltaVolumeOCITypeLabel     = "io.flightctl.delta.oci-type"
)

// PodmanInspect represents the overall structure of podman inspect output
type PodmanInspect struct {
	IsInfra     bool                  `json:"IsInfra"`
	Image       string                `json:"Image"`
	ImageDigest string                `json:"ImageDigest"`
	Restarts    int                   `json:"RestartCount"`
	State       PodmanContainerState  `json:"State"`
	Config      PodmanContainerConfig `json:"Config"`
}

// ContainerState represents the container state part of the podman inspect output
type PodmanContainerState struct {
	OciVersion  string `json:"OciVersion"`
	Status      string `json:"Status"`
	Running     bool   `json:"Running"`
	Paused      bool   `json:"Paused"`
	Restarting  bool   `json:"Restarting"`
	OOMKilled   bool   `json:"OOMKilled"`
	Dead        bool   `json:"Dead"`
	Pid         int    `json:"Pid"`
	ExitCode    int    `json:"ExitCode"`
	Error       string `json:"Error"`
	StartedAt   string `json:"StartedAt"`
	FinishedAt  string `json:"FinishedAt"`
	Healthcheck string `json:"Healthcheck"`
}

type PodmanContainerConfig struct {
	Labels map[string]string `json:"Labels"`
}

// ArtifactInspect represents the structure of artifact inspect output
type ArtifactInspect struct {
	Manifest ArtifactManifest `json:"Manifest"`
	Name     string           `json:"Name"`
	Digest   string           `json:"Digest"`
}

type ArtifactManifest struct {
	Layers []ArtifactLayer `json:"layers"`
}

type ArtifactLayer struct {
	Annotations map[string]string `json:"annotations,omitempty"`
}

// PodmanVolumeInspect contains the public volume identity needed to associate
// an application volume with installed image content. It intentionally omits
// Podman's private storage-image identity.
type PodmanVolumeInspect struct {
	Name      string            `json:"Name"`
	Driver    string            `json:"Driver"`
	CreatedAt string            `json:"CreatedAt"`
	Labels    map[string]string `json:"Labels"`
	Options   map[string]string `json:"Options"`
}

// PodmanContainerIdentity retains only image evidence from a create-event snapshot.
// Podman encodes ContainerInspectData as a JSON string containing inspect JSON.
type PodmanContainerIdentity struct {
	ID          string `json:"Id"`
	IsInfra     bool   `json:"IsInfra"`
	Image       string `json:"Image"`
	ImageDigest string `json:"ImageDigest"`
}

func (identity *PodmanContainerIdentity) UnmarshalJSON(data []byte) error {
	var snapshot string
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return nil // Optional malformed evidence must not discard lifecycle events.
	}
	type identityFields PodmanContainerIdentity
	var fields identityFields
	if err := json.Unmarshal([]byte(snapshot), &fields); err != nil {
		return nil
	}
	*identity = PodmanContainerIdentity(fields)
	return nil
}

// PodmanEvent represents the structure of a podman event as produced via a CLI events command.
// It should be noted that the CLI represents events differently from libpod. (notably the time properties)
// https://github.com/containers/podman/blob/main/cmd/podman/system/events.go#L81-L96
type PodmanEvent struct {
	// StoreOwner is attached by the watcher, never trusted from event JSON.
	StoreOwner           *v1beta1.Username        `json:"-"`
	ContainerInspectData *PodmanContainerIdentity `json:"ContainerInspectData,omitempty"`
	ContainerExitCode    *int                     `json:"ContainerExitCode,omitempty"`
	ID                   string                   `json:"ID"`
	Image                string                   `json:"Image"`
	Name                 string                   `json:"Name"`
	Status               string                   `json:"Status"`
	Type                 string                   `json:"Type"`
	TimeNano             int64                    `json:"timeNano"`
	HealthStatus         string                   `json:"health_status,omitempty"`
	Attributes           map[string]string        `json:"Attributes"`
}

type Podman struct {
	exec executer.Executer
	log  *log.PrefixLogger
	// timeout per client call
	timeout    time.Duration
	readWriter fileio.ReadWriter
	backoff    poll.Config
}

// PodmanFactory creates a podman client. A blank username means to use the process user.
type PodmanFactory func(user v1beta1.Username) (*Podman, error)

func NewPodmanFactory(log *log.PrefixLogger, backoff poll.Config, rwFactory fileio.ReadWriterFactory) PodmanFactory {
	return func(username v1beta1.Username) (*Podman, error) {
		readWriter, err := rwFactory(username)
		if err != nil {
			return nil, err
		}

		exec, err := ExecuterForUser(username)
		if err != nil {
			return nil, err
		}

		log.Debugf("Creating podman client for user %s", username)

		return NewPodman(
			log,
			exec,
			readWriter,
			backoff,
		), nil
	}
}

func NewPodman(log *log.PrefixLogger, exec executer.Executer, readWriter fileio.ReadWriter, backoff poll.Config) *Podman {
	return &Podman{
		log:        log,
		exec:       exec,
		timeout:    defaultPodmanTimeout,
		readWriter: readWriter,
		backoff:    backoff,
	}
}

// Pull pulls an image from the registry with optional retry and authentication via a pull secret.
// Logs progress periodically while the operation is in progress.
func (p *Podman) Pull(ctx context.Context, image string, opts ...ClientOption) (string, error) {
	options := &clientOptions{}
	for _, opt := range opts {
		opt(options)
	}

	return logProgress(ctx, p.log, "Pulling image, please wait...", func(ctx context.Context) (string, error) {
		return retryWithBackoff(ctx, p.log, p.backoff, func(ctx context.Context) (string, error) {
			return p.pullImage(ctx, image, options)
		})
	})
}

func (p *Podman) pullImage(ctx context.Context, image string, options *clientOptions) (string, error) {
	timeout := p.timeout
	if options.timeout > 0 {
		timeout = options.timeout
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args, err := p.appendAuthArgs([]string{"pull", image}, options)
	if err != nil {
		return "", err
	}
	args = options.appendTransportArgs(args, image, "")
	if options.signaturePolicyPath != "" {
		args = append(args, "--signature-policy", options.signaturePolicyPath)
	}
	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return "", fmt.Errorf("pull image: %w", deviceerrors.FromStderr(stderr, exitCode))
	}
	out := strings.TrimSpace(stdout)
	return out, nil
}

// PullArtifact pulls an artifact from the registry with optional retry and authentication via a pull secret.
// Logs progress periodically while the operation is in progress.
func (p *Podman) PullArtifact(ctx context.Context, artifact string, opts ...ClientOption) (string, error) {
	options := &clientOptions{}
	for _, opt := range opts {
		opt(options)
	}

	return logProgress(ctx, p.log, "Pulling artifact, please wait...", func(ctx context.Context) (string, error) {
		return retryWithBackoff(ctx, p.log, p.backoff, func(ctx context.Context) (string, error) {
			return p.pullArtifact(ctx, artifact, options)
		})
	})
}

func (p *Podman) pullArtifact(ctx context.Context, artifact string, options *clientOptions) (string, error) {
	timeout := p.timeout
	if options.timeout > 0 {
		timeout = options.timeout
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args, err := p.appendAuthArgs([]string{"artifact", "pull", artifact}, options)
	if err != nil {
		return "", err
	}
	args = options.appendTransportArgs(args, artifact, "")
	if err := p.EnsureArtifactSupport(ctx); err != nil {
		return "", err
	}

	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return "", fmt.Errorf("pull artifact: %w", deviceerrors.FromStderr(stderr, exitCode))
	}
	return strings.TrimSpace(stdout), nil
}

func (p *Podman) appendAuthArgs(args []string, options *clientOptions) ([]string, error) {
	path, err := options.pullSecret()
	if err != nil {
		return nil, err
	}
	if path == "" {
		return args, nil
	}
	exists, err := p.readWriter.PathExists(path)
	if err != nil {
		return nil, fmt.Errorf("check pull secret path: %w", err)
	}
	if exists {
		return append(args, "--authfile", path), nil
	}
	if options.pullSecretRequired {
		return nil, fmt.Errorf("required pull secret %q does not exist", path)
	}
	p.log.Errorf("Pull secret path %s does not exist", path)
	return args, nil
}

// ExtractArtifact to the given destination, which should be an already existing directory if the artifact contains multiple layers, otherwise podman will extract a single layer in the artifact to the destination path directly as a file.
//
// See
// https://github.com/opencontainers/image-spec/blob/main/manifest.md#guidelines-for-artifact-usage
// for details on the expected structure of artifacts. Regular images are considered artifacts by
// podman due to the intentional looseness of the spec.
func (p *Podman) ExtractArtifact(ctx context.Context, artifact, destination string) (string, error) {
	parsedArtifact, err := parseArtifactReference(artifact)
	if err != nil {
		return "", err
	}

	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	if err := p.EnsureArtifactSupport(ctx); err != nil {
		return "", err
	}

	args := []string{"artifact", "extract", parsedArtifact.selector, destination}
	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return "", fmt.Errorf("artifact extract: %w", deviceerrors.FromStderr(stderr, exitCode))
	}
	out := strings.TrimSpace(stdout)
	return out, nil
}

// Inspect returns the JSON output of the image inspection. The expectation is
// that the image exists in local container storage.
func (p *Podman) Inspect(ctx context.Context, image string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	args := []string{"inspect", image}
	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return "", fmt.Errorf("inspect image: %s: %w", image, deviceerrors.FromStderr(stderr, exitCode))
	}
	out := strings.TrimSpace(stdout)
	return out, nil
}

func (p *Podman) ImageExists(ctx context.Context, image string) bool {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	args := []string{"image", "exists", image}
	_, _, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	return exitCode == 0
}

// ImageID returns the immutable local identity selected by an image reference.
// Callers use it transiently to inspect held content independently of moved tags.
func (p *Podman) ImageID(ctx context.Context, image string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, "image", "inspect", "--format", "{{.Id}}", image)
	if exitCode != 0 {
		return "", fmt.Errorf("get image ID: %s: %w", image, deviceerrors.FromStderr(stderr, exitCode))
	}
	return strings.TrimSpace(stdout), nil
}

// Tag binds an existing local image identity to another local image reference.
func (p *Podman) Tag(ctx context.Context, source, target string) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	_, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, "tag", source, target)
	if exitCode != 0 {
		return fmt.Errorf("tag image %s as %s: %w", source, target, deviceerrors.FromStderr(stderr, exitCode))
	}
	return nil
}

// ImageMetadata returns the local image ID, content digest, and repository digests.
func (p *Podman) ImageMetadata(ctx context.Context, image string) (PodmanImageMetadata, error) {
	return p.imageMetadata(ctx, image, "inspect image metadata", "parse image metadata")
}

func (p *Podman) imageMetadata(ctx context.Context, image, inspectDescription, parseDescription string) (PodmanImageMetadata, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, "image", "inspect", "--format", "{{json .}}", image)
	if exitCode != 0 {
		return PodmanImageMetadata{}, fmt.Errorf("%s: %s: %w", inspectDescription, image, deviceerrors.FromStderr(stderr, exitCode))
	}
	var metadata PodmanImageMetadata
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &metadata); err != nil {
		return PodmanImageMetadata{}, fmt.Errorf("%s for %s: %w", parseDescription, image, err)
	}
	return metadata, nil
}

// ImageDigest returns the digest of the specified image.
// Returns empty string and error if the image does not exist or cannot be inspected.
func (p *Podman) ImageDigest(ctx context.Context, image string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	args := []string{"image", "inspect", "--format", "{{.Digest}}", image}
	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return "", fmt.Errorf("get image digest: %s: %w", image, deviceerrors.FromStderr(stderr, exitCode))
	}
	digest := strings.TrimSpace(stdout)
	return digest, nil
}

// ImageDigests returns the content digest and repository digests of the specified image.
// Repo digests are needed to compare local images with a registry's manifest digest.
func (p *Podman) ImageDigests(ctx context.Context, image string) ([]string, error) {
	metadata, err := p.imageMetadata(ctx, image, "get image digests", "parse image digests")
	if err != nil {
		return nil, err
	}
	return metadata.Digests(), nil
}

// ListImageDigests returns the content and repository digests for all images
// with one Podman invocation.
func (p *Podman) ListImageDigests(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	args := []string{"image", "ls", "--format", PodmanImageDigestsListFormat}
	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return nil, fmt.Errorf("list image digests: %w", deviceerrors.FromStderr(stderr, exitCode))
	}

	imageDigests, err := decodePodmanImageDigests(stdout)
	if err != nil {
		return nil, fmt.Errorf("parse listed image digests: %w", err)
	}

	digests := make([]string, 0, len(imageDigests)*2)
	for _, imageDigest := range imageDigests {
		digests = appendImageDigests(digests, imageDigest)
	}
	return digests, nil
}

// PodmanImageMetadata is the digest and runtime identity reported by Podman.
type PodmanImageMetadata struct {
	ID          string   `json:"Id"`
	Digest      string   `json:"Digest"`
	RepoDigests []string `json:"RepoDigests"`
}

// Digests returns the content digest and repository digests reported by Podman.
func (m PodmanImageMetadata) Digests() []string {
	return appendImageDigests(nil, m)
}

func decodePodmanImageDigests(output string) ([]PodmanImageMetadata, error) {
	output = strings.Trim(output, "\r\n")
	if output == "" {
		return []PodmanImageMetadata{}, nil
	}

	lines := strings.Split(output, "\n")
	imageDigests := make([]PodmanImageMetadata, 0, len(lines))
	for i, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		digest, repoDigestsJSON, ok := strings.Cut(line, "\t")
		if !ok {
			return nil, fmt.Errorf("image digest line %d is missing its separator", i+1)
		}

		var repoDigests []string
		if err := json.Unmarshal([]byte(repoDigestsJSON), &repoDigests); err != nil {
			return nil, fmt.Errorf("parse repository digests on image line %d: %w", i+1, err)
		}
		imageDigests = append(imageDigests, PodmanImageMetadata{Digest: digest, RepoDigests: repoDigests})
	}
	return imageDigests, nil
}

func appendImageDigests(digests []string, inspectResult PodmanImageMetadata) []string {
	if digest := strings.TrimSpace(inspectResult.Digest); digest != "" {
		digests = append(digests, digest)
	}
	for _, digest := range inspectResult.RepoDigests {
		if digest = strings.TrimSpace(digest); digest != "" {
			digests = append(digests, digest)
		}
	}
	return digests
}

// ArtifactExists returns true if the artifact exists in storage otherwise false.
func (p *Podman) ArtifactExists(ctx context.Context, artifact string) bool {
	parsedArtifact, err := parseArtifactReference(artifact)
	if err != nil {
		return false
	}

	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	args := []string{"artifact", "inspect", parsedArtifact.selector}
	_, _, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	return exitCode == 0
}

func (p *Podman) artifactInspect(ctx context.Context, selector string) (*ArtifactInspect, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	args := []string{"artifact", "inspect", selector}
	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return nil, fmt.Errorf("artifact inspect: %w", deviceerrors.FromStderr(stderr, exitCode))
	}

	var inspectResult ArtifactInspect
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &inspectResult); err != nil {
		return nil, fmt.Errorf("unmarshal artifact inspect output: %w", err)
	}

	return &inspectResult, nil
}

// ArtifactDigest returns the digest of the specified artifact.
func (p *Podman) ArtifactDigest(ctx context.Context, reference string) (string, error) {
	parsedReference, err := parseArtifactReference(reference)
	if err != nil {
		return "", err
	}

	observedDigest, err := p.artifactDigest(ctx, parsedReference)
	if err != nil {
		return "", err
	}
	return observedDigest.String(), nil
}

func (p *Podman) artifactDigest(ctx context.Context, parsedReference parsedArtifactReference) (digest.Digest, error) {
	if err := p.EnsureArtifactSupport(ctx); err != nil {
		return "", err
	}

	inspect, err := p.artifactInspect(ctx, parsedReference.selector)
	if err != nil {
		return "", err
	}

	if inspect.Digest == "" {
		return "", fmt.Errorf("artifact digest empty for %s", parsedReference.named.String())
	}

	observedDigest, err := digest.Parse(inspect.Digest)
	if err != nil {
		return "", fmt.Errorf("invalid artifact digest for %s: %w", parsedReference.named.String(), err)
	}
	if parsedReference.digest != "" && observedDigest != parsedReference.digest {
		return "", fmt.Errorf("artifact digest mismatch for %s: requested %s, observed %s", parsedReference.named.String(), parsedReference.digest, observedDigest)
	}
	return observedDigest, nil
}

type parsedArtifactReference struct {
	selector string
	digest   digest.Digest
	named    ref.Named
}

func parseArtifactReference(reference string) (parsedArtifactReference, error) {
	parsed, err := ref.Parse(reference)
	if err != nil {
		return parsedArtifactReference{}, fmt.Errorf("parse artifact reference %q: %w", reference, err)
	}
	named, ok := parsed.(ref.Named)
	if !ok {
		return parsedArtifactReference{}, fmt.Errorf("artifact reference %q has no repository name", reference)
	}
	parsedReference := parsedArtifactReference{selector: reference, named: named}
	if canonical, ok := parsed.(ref.Canonical); ok {
		if _, tagged := parsed.(ref.Tagged); tagged {
			return parsedArtifactReference{}, fmt.Errorf("artifact reference %q combines a tag and digest", reference)
		}
		parsedDigest := canonical.Digest()
		if err := parsedDigest.Validate(); err != nil {
			return parsedArtifactReference{}, fmt.Errorf("invalid artifact digest for %s: %w", reference, err)
		}
		parsedReference.selector = parsedDigest.Encoded()
		parsedReference.digest = parsedDigest
	}
	return parsedReference, nil
}

// ImmutableArtifactReference resolves a local artifact to a validated,
// digest-pinned reference and the manifest digest used for extraction.
func (p *Podman) ImmutableArtifactReference(ctx context.Context, reference string) (string, string, error) {
	parsedReference, err := parseArtifactReference(reference)
	if err != nil {
		return reference, "", err
	}
	observedDigest, err := p.artifactDigest(ctx, parsedReference)
	if err != nil {
		return reference, "", err
	}
	return ref.TrimNamed(parsedReference.named).String() + "@" + observedDigest.String(), observedDigest.String(), nil
}

// IsImmutablePodmanImageID reports whether value is a full local Podman image ID.
func IsImmutablePodmanImageID(value string) bool {
	if len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// InspectArtifactAnnotations inspects an OCI artifact and returns its annotations map.
func (p *Podman) InspectArtifactAnnotations(ctx context.Context, reference string) (map[string]string, error) {
	parsedReference, err := parseArtifactReference(reference)
	if err != nil {
		return nil, err
	}

	if err := p.EnsureArtifactSupport(ctx); err != nil {
		return nil, err
	}

	inspect, err := p.artifactInspect(ctx, parsedReference.selector)
	if err != nil {
		return nil, err
	}

	return extractArtifactAnnotations(inspect), nil
}

// ListImages returns a list of all container images stored on the device.
// Returns image references in the format "repository:tag" or image ID for untagged images.
func (p *Podman) ListImages(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	// Use a format that handles both tagged and untagged images
	// For tagged images: "repository:tag"
	// For untagged images: use the image ID (short format)
	// Digest-only images may have a repository but no tag; inspect them by ID.
	args := []string{"image", "ls", "--format", "{{if and .Repository (ne .Repository \"<none>\") .Tag (ne .Tag \"<none>\")}}{{.Repository}}:{{.Tag}}{{else}}{{.ID}}{{end}}"}
	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return nil, fmt.Errorf("list images: %w", deviceerrors.FromStderr(stderr, exitCode))
	}

	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	imagesSeen := make(map[string]struct{})
	images := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if _, ok := imagesSeen[line]; !ok {
			imagesSeen[line] = struct{}{}
			images = append(images, line)
		}
	}

	return images, nil
}

// ListArtifacts returns a list of all OCI artifacts stored on the device.
func (p *Podman) ListArtifacts(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	if err := p.EnsureArtifactSupport(ctx); err != nil {
		return nil, err
	}

	args := []string{"artifact", "ls", "--format", "{{.Name}}"}
	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return nil, fmt.Errorf("list artifacts: %w", deviceerrors.FromStderr(stderr, exitCode))
	}

	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	artifactsSeen := make(map[string]struct{})
	artifacts := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if _, ok := artifactsSeen[line]; !ok {
			artifactsSeen[line] = struct{}{}
			artifacts = append(artifacts, line)
		}
	}

	return artifacts, nil
}

// RemoveImage removes the specified container image from Podman.
// Returns an error if the removal fails. Handles non-existent images gracefully.
func (p *Podman) RemoveImage(ctx context.Context, image string) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	args := []string{"image", "rm", image}
	_, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		// Check if error is due to image not existing
		if strings.Contains(stderr, noSuchImageErrorSubstring) || strings.Contains(stderr, imageNotKnownErrorSubstring) {
			// Image doesn't exist - this is acceptable, return nil
			return nil
		}
		return fmt.Errorf("remove image %s: %w", image, deviceerrors.FromStderr(stderr, exitCode))
	}
	return nil
}

// RemoveArtifact removes the specified OCI artifact from Podman.
// Returns an error if the removal fails. Handles non-existent artifacts gracefully.
func (p *Podman) RemoveArtifact(ctx context.Context, artifact string) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	if err := p.EnsureArtifactSupport(ctx); err != nil {
		return err
	}

	args := []string{"artifact", "rm", artifact}
	_, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		// Check if error is due to artifact not existing
		if strings.Contains(stderr, noSuchArtifactErrorSubstring) || strings.Contains(stderr, artifactNotKnownErrorSubstring) {
			// Artifact doesn't exist - this is acceptable, return nil
			return nil
		}
		return fmt.Errorf("remove artifact %s: %w", artifact, deviceerrors.FromStderr(stderr, exitCode))
	}
	return nil
}

// extractArtifactAnnotations parses the podman artifact inspect JSON output and extracts annotations
func extractArtifactAnnotations(inspect *ArtifactInspect) map[string]string {
	// Merge annotations from all layers in the manifest
	annotations := make(map[string]string)
	for _, layer := range inspect.Manifest.Layers {
		for key, value := range layer.Annotations {
			annotations[key] = value
		}
	}

	return annotations
}

// ExecInContainer runs the given command inside a container via `podman exec`
// and returns stdout, stderr, and the exit code.
func (p *Podman) ExecInContainer(ctx context.Context, container string, args ...string) (string, string, int) {
	cmdArgs := append([]string{"exec", container}, args...)
	return p.exec.ExecuteWithContext(ctx, podmanCmd, cmdArgs...)
}

// pipeConn wraps an os/exec Cmd's stdin/stdout pipes as an io.ReadWriteCloser.
type pipeConn struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser

	closeOnce sync.Once
	closeErr  error
}

func (c *pipeConn) Read(p []byte) (int, error)  { return c.stdout.Read(p) }
func (c *pipeConn) Write(p []byte) (int, error) { return c.stdin.Write(p) }

// Close is idempotent and safe to call concurrently: callers (e.g. console session
// bridging) may close the connection both explicitly and via a ctx-cancellation watcher.
// exec.Cmd.Wait is not safe to call more than once, so the underlying close/kill/wait
// sequence only ever runs once; later callers block on and receive the same result.
func (c *pipeConn) Close() error {
	c.closeOnce.Do(func() {
		stdinErr := c.stdin.Close()
		stdoutErr := c.stdout.Close()
		var killErr error
		if c.cmd.Process != nil {
			killErr = c.cmd.Process.Kill()
		}
		waitErr := c.cmd.Wait()
		c.closeErr = errors.Join(stdinErr, stdoutErr, killErr, waitErr)
	})
	return c.closeErr
}

// Exec runs a short-lived `podman exec <containerName> <cmd...>` and returns an
// error when the command exits non-zero. Used by console sessions to reap leftover
// in-container clients that survive host-side podman exec teardown.
func (p *Podman) Exec(ctx context.Context, containerName string, cmd ...string) error {
	_, stderr, exitCode := p.ExecInContainer(ctx, containerName, cmd...)
	if exitCode != 0 {
		return fmt.Errorf("podman exec %s: %w", containerName, deviceerrors.FromStderr(stderr, exitCode))
	}
	return nil
}

// ExecStream starts `podman exec -i <containerName> <cmd...>` and returns the
// process's stdin/stdout as an io.ReadWriteCloser. Caller must Close() to release resources.
func (p *Podman) ExecStream(ctx context.Context, containerName string, cmd ...string) (io.ReadWriteCloser, error) {
	args := append([]string{"exec", "-i", containerName}, cmd...)
	c := p.exec.CommandContext(ctx, podmanCmd, args...)

	stdin, err := c.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("creating stdin pipe for podman exec %s: %w", containerName, err)
	}
	stdout, err := c.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("creating stdout pipe for podman exec %s: %w", containerName, err)
	}

	if err := c.Start(); err != nil {
		return nil, fmt.Errorf("starting podman exec %s: %w", containerName, err)
	}
	return &pipeConn{cmd: c, stdin: stdin, stdout: stdout}, nil
}

// EventsSinceCmd returns a command to get podman events since the given time. After creating the command, it should be started with exec.Start().
// When the events are in sync with the current time a sync event is emitted.
func (p *Podman) EventsSinceCmd(ctx context.Context, events []string, sinceTime string) *exec.Cmd {
	args := []string{"events", "--format", "json", "--since", sinceTime}
	for _, event := range events {
		args = append(args, "--filter", fmt.Sprintf("event=%s", event))
	}

	return p.exec.CommandContext(ctx, podmanCmd, args...)
}

func (p *Podman) Mount(ctx context.Context, image string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	args := []string{
		"image",
		"mount",
		image,
	}
	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return "", fmt.Errorf("mount image: %s: %w", image, deviceerrors.FromStderr(stderr, exitCode))
	}

	out := strings.TrimSpace(stdout)
	return out, nil
}

func (p *Podman) Unmount(ctx context.Context, image string) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	args := []string{
		"image",
		"unmount",
		image,
	}
	_, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return fmt.Errorf("unmount image: %s: %w", image, deviceerrors.FromStderr(stderr, exitCode))
	}
	return nil
}

func (p *Podman) Copy(ctx context.Context, src, dst string) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	args := []string{"cp", src, dst}
	_, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return fmt.Errorf("copy %s to %s: %w", src, dst, deviceerrors.FromStderr(stderr, exitCode))
	}
	return nil
}

func (p *Podman) InspectLabels(ctx context.Context, image string) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	resp, err := p.Inspect(ctx, image)
	if err != nil {
		return nil, err
	}

	var inspectData []PodmanInspect
	if err := json.Unmarshal([]byte(resp), &inspectData); err != nil {
		return nil, fmt.Errorf("parse image inspect response: %w", err)
	}

	if len(inspectData) == 0 {
		return nil, fmt.Errorf("no image config found")
	}

	return inspectData[0].Config.Labels, nil
}

func (p *Podman) StopContainers(ctx context.Context, labels []string) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	args := []string{"stop"}
	for _, label := range labels {
		args = append(args, "--filter", fmt.Sprintf("label=%s", label))
	}
	_, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return fmt.Errorf("stop containers: %w", deviceerrors.FromStderr(stderr, exitCode))
	}
	return nil
}

func (p *Podman) RemoveContainer(ctx context.Context, labels []string) error {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	args := []string{"rm"}
	for _, label := range labels {
		args = append(args, "--filter", fmt.Sprintf("label=%s", label))
	}
	_, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return fmt.Errorf("remove containers: %w", deviceerrors.FromStderr(stderr, exitCode))
	}
	return nil
}

func (p *Podman) CreateVolume(ctx context.Context, name string, labels []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	args := []string{"volume", "create", name}
	for _, label := range labels {
		args = append(args, "--label", label)
	}

	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return "", fmt.Errorf("create volume: %s: %w", strings.TrimSpace(stdout), deviceerrors.FromStderr(stderr, exitCode))
	}

	inspectArgs := []string{"volume", "inspect", name, "--format", "{{.Mountpoint}}"}
	mountpointOut, inspectStderr, inspectExit := p.exec.ExecuteWithContext(ctx, podmanCmd, inspectArgs...)
	if inspectExit != 0 {
		return "", fmt.Errorf("inspect volume mountpoint: %w", deviceerrors.FromStderr(inspectStderr, inspectExit))
	}

	mountpoint := strings.TrimSpace(mountpointOut)

	return mountpoint, nil
}

type podmanVolume struct {
	Name string `json:"Name"`
}

func (p *Podman) ListVolumes(ctx context.Context, labels []string, filters []string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	args := []string{
		"volume",
		"ls",
		"--format",
		"json",
	}
	args = applyFilters(args, labels, filters)
	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return nil, fmt.Errorf("list volumes: %w", deviceerrors.FromStderr(stderr, exitCode))
	}
	var podVols []podmanVolume
	err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &podVols)
	if err != nil {
		return nil, fmt.Errorf("unmarshal volumes: %w", err)
	}
	volumesSeen := make(map[string]struct{})
	volumes := make([]string, 0, len(podVols))
	for _, volume := range podVols {
		if _, ok := volumesSeen[volume.Name]; !ok {
			volumesSeen[volume.Name] = struct{}{}
			volumes = append(volumes, volume.Name)
		}
	}
	return volumes, nil
}

func (p *Podman) VolumeExists(ctx context.Context, name string) bool {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	args := []string{"volume", "exists", name}
	_, _, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	return exitCode == 0
}

func (p *Podman) inspectVolumeProperty(ctx context.Context, name string, property string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	args := []string{"volume", "inspect", name, "--format", property}
	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return "", fmt.Errorf("inspect volume property %s: %w", property, deviceerrors.FromStderr(stderr, exitCode))
	}

	return strings.TrimSpace(stdout), nil
}

func (p *Podman) InspectVolumeDriver(ctx context.Context, name string) (string, error) {
	return p.inspectVolumeProperty(ctx, name, "{{.Driver}}")
}

// InspectVolumeOptionType returns the volume's "type" mount option (e.g. "tmpfs"
// for a tmpfs-backed local volume), or an empty string if not set.
func (p *Podman) InspectVolumeOptionType(ctx context.Context, name string) (string, error) {
	return p.inspectVolumeProperty(ctx, name, "{{.Options.type}}")
}

func (p *Podman) InspectVolumeMount(ctx context.Context, name string) (string, error) {
	return p.inspectVolumeProperty(ctx, name, "{{.Mountpoint}}")
}

// InspectVolume returns only public Podman volume fields. In particular, it
// does not infer an image ID from StorageID or inspect Podman's private state.
func (p *Podman) InspectVolume(ctx context.Context, name string) (*PodmanVolumeInspect, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, "volume", "inspect", name, "--format", "{{json .}}")
	if exitCode != 0 {
		return nil, fmt.Errorf("inspect volume %s: %w", name, deviceerrors.FromStderr(stderr, exitCode))
	}

	var inspect PodmanVolumeInspect
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &inspect); err == nil && inspect.Name != "" {
		return &inspect, nil
	}
	var inspections []PodmanVolumeInspect
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &inspections); err != nil {
		return nil, fmt.Errorf("parse volume inspection for %s: %w", name, err)
	}
	if len(inspections) != 1 || inspections[0].Name == "" {
		return nil, fmt.Errorf("parse volume inspection for %s: expected one named volume", name)
	}
	return &inspections[0], nil
}

func (p *Podman) RemoveVolumes(ctx context.Context, volumes ...string) error {
	for _, volume := range volumes {
		nctx, cancel := context.WithTimeout(ctx, p.timeout)
		args := []string{"volume", "rm", volume}
		_, stderr, exitCode := p.exec.ExecuteWithContext(nctx, podmanCmd, args...)
		cancel()
		if exitCode != 0 {
			return fmt.Errorf("remove volumes: %w", deviceerrors.FromStderr(stderr, exitCode))
		}
		p.log.Infof("Removed volume %s", volume)
	}
	return nil
}

func applyFilters(args, labels, filters []string) []string {
	for _, label := range labels {
		args = append(args, "--filter", fmt.Sprintf("label=%s", label))
	}

	for _, filter := range filters {
		args = append(args, "--filter", filter)
	}
	return args
}

func (p *Podman) ListNetworks(ctx context.Context, labels []string, filters []string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	args := []string{
		"network",
		"ls",
		"--format",
		"{{.Network.ID}}",
	}
	args = applyFilters(args, labels, filters)

	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return nil, fmt.Errorf("list networks: %w", deviceerrors.FromStderr(stderr, exitCode))
	}

	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	networkSeen := make(map[string]struct{})
	for _, line := range lines {
		// handle multiple networks comma separated
		networks := strings.Split(line, ",")
		for _, network := range networks {
			network = strings.TrimSpace(network)
			if network != "" {
				networkSeen[network] = struct{}{}
			}
		}
	}

	var networks []string
	for network := range networkSeen {
		networks = append(networks, network)
	}
	return networks, nil
}

func (p *Podman) RemoveNetworks(ctx context.Context, networks ...string) error {
	for _, network := range networks {
		nctx, cancel := context.WithTimeout(ctx, p.timeout)
		args := []string{"network", "rm", network}
		_, stderr, exitCode := p.exec.ExecuteWithContext(nctx, podmanCmd, args...)
		cancel()
		if exitCode != 0 {
			return fmt.Errorf("remove networks: %w", deviceerrors.FromStderr(stderr, exitCode))
		}
		p.log.Infof("Removed network %s", network)
	}
	return nil
}

func (p *Podman) ListPods(ctx context.Context, labels []string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	// pods created by podman-compose don't have the compose project label,
	// so we need to get pod IDs from the containers that do have the label
	args := []string{
		"ps",
		"-a",
		"--format",
		"{{.Pod}}",
	}
	args = applyFilters(args, labels, []string{})

	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return nil, fmt.Errorf("list pods: %w", deviceerrors.FromStderr(stderr, exitCode))
	}

	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	podSeen := make(map[string]struct{})
	for _, line := range lines {
		line = strings.TrimSpace(line)
		// skip empty lines and containers not in a pod
		if line == "" || line == "--" {
			continue
		}
		podSeen[line] = struct{}{}
	}

	var pods []string
	for pod := range podSeen {
		pods = append(pods, pod)
	}
	return pods, nil
}

func (p *Podman) RemovePods(ctx context.Context, pods ...string) error {
	for _, pod := range pods {
		nctx, cancel := context.WithTimeout(ctx, p.timeout)
		args := []string{"pod", "rm", pod}
		_, stderr, exitCode := p.exec.ExecuteWithContext(nctx, podmanCmd, args...)
		cancel()
		if exitCode != 0 {
			return fmt.Errorf("remove pods: %w", deviceerrors.FromStderr(stderr, exitCode))
		}
		p.log.Infof("Removed pod %s", pod)
	}
	return nil
}

func (p *Podman) Unshare(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	args = append([]string{"unshare"}, args...)
	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return "", fmt.Errorf("unshare: %w", deviceerrors.FromStderr(stderr, exitCode))
	}
	out := strings.TrimSpace(stdout)
	return out, nil
}

func (p *Podman) CopyContainerData(ctx context.Context, image, destPath string) error {
	return copyContainerData(ctx, p.log, p.readWriter, p, image, destPath)
}

func (p *Podman) Compose() *Compose {
	return &Compose{
		Podman: p,
	}
}

type PodmanVersion struct {
	Major int
	Minor int
}

// EnsureArtifactSupport verifies the local podman version can execute artifact commands.
func (p *Podman) EnsureArtifactSupport(ctx context.Context) error {
	version, err := p.Version(ctx)
	if err != nil {
		return fmt.Errorf("%w: checking podman version: %w", deviceerrors.ErrNoRetry, err)
	}
	if !version.GreaterOrEqual(5, 5) {
		return fmt.Errorf("%w: OCI artifact operations require podman >= 5.5, found %d.%d", deviceerrors.ErrNoRetry, version.Major, version.Minor)
	}
	return nil
}

func (v PodmanVersion) GreaterOrEqual(major, minor int) bool {
	if v.Major > major {
		return true
	}
	if v.Major == major && v.Minor >= minor {
		return true
	}
	return false
}

// Version returns the major and monor versions of podman.
func (p *Podman) Version(ctx context.Context) (*PodmanVersion, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	args := []string{"--version"} // podman version --format "{{.Version}}" has some unexpectecd failure cases in testing
	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return nil, fmt.Errorf("podman --version: %w", deviceerrors.FromStderr(stderr, exitCode))
	}

	// Example: "podman version 5.4.2"
	fields := strings.Fields(stdout)
	if len(fields) < 3 {
		return nil, fmt.Errorf("unexpected podman version output: %q", stdout)
	}

	versionStr := fields[len(fields)-1]
	parts := strings.SplitN(versionStr, ".", 3)

	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return nil, fmt.Errorf("parse major version: %w", err)
	}

	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return nil, fmt.Errorf("parse minor version: %w", err)
	}

	return &PodmanVersion{Major: major, Minor: minor}, nil
}

// GetImageCopyTmpDir returns the image copy tmp dir exposed by the podman info API.
func (p *Podman) GetImageCopyTmpDir(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	args := []string{"info", "--format", "{{.Store.ImageCopyTmpDir}}"}
	stdout, stderr, exitCode := p.exec.ExecuteWithContext(ctx, podmanCmd, args...)
	if exitCode != 0 {
		return "", fmt.Errorf("get image copy tmpdir: %w", deviceerrors.FromStderr(stderr, exitCode))
	}

	tmpDir := strings.TrimSpace(stdout)
	return tmpDir, nil
}

func IsPodmanRootless() bool {
	return os.Geteuid() != 0
}

func copyContainerData(ctx context.Context, log *log.PrefixLogger, writer fileio.Writer, podman *Podman, image, destPath string) (err error) {
	var mountPoint string

	rootless := IsPodmanRootless()
	if rootless {
		log.Warnf("Running in rootless mode this is for testing only")
		mountPoint, err = podman.Unshare(ctx, "podman", "image", "mount", image)
		if err != nil {
			return fmt.Errorf("failed to execute podman share: %w", err)
		}
	} else {
		mountPoint, err = podman.Mount(ctx, image)
		if err != nil {
			return fmt.Errorf("failed to mount image: %w", err)
		}
	}

	if err := writer.MkdirAll(destPath, fileio.DefaultDirectoryPermissions); err != nil {
		return fmt.Errorf("failed to dest create directory: %w", err)
	}

	defer func() {
		if err := podman.Unmount(ctx, image); err != nil {
			log.Errorf("failed to unmount image: %s %v", image, err)
		}
	}()

	// recursively copy image files to agent destination
	if err := copyData(ctx, log, writer, mountPoint, destPath); err != nil {
		return fmt.Errorf("error during copy: %w", err)
	}

	return nil
}

func copyData(ctx context.Context, log *log.PrefixLogger, writer fileio.Writer, srcRoot, destRoot string) error {
	walkRoot := writer.PathFor(srcRoot)
	return filepath.Walk(walkRoot, func(walkedSrc string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}

		relPath, err := filepath.Rel(walkRoot, walkedSrc)
		if err != nil {
			return fmt.Errorf("computing relative path: %w", err)
		}

		realSrc := filepath.Join(srcRoot, relPath)
		relDest := filepath.Join(destRoot, relPath)

		if info.IsDir() {
			if info.Name() == "merged" {
				log.Tracef("Skipping merged directory: %s", walkedSrc)
				return nil
			}

			// create the directory in the destination
			log.Tracef("Creating directory: %s", relDest)

			// ensure any directories in the image are also created
			return writer.MkdirAll(relDest, fileio.DefaultDirectoryPermissions)
		}

		log.Tracef("Copying file from %s to %s", realSrc, relDest)
		return writer.CopyFile(realSrc, relDest)
	})
}

// SanitizePodmanLabel sanitizes a string to be used as a label in Podman.
// Podman labels must be lowercase and can only contain alpha numeric
// characters, hyphens, and underscores. Any other characters are replaced with
// an underscore.
func SanitizePodmanLabel(name string) string {
	var result strings.Builder
	result.Grow(len(name))

	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		// lower case alpha numeric characters, hyphen, and underscore are allowed
		case (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_':
			result.WriteByte(c)
		// upper case alpha characters are converted to lower case
		case c >= 'A' && c <= 'Z':
			// add 32 to ascii value convert to lower case
			result.WriteByte(c + 32)
		// any special characters are replaced with an underscore
		default:
			result.WriteByte('_')
		}
	}

	return result.String()
}

func retryWithBackoff(ctx context.Context, log *log.PrefixLogger, backoff poll.Config, operation func(context.Context) (string, error)) (string, error) {
	var result string
	var retriableErr error
	err := poll.BackoffWithContext(ctx, backoff, func(ctx context.Context) (bool, error) {
		var err error
		retriableErr = nil
		result, err = operation(ctx)
		if err != nil {
			if !deviceerrors.IsRetryable(err) {
				log.Error(err)
				return false, err
			}
			retriableErr = err
			log.Warnf("A retriable error occurred: %s", err)
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		if retriableErr != nil {
			err = fmt.Errorf("%w: %w", retriableErr, err)
		}
		return "", err
	}
	return result, nil
}

func logProgress(ctx context.Context, log *log.PrefixLogger, msg string, fn func(ctx context.Context) (string, error)) (string, error) {
	doneCh := make(chan struct{})
	defer close(doneCh)

	startTime := time.Now()
	go func() {
		ticker := time.NewTicker(defaultPullLogInterval)
		defer ticker.Stop()

		for {
			select {
			case <-doneCh:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				elapsed := time.Since(startTime)
				log.Infof("%s (elapsed: %v)", msg, elapsed)
			}
		}
	}()

	return fn(ctx)
}
