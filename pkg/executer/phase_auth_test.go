//go:build linux

package executer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPhaseAuthSpecValidation(t *testing.T) {
	t.Run("When auth spec has acquisition it should reject", func(t *testing.T) {
		spec := PhaseExecSpec{
			Auth:        &PhaseAuthSpec{AuthInputRoot: "/staged/root"},
			Acquisition: &PhaseAcquisitionSpec{AttemptID: "a1"},
		}
		err := validateAuthConflicts(spec)
		require.Error(t, err)
		require.Contains(t, err.Error(), "cannot carry acquisition")
	})

	t.Run("When auth spec has source pipe it should reject", func(t *testing.T) {
		r, w, err := os.Pipe()
		require.NoError(t, err)
		defer r.Close()
		defer w.Close()
		spec := PhaseExecSpec{
			Auth:     &PhaseAuthSpec{AuthInputRoot: "/staged/root"},
			SourceFD: r,
		}
		err = validateAuthConflicts(spec)
		require.Error(t, err)
		require.Contains(t, err.Error(), "cannot carry a source pipe")
	})

	t.Run("When auth spec has empty input root it should reject", func(t *testing.T) {
		spec := PhaseExecSpec{
			Auth: &PhaseAuthSpec{AuthInputRoot: ""},
		}
		err := validateAuthConflicts(spec)
		require.Error(t, err)
		require.Contains(t, err.Error(), "requires a staged input root")
	})

	t.Run("When auth spec has relative input root it should reject", func(t *testing.T) {
		spec := PhaseExecSpec{
			Auth: &PhaseAuthSpec{AuthInputRoot: "relative/path"},
		}
		err := validateAuthConflicts(spec)
		require.Error(t, err)
		require.Contains(t, err.Error(), "absolute clean path")
	})

	t.Run("When auth spec is valid it should pass", func(t *testing.T) {
		spec := PhaseExecSpec{
			Auth: &PhaseAuthSpec{AuthInputRoot: "/staged/auth-root"},
		}
		err := validateAuthConflicts(spec)
		require.NoError(t, err)
	})

	t.Run("When no auth spec is set it should pass", func(t *testing.T) {
		spec := PhaseExecSpec{}
		err := validateAuthConflicts(spec)
		require.NoError(t, err)
	})
}

func TestPhaseAuthProperties(t *testing.T) {
	t.Run("When auth root is set it should produce fixed read-only bind mounts for trust directory", func(t *testing.T) {
		root := t.TempDir()
		// Create the expected fixed subdirectories with real content.
		require.NoError(t, os.MkdirAll(filepath.Join(root, "input", "artifacts"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(root, "input", "trust", "anchors"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(root, "verifier"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, "input", "trust", "auth-input.json"), []byte(`{"version":1}`), 0o600))
		require.NoError(t, os.Chmod(filepath.Join(root, "input", "trust", "auth-input.json"), 0o444))
		require.NoError(t, os.WriteFile(filepath.Join(root, "input", "trust", "qualification.json"), []byte(`{}`), 0o600))
		require.NoError(t, os.Chmod(filepath.Join(root, "input", "trust", "qualification.json"), 0o444))
		require.NoError(t, os.WriteFile(filepath.Join(root, "input", "trust", "anchors", "aabbccdd.der"), []byte("DER"), 0o600))
		require.NoError(t, os.Chmod(filepath.Join(root, "input", "trust", "anchors", "aabbccdd.der"), 0o444))

		spec := PhaseExecSpec{
			Auth: &PhaseAuthSpec{AuthInputRoot: root},
		}
		require.NoError(t, validateAuthConflicts(spec))

		// Call the real properties builder and inspect the generated bind mounts.
		job := &PhaseJob{spec: spec}
		props := job.authProperties()
		require.Len(t, props, 1, "authProperties should return exactly one property")
		require.Equal(t, "BindReadOnlyPaths", props[0].Name,
			"authProperties must produce BindReadOnlyPaths")

		// Extract the variant value and verify three bind mounts with correct sources.
		// The variant wraps a []struct{Source, Destination string; ...}. Verify
		// through the variant's string representation that each mount source is
		// derived from root and the destinations match the fixed layout.
		varStr := props[0].Value.String()
		require.Contains(t, varStr, filepath.Join(root, "input", "artifacts"))
		require.Contains(t, varStr, filepath.Join(root, "input", "trust"))
		require.Contains(t, varStr, filepath.Join(root, "verifier"))
		// Verify fixed destinations are present (the whole trust dir, not just auth-input.json).
		require.Contains(t, varStr, "/input/artifacts")
		require.Contains(t, varStr, "/input/trust")
		require.Contains(t, varStr, "/input/verifier")
		// Verify NOT mounting only auth-input.json — the whole trust dir is mounted.
		require.NotContains(t, varStr, "/input/trust/auth-input.json /input/trust/auth-input.json",
			"should mount the trust directory, not individual files")
	})

	t.Run("When auth root has trust subdirectories the trust mount exposes anchors", func(t *testing.T) {
		root := t.TempDir()
		anchorsDir := filepath.Join(root, "input", "trust", "anchors")
		require.NoError(t, os.MkdirAll(anchorsDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(anchorsDir, "abc123.der"), []byte("DER-BYTES"), 0o600))
		require.NoError(t, os.Chmod(filepath.Join(anchorsDir, "abc123.der"), 0o444))
		require.NoError(t, os.MkdirAll(filepath.Join(root, "input", "artifacts"), 0o755))
		require.NoError(t, os.MkdirAll(filepath.Join(root, "verifier"), 0o755))

		job := &PhaseJob{spec: PhaseExecSpec{Auth: &PhaseAuthSpec{AuthInputRoot: root}}}
		props := job.authProperties()
		require.Len(t, props, 1)
		// The trust mount source is input/trust which includes anchors/ as a child.
		trustSource := filepath.Join(root, "input", "trust")
		require.DirExists(t, filepath.Join(trustSource, "anchors"))
		require.FileExists(t, filepath.Join(trustSource, "anchors", "abc123.der"))
		// Verify property references the trust directory.
		require.Contains(t, props[0].Value.String(), trustSource)
	})
}
