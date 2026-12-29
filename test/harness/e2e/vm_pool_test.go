package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSharedBaseDiskCurrent(t *testing.T) {
	newFiles := func(t *testing.T) (string, string, string) {
		t.Helper()
		dir := t.TempDir()
		src := filepath.Join(dir, "source.qcow2")
		dst := filepath.Join(dir, "shared-base-disk.qcow2")
		meta := dst + ".source"
		if err := os.WriteFile(src, []byte("base-image"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, []byte("base-image"), 0o600); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		if err := os.Chtimes(src, now, now); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(src)
		if err != nil {
			t.Fatal(err)
		}
		fingerprint := fmt.Sprintf("%d %d\n", info.Size(), info.ModTime().UnixNano())
		if err := os.WriteFile(meta, []byte(fingerprint), 0o600); err != nil {
			t.Fatal(err)
		}
		return src, dst, meta
	}

	t.Run("When the destination matches the source fingerprint it should reuse the disk", func(t *testing.T) {
		src, dst, meta := newFiles(t)
		if !sharedBaseDiskCurrent(src, dst, meta) {
			t.Fatal("sharedBaseDiskCurrent() = false for a matching disk")
		}
	})

	t.Run("When the fingerprint is missing it should copy the disk", func(t *testing.T) {
		src, dst, meta := newFiles(t)
		if err := os.Remove(meta); err != nil {
			t.Fatal(err)
		}
		if sharedBaseDiskCurrent(src, dst, meta) {
			t.Fatal("sharedBaseDiskCurrent() = true without a fingerprint")
		}
	})

	t.Run("When the destination is truncated it should copy the disk", func(t *testing.T) {
		src, dst, meta := newFiles(t)
		if err := os.WriteFile(dst, []byte("short"), 0o600); err != nil {
			t.Fatal(err)
		}
		if sharedBaseDiskCurrent(src, dst, meta) {
			t.Fatal("sharedBaseDiskCurrent() = true for a truncated destination")
		}
	})

	t.Run("When the source changes it should copy the disk", func(t *testing.T) {
		src, dst, meta := newFiles(t)
		later := time.Now().Add(time.Second)
		if err := os.Chtimes(src, later, later); err != nil {
			t.Fatal(err)
		}
		if sharedBaseDiskCurrent(src, dst, meta) {
			t.Fatal("sharedBaseDiskCurrent() = true after the source changed")
		}
	})
}
