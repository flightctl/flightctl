package reporter

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	instancev1 "github.com/flightctl/flightctl/api/grpc/instance/v1"
	"github.com/flightctl/flightctl/internal/domain"
	organizationservice "github.com/flightctl/flightctl/internal/service/organization"
	instancestore "github.com/flightctl/flightctl/internal/store/instance"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/proto"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
)

type ackRecord struct {
	orgID       uuid.UUID
	fingerprint string
	token       int64
	advanced    bool
}

type fakeReportStore struct {
	mu      sync.Mutex
	states  map[string]*model.DeviceReportState
	devices map[string]*model.FederatedDevice
	acks    []ackRecord
}

func newFakeReportStore() *fakeReportStore {
	return &fakeReportStore{
		states:  make(map[string]*model.DeviceReportState),
		devices: make(map[string]*model.FederatedDevice),
	}
}

func fakeReportKey(orgID uuid.UUID, fingerprint string) string {
	return orgID.String() + "\x00" + fingerprint
}

func (f *fakeReportStore) putState(state model.DeviceReportState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	copy := state
	f.states[fakeReportKey(state.OrgID, state.Fingerprint)] = &copy
}

func (f *fakeReportStore) putDevice(device *model.FederatedDevice) {
	f.mu.Lock()
	defer f.mu.Unlock()
	copy := *device
	f.devices[fakeReportKey(device.OrgID, device.Fingerprint)] = &copy
}

func (f *fakeReportStore) ListDirtyDeviceReportStates(_ context.Context, orgID uuid.UUID, after string, limit int) ([]model.DeviceReportState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if limit <= 0 {
		limit = reportPageSize
	}
	states := make([]model.DeviceReportState, 0)
	for _, state := range f.states {
		if state.OrgID != orgID || state.Fingerprint <= after {
			continue
		}
		if state.AckedToken != nil && *state.AckedToken == state.CurrentToken {
			continue
		}
		states = append(states, *state)
	}
	sort.Slice(states, func(i, j int) bool { return states[i].Fingerprint < states[j].Fingerprint })
	if len(states) > limit {
		states = states[:limit]
	}
	return states, nil
}

func (f *fakeReportStore) GetFederatedDevice(_ context.Context, orgID uuid.UUID, fingerprint string) (*model.FederatedDevice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	device, ok := f.devices[fakeReportKey(orgID, fingerprint)]
	if !ok {
		return nil, nil
	}
	copy := *device
	return &copy, nil
}

func (f *fakeReportStore) AcknowledgeDeviceReport(_ context.Context, orgID uuid.UUID, fingerprint string, token int64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	state, ok := f.states[fakeReportKey(orgID, fingerprint)]
	if !ok {
		return false, nil
	}
	advanced := false
	if state.CurrentToken == token && (state.AckedToken == nil || *state.AckedToken < token) {
		acked := token
		state.AckedToken = &acked
		advanced = true
	}
	f.acks = append(f.acks, ackRecord{orgID: orgID, fingerprint: fingerprint, token: token, advanced: advanced})
	return advanced, nil
}

func (f *fakeReportStore) state(orgID uuid.UUID, fingerprint string) model.DeviceReportState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *f.states[fakeReportKey(orgID, fingerprint)]
}

func newReportTestReporter(t *testing.T, reports instancestore.DeviceReportStore, clk clock.Clock) *Reporter {
	t.Helper()
	orgSvc := organizationservice.NewMockService(gomock.NewController(t))
	orgSvc.EXPECT().ListAllOrganizations(gomock.Any(), gomock.Any()).Return(&domain.OrganizationList{}, domain.StatusOK()).AnyTimes()
	r, err := New(Config{
		Enabled:        true,
		ParentURL:      "https://parent:7445",
		ReportInterval: time.Minute,
		DisplayName:    "child",
	}, Dependencies{
		Store:         &fakeStore{},
		ReportStore:   reports,
		Organizations: orgSvc,
		Clients:       &fakeClientFactory{client: &fakeClient{}},
		Clock:         clk,
		Rand:          rand.New(rand.NewPCG(1, 2)), //nolint:gosec // G404: deterministic test randomness
		Log:           logrus.New(),
	})
	require.NoError(t, err)
	return r
}

