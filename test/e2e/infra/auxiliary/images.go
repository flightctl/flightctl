package auxiliary

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/flightctl/flightctl/test/harness/containers"
	"github.com/opencontainers/go-digest"
	"github.com/sirupsen/logrus"
)

const (
	agentBundlePattern = "agent-images-bundle-*.tar"
	appBundleName      = "app-images-bundle.tar"

	// uploadConcurrency bounds how many images are copied out of a bundle at once.
	// This is I/O-bound work (reading tar offsets, pushing to a local registry), so
	// running several in parallel overlaps their I/O wait without oversubscribing the
	// runner's CPU. CI runners have enough headroom for 8 concurrent copies.
	uploadConcurrency = 8

	// perCopyTimeout bounds a single "skopeo copy" invocation. Without it, a hung
	// copy would pin an uploadConcurrency semaphore slot indefinitely and block aux
	// startup forever; the largest observed single-image copy in CI is well under
	// this budget.
	perCopyTimeout = 5 * time.Minute

	// registryCheckTimeout bounds the short requests that only involve the local registry.
	registryCheckTimeout = 30 * time.Second

	// bundleCopyRetries bounds retries for copying images out of the local app/agent
	// bundles into the local registry. CI has seen one-off local-registry 500s while
	// checking or writing blobs; retrying keeps those transient startup blips from
	// failing an entire shard before any spec code runs.
	bundleCopyRetries   = 3
	bundleCopyRetryWait = 5 * time.Second
)

// externalTestImages are external images used by e2e infrastructure or specs
// that are not built locally, so they do not appear in an app/agent bundle (see
// UploadImages). Mirroring them into the local registry avoids runtime pulls
// from external registries, which is required for disconnected profiles. List them in
// test/harness/containers/images.lock too.
var externalTestImages = []string{
	"quay.io/flightctl-tests/alpine:v1",
	"quay.io/flightctl-tests/nginx:v1",
	"quay.io/flightctl-tests/nginx:1.28-alpine-slim",
	"quay.io/flightctl-tests/nginx-config-artifact:latest",
	"quay.io/flightctl-tests/nginx-html-artifact-image:latest",
	"quay.io/flightctl-tests/quadlet-app-artifact:latest",
	"quay.io/flightctl-tests/quadlet-app-artifact:with-image-ref",
	"quay.io/flightctl-tests/quadlet-test/quadlet-app-artifact:with-image-ref",
	"quay.io/flightctl-tests/model-artifact:latest",
	"quay.io/flightctl-tests/busybox-dummy-artifact:latest",
	"quay.io/containerdisks/fedora:40",
	"quay.io/containerdisks/fedora:41",
	"quay.io/rh_ee_camadorg/oci-app-ko:latest",
	"ghcr.io/homebrew/core/sqlite:3.50.2",
	"registry.access.redhat.com/ubi9/python-312:latest",
	// Microshift payload images. They are pulled by digest, so the copy keeps
	// the manifest list and the local registry serves them by that digest.
	"docker.io/kindest/kindnetd@sha256:7a9c9fa59dd517cdc2c82eef1e51392524dd285e9cf7cb5a851c49f294d6cd11",
	"ghcr.io/topolvm/topolvm-with-sidecar:0.36.2",
	"quay.io/okd/scos-content@sha256:15f7c73f9dc18306517efbe262185db61897fe61677d8e3d20b9944217d6c915",
	"quay.io/okd/scos-content@sha256:353c0d285cf299d838db5ca9e7220d03c984c92d791d9c20ca4bbc7ecd6dfa6d",
	"quay.io/okd/scos-content@sha256:459c4a1cef26ce99a3e0ac6706f6dc4ae74077520ca5913142f1879252fc54e0",
	"quay.io/okd/scos-content@sha256:54079c187b09c1c2b7c4d02be9d439fa3d81ceef5a7de589e82bccc6b2c06737",
	"quay.io/okd/scos-content@sha256:6840ef0af4ff577e791b513218e3bb7ab2c11b88511c03f54f14463205dfd536",
	"quay.io/okd/scos-content@sha256:90eb67d5e93e014b8da68330a4b10d044f9c44645c4b77e9e88a7a0bec91f606",
	"quay.io/okd/scos-content@sha256:aa36c472584a0c689573eda62e425ebb25452b2a33c5254287950407d4f67f69",
	"quay.io/okd/scos-content@sha256:b30af9c33bd2e2ff2a6adc7cabbbd7dbc4d0550a8c0fee1ed1d979898311fcb3",
	"quay.io/okd/scos-content@sha256:c71d447bde99e4c6fa8bc2c485e5343f2ba5292c17051c512db4a1a0b97b0df8",
	"quay.io/okd/scos-content@sha256:e720c586aada1b5ef44c5fee27aa84f7279205108689ea2942d3eabfda7e831c",
	"quay.io/okd/scos-content@sha256:f1ca9a58e0ebd6ede8f22c9695a0c492ae8798f2caf156e5b0a81359d7fca9ad",
}

