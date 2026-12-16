package firmware

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"testing"

	"github.com/flightctl/flightctl/internal/agent/device/fileio"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/stretchr/testify/require"
)

type bootQualificationTestFile struct {
	*bytes.Reader
	info         fileio.EntryInfo
	contentReads int
	closed       bool
}

func (f *bootQualificationTestFile) Info() fileio.EntryInfo { return f.info }

// Stat returns the same info for this test double (no real fd, but satisfies File).
func (f *bootQualificationTestFile) Stat() (fileio.EntryInfo, error) { return f.info, nil }

// Size delegates to *bytes.Reader.Size() so the trust loader sees the actual
// content extent, not the test fixture's EntryInfo.Size (which may be zero in
// fixtures focused on metadata rather than sizing).
func (f *bootQualificationTestFile) ReadAt(p []byte, off int64) (int, error) {
	f.contentReads++
	return f.Reader.ReadAt(p, off)
}
func (f *bootQualificationTestFile) Close() error { f.closed = true; return nil }

type bootQualificationTestDir struct {
	fileio.Anchor
	files  map[string]*bootQualificationTestFile
	opened []string
}

func (d *bootQualificationTestDir) OpenFile(name string) (fileio.File, error) {
	d.opened = append(d.opened, name)
	if f := d.files[name]; f != nil {
		return f, nil
	}
	return nil, fs.ErrNotExist
}
func (*bootQualificationTestDir) Close() error { return nil }

type bootQualificationTestFS struct {
	fileio.ReadWriter
	t      *testing.T
	dirs   map[string]*bootQualificationTestDir
	opened []string
}

func (r *bootQualificationTestFS) OpenAnchor(path string, opts fileio.DirOptions) (fileio.Anchor, error) {
	r.t.Helper()
	require.True(r.t, opts.Trusted)
	r.opened = append(r.opened, path)
	if d := r.dirs[path]; d != nil {
		return d, nil
	}
	return nil, fs.ErrNotExist
}

