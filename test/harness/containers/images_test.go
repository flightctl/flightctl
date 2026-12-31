package containers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func TestImageLock(t *testing.T) {
	entry := regexp.MustCompile(`^[a-z0-9.-]+\.[a-z]+/[a-z0-9./_-]+(:[A-Za-z0-9._-]+|@sha256:[0-9a-f]{64}) sha256:[0-9a-f]{64}$`)
	seen := map[string]bool{}
	for line := range strings.Lines(imageLock) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		require.Regexp(t, entry, line)
		image := strings.Fields(line)[0]
		require.False(t, seen[image], "%s is listed twice", image)
		seen[image] = true
	}
	require.NotEmpty(t, seen)
}

// unlockedImages have no copy on purpose: Flight Control's own images, images that need a
// login, and the optional observability services of the quadlets.
var unlockedImages = regexp.MustCompile(`(^|/)flightctl-[a-z0-9-]+:|^registry\.redhat\.io/|^docker\.io/grafana/grafana:|^docker\.io/prom/prometheus:v2\.13\.1$`)

func TestUsedImagesAreLocked(t *testing.T) {
	tests := []struct {
		name  string
		files []string
		find  func(t *testing.T, content []byte) []string
	}{
		{
			name:  "When an auxiliary service uses an image it should be locked",
			files: []string{"test/e2e/infra/auxiliary/*.go", "test/scripts/test_images.sh"},
			find:  imageReferences,
		},
		{
			name:  "When an integration test service uses an image it should be locked",
			files: []string{"test/integration/integrationstack/*.go"},
			find:  imageReferences,
		},
		{
			name:  "When a linter uses an image it should be locked",
			files: []string{"Makefile"},
			find:  imageReferences,
		},
		{
			name:  "When a quadlet uses an image it should be locked",
			files: []string{"deploy/podman/*/*.container"},
			find:  imageReferences,
		},
		{
			name:  "When the Helm chart or the quadlet configuration uses an image it should be locked",
			files: []string{"deploy/helm/flightctl/values.yaml", "packaging/images/*/local-images.yaml"},
			find:  yamlImages,
		},
		{
			name:  "When an image build uses a public image it should be locked",
			files: []string{"packaging/images/*/Containerfile.*", "test/scripts/agent-images/scripts/qcow2.sh"},
			find:  imageReferences,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, pattern := range tt.files {
				paths, err := filepath.Glob(filepath.Join("../../..", pattern))
				require.NoError(t, err)
				var found []string
				for _, path := range paths {
					if strings.HasSuffix(path, "_test.go") {
						continue // These have made-up images.
					}
					content, err := os.ReadFile(path)
					require.NoError(t, err)
					images := tt.find(t, content)
					found = append(found, images...)
					for _, image := range images {
						if !unlockedImages.MatchString(image) {
							assert.NotEmpty(t, lockedDigest(imageLock, image),
								"%s uses %s, which is not in test/harness/containers/images.lock. Add a line with the image and any digest, and run: make update-test-images", path, image)
						}
					}
				}
				require.NotEmpty(t, found, "found no images in %s", pattern)
			}
		})
	}
}

var imageReference = regexp.MustCompile(`\b[a-z0-9-]+(?:\.[a-z0-9-]+)*\.(?:io|com)/[a-z0-9./_-]+(?::[A-Za-z0-9][A-Za-z0-9._-]*|@sha256:[0-9a-f]{64})`)

func imageReferences(_ *testing.T, content []byte) []string {
	return imageReference.FindAllString(string(content), -1)
}

// yamlImages returns every image that has a tag next to it.
func yamlImages(t *testing.T, content []byte) []string {
	var root any
	require.NoError(t, yaml.Unmarshal(content, &root))
	var images []string
	var walk func(node any)
	walk = func(node any) {
		fields, ok := node.(map[string]any)
		if !ok {
			return
		}
		image, _ := fields["image"].(string)
		tag, _ := fields["tag"].(string)
		if image != "" && tag != "" {
			images = append(images, image+":"+tag)
		}
		for _, field := range fields {
			walk(field)
		}
	}
	walk(root)
	return images
}

