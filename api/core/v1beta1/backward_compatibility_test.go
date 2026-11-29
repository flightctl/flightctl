package v1beta1

import (
	"encoding/json"
	"testing"
)

// legacyDeviceSystemInfo models the custom decoder generated before typed
// boolean capabilities were added. Unknown system-info properties are decoded
// as strings, which is why new boolean fields must not be added there.
type legacyDeviceSystemInfo struct {
	AgentVersion         string
	AdditionalProperties map[string]string
}

func (s *legacyDeviceSystemInfo) UnmarshalJSON(data []byte) error {
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for name, raw := range fields {
		if name == "agentVersion" {
			if err := json.Unmarshal(raw, &s.AgentVersion); err != nil {
				return err
			}
			continue
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return err
		}
		if s.AdditionalProperties == nil {
			s.AdditionalProperties = map[string]string{}
		}
		s.AdditionalProperties[name] = value
	}
	return nil
}

type legacyDeviceCapabilities struct{}

type legacyDeviceStatus struct {
	SystemInfo   legacyDeviceSystemInfo    `json:"systemInfo"`
	Capabilities *legacyDeviceCapabilities `json:"capabilities,omitempty"`
}

type legacyDevice struct {
	Status *legacyDeviceStatus `json:"status,omitempty"`
}

type legacyDeviceList struct {
	Items []legacyDevice `json:"items"`
}

func TestLegacyDeviceListClientDecodesOneTimeWindowsCapability(t *testing.T) {
	eligible := true
	payload, err := json.Marshal(DeviceList{
		Items: []Device{{
			Status: &DeviceStatus{
				SystemInfo: DeviceSystemInfo{
					AgentVersion:    "1.4.0",
					Architecture:    "amd64",
					BootID:          "boot-id",
					OperatingSystem: "linux",
				},
				Capabilities: &DeviceCapabilities{OneTimeWindowsEligible: &eligible},
			},
		}},
	})
	if err != nil {
		t.Fatalf("marshal device list: %v", err)
	}

	var decoded legacyDeviceList
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("legacy client failed to decode device list: %v", err)
	}
	if len(decoded.Items) != 1 || decoded.Items[0].Status == nil || decoded.Items[0].Status.Capabilities == nil {
		t.Fatalf("legacy client did not decode the typed capabilities object: %#v", decoded)
	}
}
