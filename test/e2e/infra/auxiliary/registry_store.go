package auxiliary

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/opencontainers/go-digest"
	imagespec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sirupsen/logrus"
	"golang.org/x/sync/errgroup"
)

const (
	// registryStorePath is where the registry container keeps its data.
	registryStorePath = "/var/lib/registry"

	ociLayoutPrefix = "oci/"
	ociBlobPrefix   = ociLayoutPrefix + "blobs/"

	mediaTypeDockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
)

// registryStore is the filesystem storage of a distribution v2 registry.
//
// The layers of the agent bundles are uncompressed, several gigabytes in total.
// Pushing them means unpacking the bundle, hashing every layer in skopeo and
// again in the registry, and writing it a second time. The blobs of an OCI
// layout are the same files as those in the registry storage, so writing them
// there once has the same result.
type registryStore string

// localStore returns the storage of the registry container, or an empty string
// when this process cannot write to it, as with a rootful engine.
func (r *Registry) localStore(ctx context.Context) registryStore {
	if r.container == nil {
		return ""
	}
	info, err := r.container.Inspect(ctx)
	if err != nil {
		logrus.Warnf("Could not inspect the registry container for local storage: %v", err)
		return ""
	}
	if info == nil {
		return ""
	}
	for _, mount := range info.Mounts {
		if mount.Destination != registryStorePath || mount.Source == "" {
			continue
		}
		probe, err := os.MkdirTemp(mount.Source, ".probe-")
		if err != nil {
			logrus.Warnf("Registry storage %s is not writable: %v", mount.Source, err)
			return ""
		}
		if err := os.Remove(probe); err != nil {
			logrus.Warnf("Could not remove registry storage probe %s: %v", probe, err)
		}
		return registryStore(mount.Source)
	}
	return ""
}

func (s registryStore) path(elem ...string) string {
	return filepath.Join(append([]string{string(s), "docker", "registry", "v2"}, elem...)...)
}

func (s registryStore) blobPath(d digest.Digest) string {
	return s.path("blobs", d.Algorithm().String(), d.Encoded()[:2], d.Encoded(), "data")
}

// ociBundle is the content of an agent bundle. The blobs are read from the open
// file when they are needed.
type ociBundle struct {
	blobs       map[digest.Digest]*io.SectionReader
	refs, index []byte
}

func readOCIBundle(bundle *os.File) (*ociBundle, error) {
	content := &ociBundle{blobs: map[digest.Digest]*io.SectionReader{}}
	reader := tar.NewReader(bundle)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return content, nil
		}
		if err != nil {
			return nil, err
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		switch name := filepath.ToSlash(filepath.Clean(header.Name)); {
		case name == "e2e-refs.tsv":
			content.refs, err = io.ReadAll(reader)
		case name == ociLayoutPrefix+"index.json":
			content.index, err = io.ReadAll(reader)
		case strings.HasPrefix(name, ociBlobPrefix):
			d := digest.Digest(strings.Replace(strings.TrimPrefix(name, ociBlobPrefix), "/", ":", 1))
			if err := d.Validate(); err != nil {
				return nil, fmt.Errorf("blob %q: %w", name, err)
			}
			offset, seekErr := bundle.Seek(0, io.SeekCurrent)
			err = seekErr
			content.blobs[d] = io.NewSectionReader(bundle, offset, header.Size)
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", header.Name, err)
		}
	}
}

// importBlobs adds the blobs of a bundle to the storage. Blobs that are already
// there are not written again.
func (s registryStore) importBlobs(ctx context.Context, blobs map[digest.Digest]*io.SectionReader) error {
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(uploadConcurrency)
	for d, content := range blobs {
		group.Go(func() error {
			if err := groupCtx.Err(); err != nil {
				return err
			}
			return s.writeBlob(d, content)
		})
	}
	return group.Wait()
}

func closeBundle(bundle *os.File) {
	if err := bundle.Close(); err != nil {
		logrus.Warnf("Failed to close bundle %s: %v", bundle.Name(), err)
	}
}