func grantOrganization(r *Reporter, orgID uuid.UUID) {
	r.setGrants(&instancev1.GrantSet{
		Revision: 1,
		Grants: []*instancev1.Grant{{
			ChildOrgId:  orgID.String(),
			ParentOrgId: uuid.NewString(),
			GrantId:     "grant-1",
		}},
	})
}

func testFederatedDevice(orgID uuid.UUID, fingerprint, name string) *model.FederatedDevice {
	return &model.FederatedDevice{
		OrgID:          orgID,
		Fingerprint:    fingerprint,
		Name:           name,
		SourceInstance: "child-1",
		SourceOrg:      orgID.String(),
		IsLocal:        true,
		Labels:         model.MakeJSONMap(map[string]string{"device": name}),
		Status:         model.MakeJSONField(json.RawMessage(`{"summary":{"status":"Online"}}`)),
		FleetRef:       model.MakeJSONField(json.RawMessage(`{"name":"fleet-a","templateVersion":"1","sourceInstance":"child-1"}`)),
		CatalogRefs:    model.MakeJSONField(json.RawMessage(`[{"catalog":"default","item":"rhel-9","version":"9.4"}]`)),
		RepositoryRefs: model.MakeJSONField(json.RawMessage(`[{"name":"app-config","type":"git","displayUrl":"https://git.example.com/org/repo.git"}]`)),
	}
}

func TestBuildDeviceReportIncludesDirtyDevicesAndTombstones(t *testing.T) {
	orgID := uuid.New()
	store := newFakeReportStore()
	store.putState(model.DeviceReportState{OrgID: orgID, Fingerprint: "fp-b", CurrentToken: 2})
	store.putState(model.DeviceReportState{OrgID: orgID, Fingerprint: "fp-a", CurrentToken: 1, Deleted: true})
	acked := int64(1)
	store.putState(model.DeviceReportState{OrgID: orgID, Fingerprint: "fp-clean", CurrentToken: 1, AckedToken: &acked})
	store.putDevice(testFederatedDevice(orgID, "fp-b", "device-b"))

	r := newReportTestReporter(t, store, clocktesting.NewFakeClock(time.Now()))
	grantOrganization(r, orgID)

	report, err := r.buildDeviceReport(context.Background(), r.deps.Clock.Now())
	require.NoError(t, err)
	require.NotNil(t, report)
	require.Equal(t, orgID.String(), report.organization)
	require.Len(t, report.items, 2)
	require.True(t, report.items[0].deleted)
	require.Equal(t, "fp-a", report.items[0].fingerprint)
	require.False(t, report.items[1].deleted)
	require.Equal(t, "fp-b", report.items[1].fingerprint)

	require.Len(t, report.proto.GetTombstones(), 1)
	require.Equal(t, "fp-a", report.proto.GetTombstones()[0].GetFingerprint())
	require.Len(t, report.proto.GetDevices(), 1)
	require.Equal(t, "device-b", report.proto.GetDevices()[0].GetName())
	require.Equal(t, "child-1", report.proto.GetDevices()[0].GetSourceInstance())
	require.Len(t, report.proto.GetDevices()[0].GetCatalogRefsJson(), 1)
	require.LessOrEqual(t, proto.Size(report.proto), maxReportBytes)
}

func TestBuildDeviceReportBatchesAtOneThousandDevices(t *testing.T) {
	orgID := uuid.New()
	store := newFakeReportStore()
	for i := 0; i < 2500; i++ {
		fingerprint := fmt.Sprintf("fp-%04d", i)
		store.putState(model.DeviceReportState{OrgID: orgID, Fingerprint: fingerprint, CurrentToken: 1})
		store.putDevice(testFederatedDevice(orgID, fingerprint, fingerprint))
	}

	r := newReportTestReporter(t, store, clocktesting.NewFakeClock(time.Now()))
	grantOrganization(r, orgID)

	expected := []int{1000, 1000, 500}
	for _, count := range expected {
		report, err := r.buildDeviceReport(context.Background(), r.deps.Clock.Now())
		require.NoError(t, err)
		require.NotNil(t, report)
		require.Len(t, report.items, count)
		require.LessOrEqual(t, len(report.proto.GetDevices()), maxReportDevices)
		require.LessOrEqual(t, proto.Size(report.proto), maxReportBytes)
		for _, item := range report.items {
			_, err := store.AcknowledgeDeviceReport(context.Background(), orgID, item.fingerprint, item.token)
			require.NoError(t, err)
		}
	}

	report, err := r.buildDeviceReport(context.Background(), r.deps.Clock.Now())
	require.NoError(t, err)
	require.Nil(t, report)
}

