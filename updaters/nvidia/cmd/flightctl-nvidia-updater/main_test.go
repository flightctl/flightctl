package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
	"github.com/flightctl/flightctl/updaters/nvidia"
	"github.com/stretchr/testify/require"
)

type prepareFixture struct {
	Profile  nvidia.Profile
	Config   json.RawMessage
	Intent   json.RawMessage
	Evidence json.RawMessage
}

func readPrepareFixture(t *testing.T) prepareFixture {
	t.Helper()
	data, err := os.ReadFile("../../testdata/prepare.json")
	require.NoError(t, err)
	var fixture prepareFixture
	require.NoError(t, json.Unmarshal(data, &fixture))
	var config nvidia.Config
	require.NoError(t, json.Unmarshal(fixture.Config, &config))
	fixture.Intent = config.Intent
	return fixture
}

func TestPrepareEntrypoint(t *testing.T) {
	fixture := readPrepareFixture(t)
	input, err := json.Marshal(selectionInput{Intent: fixture.Intent, Evidence: fixture.Evidence})
	require.NoError(t, err)
	var projection selectionInput
	require.NoError(t, json.Unmarshal(input, &projection))
	id, err := json.Marshal(requestIdentity{Protocol: 1, Action: "prepare", ConfigDigest: policy.Hash(fixture.Config), IntentDigest: policy.Hash(projection.Intent), SelectionInputDigest: policy.Hash(input)})
	require.NoError(t, err)
	request := prepareRequest{Identity: id, Config: fixture.Config, SelectionInput: input}
	profilePath := filepath.Join(t.TempDir(), "profile.json")
	profile, err := json.Marshal(fixture.Profile)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(profilePath, profile, 0o600))
	requestPath := filepath.Join(t.TempDir(), "request.json")

	for _, tc := range []struct {
		name   string
		edit   func(*prepareRequest)
		kind   string
		reason string
	}{
		{name: "When prepare selects it should emit a checkpoint", kind: "Checkpoint"},
		{name: "When evidence differs from its digest it should fail closed", edit: func(r *prepareRequest) { r.SelectionInput = []byte(`{}`) }, kind: "Failed", reason: "EvidenceUnavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := request
			if tc.edit != nil {
				tc.edit(&current)
			}
			raw, err := json.Marshal(current)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(requestPath, raw, 0o600))
			var output bytes.Buffer
			require.NoError(t, execute(requestPath, profilePath, nil, &output, ""))
			var result prepareResult
			require.NoError(t, json.Unmarshal(output.Bytes(), &result))
			require.JSONEq(t, string(id), string(result.Identity))
			require.Equal(t, tc.kind, result.Kind)
			if tc.reason != "" {
				require.Equal(t, tc.reason, result.Evidence.Reason)
				require.Nil(t, result.Checkpoint)
				return
			}
			require.Equal(t, nvidia.CheckpointFormat, result.Checkpoint.Format)
			checkpoint, err := nvidia.RestoreSelection(result.Checkpoint.Bytes, policy.Hash(input), policy.Hash(projection.Intent), policy.Hash(fixture.Config))
			require.NoError(t, err)
			require.Equal(t, "36.4.10", checkpoint.Artifacts[0].Version)
			var resumeIdentity requestIdentity
			require.NoError(t, json.Unmarshal(id, &resumeIdentity))
			resumeIdentity.CheckpointDigest = result.Checkpoint.Digest
			resumeIdentity.CheckpointFormat = result.Checkpoint.Format
			resumeIdentity.CheckpointRevision = result.Checkpoint.Revision
			resume := request
			resume.Checkpoint = result.Checkpoint
			resume.Identity, err = json.Marshal(resumeIdentity)
			require.NoError(t, err)
			raw, err = json.Marshal(resume)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(requestPath, raw, 0o600))
			output.Reset()
			require.NoError(t, execute(requestPath, profilePath, nil, &output, ""))
			var resumed prepareResult
			require.NoError(t, json.Unmarshal(output.Bytes(), &resumed))
			require.Equal(t, "Failed", resumed.Kind)
			require.Equal(t, "FirmwareNotSupported", resumed.Evidence.Reason)
			require.Nil(t, resumed.Checkpoint)
		})
	}
}