// preloadOCIBlobs adds only the blobs of a bundle. The registry does not serve
// them until a later import adds an image that uses them.
func (s registryStore) preloadOCIBlobs(ctx context.Context, bundlePath string) (int, error) {
	bundle, err := os.Open(bundlePath)
	if err != nil {
		return 0, err
	}
	defer closeBundle(bundle)
	content, err := readOCIBundle(bundle)
	if err != nil {
		return 0, err
	}
	return len(content.blobs), s.importBlobs(ctx, content.blobs)
}

// importOCIBundle adds the images of an agent bundle to the storage. The tags
// are written last, so the registry never serves an image without its layers.
func (s registryStore) importOCIBundle(ctx context.Context, bundlePath string) ([]e2eRef, error) {
	bundle, err := os.Open(bundlePath)
	if err != nil {
		return nil, err
	}
	defer closeBundle(bundle)
	content, err := readOCIBundle(bundle)
	if err != nil {
		return nil, err
	}

	refs, err := parseE2ERefs(content.refs)
	if err != nil {
		return nil, err
	}
	var index imagespec.Index
	if err := json.Unmarshal(content.index, &index); err != nil {
		return nil, fmt.Errorf("parse OCI index: %w", err)
	}
	if err := s.importBlobs(ctx, content.blobs); err != nil {
		return nil, err
	}

	for i := range refs {
		descriptor, err := findManifest(index, refs[i].tag)
		if err != nil {
			return nil, err
		}
		if err := s.linkImage(refs[i].ref, descriptor.Digest); err != nil {
			return nil, fmt.Errorf("link %s: %w", refs[i].ref, err)
		}
		refs[i].digest = descriptor.Digest
	}
	return refs, nil
}

func findManifest(index imagespec.Index, tag string) (imagespec.Descriptor, error) {
	for _, descriptor := range index.Manifests {
		if descriptor.Annotations[imagespec.AnnotationRefName] == tag {
			return descriptor, descriptor.Digest.Validate()
		}
	}
	return imagespec.Descriptor{}, fmt.Errorf("tag %q is not in the OCI index", tag)
}

func (s registryStore) writeBlob(want digest.Digest, content *io.SectionReader) error {
	path := s.blobPath(want)
	if info, err := os.Stat(path); err == nil && info.Size() == content.Size() {
		return nil
	}
	verifier := want.Verifier()
	return s.writeFile(path, io.TeeReader(content, verifier), func() error {
		if !verifier.Verified() {
			return fmt.Errorf("content of blob %s does not match its digest", want)
		}
		return nil
	})
}

// linkImage makes the blobs of an image available in its repository, and points
// its tag to the manifest.
func (s registryStore) linkImage(ref string, manifestDigest digest.Digest) error {
	repository, tag, err := splitRepositoryTag(ref)
	if err != nil {
		return err
	}
	content, err := os.ReadFile(s.blobPath(manifestDigest))
	if err != nil {
		return err
	}
	var manifest imagespec.Manifest
	if err := json.Unmarshal(content, &manifest); err != nil {
		return fmt.Errorf("parse manifest: %w", err)
	}
	switch manifest.MediaType {
	case "", imagespec.MediaTypeImageManifest, mediaTypeDockerManifest:
	default:
		return fmt.Errorf("unsupported manifest type %q", manifest.MediaType)
	}
	if manifest.Config.Digest == "" {
		return errors.New("manifest has no config")
	}

	links := func(d digest.Digest, elem ...string) string {
		elem = append([]string{"repositories", repository}, elem...)
		return s.path(append(elem, d.Algorithm().String(), d.Encoded(), "link")...)
	}
	for _, blob := range append([]imagespec.Descriptor{manifest.Config}, manifest.Layers...) {
		if err := blob.Digest.Validate(); err != nil {
			return err
		}
		if _, err := os.Stat(s.blobPath(blob.Digest)); err != nil {
			return err
		}
		if err := s.writeLink(links(blob.Digest, "_layers"), blob.Digest); err != nil {
			return err
		}
	}
	for _, path := range []string{
		links(manifestDigest, "_manifests", "revisions"),
		links(manifestDigest, "_manifests", "tags", tag, "index"),
		s.path("repositories", repository, "_manifests", "tags", tag, "current", "link"),
	} {
		if err := s.writeLink(path, manifestDigest); err != nil {
			return err
		}
	}
	return nil
}