// MirrorExternalTestImages copies each image in externalTestImages straight
// into the local registry, in parallel across images. Images that a reused
// registry already has with their locked content are skipped, so later suites and
// runs need no external registry.
func (s *Services) MirrorExternalTestImages(ctx context.Context) error {
	logrus.Infof("Mirroring %d external test image(s) into registry %s", len(externalTestImages), s.Registry.URL)

	sem := make(chan struct{}, uploadConcurrency)
	errCh := make(chan error, len(externalTestImages))
	var wg sync.WaitGroup
	for _, ref := range externalTestImages {
		wg.Add(1)
		go func(ref string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			errCh <- s.copyExternalImage(ctx, ref)
		}(ref)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		if err != nil {
			return err
		}
	}
	logrus.Info("External test image mirroring completed")
	return nil
}

// externalImageTarget returns where the local registry keeps an external image. The
// specs use the reference in path. The one in marker names the locked content: a copy
// can have another digest than the original, because only one platform of a manifest
// list is copied, so the digest alone does not show whether an image is current. Both
// are the same for images that are pulled by digest.
func externalImageTarget(ref, digest string) (path, marker string) {
	path = ref
	if idx := strings.Index(ref, "/"); idx != -1 {
		path = ref[idx+1:]
	}
	short := strings.TrimPrefix(digest, "sha256:")
	if len(short) > 12 {
		short = short[:12]
	}
	if at := strings.Index(path, "@"); at != -1 {
		path = path[:at] + ":payload-" + short
		return path, path
	}
	repository := path
	if colon := strings.LastIndex(path, ":"); colon > strings.LastIndex(path, "/") {
		repository = path[:colon]
	}
	return path, repository + ":locked-" + short
}

// lockedImageDigest returns the digest that images.lock has for ref, or "".
func lockedImageDigest(ref string) string {
	sources := containers.ImageSources(ref)
	if len(sources) == 0 {
		return ""
	}
	_, digest, _ := strings.Cut(sources[0], "@")
	return digest
}

// registryHasSame reports whether both references exist in the local registry and have
// the same manifest. Any error means no: the image is then copied again.
func (s *Services) registryHasSame(ctx context.Context, path, marker string) bool {
	ctx, cancel := context.WithTimeout(ctx, registryCheckTimeout)
	defer cancel()
	manifest := func(path string) []byte {
		//nolint:gosec // G204: the URL is the test registry and path comes from externalTestImages.
		output, err := exec.CommandContext(ctx, "skopeo", "inspect", "--raw", "--tls-verify=false",
			fmt.Sprintf("docker://%s/%s", s.Registry.URL, path)).Output()
		if err != nil {
			return nil
		}
		return output
	}
	want := manifest(marker)
	if len(want) == 0 {
		return false
	}
	return path == marker || bytes.Equal(manifest(path), want)
}

