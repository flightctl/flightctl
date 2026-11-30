package nvidia_test

import (
	"encoding/json"
	"testing"

	"github.com/flightctl/flightctl/internal/firmwareupdater/nvidia"
	"github.com/stretchr/testify/require"
)

func TestRestoreSelection(t *testing.T) {
	checkpoint := nvidia.SelectionCheckpoint{
		Selection:            nvidia.Selection{Artifacts: []nvidia.SelectedArtifact{{Kind: "component", Name: "system", Version: "36.4.10"}}},
		SelectionInputDigest: "input", IntentDigest: "intent", ConfigDigest: "config",
	}
	data, err := json.Marshal(checkpoint)
	require.NoError(t, err)
	got, err := nvidia.RestoreSelection(data, "input", "intent", "config")
	require.NoError(t, err)
	require.Equal(t, checkpoint, got)
	_, err = nvidia.RestoreSelection(data, "new-input", "intent", "config")
	require.ErrorContains(t, err, "AttemptStateUnavailable")
}
