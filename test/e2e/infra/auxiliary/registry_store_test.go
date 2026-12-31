package auxiliary

import (
	"archive/tar"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	imagespec "github.com/opencontainers/image-spec/specs-go/v1"
)

type bundleFile struct {
	name    string
	content string
}

func writeBundle(t *testing.T, files []bundleFile) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bundle.tar")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := out.Close(); err != nil {
			t.Fatalf("close bundle: %v", err)
		}
	}()
	writer := tar.NewWriter(out)
	for _, file := range files {
		if err := writer.WriteHeader(&tar.Header{Name: file.name, Mode: 0o600, Size: int64(len(file.content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte(file.content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func toJSON(t *testing.T, value any) string {
	t.Helper()
	content, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func TestImportOCIBundle(t *testing.T) {
	const config, layer = `{"os":"linux"}`, "layer content"
	configDigest, layerDigest := digest.FromString(config), digest.FromString(layer)
	manifest := toJSON(t, imagespec.Manifest{
		MediaType: imagespec.MediaTypeImageManifest,
		Config:    imagespec.Descriptor{Digest: configDigest},
		Layers:    []imagespec.Descriptor{{Digest: layerDigest}},
	})
	manifestDigest := digest.FromString(manifest)
	index := toJSON(t, imagespec.Index{Manifests: []imagespec.Descriptor{{
		Digest:      manifestDigest,
		Annotations: map[string]string{imagespec.AnnotationRefName: "v2"},
	}}})
	blobName := func(d digest.Digest) string { return "oci/blobs/sha256/" + d.Encoded() }
	files := func(refs, layerContent string) []bundleFile {
		return []bundleFile{
			{"e2e-refs.tsv", refs},
			{blobName(manifestDigest), manifest},
			{blobName(layerDigest), layerContent},
			{"oci/index.json", index},
			{blobName(configDigest), config},
			{"oci/oci-layout", `{"imageLayoutVersion":"1.0.0"}`},
		}
	}
	const refs = "v2\tquay.io/flightctl/device:v2\n"

	tests := []struct {
		name    string
		files   []bundleFile
		wantErr string
	}{
		{name: "When the bundle is complete it should store and tag the image", files: files(refs, layer)},
		{name: "When a layer does not match its digest it should fail", files: files(refs, "Layer content"), wantErr: "does not match its digest"},
		{name: "When a layer is missing it should fail", files: append(files(refs, layer)[:2:2], files(refs, layer)[3:]...), wantErr: "no such file"},
		{name: "When a tag is not in the index it should fail", files: files("v3\tquay.io/flightctl/device:v3\n", layer), wantErr: "not in the OCI index"},
		{name: "When a reference leaves the storage it should fail", files: files("v2\tquay.io/../../device:v2\n", layer), wantErr: "invalid image reference"},
		{name: "When a tag contains path traversal it should fail", files: files("v2\tquay.io/repo:../../y\n", layer), wantErr: "invalid image reference"},
		{name: "When a repository contains a parent segment it should fail", files: files("v2\tquay.io/victim/child/..:latest\n", layer), wantErr: "invalid image reference"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := registryStore(t.TempDir())
			got, err := store.importOCIBundle(context.Background(), writeBundle(t, tt.files))
			tag := store.path("repositories", "flightctl/device", "_manifests", "tags", "v2", "current", "link")
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("importOCIBundle() error = %v, want %q", err, tt.wantErr)
				}
				if _, err := os.Stat(tag); err == nil {
					t.Fatal("the tag exists after a failed import")
				}
				return
			}
			if err != nil {
				t.Fatalf("importOCIBundle() error = %v", err)
			}
			if len(got) != 1 || got[0].digest != manifestDigest {
				t.Fatalf("importOCIBundle() = %+v, want digest %s", got, manifestDigest)
			}
			layers := []string{"repositories", "flightctl/device", "_layers", "sha256"}
			for path, want := range map[string]string{
				store.blobPath(manifestDigest): manifest,
				store.blobPath(configDigest):   config,
				store.blobPath(layerDigest):    layer,
				tag:                            manifestDigest.String(),
				store.path(append(layers, layerDigest.Encoded(), "link")...):  layerDigest.String(),
				store.path(append(layers, configDigest.Encoded(), "link")...): configDigest.String(),
			} {
				content, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if string(content) != want {
					t.Errorf("%s = %q, want %q", path, content, want)
				}
			}
		})
	}
}

func TestPreloadOCIBlobs(t *testing.T) {
	const config, layer = `{"os":"linux"}`, "layer content"
	configDigest, layerDigest := digest.FromString(config), digest.FromString(layer)
	manifest := toJSON(t, imagespec.Manifest{
		MediaType: imagespec.MediaTypeImageManifest,
		Config:    imagespec.Descriptor{Digest: configDigest},
		Layers:    []imagespec.Descriptor{{Digest: layerDigest}},
	})
	manifestDigest := digest.FromString(manifest)
	index := toJSON(t, imagespec.Index{Manifests: []imagespec.Descriptor{{
		Digest:      manifestDigest,
		Annotations: map[string]string{imagespec.AnnotationRefName: "v2"},
	}}})
	blobName := func(d digest.Digest) string { return "oci/blobs/sha256/" + d.Encoded() }
	imagesWithoutLayer := []bundleFile{
		{"e2e-refs.tsv", "v2\tquay.io/flightctl/device:v2\n"},
		{blobName(manifestDigest), manifest},
		{blobName(configDigest), config},
		{"oci/index.json", index},
	}

	tests := []struct {
		name       string
		preload    []bundleFile
		wantCount  int
		preloadErr string
		importErr  string
	}{
		{
			name:      "When the missing layer was preloaded it should import the images",
			preload:   []bundleFile{{blobName(layerDigest), layer}},
			wantCount: 1,
		},
		{
			name:      "When another layer was preloaded it should reject the images",
			preload:   []bundleFile{{blobName(digest.FromString("other")), "other"}},
			wantCount: 1,
			importErr: "no such file",
		},
		{
			name:       "When a preloaded layer does not match its digest it should fail",
			preload:    []bundleFile{{blobName(layerDigest), "Layer content"}},
			preloadErr: "does not match its digest",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := registryStore(t.TempDir())
			count, err := store.preloadOCIBlobs(context.Background(), writeBundle(t, tt.preload))
			if tt.preloadErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.preloadErr) {
					t.Fatalf("preloadOCIBlobs() error = %v, want %q", err, tt.preloadErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("preloadOCIBlobs() error = %v", err)
			}
			if count != tt.wantCount {
				t.Fatalf("preloadOCIBlobs() = %d, want %d", count, tt.wantCount)
			}
			if _, err := os.Stat(store.path("repositories")); !os.IsNotExist(err) {
				t.Fatalf("preloading must not create a repository, got %v", err)
			}

			_, err = store.importOCIBundle(context.Background(), writeBundle(t, imagesWithoutLayer))
			if tt.importErr == "" && err != nil {
				t.Fatalf("importOCIBundle() error = %v", err)
			}
			if tt.importErr != "" && (err == nil || !strings.Contains(err.Error(), tt.importErr)) {
				t.Fatalf("importOCIBundle() error = %v, want %q", err, tt.importErr)
			}
		})
	}
}
