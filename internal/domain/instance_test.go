package domain

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParentConnectionJSONRoundTrip(t *testing.T) {
	now := time.Date(2026, time.December, 27, 12, 0, 0, 0, time.UTC)
	original := ParentConnection{
		State:                     ParentConnectionStateConnected,
		InstanceID:                "3f2a1f3e-6f1c-4a52-8f2d-0e4a2c1f9b10",
		DisplayName:               "child",
		ParentURL:                 "https://parent:7445",
		LastReportTime:            &now,
		Organizations:             []ParentConnectionOrganization{{ID: "org-1", DisplayName: "Default", Status: "Reported"}},
		CertificateExpirationTime: &now,
		LastError:                 &ParentConnectionError{Time: now, Reason: "ParentUnavailable", Message: "connection refused"},
		RefusedItemCount:          1,
		RefusedItems: []ParentConnectionRefusedItem{{
			Fingerprint:  "7f3a9c2e8b1d4f6a5c0e9b7d2a4f8c1e6b3d5a9f0c2e7b4d8a1f6c3e9b5d2a7f",
			Name:         "edge-1",
			Organization: "org-1",
			Reason:       "Invalid",
			NextTryTime:  &now,
		}},
	}

	data, err := json.Marshal(original)
	require.NoError(t, err)
	var decoded ParentConnection
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.Equal(t, original, decoded)
}