// copyExternalImage copies a single image to the registry, from the mirror of the test
// images or else from the registry it comes from. Both are external, so transient
// failures are retried. Every attempt has a timeout, so a hung skopeo process can't
// block the uploadConcurrency semaphore indefinitely.
func (s *Services) copyExternalImage(ctx context.Context, ref string) error {
	digest := lockedImageDigest(ref)
	path, marker := externalImageTarget(ref, digest)
	if digest != "" && s.registryHasSame(ctx, path, marker) {
		logrus.Debugf("%s is already in the registry", ref)
		return nil
	}

	// Recent skopeo versions fail to copy the signatures of Red Hat images, unless the
	// host is configured to store them. The content is pinned by its digest anyway.
	args := []string{"copy", "--remove-signatures", "--dest-tls-verify=false"}
	if strings.Contains(ref, "@") {
		// A digest reference is pulled by digest. Push the whole manifest list
		// under a tag, so the registry also serves it by that digest.
		args = append(args, "--all", "--preserve-digests")
	}
	dst := fmt.Sprintf("docker://%s/%s", s.Registry.URL, path)

	err := containers.FromImageSources(ctx, ref, func(ctx context.Context, source string) error {
		//nolint:gosec // G204: source comes from images.lock and dst is the test registry.
		output, err := exec.CommandContext(ctx, "skopeo", append(args, "docker://"+source, dst)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("skopeo copy: %w, output: %s", err, string(output))
		}
		return nil
	})
	if err != nil || digest == "" || path == marker {
		return err
	}

	// The image itself is in place. Without the marker, the next run copies it again.
	markCtx, cancel := context.WithTimeout(ctx, registryCheckTimeout)
	defer cancel()
	//nolint:gosec // G204: both references are in the test registry.
	output, err := exec.CommandContext(markCtx, "skopeo", "copy", "--src-tls-verify=false", "--dest-tls-verify=false",
		dst, fmt.Sprintf("docker://%s/%s", s.Registry.URL, marker)).CombinedOutput()
	if err != nil {
		logrus.Warnf("Could not mark %s as current in the registry: %v, output: %s", ref, err, string(output))
	}
	return nil
}

// UploadImages uploads all image bundles to the registry. It reports false when
// there were no bundles to upload.
func (s *Services) UploadImages(ctx context.Context) (bool, error) {
	projectRoot, err := getProjectRoot()
	if err != nil {
		return false, fmt.Errorf("failed to get project root: %w", err)
	}
	return s.uploadBundles(ctx, projectRoot)
}

func (s *Services) uploadBundles(ctx context.Context, projectRoot string) (bool, error) {
	bundles := s.findImageBundles(projectRoot)
	if len(bundles) == 0 {
		logrus.Warnf("No image bundles found (bin/agent-artifacts/%s or bin/%s) - skipping image upload",
			agentBundlePattern, appBundleName)
		return false, nil
	}
	// Each bundle is a .tar file (agent-images-bundle-*.tar and/or app-images-bundle.tar) containing many images.
	logrus.Infof("Uploading %d bundle file(s) to registry %s (each bundle can contain many images)",
		len(bundles), s.Registry.URL)
	for _, bundle := range bundles {
		logrus.Infof("Uploading bundle: %s", filepath.Base(bundle))
		if err := s.uploadBundle(ctx, bundle); err != nil {
			return false, fmt.Errorf("failed to upload bundle %s: %w", bundle, err)
		}
	}
	logrus.Info("Image bundle upload completed")
	return true, nil
}

func (s *Services) findImageBundles(projectRoot string) []string {
	var bundles []string
	agentArtifactsDir := filepath.Join(projectRoot, "bin", "agent-artifacts")
	matches, _ := filepath.Glob(filepath.Join(agentArtifactsDir, agentBundlePattern))
	bundles = append(bundles, matches...)
	appBundle := filepath.Join(projectRoot, "bin", appBundleName)
	if fileExists(appBundle) {
		bundles = append(bundles, appBundle)
	}
	return bundles
}

func (s *Services) uploadBundle(ctx context.Context, bundlePath string) error {
	oci, err := tarContains(bundlePath, "oci/oci-layout")
	if err != nil {
		return err
	}
	if oci {
		return s.uploadOCIBundle(ctx, bundlePath)
	}
	return s.uploadDockerArchiveBundle(ctx, bundlePath)
}

