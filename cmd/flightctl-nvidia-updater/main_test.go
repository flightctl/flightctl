package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwareupdater/nvidia"
	"github.com/stretchr/testify/require"
)

func TestPrepareEntrypoint(t *testing.T) {
	data, err := os.ReadFile("../../internal/firmwareupdater/nvidia/testdata/prepare.json")
	require.NoError(t, err)
	var fixture struct {
		Profile  nvidia.Profile
		Config   json.RawMessage
		Intent   json.RawMessage
		Evidence json.RawMessage
	}
	require.NoError(t, json.Unmarshal(data, &fixture))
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
			require.NoError(t, execute(requestPath, profilePath, &output))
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
			require.NoError(t, execute(requestPath, profilePath, &output))
			var resumed prepareResult
			require.NoError(t, json.Unmarshal(output.Bytes(), &resumed))
			require.Equal(t, "Failed", resumed.Kind)
			require.Equal(t, "FirmwareNotSupported", resumed.Evidence.Reason)
			require.Nil(t, resumed.Checkpoint)
		})
	}
}
