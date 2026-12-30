package containers

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	dockerimage "github.com/docker/docker/api/types/image"
	"github.com/sirupsen/logrus"
	"github.com/testcontainers/testcontainers-go"
)

// images.lock pins the images that tests take from public registries.
// test/scripts/test_images.sh reads the same file.
//
//go:embed images.lock
var imageLock string

const (
	// defaultImageMirror holds a copy of every image in images.lock. Only the main
	// branch publishes to it, see .github/workflows/publish-test-images.yaml.
	defaultImageMirror = "ghcr.io/flightctl/ci-images"
	imageMirrorEnv     = "TEST_IMAGE_MIRROR"

	imagePullAttempts = 3
	imagePullWait     = 5 * time.Second
	imagePullTimeout  = 5 * time.Minute
)

// ImageSources returns the references that provide the locked content of image, in the
// order in which to try them: the mirror, then the registry the image comes from. The
// result is empty when image is not in images.lock.
func ImageSources(image string) []string {
	digest := lockedDigest(imageLock, image)
	if digest == "" {
		return nil
	}
	mirror := strings.TrimSpace(os.Getenv(imageMirrorEnv))
	if mirror == "" {
		mirror = defaultImageMirror
	}
	return []string{mirror + "@" + digest, imageRepository(image) + "@" + digest}
}

func lockedDigest(lock, image string) string {
	for line := range strings.Lines(lock) {
		if fields := strings.Fields(line); len(fields) == 2 && fields[0] == image {
			return fields[1]
		}
	}
	return ""
}

// imageRepository returns image without its tag or digest. A colon before the
// last slash belongs to the port of the registry.
func imageRepository(image string) string {
	if at := strings.LastIndex(image, "@"); at >= 0 {
		return image[:at]
	}
	if colon := strings.LastIndex(image, ":"); colon > strings.LastIndex(image, "/") {
		return image[:colon]
	}
	return image
}

// FromImageSources calls fetch with each source of image until one succeeds, and goes
// through all of them several times.
func FromImageSources(ctx context.Context, image string, fetch func(ctx context.Context, source string) error) error {
	return fromSources(ctx, image, ImageSources(image), imagePullWait, fetch)
}

func fromSources(ctx context.Context, image string, sources []string, wait time.Duration, fetch func(ctx context.Context, source string) error) error {
	if len(sources) == 0 {
		logrus.Warnf("%s is not in images.lock, so it has no copy in the mirror", image)
		sources = []string{image}
	}
	var errs []error
	for attempt := range imagePullAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return errors.Join(append(errs, ctx.Err())...)
			case <-time.After(wait):
			}
		}
		for _, source := range sources {
			err := fetchOnce(ctx, source, fetch)
			if err == nil {
				return nil
			}
			logrus.Warnf("Could not get %s from %s (attempt %d/%d): %v", image, source, attempt+1, imagePullAttempts, err)
			errs = append(errs, fmt.Errorf("%s: %w", source, err))
		}
	}
	return fmt.Errorf("getting image %s: %w", image, errors.Join(errs...))
}

func fetchOnce(ctx context.Context, source string, fetch func(ctx context.Context, source string) error) error {
	ctx, cancel := context.WithTimeout(ctx, imagePullTimeout)
	defer cancel()
	return fetch(ctx, source)
}

// ensureImage makes the locked content of image available under its usual name. An image
// that exists with other content is replaced. Images that are not locked are left to
// testcontainers. It uses the API that also starts the container: the command line tools
// can use another image store, for example in tests that change their storage configuration.
func ensureImage(ctx context.Context, image string) error {
	digest := lockedDigest(imageLock, image)
	if digest == "" {
		return nil
	}
	cli, err := testcontainers.NewDockerClientWithOpts(ctx)
	if err != nil {
		return fmt.Errorf("connecting to the container runtime: %w", err)
	}
	defer cli.Close() // Only releases idle connections.
	// An error normally means that the image does not exist. If the runtime itself has a
	// problem, the pull reports it.
	if local, err := cli.ImageInspect(ctx, image); err == nil && hasDigest(local.RepoDigests, digest) {
		return nil
	}
	return FromImageSources(ctx, image, func(ctx context.Context, source string) error {
		progress, err := cli.ImagePull(ctx, source, dockerimage.PullOptions{})
		if err != nil {
			return fmt.Errorf("pull: %w", err)
		}
		defer progress.Close() // Read-only, and waitForPull returns the read errors.
		if err := waitForPull(progress); err != nil {
			return fmt.Errorf("pull: %w", err)
		}
		if err := cli.ImageTag(ctx, source, image); err != nil {
			return fmt.Errorf("tag: %w", err)
		}
		return nil
	})
}

// hasDigest reports whether one of the references, such as "docker.io/library/redis@sha256:...",
// has the digest. The repository does not matter: it can be the mirror.
func hasDigest(references []string, digest string) bool {
	return slices.ContainsFunc(references, func(reference string) bool {
		return strings.HasSuffix(reference, "@"+digest)
	})
}

// waitForPull reads the progress messages of a pull until it ends. An error during the
// pull is one of the messages.
func waitForPull(progress io.Reader) error {
	decoder := json.NewDecoder(progress)
	for {
		var message struct {
			Error string `json:"error"`
		}
		if err := decoder.Decode(&message); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if message.Error != "" {
			return errors.New(message.Error)
		}
	}
}