func TestExecuteRejectsMalformedRequest(t *testing.T) {
	fixture := readPrepareFixture(t)
	input, err := json.Marshal(selectionInput{Intent: fixture.Intent, Evidence: json.RawMessage(`{}`)})
	require.NoError(t, err)
	var projection selectionInput
	require.NoError(t, json.Unmarshal(input, &projection))
	identity, err := json.Marshal(requestIdentity{
		Protocol: 1, Action: "prepare", ConfigDigest: policy.Hash(fixture.Config),
		IntentDigest: policy.Hash(projection.Intent), SelectionInputDigest: policy.Hash(input),
	})
	require.NoError(t, err)
	request := prepareRequest{Identity: identity, Config: fixture.Config, SelectionInput: input}
	profileFile := filepath.Join(t.TempDir(), "profile.json")
	profile, err := json.Marshal(fixture.Profile)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(profileFile, profile, 0o600))

	for _, tc := range []struct {
		name   string
		path   string
		edit   func(*prepareRequest)
		encode bool
	}{
		{name: "When request file is missing it should reject", path: filepath.Join(t.TempDir(), "missing.json")},
		{name: "When request exceeds the size ceiling it should reject", path: filepath.Join(t.TempDir(), "large.json")},
		{name: "When request JSON is malformed it should reject", path: filepath.Join(t.TempDir(), "malformed.json"), encode: true, edit: func(*prepareRequest) {}},
		{name: "When request includes an unknown member it should reject", path: filepath.Join(t.TempDir(), "unknown.json"), encode: true, edit: func(*prepareRequest) {}},
		{name: "When identity has the wrong protocol it should reject", path: filepath.Join(t.TempDir(), "identity.json"), encode: true, edit: func(r *prepareRequest) {
			var id requestIdentity
			require.NoError(t, json.Unmarshal(r.Identity, &id))
			id.Protocol = 2
			r.Identity, err = json.Marshal(id)
			require.NoError(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "When request exceeds the size ceiling it should reject" {
				require.NoError(t, os.WriteFile(tc.path, bytes.Repeat([]byte("x"), maxInputBytes+1), 0o600))
			} else if tc.encode {
				current := request
				if tc.edit != nil {
					tc.edit(&current)
				}
				raw, marshalErr := json.Marshal(current)
				require.NoError(t, marshalErr)
				switch tc.name {
				case "When request JSON is malformed it should reject":
					raw = []byte("{")
				case "When request includes an unknown member it should reject":
					raw = append(raw[:len(raw)-1], []byte(`,"unknown":true}`)...)
				}
				require.NoError(t, os.WriteFile(tc.path, raw, 0o600))
			}
			err := execute(tc.path, profileFile, nil, &bytes.Buffer{}, "")
			require.Error(t, err)
		})
	}
}

