package projection

import (
	"encoding/json"
	"testing"

	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestBuildDeviceProjectionUsesFlattenedRecords(t *testing.T) {
	orgID := uuid.New()
	device := &model.FederatedDevice{
		OrgID:          orgID,
		Fingerprint:    "fingerprint-1",
		Name:           "device-1",
		SourceInstance: "child-1",
		SourceOrg:      "child-org",
		IsLocal:        true,
		Labels:         model.MakeJSONMap(map[string]string{"site": "factory-a"}),
		Status:         model.MakeJSONField(json.RawMessage(`{"summary":{"status":"Online"}}`)),
		FleetRef:       model.MakeJSONField(json.RawMessage(`{"name":"fleet-a","templateVersion":"3","sourceInstance":"child-1"}`)),
		CatalogRefs: model.MakeJSONField(json.RawMessage(`[
			{"catalog":"default","item":"rhel-9","version":"9.4"},
			{"catalog":"default","item":"microshift","version":"4.18"}
		]`)),
		RepositoryRefs: model.MakeJSONField(json.RawMessage(`[
			{"name":"app-config","type":"git","displayUrl":"https://git.example.com/org/repo.git"}
		]`)),
	}

	projection, err := NewBuilder().BuildDeviceProjection(device)
	require.NoError(t, err)
	require.Equal(t, "fingerprint-1", projection.GetFingerprint())
	require.Equal(t, "device-1", projection.GetName())
	require.Equal(t, "child-1", projection.GetSourceInstance())
	require.Equal(t, "child-org", projection.GetSourceOrg())
	require.Equal(t, map[string]string{"site": "factory-a"}, projection.GetLabels())
	require.JSONEq(t, `{"summary":{"status":"Online"}}`, string(projection.GetStatusJson()))
	require.JSONEq(t, `{"name":"fleet-a","templateVersion":"3","sourceInstance":"child-1"}`, string(projection.GetFleetRefJson()))
	require.Len(t, projection.GetCatalogRefsJson(), 2)
	require.JSONEq(t, `{"catalog":"default","item":"rhel-9","version":"9.4"}`, string(projection.GetCatalogRefsJson()[0]))
	require.JSONEq(t, `{"catalog":"default","item":"microshift","version":"4.18"}`, string(projection.GetCatalogRefsJson()[1]))
	require.Len(t, projection.GetRepositoryRefsJson(), 1)
	require.JSONEq(t, `{"name":"app-config","type":"git","displayUrl":"https://git.example.com/org/repo.git"}`, string(projection.GetRepositoryRefsJson()[0]))
}

func TestBuildDeviceProjectionRejectsInvalidProjection(t *testing.T) {
	_, err := NewBuilder().BuildDeviceProjection(nil)
	require.Error(t, err)

	device := &model.FederatedDevice{
		OrgID:          uuid.New(),
		Fingerprint:    "fingerprint-1",
		Name:           "device-1",
		SourceInstance: "child-1",
		SourceOrg:      "child-org",
		CatalogRefs:    model.MakeJSONField(json.RawMessage(`{"not":"an array"}`)),
	}
	_, err = NewBuilder().BuildDeviceProjection(device)
	require.Error(t, err)
}
