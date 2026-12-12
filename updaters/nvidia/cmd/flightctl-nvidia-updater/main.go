package main

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"os"
	"slices"

	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
	"github.com/flightctl/flightctl/updaters/nvidia"
)

const (
	requestPath   = "/request.json"
	profilePath   = "/payload/orin-profile.json"
	maxInputBytes = 1 << 20
)

type requestIdentity struct {
	Protocol             int    `json:"protocol"`
	Action               string `json:"action"`
	ConfigDigest         string `json:"configDigest"`
	IntentDigest         string `json:"intentDigest"`
	SelectionInputDigest string `json:"selectionInputDigest"`
	AcquisitionSelection bool   `json:"acquisitionSelection"`
	SourceIdentityDigest string `json:"sourceIdentityDigest"`
	CheckpointDigest     string `json:"checkpointDigest"`
	CheckpointFormat     string `json:"checkpointFormat"`
	CheckpointRevision   int64  `json:"checkpointRevision"`
}

type selectionInput struct {
	Intent   json.RawMessage `json:"intent"`
	Evidence json.RawMessage `json:"evidence"`
}

type wireCheckpoint struct {
	Format   string `json:"format"`
	Revision int64  `json:"revision"`
	Bytes    []byte `json:"bytes"`
	Digest   string `json:"digest"`
}

type prepareRequest struct {
	Identity       json.RawMessage `json:"identity"`
	Config         []byte          `json:"config"`
	SelectionInput []byte          `json:"selectionInput"`
	Checkpoint     *wireCheckpoint `json:"checkpoint,omitempty"`
}

type prepareResult struct {
	Identity              json.RawMessage        `json:"identity"`
	Kind                  string                 `json:"kind"`
	Checkpoint            *wireCheckpoint        `json:"checkpoint,omitempty"`
	Evidence              *nvidia.SelectionError `json:"evidence,omitempty"`
	RequestedRepositories []string               `json:"requestedRepositories,omitzero"`
}

func main() {
	if !slices.Equal(os.Args[1:], []string{"--protocol", "1", "--action", "prepare", "--request", requestPath}) ||
		execute(requestPath, profilePath, os.Stdin, os.Stdout, "/work") != nil {
		os.Exit(1)
	}
}

func execute(requestFile, profileFile string, source io.Reader, output io.Writer, workspace string) error {
	var request prepareRequest
	if err := readInput(requestFile, &request); err != nil {
		return err
	}
	var identity requestIdentity
	if err := jsonv2.Unmarshal(request.Identity, &identity); err != nil || identity.Protocol != 1 || identity.Action != "prepare" {
		return errors.New("invalid NVIDIA prepare identity")
	}
	result := prepareResult{Identity: request.Identity}
	var checkpoint *wireCheckpoint
	var err error
	if identity.SourceIdentityDigest != "" {
		checkpoint, err = acquireCheckpoint(request, identity, source, workspace)
	} else {
		var selection nvidia.SelectionCheckpoint
		selection, err = selectFirmware(request, identity, profileFile)
		if err == nil && identity.AcquisitionSelection {
			result.RequestedRepositories, err = nvidia.SelectedRepositories(selection.Selection)
		}
		if err == nil {
			checkpoint, err = encodeCheckpoint(selection, 1)
		}
	}
	if err != nil {
		result.Kind = "Failed"
		if !errors.As(err, &result.Evidence) {
			result.Evidence = &nvidia.SelectionError{Reason: "FirmwareNotSupported"}
		}
		sanitized := result.Evidence.Sanitized()
		result.Evidence = &sanitized
	} else {
		result.Kind, result.Checkpoint = "Checkpoint", checkpoint
	}
	return json.NewEncoder(output).Encode(result)
}

func acquireCheckpoint(request prepareRequest, identity requestIdentity, source io.Reader, workspace string) (*wireCheckpoint, error) {
	if source == nil || request.SelectionInput != nil || identity.AcquisitionSelection || identity.ConfigDigest != policy.Hash(request.Config) {
		return nil, &nvidia.SelectionError{Reason: "AttemptStateUnavailable"}
	}
	checkpoint, err := restoreSelection(identity, request.Checkpoint)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(source, firmwaretransport.MaxAcquisitionBytes+1))
	if err != nil {
		return nil, &nvidia.SelectionError{Reason: "SourceRejected"}
	}
	input, err := firmwaretransport.DecodeAcquisitionInput(data)
	if err != nil {
		return nil, &nvidia.SelectionError{Reason: "SourceRejected"}
	}
	digest, err := firmwaretransport.IdentityDigest(input.Binding)
	if err != nil || digest != identity.SourceIdentityDigest {
		return nil, &nvidia.SelectionError{Reason: "SourceRejected"}
	}
	acquired, err := nvidia.AcquireSelectedArtifacts(context.Background(), input, checkpoint, workspace)
	if err != nil {
		return nil, err
	}
	return encodeCheckpoint(acquired, 2)
}

