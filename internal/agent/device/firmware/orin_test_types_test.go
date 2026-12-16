package firmware

import "encoding/json"

// orinTestSelectionCheckpoint is a test-local equivalent of nvidia.SelectionCheckpoint
// for JSON checkpoint parsing without importing the updater package.
type orinTestSelectionCheckpoint struct {
	Artifacts            []orinTestSelectedArtifact `json:"artifacts"`
	Changed              bool                       `json:"changed"`
	SelectionInputDigest string                     `json:"selectionInputDigest"`
	IntentDigest         string                     `json:"intentDigest"`
	ConfigDigest         string                     `json:"configDigest"`
}

type orinTestSelectedArtifact struct {
	Kind         string `json:"kind"`
	Name         string `json:"name"`
	Version      string `json:"version"`
	Digest       string `json:"digest"`
	ResourceGUID string `json:"resourceGUID,omitempty"`
}

// orinRestoreSelection is a test-local equivalent of nvidia.RestoreSelection.
func orinRestoreSelection(data []byte, selectionInputDigest, intentDigest, configDigest string) (orinTestSelectionCheckpoint, error) {
	var checkpoint orinTestSelectionCheckpoint
	if err := json.Unmarshal(data, &checkpoint); err != nil || len(checkpoint.Artifacts) == 0 ||
		checkpoint.SelectionInputDigest != selectionInputDigest || checkpoint.IntentDigest != intentDigest ||
		checkpoint.ConfigDigest != configDigest {
		return orinTestSelectionCheckpoint{}, &orinSelectionError{Reason: "AttemptStateUnavailable"}
	}
	return checkpoint, nil
}

// orinTestSelectionIntent is a test-local equivalent of nvidia.SelectionIntent.
type orinTestSelectionIntent struct {
	Profile    string                    `json:"profile"`
	Components []orinTestComponentIntent `json:"components"`
	Overlays   []json.RawMessage         `json:"overlays,omitempty"`
}

// orinTestComponentIntent is a test-local equivalent of nvidia.ComponentIntent.
type orinTestComponentIntent struct {
	Name           string                     `json:"name"`
	Version        orinTestVersionConstraints `json:"version"`
	ArtifactDigest *string                    `json:"artifactDigest,omitempty"`
}

// orinTestVersionConstraints is a test-local equivalent of nvidia.VersionConstraints.
type orinTestVersionConstraints struct {
	Exact   *string `json:"exact,omitempty"`
	Minimum *string `json:"minimum,omitempty"`
	Maximum *string `json:"maximum,omitempty"`
	Latest  *bool   `json:"latest,omitempty"`
}

// orinTestPlatformEvidence is a test-local JSON-compatible struct for
// nvidia.PlatformEvidence.
type orinTestPlatformEvidence struct {
	DMI  string            `json:"dmi"`
	ESRT []json.RawMessage `json:"esrt,omitempty"`
}