func TestLoadAuthQualificationProtectedSnapshot(t *testing.T) {
	const profile = "qualification-unit-test"
	const build = "synthetic-build"
	const boot = "unit-test-boot"
	const role = "orin-fmp"
	const verifier = "synthetic-verifier"
	const guid = "00000000-0000-4000-8000-000000000001"
	pem, der := genTestCertForQual(t, "Qualification synthetic trust anchor")
	instance := uint64(0)
	targets := []QualifiedTargetMapping{{TargetGUID: guid, UpdateImageIndex: 1, UpdateHardwareInstance: &instance, RawVersion: 1, BSPVersion: "36.4.4"}}
	inner := buildQualRecord(t, fpDERQual(der), profile, build, verifier, role, "unit-carrier", "unit-sku", []string{"unit,board"}, targets)
	wire, err := json.Marshal(map[string]any{"apiVersion": authQualificationVersion, "bootID": boot, "qualification": json.RawMessage(inner)})
	require.NoError(t, err)
	policy, err := json.Marshal(map[string]any{"id": "unit-policy", "revision": 1, "profile": profile, "installedBuilds": []string{build}, "resourceGUIDs": []string{guid}, "fmpAnchors": []map[string]string{{"path": "anchor.pem"}}, "verifierMode": VerifierModeEDK2FmpPKCS7V1})
	require.NoError(t, err)
	input := AuthQualificationInput{
		Profile: profile, CurrentBootID: boot, ExpectedRole: role, VerifierIdentity: verifier, RecordLimit: 64 << 10,
		Observed:        InstalledIdentityObservation{Build: build, BoardCompatible: []string{"unit,board"}, Carrier: "unit-carrier", SKU: "unit-sku"},
		SelectedTargets: []SelectedTarget{{TargetGUID: guid, UpdateImageIndex: 1, UpdateHardwareInstance: &instance}},
	}
	profilePath := trustBaseDir + "/" + profile
	file := func(data []byte) *bootQualificationTestFile {
		return &bootQualificationTestFile{Reader: bytes.NewReader(data), info: fileio.EntryInfo{UID: 0, Perm: 0o640, Nlink: 1}}
	}
	newFS := func(t *testing.T, raw []byte) *bootQualificationTestFS {
		t.Helper()
		return &bootQualificationTestFS{t: t, dirs: map[string]*bootQualificationTestDir{
			authQualificationDir: {files: map[string]*bootQualificationTestFile{authQualificationFile: file(raw)}},
			profilePath:          {files: map[string]*bootQualificationTestFile{trustPolicyFile: file(policy), "anchor.pem": file(pem)}},
		}}
	}
	t.Run("When admitted record bytes differ only in whitespace they should have different digests", func(t *testing.T) {
		var previous string
		for _, raw := range [][]byte{wire, append(append([]byte(nil), wire...), '\n')} {
			rw := newFS(t, raw)
			out, err := LoadAuthQualification(rw, input)
			require.NoError(t, err)
			require.NotNil(t, out)
			require.NotNil(t, out.Approval)
			require.Equal(t, fmt.Sprintf("sha256:%x", sha256.Sum256(raw)), out.QualificationDigest)
			require.NotEqual(t, previous, out.QualificationDigest)
			previous = out.QualificationDigest
			require.Equal(t, []string{authQualificationDir, profilePath}, rw.opened)
			require.Equal(t, []string{authQualificationFile}, rw.dirs[authQualificationDir].opened)
			require.Equal(t, []string{trustPolicyFile, "anchor.pem"}, rw.dirs[profilePath].opened)
			for _, dir := range rw.dirs {
				for _, f := range dir.files {
					require.Equal(t, 1, f.contentReads)
					require.True(t, f.closed)
				}
			}
		}
	})
	t.Run("When local qualification is invalid it should return the typed trust hold", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			change func(*bootQualificationTestFS, *AuthQualificationInput)
		}{
			{"missing", func(r *bootQualificationTestFS, _ *AuthQualificationInput) {
				delete(r.dirs[authQualificationDir].files, authQualificationFile)
			}},
			{"malformed", func(r *bootQualificationTestFS, _ *AuthQualificationInput) {
				r.dirs[authQualificationDir].files[authQualificationFile] = file([]byte("{"))
			}},
			{"old boot", func(_ *bootQualificationTestFS, i *AuthQualificationInput) { i.CurrentBootID = "different-boot" }},
			{"untrusted record", func(r *bootQualificationTestFS, _ *AuthQualificationInput) {
				r.dirs[authQualificationDir].files[authQualificationFile].info.UID = 1
			}},
			{"untrusted policy", func(r *bootQualificationTestFS, _ *AuthQualificationInput) {
				r.dirs[profilePath].files[trustPolicyFile].info.Perm = 0o662
			}},
			{"untrusted anchor", func(r *bootQualificationTestFS, _ *AuthQualificationInput) {
				r.dirs[profilePath].files["anchor.pem"].info.Nlink = 2
			}},
			{"different verifier", func(_ *bootQualificationTestFS, i *AuthQualificationInput) { i.VerifierIdentity = "different-instance" }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rw, supplied := newFS(t, wire), input
				tc.change(rw, &supplied)
				out, err := LoadAuthQualification(rw, supplied)
				require.Nil(t, out)
				var outcome *FetchError
				require.ErrorAs(t, err, &outcome)
				require.Equal(t, ReasonTrustPrerequisiteMissing, outcome.Reason)
				for _, dir := range rw.dirs {
					for _, f := range dir.files {
						if f.info.UID != 0 || f.info.Perm&0o022 != 0 || f.info.Nlink != 1 {
							require.Zero(t, f.contentReads)
						}
					}
				}
			})
		}
	})
	t.Run("When the record exceeds the admitted extent it should not read content", func(t *testing.T) {
		rw, tight := newFS(t, wire), input
		tight.RecordLimit = int64(len(wire) - 1)
		out, err := LoadAuthQualification(rw, tight)
		require.Nil(t, out)
		var outcome *FetchError
		require.ErrorAs(t, err, &outcome)
		require.Equal(t, ReasonResourceLimitExceeded, outcome.Reason)
		require.Equal(t, QualificationRecordBudget, outcome.ExceededBudget)
		require.Zero(t, rw.dirs[authQualificationDir].files[authQualificationFile].contentReads)
		require.Equal(t, []string{authQualificationDir}, rw.opened)
	})
}