func TestBuildDeviceReportHonorsThreeMiBLimit(t *testing.T) {
	orgID := uuid.New()
	store := newFakeReportStore()
	largeStatus := `{"summary":{"status":"Online"},"padding":"` + strings.Repeat("x", 200*1024) + `"}`
	for i := 0; i < 40; i++ {
		fingerprint := fmt.Sprintf("fp-%02d", i)
		device := testFederatedDevice(orgID, fingerprint, fingerprint)
		device.Status = model.MakeJSONField(json.RawMessage(largeStatus))
		store.putState(model.DeviceReportState{OrgID: orgID, Fingerprint: fingerprint, CurrentToken: 1})
		store.putDevice(device)
	}

	r := newReportTestReporter(t, store, clocktesting.NewFakeClock(time.Now()))
	grantOrganization(r, orgID)

	report, err := r.buildDeviceReport(context.Background(), r.deps.Clock.Now())
	require.NoError(t, err)
	require.NotNil(t, report)
	require.NotEmpty(t, report.items)
	require.Less(t, len(report.items), 40)
	require.LessOrEqual(t, proto.Size(report.proto), maxReportBytes)
}

func TestBuildDeviceReportSkipsSingleOversizedProjection(t *testing.T) {
	orgID := uuid.New()
	store := newFakeReportStore()
	device := testFederatedDevice(orgID, "fp-huge", "huge")
	device.Status = model.MakeJSONField(json.RawMessage(`{"summary":{"status":"Online"},"padding":"` + strings.Repeat("x", maxReportBytes) + `"}`))
	store.putState(model.DeviceReportState{OrgID: orgID, Fingerprint: "fp-huge", CurrentToken: 1})
	store.putDevice(device)

	r := newReportTestReporter(t, store, clocktesting.NewFakeClock(time.Now()))
	grantOrganization(r, orgID)

	report, err := r.buildDeviceReport(context.Background(), r.deps.Clock.Now())
	require.NoError(t, err)
	require.Nil(t, report)
	require.Len(t, r.refusals, 1)
}

func TestAcknowledgementChangeDuringSendRemainsDirty(t *testing.T) {
	orgID := uuid.New()
	store := newFakeReportStore()
	store.putState(model.DeviceReportState{OrgID: orgID, Fingerprint: "fp-1", CurrentToken: 1})
	store.putDevice(testFederatedDevice(orgID, "fp-1", "device-1"))
	clk := clocktesting.NewFakeClock(time.Now())
	r := newReportTestReporter(t, store, clk)
	grantOrganization(r, orgID)

	report, err := r.buildDeviceReport(context.Background(), clk.Now())
	require.NoError(t, err)
	require.NotNil(t, report)
	require.Equal(t, int64(1), report.items[0].token)

	// The device changes after the report was read but before the ack.
	store.mu.Lock()
	store.states[fakeReportKey(orgID, "fp-1")].CurrentToken = 2
	store.mu.Unlock()

	ack := &instancev1.ReportAck{
		ReportId: report.id,
		Results: []*instancev1.DeviceResult{{
			Fingerprint: "fp-1",
			Status:      instancev1.ItemStatus_ITEM_STATUS_ACCEPTED,
		}},
	}
	require.NoError(t, r.applyReportAck(context.Background(), report, ack, clk.Now()))
	require.Nil(t, store.state(orgID, "fp-1").AckedToken)

	next, err := r.buildDeviceReport(context.Background(), clk.Now())
	require.NoError(t, err)
	require.NotNil(t, next)
	require.Equal(t, int64(2), next.items[0].token)
}