func TestImageSources(t *testing.T) {
	const image = "docker.io/library/redis:7-alpine"
	digest := lockedDigest(imageLock, image)
	require.NotEmpty(t, digest)
	const payloadImage = "quay.io/okd/scos-content@sha256:c71d447bde99e4c6fa8bc2c485e5343f2ba5292c17051c512db4a1a0b97b0df8"
	payloadDigest := lockedDigest(imageLock, payloadImage)
	require.NotEmpty(t, payloadDigest)

	tests := []struct {
		name   string
		image  string
		mirror string
		want   []string
	}{
		{
			name:  "When an image is locked it should prefer the mirror over the original registry",
			image: image,
			want:  []string{defaultImageMirror + "@" + digest, "docker.io/library/redis@" + digest},
		},
		{
			name:   "When another mirror is configured it should use that one",
			image:  image,
			mirror: "localhost:5000/mirror",
			want:   []string{"localhost:5000/mirror@" + digest, "docker.io/library/redis@" + digest},
		},
		{
			name:  "When an image is pinned by digest it should use its repository with that digest",
			image: payloadImage,
			want:  []string{defaultImageMirror + "@" + payloadDigest, "quay.io/okd/scos-content@" + payloadDigest},
		},
		{
			name:  "When an image is not locked it should return no sources",
			image: "localhost/git-server:latest",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(imageMirrorEnv, tt.mirror)
			require.Equal(t, tt.want, ImageSources(tt.image))
		})
	}
}

func TestImageRepository(t *testing.T) {
	require.Equal(t, "quay.io/org/app", imageRepository("quay.io/org/app:v1"))
	require.Equal(t, "localhost:5000/app", imageRepository("localhost:5000/app:v1"))
	require.Equal(t, "localhost:5000/app", imageRepository("localhost:5000/app"))
	require.Equal(t, "quay.io/okd/scos-content", imageRepository("quay.io/okd/scos-content@sha256:c71d447bde99e4c6fa8bc2c485e5343f2ba5292c17051c512db4a1a0b97b0df8"))
}

func TestFromSources(t *testing.T) {
	errUnavailable := errors.New("502 Bad Gateway")
	tests := []struct {
		name     string
		failures int
		sources  []string
		want     []string
		wantErr  bool
	}{
		{
			name:    "When the mirror works it should not contact the original registry",
			sources: []string{"mirror", "origin"},
			want:    []string{"mirror"},
		},
		{
			name:     "When the mirror fails it should use the original registry",
			failures: 1,
			sources:  []string{"mirror", "origin"},
			want:     []string{"mirror", "origin"},
		},
		{
			name:     "When both fail once it should try them again",
			failures: 2,
			sources:  []string{"mirror", "origin"},
			want:     []string{"mirror", "origin", "mirror"},
		},
		{
			name:     "When every attempt fails it should return the errors",
			failures: 100,
			sources:  []string{"mirror", "origin"},
			want:     []string{"mirror", "origin", "mirror", "origin", "mirror", "origin"},
			wantErr:  true,
		},
		{
			name: "When an image is not locked it should use the image itself",
			want: []string{"image"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			err := fromSources(context.Background(), "image", tt.sources, time.Millisecond, func(_ context.Context, source string) error {
				got = append(got, source)
				if len(got) <= tt.failures {
					return errUnavailable
				}
				return nil
			})
			require.Equal(t, tt.want, got)
			if !tt.wantErr {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, errUnavailable)
		})
	}
}

func TestHasDigest(t *testing.T) {
	const digest = "sha256:aaaa"
	tests := []struct {
		name       string
		references []string
		want       bool
	}{
		{
			name:       "When the image came from the mirror it should match",
			references: []string{defaultImageMirror + "@sha256:bbbb", defaultImageMirror + "@" + digest},
			want:       true,
		},
		{
			name:       "When the tag has other content it should not match",
			references: []string{"docker.io/library/redis@sha256:bbbb"},
		},
		{
			name: "When the image was built locally it should not match",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, hasDigest(tt.references, digest))
		})
	}
}

func TestWaitForPull(t *testing.T) {
	tests := []struct {
		name     string
		progress string
		wantErr  string
	}{
		{
			name:     "When the pull succeeds it should return no error",
			progress: `{"status":"Pulling fs layer"}` + "\n" + `{"status":"Download complete"}`,
		},
		{
			name:     "When the pull fails after it started it should return that error",
			progress: `{"status":"Pulling fs layer"}` + "\n" + `{"error":"received unexpected HTTP status: 502 Bad Gateway"}`,
			wantErr:  "502 Bad Gateway",
		},
		{
			name:     "When the connection breaks it should return an error",
			progress: `{"status":"Pulling`,
			wantErr:  "unexpected EOF",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := waitForPull(strings.NewReader(tt.progress))
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}
