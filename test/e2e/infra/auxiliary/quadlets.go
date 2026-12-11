package auxiliary

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
)

const (
	quadletPublishTimeout = 5 * time.Minute
	quadletCleanupTimeout = time.Minute
)

// UploadQuadlets uploads quadlet artifacts to the registry.
func (s *Services) UploadQuadlets(ctx context.Context) error {
	projectRoot, err := getProjectRoot()
	if err != nil {
		return fmt.Errorf("failed to get project root: %w", err)
	}
	quadletsDir := filepath.Join(projectRoot, "test", "scripts", "agent-images", "quadlets")
	if !fileExists(quadletsDir) {
		logrus.Warn("Quadlets directory not found, skipping quadlet upload")
		return nil
	}

	artifactCount := 0

	appsDir := filepath.Join(quadletsDir, "apps")
	if fileExists(appsDir) {
		entries, err := os.ReadDir(appsDir)
		if err != nil {
			return fmt.Errorf("failed to read apps directory: %w", err)
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			appDir := filepath.Join(appsDir, entry.Name())
			artifactRef := fmt.Sprintf("%s/flightctl/quadlets/%s:latest", s.Registry.URL, entry.Name())
			if err := PublishQuadletApp(ctx, artifactRef, appDir); err != nil {
				return err
			}
			artifactCount++
		}
	}

	volumesDir := filepath.Join(quadletsDir, "volumes")
	if fileExists(volumesDir) {
		entries, err := os.ReadDir(volumesDir)
		if err != nil {
			return fmt.Errorf("failed to read volumes directory: %w", err)
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			volumeDir := filepath.Join(volumesDir, entry.Name())
			artifactRef := fmt.Sprintf("%s/flightctl/quadlets/%s:latest", s.Registry.URL, entry.Name())
			if err := PublishQuadletVolume(ctx, artifactRef, volumeDir); err != nil {
				return err
			}
			artifactCount++
		}
	}

	logrus.Infof("Uploaded %d quadlet artifact(s) to registry %s", artifactCount, s.Registry.URL)
	return nil
}

// PublishQuadletApp bundles a directory of Quadlet units and pushes it to artifactRef.
func PublishQuadletApp(ctx context.Context, artifactRef, appDir string) error {
	tmpDir, err := os.MkdirTemp("", "quadlet-*")
	if err != nil {
		return fmt.Errorf("failed to create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	tarball := filepath.Join(tmpDir, filepath.Base(appDir)+".tar.gz")
	if err := createTarGz(tarball, appDir); err != nil {
		return fmt.Errorf("failed to create tarball: %w", err)
	}

	logrus.Infof("Pushing Quadlet app to %s", artifactRef)
	ctx, cancel := context.WithTimeout(ctx, quadletPublishTimeout)
	defer cancel()
	return pushArtifact(ctx, artifactRef, tarball)
}

func createTarGz(tarballPath, srcDir string) error {
	tarball, err := os.Create(tarballPath)
	if err != nil {
		return err
	}
	defer tarball.Close()

	gzWriter := gzip.NewWriter(tarball)
	defer gzWriter.Close()

	tarWriter := tar.NewWriter(gzWriter)
	defer tarWriter.Close()

	return filepath.Walk(srcDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		relPath, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if relPath == "." {
			return nil
		}

		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = relPath

		if err := tarWriter.WriteHeader(header); err != nil {
			return err
		}

		if info.IsDir() {
			return nil
		}

		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()

		_, err = io.Copy(tarWriter, file)
		return err
	})
}

// PublishQuadletVolume pushes the files in volumeDir as a volume artifact.
func PublishQuadletVolume(ctx context.Context, artifactRef, volumeDir string) error {
	entries, err := os.ReadDir(volumeDir)
	if err != nil {
		return fmt.Errorf("failed to read volume directory: %w", err)
	}

	var files []string
	for _, entry := range entries {
		if !entry.IsDir() {
			files = append(files, filepath.Join(volumeDir, entry.Name()))
		}
	}

	if len(files) == 0 {
		logrus.Warnf("No files found in %s, skipping", volumeDir)
		return nil
	}

	logrus.Infof("Pushing Quadlet volume to %s", artifactRef)
	ctx, cancel := context.WithTimeout(ctx, quadletPublishTimeout)
	defer cancel()
	if hasPodmanArtifact(ctx) {
		return pushArtifactViaPodman(ctx, artifactRef, files)
	}
	if hasOras() {
		return pushVolumeArtifactViaOras(ctx, artifactRef, volumeDir, files)
	}
	return fmt.Errorf("neither 'podman artifact' (podman 5.4+) nor 'oras' is available")
}

// pushArtifact publishes a Quadlet archive using Podman when available or ORAS otherwise.
func pushArtifact(ctx context.Context, artifactRef, filePath string) error {
	if hasPodmanArtifact(ctx) {
		return pushArtifactViaPodman(ctx, artifactRef, []string{filePath})
	}
	if hasOras() {
		return pushArtifactViaOras(ctx, artifactRef, filePath)
	}
	return fmt.Errorf("neither 'podman artifact' (podman 5.4+) nor 'oras' is available")
}

// pushArtifactViaPodman builds and pushes an artifact, then removes the local tag
// under a separate deadline so cleanup can finish after cancellation.
func pushArtifactViaPodman(ctx context.Context, artifactRef string, files []string) (err error) {
	if err := removeLocalArtifact(ctx, artifactRef); err != nil {
		return err
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), quadletCleanupTimeout)
		defer cancel()
		if cleanupErr := removeLocalArtifact(cleanupCtx, artifactRef); cleanupErr != nil {
			if err != nil {
				err = errors.Join(err, cleanupErr)
			} else {
				// A successful push lets the caller track and clean up the remote fixture.
				logrus.WithError(cleanupErr).Warnf("Published Quadlet artifact %s with incomplete local cleanup", artifactRef)
			}
		}
	}()

	args := append([]string{"artifact", "add", artifactRef}, files...)
	addCmd := exec.CommandContext(ctx, "podman", args...)
	if out, err := addCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("podman artifact add failed: %w, output: %s", err, string(out))
	}

	pushCmd := exec.CommandContext(ctx, "podman", "artifact", "push", "--tls-verify=false", artifactRef)
	if out, err := pushCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("podman artifact push failed: %w, output: %s", err, string(out))
	}
	return nil
}