func TestLostAcknowledgementIsRebuiltAndReapplied(t *testing.T) {
	orgID := uuid.New()
	store := newFakeReportStore()
	store.putState(model.DeviceReportState{OrgID: orgID, Fingerprint: "fp-1", CurrentToken: 7})
	store.putDevice(testFederatedDevice(orgID, "fp-1", "device-1"))
	clk := clocktesting.NewFakeClock(time.Now())
	r := newReportTestReporter(t, store, clk)
	grantOrganization(r, orgID)

	first, err := r.buildDeviceReport(context.Background(), clk.Now())
	require.NoError(t, err)
	require.NotNil(t, first)

	// No acknowledgement arrives. A reconnect rebuilds from the same dirty
	// row and sends the same token.
	second, err := r.buildDeviceReport(context.Background(), clk.Now())
	require.NoError(t, err)
	require.NotNil(t, second)
	require.Equal(t, first.items[0].token, second.items[0].token)
	require.NotEqual(t, first.id, second.id)

	ack := &instancev1.ReportAck{
		ReportId: second.id,
		Results: []*instancev1.DeviceResult{{
			Fingerprint: "fp-1",
			Status:      instancev1.ItemStatus_ITEM_STATUS_ACCEPTED,
		}},
	}
	require.NoError(t, r.applyReportAck(context.Background(), second, ack, clk.Now()))
	require.NotNil(t, store.state(orgID, "fp-1").AckedToken)
	require.Equal(t, int64(7), *store.state(orgID, "fp-1").AckedToken)
}

func TestRefusedDeviceBacksOffAndChangeMakesItEligible(t *testing.T) {
	orgID := uuid.New()
	store := newFakeReportStore()
	store.putState(model.DeviceReportState{OrgID: orgID, Fingerprint: "fp-1", CurrentToken: 1})
	store.putState(model.DeviceReportState{OrgID: orgID, Fingerprint: "fp-2", CurrentToken: 1})
	store.putDevice(testFederatedDevice(orgID, "fp-1", "device-1"))
	store.putDevice(testFederatedDevice(orgID, "fp-2", "device-2"))
	clk := clocktesting.NewFakeClock(time.Now())
	r := newReportTestReporter(t, store, clk)
	grantOrganization(r, orgID)

	report, err := r.buildDeviceReport(context.Background(), clk.Now())
	require.NoError(t, err)
	require.NotNil(t, report)
	require.Len(t, report.items, 2)

	ack := &instancev1.ReportAck{
		ReportId: report.id,
		Results: []*instancev1.DeviceResult{
			{Fingerprint: "fp-1", Status: instancev1.ItemStatus_ITEM_STATUS_REFUSED, Reason: "TRANSIENT_REFUSAL"},
			{Fingerprint: "fp-2", Status: instancev1.ItemStatus_ITEM_STATUS_ACCEPTED},
		},
	}
	require.NoError(t, r.applyReportAck(context.Background(), report, ack, clk.Now()))
	require.NotNil(t, store.state(orgID, "fp-2").AckedToken)
	require.Nil(t, store.state(orgID, "fp-1").AckedToken)
	require.Len(t, r.refusals, 1)

	// The refused device waits one report interval; the accepted device is
	// no longer dirty.
	next, err := r.buildDeviceReport(context.Background(), clk.Now())
	require.NoError(t, err)
	require.Nil(t, next)
	clk.Step(time.Minute)
	next, err = r.buildDeviceReport(context.Background(), clk.Now())
	require.NoError(t, err)
	require.NotNil(t, next)
	require.Equal(t, "fp-1", next.items[0].fingerprint)

	// A later change bypasses the remaining backoff.
	require.NoError(t, r.applyReportAck(context.Background(), next, &instancev1.ReportAck{
		ReportId: next.id,
		Results:  []*instancev1.DeviceResult{{Fingerprint: "fp-1", Status: instancev1.ItemStatus_ITEM_STATUS_REFUSED, Reason: "TRANSIENT_REFUSAL"}},
	}, clk.Now()))
	store.mu.Lock()
	store.states[fakeReportKey(orgID, "fp-1")].CurrentToken = 2
	store.mu.Unlock()
	immediate, err := r.buildDeviceReport(context.Background(), clk.Now())
	require.NoError(t, err)
	require.NotNil(t, immediate)
	require.Equal(t, int64(2), immediate.items[0].token)
}
