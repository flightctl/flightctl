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

func TestParseSystemdProperties(t *testing.T) {
	tests := []struct {
		name       string
		output     string
		wantState  string
		wantResult string
	}{
		{
			name:       "When systemctl prints Result first it should still map each value to its name",
			output:     "Result=success\nActiveState=activating\n",
			wantState:  "activating",
			wantResult: "success",
		},
		{
			name:       "When systemctl prints ActiveState first it should map each value to its name",
			output:     "ActiveState=active\nResult=success\n",
			wantState:  "active",
			wantResult: "success",
		},
		{
			name:       "When output has carriage returns and blank lines it should ignore them",
			output:     "\r\nResult=exit-code\r\nActiveState=failed\r\n\r\n",
			wantState:  "failed",
			wantResult: "exit-code",
		},
		{
			name: "When output is empty it should return no properties",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseSystemdProperties(tt.output)
			if got["ActiveState"] != tt.wantState || got["Result"] != tt.wantResult {
				t.Fatalf("parseSystemdProperties() = %v, want ActiveState=%q Result=%q", got, tt.wantState, tt.wantResult)
			}
		})
	}
}

func TestPlaceSharedBaseDisk(t *testing.T) {
	tests := []struct {
		name     string
		prebuilt string
		linked   bool
	}{
		{name: "When the artifacts are prebuilt it should link the disk", prebuilt: "true", linked: true},
		{name: "When the disk can be rebuilt it should copy the disk", prebuilt: "", linked: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("E2E_PREBUILT", tt.prebuilt)
			dir := t.TempDir()
			src := filepath.Join(dir, "source.qcow2")
			dst := filepath.Join(dir, "shared.tmp")
			if err := os.WriteFile(src, []byte("base-image"), 0o600); err != nil {
				t.Fatal(err)
			}
			// The caller creates the destination to reserve a unique name.
			if err := os.WriteFile(dst, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := placeSharedBaseDisk(src, dst); err != nil {
				t.Fatal(err)
			}
			content, err := os.ReadFile(dst)
			if err != nil {
				t.Fatal(err)
			}
			if string(content) != "base-image" {
				t.Fatalf("content = %q", content)
			}
			srcInfo, err := os.Stat(src)
			if err != nil {
				t.Fatal(err)
			}
			dstInfo, err := os.Stat(dst)
			if err != nil {
				t.Fatal(err)
			}
			if os.SameFile(srcInfo, dstInfo) != tt.linked {
				t.Fatalf("linked = %v, want %v", !tt.linked, tt.linked)
			}
		})
	}
}