// removeLocalArtifact clears a local tag if it exists. Podman 5.4 reports an absent tag as an error.
func removeLocalArtifact(ctx context.Context, artifactRef string) error {
	out, err := exec.CommandContext(ctx, "podman", "artifact", "rm", artifactRef).CombinedOutput()
	if err != nil && !strings.Contains(string(out), "artifact does not exist") {
		return fmt.Errorf("podman artifact rm failed: %w, output: %s", err, out)
	}
	return nil
}

// pushVolumeArtifactViaOras uploads each volume file as a separate layer.
func pushVolumeArtifactViaOras(ctx context.Context, artifactRef, dir string, files []string) error {
	var orasFiles []string
	for _, f := range files {
		orasFiles = append(orasFiles, fmt.Sprintf("%s:text/plain", filepath.Base(f)))
	}

	args := []string{"push", "--insecure", artifactRef}
	args = append(args, orasFiles...)
	cmd := exec.CommandContext(ctx, "oras", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("oras push failed: %w, output: %s", err, string(out))
	}
	return nil
}

// pushArtifactViaOras uploads the Quadlet archive as a gzip layer.
func pushArtifactViaOras(ctx context.Context, artifactRef, filePath string) error {
	dir := filepath.Dir(filePath)
	filename := filepath.Base(filePath)
	fileArg := fmt.Sprintf("%s:application/x-gzip", filename)

	cmd := exec.CommandContext(ctx, "oras", "push", "--insecure", artifactRef, fileArg)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("oras push failed: %w, output: %s", err, string(out))
	}
	return nil
}

// hasPodmanArtifact reports whether the host has Podman 5.4 or newer.
func hasPodmanArtifact(ctx context.Context) bool {
	out, err := exec.CommandContext(ctx, "podman", "--version").Output()
	if err != nil {
		return false
	}
	version := strings.TrimSpace(string(out))
	parts := strings.Fields(version)
	if len(parts) < 3 {
		return false
	}
	verStr := parts[2]
	verParts := strings.Split(verStr, ".")
	if len(verParts) < 2 {
		return false
	}
	major, err := strconv.Atoi(verParts[0])
	if err != nil {
		return false
	}
	minor, err := strconv.Atoi(verParts[1])
	if err != nil {
		return false
	}
	return major > 5 || (major == 5 && minor >= 4)
}

func hasOras() bool {
	_, err := exec.LookPath("oras")
	return err == nil
}