func TestExecuteReportsSanitizedFailures(t *testing.T) {
	fixture := readPrepareFixture(t)
	input, err := json.Marshal(selectionInput{Intent: fixture.Intent, Evidence: fixture.Evidence})
	require.NoError(t, err)
	var projection selectionInput
	require.NoError(t, json.Unmarshal(input, &projection))
	identity, err := json.Marshal(requestIdentity{
		Protocol: 1, Action: "prepare", ConfigDigest: policy.Hash(fixture.Config),
		IntentDigest: policy.Hash(projection.Intent), SelectionInputDigest: policy.Hash(input),
	})
	require.NoError(t, err)
	request := prepareRequest{Identity: identity, Config: fixture.Config, SelectionInput: input}
	profileFile := filepath.Join(t.TempDir(), "profile.json")
	profile, err := json.Marshal(fixture.Profile)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(profileFile, profile, 0o600))

	for _, tc := range []struct {
		name      string
		edit      func(*prepareRequest) string
		want      string
		wantClean string
	}{
		{name: "When config digest differs it should reject the input", edit: func(r *prepareRequest) string {
			var id requestIdentity
			require.NoError(t, json.Unmarshal(r.Identity, &id))
			id.ConfigDigest = "sha256:wrong"
			r.Identity, err = json.Marshal(id)
			require.NoError(t, err)
			return profileFile
		}, want: "EvidenceUnavailable"},
		{name: "When config has an unsupported member it should fail closed", edit: func(r *prepareRequest) string {
			r.Config = []byte(`{"releases":[],"unexpected":"canary-private-probe-data"}`)
			var id requestIdentity
			require.NoError(t, json.Unmarshal(r.Identity, &id))
			id.ConfigDigest = policy.Hash(r.Config)
			r.Identity, err = json.Marshal(id)
			require.NoError(t, err)
			return profileFile
		}, want: "FirmwareNotSupported", wantClean: "canary-private-probe-data"},
		{name: "When an artifact suffix has a parent-directory segment it should fail without a checkpoint", edit: func(r *prepareRequest) string {
			var config nvidia.Config
			require.NoError(t, json.Unmarshal(r.Config, &config))
			config.Releases[1].Artifact.Source.Suffix = "firmware/../system.cap"
			r.Config, err = json.Marshal(config)
			require.NoError(t, err)
			var id requestIdentity
			require.NoError(t, json.Unmarshal(r.Identity, &id))
			id.ConfigDigest = policy.Hash(r.Config)
			r.Identity, err = json.Marshal(id)
			require.NoError(t, err)
			return profileFile
		}, want: "FirmwareNotSupported", wantClean: "firmware/../system.cap"},
		{name: "When selection input lacks the bound intent digest it should reject the input", edit: func(r *prepareRequest) string {
			var selection selectionInput
			require.NoError(t, json.Unmarshal(r.SelectionInput, &selection))
			selection.Intent = json.RawMessage(`{"profile":"fixture"}`)
			r.SelectionInput, err = json.Marshal(selection)
			require.NoError(t, err)
			var id requestIdentity
			require.NoError(t, json.Unmarshal(r.Identity, &id))
			id.SelectionInputDigest = policy.Hash(r.SelectionInput)
			r.Identity, err = json.Marshal(id)
			require.NoError(t, err)
			return profileFile
		}, want: "EvidenceUnavailable"},
		{name: "When bound input and configured intent differ it should reject", edit: func(r *prepareRequest) string {
			var selection selectionInput
			require.NoError(t, json.Unmarshal(r.SelectionInput, &selection))
			selection.Intent = json.RawMessage(`{"profile":"other"}`)
			r.SelectionInput, err = json.Marshal(selection)
			require.NoError(t, err)
			sealRequestDigests(t, r)
			return profileFile
		}, want: "AttemptStateUnavailable"},
		{name: "When configured intent has an unsupported member it should fail closed", edit: func(r *prepareRequest) string {
			var selection selectionInput
			require.NoError(t, json.Unmarshal(r.SelectionInput, &selection))
			selection.Intent = json.RawMessage(`{"profile":"fixture","unexpected":"canary-private-probe-data"}`)
			setConfiguredIntent(t, r, selection)
			return profileFile
		}, want: "FirmwareNotSupported", wantClean: "canary-private-probe-data"},
		{name: "When the profile is unavailable it should fail closed", edit: func(*prepareRequest) string {
			return filepath.Join(t.TempDir(), "missing-profile.json")
		}, want: "FirmwareNotSupported"},
		{name: "When evidence is not an object it should reject the input", edit: func(r *prepareRequest) string {
			var selection selectionInput
			require.NoError(t, json.Unmarshal(r.SelectionInput, &selection))
			selection.Evidence = []byte(`null`)
			r.SelectionInput, err = json.Marshal(selection)
			require.NoError(t, err)
			sealRequestDigests(t, r)
			return profileFile
		}, want: "EvidenceUnavailable"},
		{name: "When platform evidence cannot resolve the resource it should fail closed", edit: func(r *prepareRequest) string {
			var selection selectionInput
			require.NoError(t, json.Unmarshal(r.SelectionInput, &selection))
			var evidence nvidia.PlatformEvidence
			require.NoError(t, json.Unmarshal(selection.Evidence, &evidence))
			evidence.ESRT = nil
			selection.Evidence, err = json.Marshal(evidence)
			require.NoError(t, err)
			r.SelectionInput, err = json.Marshal(selection)
			require.NoError(t, err)
			sealRequestDigests(t, r)
			return profileFile
		}, want: "EvidenceUnavailable"},
		{name: "When the artifact digest does not match a release it should fail closed", edit: func(r *prepareRequest) string {
			var selection selectionInput
			require.NoError(t, json.Unmarshal(r.SelectionInput, &selection))
			var intent nvidia.SelectionIntent
			require.NoError(t, json.Unmarshal(selection.Intent, &intent))
			digest := "sha256:" + strings.Repeat("0", 64)
			intent.Components[0].ArtifactDigest = &digest
			selection.Intent, err = json.Marshal(intent)
			require.NoError(t, err)
			setConfiguredIntent(t, r, selection)
			return profileFile
		}, want: "NoCompatibleArtifact"},
		{name: "When checkpoint metadata is present without a checkpoint it should reject the attempt", edit: func(r *prepareRequest) string {
			var id requestIdentity
			require.NoError(t, json.Unmarshal(r.Identity, &id))
			id.CheckpointRevision = 1
			r.Identity, err = json.Marshal(id)
			require.NoError(t, err)
			return profileFile
		}, want: "AttemptStateUnavailable"},
		{name: "When checkpoint metadata is inconsistent it should reject the attempt", edit: func(r *prepareRequest) string {
			var id requestIdentity
			require.NoError(t, json.Unmarshal(r.Identity, &id))
			id.CheckpointFormat = nvidia.CheckpointFormat
			id.CheckpointRevision = 1
			id.CheckpointDigest = "sha256:wrong"
			r.Identity, err = json.Marshal(id)
			require.NoError(t, err)
			r.Checkpoint = &wireCheckpoint{Format: nvidia.CheckpointFormat, Revision: 1, Bytes: []byte("{}"), Digest: "sha256:wrong"}
			return profileFile
		}, want: "AttemptStateUnavailable"},
		{name: "When a sealed checkpoint fails input binding it should reject the attempt", edit: func(r *prepareRequest) string {
			checkpointBytes := []byte(`{}`)
			checkpointDigest := policy.Hash(checkpointBytes)
			var id requestIdentity
			require.NoError(t, json.Unmarshal(r.Identity, &id))
			id.CheckpointFormat = nvidia.CheckpointFormat
			id.CheckpointRevision = 1
			id.CheckpointDigest = checkpointDigest
			r.Identity, err = json.Marshal(id)
			require.NoError(t, err)
			r.Checkpoint = &wireCheckpoint{Format: nvidia.CheckpointFormat, Revision: 1, Bytes: checkpointBytes, Digest: checkpointDigest}
			return profileFile
		}, want: "AttemptStateUnavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := request
			current.Identity = append(json.RawMessage(nil), request.Identity...)
			current.Config = append([]byte(nil), request.Config...)
			current.SelectionInput = append([]byte(nil), request.SelectionInput...)
			currentProfile := profileFile
			if tc.edit != nil {
				currentProfile = tc.edit(&current)
			}
			raw, marshalErr := json.Marshal(current)
			require.NoError(t, marshalErr)
			requestFile := filepath.Join(t.TempDir(), "request.json")
			require.NoError(t, os.WriteFile(requestFile, raw, 0o600))
			var output bytes.Buffer
			require.NoError(t, execute(requestFile, currentProfile, nil, &output, ""))
			var result prepareResult
			require.NoError(t, json.Unmarshal(output.Bytes(), &result))
			require.Equal(t, "Failed", result.Kind)
			require.Nil(t, result.Checkpoint)
			require.Equal(t, tc.want, result.Evidence.Reason)
			if tc.wantClean != "" {
				require.NotContains(t, output.String(), tc.wantClean)
			}
		})
	}
}