func (s *Services) uploadOCIBundle(ctx context.Context, bundlePath string) error {
	if s.importOCIBundle(ctx, bundlePath) {
		return nil
	}
	dir, err := os.MkdirTemp("", "e2e-oci-bundle-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := extractTar(bundlePath, dir); err != nil {
		return err
	}
	refsFile, err := os.ReadFile(filepath.Join(dir, "e2e-refs.tsv"))
	if err != nil {
		return err
	}
	refs, err := parseE2ERefs(refsFile)
	if err != nil {
		return err
	}
	layout := filepath.Join(dir, "oci")
	return s.copyRefsParallel(ctx, refs, func(ctx context.Context, rec e2eRef) error {
		src := fmt.Sprintf("oci:%s:%s", layout, rec.tag)
		return s.copyPreserveDigest(ctx, src, rec.ref)
	})
}

func (s *Services) uploadDockerArchiveBundle(ctx context.Context, bundlePath string) error {
	names, err := extractImageRefs(bundlePath)
	if err != nil {
		return err
	}
	refs := make([]e2eRef, 0, len(names))
	for _, ref := range names {
		refs = append(refs, e2eRef{ref: ref})
	}
	return s.copyRefsParallel(ctx, refs, func(ctx context.Context, rec e2eRef) error {
		src := fmt.Sprintf("docker-archive:%s:%s", bundlePath, rec.ref)
		return s.skopeoCopy(ctx, rec.ref, src, destDockerRef(s.Registry.URL, rec.ref), false)
	})
}

type e2eRef struct {
	tag    string
	ref    string
	digest digest.Digest
}

func (s *Services) copyRefsParallel(ctx context.Context, refs []e2eRef, copyFn func(context.Context, e2eRef) error) error {
	if len(refs) == 0 {
		return nil
	}
	sem := make(chan struct{}, uploadConcurrency)
	errCh := make(chan error, len(refs))
	var wg sync.WaitGroup
	for _, ref := range refs {
		wg.Add(1)
		go func(ref e2eRef) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			errCh <- copyFn(ctx, ref)
		}(ref)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Services) copyPreserveDigest(ctx context.Context, src, originalRef string) error {
	dst := destDockerRef(s.Registry.URL, originalRef)
	if err := s.skopeoCopy(ctx, originalRef, src, dst, true); err != nil {
		return err
	}
	want, err := skopeoDigest(ctx, src, false)
	if err != nil {
		return fmt.Errorf("inspect source %s: %w", src, err)
	}
	got, err := skopeoDigestWithRetry(ctx, dst, true)
	if err != nil {
		return fmt.Errorf("inspect dest %s: %w", dst, err)
	}
	if want != got {
		return fmt.Errorf("manifest digest changed for %s: source %s dest %s", originalRef, want, got)
	}
	return nil
}

func destDockerRef(registryURL, ref string) string {
	return fmt.Sprintf("docker://%s/%s", registryURL, repositoryPath(ref))
}

// repositoryPath returns an image reference without its registry.
func repositoryPath(ref string) string {
	if _, path, found := strings.Cut(ref, "/"); found {
		return path
	}
	return ref
}

func (s *Services) skopeoCopy(ctx context.Context, ref, src, dst string, preserveDigests bool) error {
	var lastErr error
	for attempt := 1; attempt <= bundleCopyRetries; attempt++ {
		copyCtx, cancel := context.WithTimeout(ctx, perCopyTimeout)
		args := []string{"copy", "--dest-tls-verify=false"}
		if preserveDigests {
			args = append(args, "--preserve-digests")
		}
		args = append(args, src, dst)
		copyCmd := exec.CommandContext(copyCtx, "skopeo", args...)
		output, err := copyCmd.CombinedOutput()
		timedOut := copyCtx.Err() != nil
		cancel()

		if timedOut {
			lastErr = fmt.Errorf("skopeo copy for %s did not complete within %s: %w", ref, perCopyTimeout, copyCtx.Err())
		} else if err != nil {
			lastErr = fmt.Errorf("skopeo copy failed for %s: %w, output: %s", ref, err, string(output))
		} else {
			return nil
		}

		if attempt < bundleCopyRetries {
			logrus.Warnf("Retrying bundle image upload for %s (attempt %d/%d): %v", ref, attempt, bundleCopyRetries, lastErr)
			select {
			case <-ctx.Done():
				return lastErr
			case <-time.After(bundleCopyRetryWait):
			}
		}
	}
	return lastErr
}

