package nvidia

import "encoding/json"

const CheckpointFormat = "nvidia-orin-selection/v1"

type SelectionCheckpoint struct {
	Selection
	SelectionInputDigest string `json:"selectionInputDigest"`
	IntentDigest         string `json:"intentDigest"`
	ConfigDigest         string `json:"configDigest"`
}

func RestoreSelection(data []byte, selectionInputDigest, intentDigest, configDigest string) (SelectionCheckpoint, error) {
	var checkpoint SelectionCheckpoint
	if err := json.Unmarshal(data, &checkpoint); err != nil || len(checkpoint.Artifacts) == 0 ||
		checkpoint.SelectionInputDigest != selectionInputDigest || checkpoint.IntentDigest != intentDigest ||
		checkpoint.ConfigDigest != configDigest {
		return SelectionCheckpoint{}, &SelectionError{Reason: "AttemptStateUnavailable"}
	}
	return checkpoint, nil
}
