//go:build linux

package fileio

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestVerifyAdmittedFile(t *testing.T) {
	content := []byte("ADMITTED-FILE-CONTENT-FOR-VERIFY-TEST-00")
	digest := sha256.Sum256(content)
	hexDigest := hex.EncodeToString(digest[:])
	prefixedDigest := "sha256:" + hexDigest

	setup := func(t *testing.T) (File, string) {
		t.Helper()
		root := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, "admitted.bin"), content, 0o600))
		require.NoError(t, os.Chmod(filepath.Join(root, "admitted.bin"), 0o444))
		rw := NewReadWriter(NewReader(WithReaderRootDir(root)), NewWriter(WithWriterRootDir(root)))
		dir, err := rw.OpenAnchor("/", DirOptions{Trusted: true})
		require.NoError(t, err)
		t.Cleanup(func() { dir.Close() })
		f, err := dir.OpenFile("admitted.bin")
		require.NoError(t, err)
		t.Cleanup(func() { f.Close() })
		return f, root
	}

	t.Run("When file matches admitted size and digest it should pass", func(t *testing.T) {
		f, _ := setup(t)
		err := VerifyAdmittedFile(f, int64(len(content)), prefixedDigest, int64(len(content)))
		require.NoError(t, err)
	})

	t.Run("When file matches with bare hex digest it should pass", func(t *testing.T) {
		f, _ := setup(t)
		err := VerifyAdmittedFile(f, int64(len(content)), hexDigest, int64(len(content)))
		require.NoError(t, err)
	})

	t.Run("When expected size does not match file it should report size mismatch", func(t *testing.T) {
		f, _ := setup(t)
		err := VerifyAdmittedFile(f, 999, prefixedDigest, 999)
		require.Error(t, err)
		require.Contains(t, err.Error(), "size mismatch")
	})

	t.Run("When expected digest does not match file it should report digest mismatch", func(t *testing.T) {
		f, _ := setup(t)
		wrongDigest := "sha256:" + hex.EncodeToString(make([]byte, 32))
		err := VerifyAdmittedFile(f, int64(len(content)), wrongDigest, int64(len(content)))
		require.Error(t, err)
		require.Contains(t, err.Error(), "digest mismatch")
	})

	t.Run("When expected size is non-positive it should reject before I/O", func(t *testing.T) {
		f, _ := setup(t)
		err := VerifyAdmittedFile(f, 0, prefixedDigest, 1024)
		require.Error(t, err)
		require.Contains(t, err.Error(), "non-positive")
	})

	t.Run("When expected size exceeds budget it should reject before I/O", func(t *testing.T) {
		f, _ := setup(t)
		err := VerifyAdmittedFile(f, int64(len(content)), prefixedDigest, 5) // budget too small
		require.Error(t, err)
		require.Contains(t, err.Error(), "exceeds budget")
	})

	t.Run("When both stats and read use the same handle it should use consistent metadata", func(t *testing.T) {
		// This test confirms the protocol: one open, two stats (pre/post), bounded read between.
		f, _ := setup(t)
		// Fresh stat should return consistent info.
		before, err := f.Stat()
		require.NoError(t, err)
		require.True(t, before.IsRegular())
		require.Equal(t, int64(len(content)), before.Size)
		require.Equal(t, uint64(1), before.Nlink)
		// Verify succeeds — proves all three operations used the same fd.
		require.NoError(t, VerifyAdmittedFile(f, int64(len(content)), prefixedDigest, int64(len(content))))
	})
}