func skopeoDigest(ctx context.Context, image string, insecureTLS bool) (string, error) {
	inspectCtx, cancel := context.WithTimeout(ctx, perCopyTimeout)
	defer cancel()
	args := []string{"inspect", "--format", "{{.Digest}}"}
	if insecureTLS {
		args = append(args, "--tls-verify=false")
	}
	args = append(args, image)
	cmd := exec.CommandContext(inspectCtx, "skopeo", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if inspectCtx.Err() != nil {
			return "", fmt.Errorf("skopeo inspect for %s did not complete within %s: %w", image, perCopyTimeout, inspectCtx.Err())
		}
		return "", fmt.Errorf("%w: %s", err, string(out))
	}
	return strings.TrimSpace(string(out)), nil
}

// skopeoDigestWithRetry retries destination manifest reads because the local
// registry can briefly return HTTP 500 after accepting an image copy.
func skopeoDigestWithRetry(ctx context.Context, image string, insecureTLS bool) (string, error) {
	var lastErr error
	for attempt := 1; attempt <= bundleCopyRetries; attempt++ {
		digest, err := skopeoDigest(ctx, image, insecureTLS)
		if err == nil {
			return digest, nil
		}
		lastErr = err

		if attempt < bundleCopyRetries {
			logrus.Warnf("Retrying bundle image manifest inspection for %s (attempt %d/%d): %v", image, attempt, bundleCopyRetries, lastErr)
			select {
			case <-ctx.Done():
				return "", fmt.Errorf("context: %w", ctx.Err())
			case <-time.After(bundleCopyRetryWait):
			}
		}
	}
	return "", lastErr
}

func extractImageRefs(bundlePath string) ([]string, error) {
	f, err := os.Open(bundlePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var reader io.Reader = f
	if strings.HasSuffix(bundlePath, ".tar.gz") || strings.HasSuffix(bundlePath, ".tgz") {
		gz, err := gzip.NewReader(f)
		if err == nil {
			reader = gz
			defer gz.Close()
		}
	}
	tr := tar.NewReader(reader)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if header.Name == "manifest.json" {
			return parseManifestJSON(tr)
		}
	}
	return nil, fmt.Errorf("manifest.json not found in bundle")
}

type manifestEntry struct {
	RepoTags []string `json:"RepoTags"`
}

func parseManifestJSON(r io.Reader) ([]string, error) {
	content, err := io.ReadAll(bufio.NewReader(r))
	if err != nil {
		return nil, err
	}
	var entries []manifestEntry
	if err := json.Unmarshal(content, &entries); err != nil {
		return nil, err
	}
	var refs []string
	for _, entry := range entries {
		refs = append(refs, entry.RepoTags...)
	}
	return refs, nil
}

func tarContains(bundlePath, name string) (bool, error) {
	f, err := os.Open(bundlePath)
	if err != nil {
		return false, err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if hdr.Name == name {
			return true, nil
		}
	}
}

func parseE2ERefs(b []byte) ([]e2eRef, error) {
	var out []e2eRef
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		tag, ref, ok := strings.Cut(line, "\t")
		if !ok || tag == "" || ref == "" {
			return nil, fmt.Errorf("invalid e2e-refs line %q", line)
		}
		out = append(out, e2eRef{tag: tag, ref: ref})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("e2e-refs.tsv has no entries")
	}
	return out, nil
}

func extractTar(bundlePath, dest string) error {
	f, err := os.Open(bundlePath)
	if err != nil {
		return err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := writeTarHeader(dest, hdr, tr); err != nil {
			return err
		}
	}
}

func writeTarHeader(dest string, hdr *tar.Header, r io.Reader) error {
	name := filepath.Clean(hdr.Name)
	if strings.HasPrefix(name, "..") {
		return fmt.Errorf("invalid tar path %q", hdr.Name)
	}
	target := filepath.Join(dest, name)
	switch hdr.Typeflag {
	case tar.TypeDir:
		return os.MkdirAll(target, 0o755)
	case tar.TypeReg:
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, hdr.FileInfo().Mode())
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, r)
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	default:
		return nil
	}
}