func encodeCheckpoint(checkpoint any, revision int64) (*wireCheckpoint, error) {
	data, err := json.Marshal(checkpoint)
	if err != nil {
		return nil, err
	}
	return &wireCheckpoint{Format: nvidia.CheckpointFormat, Revision: revision, Bytes: data, Digest: policy.Hash(data)}, nil
}

func restoreSelection(identity requestIdentity, checkpoint *wireCheckpoint) (nvidia.SelectionCheckpoint, error) {
	if checkpoint == nil || checkpoint.Format != nvidia.CheckpointFormat || checkpoint.Format != identity.CheckpointFormat ||
		checkpoint.Revision != 1 || checkpoint.Revision != identity.CheckpointRevision ||
		checkpoint.Digest != policy.Hash(checkpoint.Bytes) || checkpoint.Digest != identity.CheckpointDigest {
		return nvidia.SelectionCheckpoint{}, &nvidia.SelectionError{Reason: "AttemptStateUnavailable"}
	}
	return nvidia.RestoreSelection(checkpoint.Bytes, identity.SelectionInputDigest, identity.IntentDigest, identity.ConfigDigest)
}

func selectFirmware(request prepareRequest, identity requestIdentity, profileFile string) (nvidia.SelectionCheckpoint, error) {
	var input selectionInput
	if identity.ConfigDigest != policy.Hash(request.Config) || identity.SelectionInputDigest != policy.Hash(request.SelectionInput) ||
		jsonv2.Unmarshal(request.SelectionInput, &input, jsonv2.RejectUnknownMembers(true)) != nil ||
		len(input.Intent) == 0 || identity.IntentDigest != policy.Hash(input.Intent) {
		return nvidia.SelectionCheckpoint{}, &nvidia.SelectionError{Reason: "EvidenceUnavailable"}
	}
	if checkpoint := request.Checkpoint; checkpoint != nil {
		if _, err := restoreSelection(identity, checkpoint); err != nil {
			return nvidia.SelectionCheckpoint{}, err
		}
		return nvidia.SelectionCheckpoint{}, &nvidia.SelectionError{Reason: "FirmwareNotSupported"}
	}
	if identity.CheckpointDigest != "" || identity.CheckpointFormat != "" || identity.CheckpointRevision != 0 {
		return nvidia.SelectionCheckpoint{}, &nvidia.SelectionError{Reason: "AttemptStateUnavailable"}
	}
	var config nvidia.Config
	var intent nvidia.SelectionIntent
	if jsonv2.Unmarshal(request.Config, &config, jsonv2.RejectUnknownMembers(true)) != nil ||
		jsonv2.Unmarshal(config.Intent, &intent, jsonv2.RejectUnknownMembers(true)) != nil {
		return nvidia.SelectionCheckpoint{}, &nvidia.SelectionError{Reason: "FirmwareNotSupported"}
	}
	if policy.Hash(config.Intent) != identity.IntentDigest {
		return nvidia.SelectionCheckpoint{}, &nvidia.SelectionError{Reason: "AttemptStateUnavailable"}
	}
	var profile nvidia.Profile
	if err := readInput(profileFile, &profile); err != nil {
		return nvidia.SelectionCheckpoint{}, &nvidia.SelectionError{Reason: "FirmwareNotSupported"}
	}
	var evidence nvidia.PlatformEvidence
	if len(input.Evidence) == 0 || input.Evidence[0] != '{' || jsonv2.Unmarshal(input.Evidence, &evidence, jsonv2.RejectUnknownMembers(true)) != nil {
		return nvidia.SelectionCheckpoint{}, &nvidia.SelectionError{Reason: "EvidenceUnavailable"}
	}
	platform, err := nvidia.ResolvePlatform(profile, evidence)
	if err != nil {
		return nvidia.SelectionCheckpoint{}, err
	}
	selection, err := nvidia.Select(intent, config, platform)
	if err != nil {
		return nvidia.SelectionCheckpoint{}, err
	}
	return nvidia.SelectionCheckpoint{
		Selection: selection, SelectionInputDigest: identity.SelectionInputDigest,
		ConfigDigest: identity.ConfigDigest, IntentDigest: identity.IntentDigest,
	}, nil
}

func readInput(path string, target any) error {
	file, err := os.Open(path) // #nosec G304 -- main provides fixed, sandbox-local paths.
	if err != nil {
		return err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxInputBytes+1))
	if err != nil || len(data) > maxInputBytes {
		return errors.New("invalid NVIDIA updater input size")
	}
	return jsonv2.Unmarshal(data, target, jsonv2.RejectUnknownMembers(true))
}