func TestExecuteReturnsOutputWriteFailure(t *testing.T) {
	fixture := readPrepareFixture(t)
	input, err := json.Marshal(selectionInput{Intent: fixture.Intent, Evidence: fixture.Evidence})
	require.NoError(t, err)
	var projection selectionInput
	require.NoError(t, json.Unmarshal(input, &projection))
	identity, err := json.Marshal(requestIdentity{
		Protocol: 1, Action: "prepare", ConfigDigest: policy.Hash(fixture.Config),
		IntentDigest: policy.Hash(projection.Intent), SelectionInputDigest: policy.Hash(input),
	})
	require.NoError(t, err)
	request := prepareRequest{Identity: identity, Config: fixture.Config, SelectionInput: input}
	requestFile := filepath.Join(t.TempDir(), "request.json")
	raw, err := json.Marshal(request)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(requestFile, raw, 0o600))
	profileFile := filepath.Join(t.TempDir(), "profile.json")
	profile, err := json.Marshal(fixture.Profile)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(profileFile, profile, 0o600))

	require.ErrorIs(t, execute(requestFile, profileFile, nil, failingWriter{}, ""), errOutputClosed)
}

var errOutputClosed = errors.New("output closed")

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errOutputClosed }

func sealRequestDigests(t *testing.T, request *prepareRequest) {
	t.Helper()
	var input selectionInput
	require.NoError(t, json.Unmarshal(request.SelectionInput, &input))
	var identity requestIdentity
	require.NoError(t, json.Unmarshal(request.Identity, &identity))
	identity.ConfigDigest = policy.Hash(request.Config)
	identity.IntentDigest = policy.Hash(input.Intent)
	identity.SelectionInputDigest = policy.Hash(request.SelectionInput)
	identityBytes, err := json.Marshal(identity)
	require.NoError(t, err)
	request.Identity = identityBytes
}

