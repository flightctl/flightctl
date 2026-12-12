package main

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"os"
	"slices"

	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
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
	Identity   json.RawMessage        `json:"identity"`
	Kind       string                 `json:"kind"`
	Checkpoint *wireCheckpoint        `json:"checkpoint,omitempty"`
	Evidence   *nvidia.SelectionError `json:"evidence,omitempty"`
}

func main() {
	if !slices.Equal(os.Args[1:], []string{"--protocol", "1", "--action", "prepare", "--request", requestPath}) ||
		execute(requestPath, profilePath, os.Stdout) != nil {
		os.Exit(1)
	}
}

func execute(requestFile, profileFile string, output io.Writer) error {
	var request prepareRequest
	if err := readInput(requestFile, &request); err != nil {
		return err
	}
	var identity requestIdentity
	if err := jsonv2.Unmarshal(request.Identity, &identity); err != nil || identity.Protocol != 1 || identity.Action != "prepare" {
		return errors.New("invalid NVIDIA prepare identity")
	}
	result := prepareResult{Identity: request.Identity}
	checkpoint, err := selectCheckpoint(request, identity, profileFile)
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

func selectCheckpoint(request prepareRequest, identity requestIdentity, profileFile string) (*wireCheckpoint, error) {
	var input selectionInput
	if identity.ConfigDigest != policy.Hash(request.Config) || identity.SelectionInputDigest != policy.Hash(request.SelectionInput) ||
		jsonv2.Unmarshal(request.SelectionInput, &input, jsonv2.RejectUnknownMembers(true)) != nil ||
		len(input.Intent) == 0 || identity.IntentDigest != policy.Hash(input.Intent) {
		return nil, &nvidia.SelectionError{Reason: "EvidenceUnavailable"}
	}
	if checkpoint := request.Checkpoint; checkpoint != nil {
		if checkpoint.Format != nvidia.CheckpointFormat || checkpoint.Format != identity.CheckpointFormat ||
			checkpoint.Revision <= 0 || checkpoint.Revision != identity.CheckpointRevision ||
			checkpoint.Digest != policy.Hash(checkpoint.Bytes) || checkpoint.Digest != identity.CheckpointDigest {
			return nil, &nvidia.SelectionError{Reason: "AttemptStateUnavailable"}
		}
		if _, err := nvidia.RestoreSelection(checkpoint.Bytes, identity.SelectionInputDigest, identity.IntentDigest, identity.ConfigDigest); err != nil {
			return nil, err
		}
		return nil, &nvidia.SelectionError{Reason: "FirmwareNotSupported"}
	}
	if identity.CheckpointDigest != "" || identity.CheckpointFormat != "" || identity.CheckpointRevision != 0 {
		return nil, &nvidia.SelectionError{Reason: "AttemptStateUnavailable"}
	}
	var config nvidia.Config
	var intent nvidia.SelectionIntent
	if jsonv2.Unmarshal(request.Config, &config, jsonv2.RejectUnknownMembers(true)) != nil ||
		jsonv2.Unmarshal(config.Intent, &intent, jsonv2.RejectUnknownMembers(true)) != nil {
		return nil, &nvidia.SelectionError{Reason: "FirmwareNotSupported"}
	}
	if policy.Hash(config.Intent) != identity.IntentDigest {
		return nil, &nvidia.SelectionError{Reason: "AttemptStateUnavailable"}
	}
	var profile nvidia.Profile
	if err := readInput(profileFile, &profile); err != nil {
		return nil, &nvidia.SelectionError{Reason: "FirmwareNotSupported"}
	}
	var evidence nvidia.PlatformEvidence
	if len(input.Evidence) == 0 || input.Evidence[0] != '{' || jsonv2.Unmarshal(input.Evidence, &evidence, jsonv2.RejectUnknownMembers(true)) != nil {
		return nil, &nvidia.SelectionError{Reason: "EvidenceUnavailable"}
	}
	platform, err := nvidia.ResolvePlatform(profile, evidence)
	if err != nil {
		return nil, err
	}
	selection, err := nvidia.Select(intent, config, platform)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(nvidia.SelectionCheckpoint{
		Selection: selection, SelectionInputDigest: identity.SelectionInputDigest,
		ConfigDigest: identity.ConfigDigest, IntentDigest: identity.IntentDigest,
	})
	if err != nil {
		return nil, err
	}
	return &wireCheckpoint{Format: nvidia.CheckpointFormat, Revision: 1, Bytes: data, Digest: policy.Hash(data)}, nil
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