func (s registryStore) writeLink(path string, d digest.Digest) error {
	return s.writeFile(path, strings.NewReader(d.String()), nil)
}

// writeFile creates the file in one step, after check accepted its content.
func (s registryStore) writeFile(path string, content io.Reader, check func() error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(string(s), ".import-*")
	if err != nil {
		return err
	}
	// Best-effort cleanup; the file is renamed on success.
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = io.Copy(tmp, content)
	if err == nil && check != nil {
		err = check()
	}
	if err == nil {
		err = tmp.Chmod(0o644)
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// importOCIBundle is uploadOCIBundle for a registry whose storage is a local
// directory. It reports false when the images have to be pushed instead.
func (s *Services) importOCIBundle(ctx context.Context, bundlePath string) bool {
	store := s.Registry.localStore(ctx)
	if store == "" {
		logrus.Info("Registry storage is not writable from here; pushing the images")
		return false
	}
	refs, err := store.importOCIBundle(ctx, bundlePath)
	if err == nil {
		// Ask the registry, so that a problem with the storage shows up here.
		err = s.copyRefsParallel(ctx, refs, func(ctx context.Context, rec e2eRef) error {
			got, err := skopeoDigestWithRetry(ctx, destDockerRef(s.Registry.URL, rec.ref), true)
			if err != nil {
				return err
			}
			if got != rec.digest.String() {
				return fmt.Errorf("registry serves %s for %s, want %s", got, rec.ref, rec.digest)
			}
			return nil
		})
	}
	if err != nil {
		logrus.Warnf("Could not add %s to the registry storage, pushing the images: %v", filepath.Base(bundlePath), err)
		return false
	}
	logrus.Infof("Added %d images to the registry storage", len(refs))
	return true
}

// PreloadRegistry adds the layers in an OCI bundle to the storage of the running
// registry, before the bundle with the images that use them exists. Importing
// that bundle then only writes what is new. It does nothing for a registry
// whose storage is not a local directory: the complete bundle is pushed later.
func PreloadRegistry(ctx context.Context, bundlePath string) error {
	registry := &Registry{deferRemap: true}
	if err := registry.Start(ctx, GetDockerNetwork(), true); err != nil {
		return fmt.Errorf("failed to start registry: %w", err)
	}
	store := registry.localStore(ctx)
	if store == "" {
		logrus.Info("Registry storage is not writable from here; nothing to preload")
		return nil
	}
	count, err := store.preloadOCIBlobs(ctx, bundlePath)
	if err != nil {
		return fmt.Errorf("preload %s: %w", filepath.Base(bundlePath), err)
	}
	logrus.Infof("Preloaded %d blobs into the registry storage", count)
	return nil
}

var (
	ociTagPattern       = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	repositoryComponent = regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*$`)
)

// validRepository rejects path traversal and anything outside the OCI
// repository grammar before the name becomes a directory in the storage.
func validRepository(repository string) bool {
	if repository == "" {
		return false
	}
	for _, component := range strings.Split(repository, "/") {
		if !repositoryComponent.MatchString(component) {
			return false
		}
	}
	return true
}

func splitRepositoryTag(ref string) (string, string, error) {
	path := repositoryPath(ref)
	i := strings.LastIndex(path, ":")
	if i <= 0 || i == len(path)-1 || !filepath.IsLocal(path) {
		return "", "", fmt.Errorf("invalid image reference %q", ref)
	}
	repository, tag := path[:i], path[i+1:]
	// Both become directory names in the registry storage, so accept only the
	// OCI grammars and reject path separators and traversal.
	if !validRepository(repository) || !ociTagPattern.MatchString(tag) {
		return "", "", fmt.Errorf("invalid image reference %q", ref)
	}
	return repository, tag, nil
}