func setConfiguredIntent(t *testing.T, request *prepareRequest, input selectionInput) {
	t.Helper()
	var config nvidia.Config
	require.NoError(t, json.Unmarshal(request.Config, &config))
	config.Intent = input.Intent
	var err error
	request.Config, err = json.Marshal(config)
	require.NoError(t, err)
	request.SelectionInput, err = json.Marshal(input)
	require.NoError(t, err)
	sealRequestDigests(t, request)
}

func TestNativePrepareAdvancesAnAcquisitionSelection(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/prepare.json")
	require.NoError(t, err)
	var fixture struct {
		Profile  json.RawMessage
		Config   nvidia.Config
		Evidence json.RawMessage
	}
	require.NoError(t, json.Unmarshal(raw, &fixture))
	const payload = "verified cached capsule"
	digest := policy.Hash([]byte(payload))
	fixture.Config.Releases[1].Artifact.Digest = digest
	config, err := json.Marshal(fixture.Config)
	require.NoError(t, err)
	input, err := json.Marshal(selectionInput{Intent: fixture.Config.Intent, Evidence: fixture.Evidence})
	require.NoError(t, err)
	var projected selectionInput
	require.NoError(t, json.Unmarshal(input, &projected))
	identity := requestIdentity{Protocol: 1, Action: "prepare", ConfigDigest: policy.Hash(config), IntentDigest: policy.Hash(projected.Intent),
		SelectionInputDigest: policy.Hash(input), AcquisitionSelection: true}
	req := prepareRequest{Config: config, SelectionInput: input}
	workspace := t.TempDir()
	profile := filepath.Join(t.TempDir(), "profile.json")
	require.NoError(t, os.WriteFile(profile, fixture.Profile, 0o600))
	requestPath := filepath.Join(t.TempDir(), "request.json")
	run := func(source io.Reader) (prepareResult, []byte) {
		t.Helper()
		req.Identity, err = json.Marshal(identity)
		require.NoError(t, err)
		data, err := json.Marshal(req)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(requestPath, data, 0o600))
		var output bytes.Buffer
		require.NoError(t, execute(requestPath, profile, source, &output, workspace))
		var result prepareResult
		require.NoError(t, json.Unmarshal(output.Bytes(), &result))
		return result, output.Bytes()
	}
	// The raw output is not needed here; the parsed checkpoint is asserted below.
	selected, _ := run(nil)
	require.Equal(t, "Checkpoint", selected.Kind)
	require.Equal(t, []string{"firmware-artifacts"}, selected.RequestedRepositories)
	require.EqualValues(t, 1, selected.Checkpoint.Revision)

	// Reopening a retained workspace should rehash the file and require no
	// network request when all selected objects are already present.
	require.NoError(t, os.WriteFile(filepath.Join(workspace, strings.TrimPrefix(digest, "sha256:")), []byte(payload), 0o600))
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	transport := firmwaretransport.AcquisitionInput{
		WorkspaceBytes: 4096,
		Dial:           map[string][]netip.Addr{"firmware-artifacts": {netip.MustParseAddr("192.0.2.1")}},
		Binding: firmwaretransport.Binding{APIVersion: firmwaretransport.Version, Sources: []firmwaretransport.Source{
			{Repository: "firmware-artifacts", URL: "https://fixture.example/orin", CACrt: base64.StdEncoding.EncodeToString(cert),
				Auth: &firmwaretransport.Auth{Token: "native-phase-canary", Modes: []string{"bearer"}}},
		}},
	}
	wire, err := transport.Marshal()
	require.NoError(t, err)
	req.Checkpoint, req.SelectionInput = selected.Checkpoint, nil
	identity.AcquisitionSelection = false
	identity.CheckpointFormat, identity.CheckpointRevision, identity.CheckpointDigest = req.Checkpoint.Format, req.Checkpoint.Revision, req.Checkpoint.Digest
	identity.SourceIdentityDigest, err = firmwaretransport.IdentityDigest(transport.Binding)
	require.NoError(t, err)
	acquired, output := run(bytes.NewReader(wire))
	require.Equal(t, "Checkpoint", acquired.Kind)
	require.EqualValues(t, 2, acquired.Checkpoint.Revision)
	require.Nil(t, acquired.RequestedRepositories)
	require.NotContains(t, string(output), "native-phase-canary")
	require.NotContains(t, string(acquired.Checkpoint.Bytes), "native-phase-canary")
	var checkpoint nvidia.AcquisitionCheckpoint
	require.NoError(t, json.Unmarshal(acquired.Checkpoint.Bytes, &checkpoint))
	require.Equal(t, identity.SourceIdentityDigest, checkpoint.SourceIdentityDigest)
	require.Equal(t, digest, checkpoint.Objects[0].Digest)
}
