package auxiliary

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestRegistryAlreadySeeded(t *testing.T) {
	t.Run("When no marker path is configured it should always seed", func(t *testing.T) {
		t.Setenv(seedMarkerEnv, "")
		if registryAlreadySeeded("container-a") {
			t.Fatal("registryAlreadySeeded() = true with no marker path")
		}
	})

	t.Run("When the marker does not exist it should seed", func(t *testing.T) {
		t.Setenv(seedMarkerEnv, filepath.Join(t.TempDir(), "seeded"))
		if registryAlreadySeeded("container-a") {
			t.Fatal("registryAlreadySeeded() = true before the marker was written")
		}
	})

	t.Run("When the marker matches the registry instance it should skip seeding", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "seeded")
		t.Setenv(seedMarkerEnv, marker)
		if err := markRegistrySeeded("container-a"); err != nil {
			t.Fatalf("markRegistrySeeded() error = %v", err)
		}
		if !registryAlreadySeeded("container-a") {
			t.Fatal("registryAlreadySeeded() = false after the marker was written")
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("marker file was not created: %v", err)
		}
	})

	t.Run("When the registry was replaced it should seed again", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "seeded")
		t.Setenv(seedMarkerEnv, marker)
		if err := markRegistrySeeded("container-a"); err != nil {
			t.Fatalf("markRegistrySeeded() error = %v", err)
		}
		if registryAlreadySeeded("container-b") {
			t.Fatal("registryAlreadySeeded() = true for a different registry instance")
		}
	})
}

func TestUploadBundles(t *testing.T) {
	t.Run("When there are no bundles yet it should report that nothing was uploaded", func(t *testing.T) {
		uploaded, err := (&Services{Registry: &Registry{}}).uploadBundles(context.Background(), t.TempDir())
		if err != nil {
			t.Fatalf("uploadBundles() error = %v", err)
		}
		if uploaded {
			t.Fatal("uploadBundles() = true without any bundle")
		}
	})
}