func TestDeriveSelectedArtifacts(t *testing.T) {
	mkCheckpoint := func(artifacts string) *phaseCheckpoint {
		raw := []byte(`{"artifacts":` + artifacts + `,"changed":true,"selectionInputDigest":"sha256:aaa","intentDigest":"sha256:bbb","configDigest":"sha256:ccc"}`)
		return &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 2, Bytes: raw, Digest: "sha256:ddd"}
	}

	for _, tc := range []struct {
		name   string
		record phaseRecord
		want   int
	}{
		{
			name:   "When rev2 has two component artifacts it should return both",
			record: phaseRecord{Checkpoint: mkCheckpoint(`[{"kind":"component","name":"system","version":"36.4.4","digest":"sha256:aaa","resourceGUID":"guid-1"},{"kind":"component","name":"bootloader","version":"36.4.4","digest":"sha256:bbb","resourceGUID":"guid-2"}]`)},
			want:   2,
		},
		{
			name:   "When rev2 has a shared digest with two components it should return both",
			record: phaseRecord{Checkpoint: mkCheckpoint(`[{"kind":"component","name":"system","version":"36.4.4","digest":"sha256:shared","resourceGUID":"guid-1"},{"kind":"component","name":"bootloader","version":"36.4.4","digest":"sha256:shared","resourceGUID":"guid-2"}]`)},
			want:   2,
		},
		{
			name:   "When rev2 has overlays without GUID they should be excluded",
			record: phaseRecord{Checkpoint: mkCheckpoint(`[{"kind":"component","name":"system","version":"36.4.4","digest":"sha256:aaa","resourceGUID":"guid-1"},{"kind":"overlay","name":"camera","digest":"sha256:ccc"}]`)},
			want:   1,
		},
		{
			name:   "When rev1 has no acquisition it should return nil",
			record: phaseRecord{Checkpoint: &phaseCheckpoint{Format: "nvidia-orin-selection/v1", Revision: 1, Bytes: []byte(`{}`)}},
			want:   0,
		},
		{
			name:   "When checkpoint is nil it should return nil",
			record: phaseRecord{},
			want:   0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := deriveSelectedArtifacts(tc.record)
			require.Equal(t, tc.want, len(result))
			if tc.want > 0 {
				for _, s := range result {
					require.NotEmpty(t, s.Component)
					require.NotEmpty(t, s.ResourceGUID)
				}
			}
		})
	}
}

func TestAcquisitionInvocationCeiling(t *testing.T) {
	for _, tc := range []struct {
		name    string
		authCap bool
	}{
		{name: "When release has no auth capability the acquisition ceiling should be 1+MaxAttempts", authCap: false},
		{name: "When release has auth capability the acquisition ceiling should still be 1+MaxAttempts", authCap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &policy.ReleaseDescriptor{
				Name: "test-updater", Version: "0.1.0", Protocol: 1,
				AuthenticationContinuation: tc.authCap,
			}
			d.Limits.MaxAttempts = 3
			inv := newAcquisitionInvocation(Pin{AttemptID: "attempt-1"}, acquisitionTarget{}, policy.Binding{}, d, phaseRecord{})
			require.Equal(t, int64(4), inv.dispatchCeiling, "acquisition ceiling must be 1+MaxAttempts=4 regardless of auth capability")
		})
	}
}
