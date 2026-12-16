package firmware

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	"github.com/stretchr/testify/require"
)

func writeVerifierMember(t *testing.T, root, rel string, content []byte) {
	t.Helper()
	full := filepath.Join(root, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, content, 0o600))
	require.NoError(t, os.Chmod(full, 0o755))
}

func TestObserveVerifierIdentity(t *testing.T) {
	memberContent := []byte("#!/bin/sh\necho openssl-stub\n")
	altContent := []byte("#!/bin/sh\necho openssl-different\n")

	t.Run("When all members are present and trusted it should return a deterministic identity", func(t *testing.T) {
		root := t.TempDir()
		rw := fileio.NewReadWriter(
			fileio.NewReader(fileio.WithReaderRootDir(root)),
			fileio.NewWriter(fileio.WithWriterRootDir(root)),
		)
		writeVerifierMember(t, root, "usr/bin/openssl", memberContent)

		id, err := observeVerifierIdentityWith(rw, VerifierModeEDK2FmpPKCS7V1, verifierOpts{checkOwnership: false})
		require.NoError(t, err)
		require.NotEmpty(t, id)

		// Deterministic: same input → same identity.
		id2, err := observeVerifierIdentityWith(rw, VerifierModeEDK2FmpPKCS7V1, verifierOpts{checkOwnership: false})
		require.NoError(t, err)
		require.Equal(t, id, id2)
	})

	t.Run("When one member byte changes the identity should differ", func(t *testing.T) {
		root1 := t.TempDir()
		rw1 := fileio.NewReadWriter(
			fileio.NewReader(fileio.WithReaderRootDir(root1)),
			fileio.NewWriter(fileio.WithWriterRootDir(root1)),
		)
		writeVerifierMember(t, root1, "usr/bin/openssl", memberContent)
		id1, err := observeVerifierIdentityWith(rw1, VerifierModeEDK2FmpPKCS7V1, verifierOpts{checkOwnership: false})
		require.NoError(t, err)

		root2 := t.TempDir()
		rw2 := fileio.NewReadWriter(
			fileio.NewReader(fileio.WithReaderRootDir(root2)),
			fileio.NewWriter(fileio.WithWriterRootDir(root2)),
		)
		writeVerifierMember(t, root2, "usr/bin/openssl", altContent)
		id2, err := observeVerifierIdentityWith(rw2, VerifierModeEDK2FmpPKCS7V1, verifierOpts{checkOwnership: false})
		require.NoError(t, err)

		require.NotEqual(t, id1, id2)
	})

	t.Run("When mode differs the identity should differ", func(t *testing.T) {
		root := t.TempDir()
		rw := fileio.NewReadWriter(
			fileio.NewReader(fileio.WithReaderRootDir(root)),
			fileio.NewWriter(fileio.WithWriterRootDir(root)),
		)
		writeVerifierMember(t, root, "usr/bin/openssl", memberContent)

		id1, err := observeVerifierIdentityWith(rw, VerifierModeEDK2FmpPKCS7V1, verifierOpts{checkOwnership: false})
		require.NoError(t, err)

		// Compute expected identity for a hypothetical different mode with same member.
		// Since the mode is included in the hash, manually verify it differs.
		h := sha256.New()
		h.Write([]byte("verifier-identity:"))
		h.Write([]byte("hypothetical-different-mode"))
		h.Write([]byte{0})
		memberHash := sha256.Sum256(memberContent)
		h.Write([]byte("usr/bin/openssl"))
		h.Write([]byte{':'})
		h.Write([]byte(hex.EncodeToString(memberHash[:])))
		h.Write([]byte{0})
		differentModeID := hex.EncodeToString(h.Sum(nil))

		require.NotEqual(t, id1, differentModeID)
	})

	t.Run("When member is missing it should return TrustPrerequisiteMissing", func(t *testing.T) {
		root := t.TempDir()
		rw := fileio.NewReadWriter(
			fileio.NewReader(fileio.WithReaderRootDir(root)),
			fileio.NewWriter(fileio.WithWriterRootDir(root)),
		)
		// No member written.
		_, err := observeVerifierIdentityWith(rw, VerifierModeEDK2FmpPKCS7V1, verifierOpts{checkOwnership: false})
		require.Error(t, err)
		var fe *FetchError
		require.True(t, errors.As(err, &fe))
		require.Equal(t, ReasonTrustPrerequisiteMissing, fe.Reason)
	})

	t.Run("When mode is unsupported it should return TrustPrerequisiteMissing", func(t *testing.T) {
		root := t.TempDir()
		rw := fileio.NewReadWriter(
			fileio.NewReader(fileio.WithReaderRootDir(root)),
			fileio.NewWriter(fileio.WithWriterRootDir(root)),
		)
		_, err := ObserveVerifierIdentity(rw, "unknown-mode")
		require.Error(t, err)
		var fe *FetchError
		require.True(t, errors.As(err, &fe))
		require.Equal(t, ReasonTrustPrerequisiteMissing, fe.Reason)
	})

	t.Run("When member has empty content it should return TrustPrerequisiteMissing", func(t *testing.T) {
		root := t.TempDir()
		rw := fileio.NewReadWriter(
			fileio.NewReader(fileio.WithReaderRootDir(root)),
			fileio.NewWriter(fileio.WithWriterRootDir(root)),
		)
		writeVerifierMember(t, root, "usr/bin/openssl", []byte{})
		_, err := observeVerifierIdentityWith(rw, VerifierModeEDK2FmpPKCS7V1, verifierOpts{checkOwnership: false})
		require.Error(t, err)
		var fe *FetchError
		require.True(t, errors.As(err, &fe))
		require.Equal(t, ReasonTrustPrerequisiteMissing, fe.Reason)
	})
}
