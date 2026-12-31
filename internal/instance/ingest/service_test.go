package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	instancev1 "github.com/flightctl/flightctl/api/grpc/instance/v1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

type fakeInventory struct {
	mu      sync.Mutex
	devices map[string]*model.FederatedDevice
}

func newFakeInventory() *fakeInventory {
	return &fakeInventory{devices: make(map[string]*model.FederatedDevice)}
}

func inventoryKey(orgID uuid.UUID, fingerprint string) string {
	return orgID.String() + "\x00" + fingerprint
}

func (f *fakeInventory) Upsert(_ context.Context, device *model.FederatedDevice) error {
	if err := device.Validate(); err != nil {
		return err
	}
	copied := *device
	f.mu.Lock()
	defer f.mu.Unlock()
	f.devices[inventoryKey(device.OrgID, device.Fingerprint)] = &copied
	return nil
}

func (f *fakeInventory) Find(_ context.Context, orgID uuid.UUID, fingerprint string) (*model.FederatedDevice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	device, ok := f.devices[inventoryKey(orgID, fingerprint)]
	if !ok {
		return nil, nil
	}
	copied := *device
	return &copied, nil
}

func (f *fakeInventory) Delete(_ context.Context, orgID uuid.UUID, fingerprint string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := inventoryKey(orgID, fingerprint)
	if _, ok := f.devices[key]; !ok {
		return false, nil
	}
	delete(f.devices, key)
	return true, nil
}

func (f *fakeInventory) ListOrganizationsBySourceInstance(_ context.Context, instance string) ([]uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	seen := make(map[uuid.UUID]struct{})
	var orgIDs []uuid.UUID
	for _, device := range f.devices {
		if device.SourceInstance != instance {
			continue
		}
		if _, ok := seen[device.OrgID]; ok {
			continue
		}
		seen[device.OrgID] = struct{}{}
		orgIDs = append(orgIDs, device.OrgID)
	}
	return orgIDs, nil
}

func (f *fakeInventory) DeleteByInstanceBatch(_ context.Context, orgID uuid.UUID, instance string, limit int) (int64, error) {
	return f.deleteBatch(orgID, instance, "", limit), nil
}

func (f *fakeInventory) DeleteBySourceBatch(_ context.Context, orgID uuid.UUID, instance, sourceOrg string, limit int) (int64, error) {
	if sourceOrg == "" {
		return 0, errors.New("source organization is required")
	}
	return f.deleteBatch(orgID, instance, sourceOrg, limit), nil
}

func (f *fakeInventory) deleteBatch(orgID uuid.UUID, instance, sourceOrg string, limit int) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if limit <= 0 {
		limit = DefaultRemovalBatchSize
	}
	var deleted int64
	for key, device := range f.devices {
		if deleted >= int64(limit) {
			break
		}
		if device.OrgID != orgID || device.SourceInstance != instance {
			continue
		}
		if sourceOrg != "" && device.SourceOrg != sourceOrg {
			continue
		}
		delete(f.devices, key)
		deleted++
	}
	return deleted
}

func (f *fakeInventory) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.devices)
}

type eventRecorder struct {
	mu     sync.Mutex
	events []recordedEvent
}

type recordedEvent struct {
	orgID uuid.UUID
	event *domain.Event
}

func (r *eventRecorder) CreateEvent(_ context.Context, orgID uuid.UUID, event *domain.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, recordedEvent{orgID: orgID, event: event})
}

func (r *eventRecorder) CreateEventWithRetry(ctx context.Context, orgID uuid.UUID, event *domain.Event) error {
	r.CreateEvent(ctx, orgID, event)
	return nil
}

func (r *eventRecorder) PersistEvent(ctx context.Context, orgID uuid.UUID, event *domain.Event) error {
	r.CreateEvent(ctx, orgID, event)
	return nil
}

func (r *eventRecorder) PublishEvent(context.Context, uuid.UUID, *domain.Event) error { return nil }

func (r *eventRecorder) HandleGenericResourceDeletedEvents(context.Context, domain.ResourceKind, uuid.UUID, string, interface{}, interface{}, bool, error) {
}

func (r *eventRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events)
}

func testChild(orgID, parentOrgID uuid.UUID) Child {
	return Child{
		InstanceID: "child-1",
		Approved:   true,
		Grants: []Grant{{
			ChildOrganization:  orgID.String(),
			ParentOrganization: parentOrgID.String(),
			GrantID:            "grant-1",
		}},
		Descendants: []Descendant{{
			InstanceID:    "grandchild-1",
			Organizations: []string{"grandchild-org"},
		}},
	}
}

func validProjection(orgID uuid.UUID) *instancev1.DeviceProjection {
	return &instancev1.DeviceProjection{
		Fingerprint:    "fingerprint-1",
		Name:           "device-1",
		Token:          7,
		SourceInstance: "child-1",
		SourceOrg:      orgID.String(),
		Labels:         map[string]string{"site": "factory-a"},
		StatusJson:     []byte(`{"summary":{"status":"Online"}}`),
		FleetRefJson:   []byte(`{"name":"fleet-1","templateVersion":"1","sourceInstance":"child-1"}`),
		CatalogRefsJson: [][]byte{
			[]byte(`{"catalog":"default","item":"rhel-9-bootc","displayName":"RHEL 9"}`),
		},
		RepositoryRefsJson: [][]byte{
			[]byte(`{"name":"app-config","type":"git","displayUrl":"https://git.example.com/org/repo.git"}`),
		},
	}
}

func newTestIngestor(t *testing.T, inventory InventoryStore, recorder *eventRecorder) *Ingestor {
	t.Helper()
	opts := []Option{WithClock(func() time.Time { return time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC) })}
	var eventService events.Service
	if recorder != nil {
		eventService = recorder
	} else {
		eventService = events.NewMockService(gomock.NewController(t))
	}
	ingestor, err := NewIngestor(inventory, eventService, logrus.New(), opts...)
	require.NoError(t, err)
	return ingestor
}

func TestIngestReportAcceptsValidProjection(t *testing.T) {
	orgID := uuid.New()
	parentOrgID := uuid.New()
	inventory := newFakeInventory()
	ingestor := newTestIngestor(t, inventory, nil)
	child := testChild(orgID, parentOrgID)

	ack, err := ingestor.IngestReport(context.Background(), child, &instancev1.DeviceReport{
		ReportId:     "report-1",
		Organization: orgID.String(),
		Devices:      []*instancev1.DeviceProjection{validProjection(orgID)},
	})
	require.NoError(t, err)
	require.Equal(t, "report-1", ack.GetReportId())
	require.Len(t, ack.GetResults(), 1)
	require.Equal(t, instancev1.ItemStatus_ITEM_STATUS_ACCEPTED, ack.GetResults()[0].GetStatus())
	require.Equal(t, int64(7), ack.GetResults()[0].GetToken())
	require.Equal(t, "device-1", ack.GetResults()[0].GetName())

	stored, err := inventory.Find(context.Background(), parentOrgID, "fingerprint-1")
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, parentOrgID, stored.OrgID)
	require.Equal(t, "child-1", stored.SourceInstance)
	require.Equal(t, orgID.String(), stored.SourceOrg)
	require.False(t, stored.IsLocal)
	require.Equal(t, "factory-a", stored.Labels["site"])
	require.Equal(t, time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC), stored.LastReceivedAt)
}

func TestIngestReportValidation(t *testing.T) {
	orgID := uuid.New()
	parentOrgID := uuid.New()

	tests := []struct {
		name       string
		mutate     func(*Child, *instancev1.DeviceReport)
		wantErr    error
		wantReason string
	}{
		{
			name: "When the authenticated identity is missing it should refuse the report",
			mutate: func(child *Child, _ *instancev1.DeviceReport) {
				child.InstanceID = ""
			},
			wantErr: ErrChildIdentityRequired,
		},
		{
			name: "When the child is not approved it should refuse the report",
			mutate: func(child *Child, _ *instancev1.DeviceReport) {
				child.Approved = false
			},
			wantErr: ErrChildNotApproved,
		},
		{
			name: "When the organization is not granted it should refuse the item",
			mutate: func(_ *Child, report *instancev1.DeviceReport) {
				report.Organization = uuid.NewString()
			},
			wantReason: ReasonNotGranted,
		},
		{
			name: "When the fingerprint is malformed it should refuse the item",
			mutate: func(_ *Child, report *instancev1.DeviceReport) {
				report.Devices[0].Fingerprint = "Invalid_Fingerprint"
			},
			wantReason: ReasonInvalidFingerprint,
		},
		{
			name: "When a direct device has no source instance it should refuse the item",
			mutate: func(_ *Child, report *instancev1.DeviceReport) {
				report.Devices[0].SourceInstance = ""
			},
			wantReason: ReasonSourceInstanceRequired,
		},
		{
			name: "When a direct device has no source organization it should refuse the item",
			mutate: func(_ *Child, report *instancev1.DeviceReport) {
				report.Devices[0].SourceOrg = ""
			},
			wantReason: ReasonSourceOrgRequired,
		},
		{
			name: "When a direct device names another source instance it should refuse the item",
			mutate: func(_ *Child, report *instancev1.DeviceReport) {
				report.Devices[0].SourceInstance = "other-child"
			},
			wantReason: ReasonSourceInstanceNotAuthorized,
		},
		{
			name: "When a direct device names another source organization it should refuse the item",
			mutate: func(_ *Child, report *instancev1.DeviceReport) {
				report.Devices[0].SourceOrg = uuid.NewString()
			},
			wantReason: ReasonSourceOrgMismatch,
		},
		{
			name: "When a forwarded device names an unknown instance it should refuse the item",
			mutate: func(_ *Child, report *instancev1.DeviceReport) {
				report.Devices[0].SourceInstance = "unknown-grandchild"
				report.Devices[0].SourceOrg = "grandchild-org"
			},
			wantReason: ReasonSourceInstanceNotAuthorized,
		},
		{
			name: "When a forwarded device names an unreported organization it should refuse the item",
			mutate: func(_ *Child, report *instancev1.DeviceReport) {
				report.Devices[0].SourceInstance = "grandchild-1"
				report.Devices[0].SourceOrg = "other-org"
			},
			wantReason: ReasonSourceOrgNotAuthorized,
		},
		{
			name: "When status is malformed it should refuse the item",
			mutate: func(_ *Child, report *instancev1.DeviceReport) {
				report.Devices[0].StatusJson = []byte(`{"summary":`)
			},
			wantReason: ReasonInvalidProjection,
		},
		{
			name: "When status contains a forbidden field it should refuse the item",
			mutate: func(_ *Child, report *instancev1.DeviceReport) {
				report.Devices[0].StatusJson = []byte(`{"summary":{"status":"Online"},"password":"secret"}`)
			},
			wantReason: ReasonForbiddenField,
		},
		{
			name: "When a catalog reference contains a forbidden field it should refuse the item",
			mutate: func(_ *Child, report *instancev1.DeviceReport) {
				report.Devices[0].CatalogRefsJson = [][]byte{[]byte(`{"catalog":"default","item":"rhel","token":"secret"}`)}
			},
			wantReason: ReasonForbiddenField,
		},
		{
			name: "When a repository URL contains credentials it should refuse the item",
			mutate: func(_ *Child, report *instancev1.DeviceReport) {
				report.Devices[0].RepositoryRefsJson = [][]byte{[]byte(`{"name":"app","type":"git","displayUrl":"https://user:pass@git.example.com/repo.git"}`)}
			},
			wantReason: ReasonForbiddenField,
		},
		{
			name: "When labels are invalid it should refuse the item",
			mutate: func(_ *Child, report *instancev1.DeviceReport) {
				report.Devices[0].Labels = map[string]string{"bad key": "value"}
			},
			wantReason: ReasonInvalidLabels,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inventory := newFakeInventory()
			recorder := &eventRecorder{}
			ingestor := newTestIngestor(t, inventory, recorder)
			child := testChild(orgID, parentOrgID)
			report := &instancev1.DeviceReport{
				ReportId:     "report-1",
				Organization: orgID.String(),
				Devices:      []*instancev1.DeviceProjection{validProjection(orgID)},
			}
			tt.mutate(&child, report)

			ack, err := ingestor.IngestReport(context.Background(), child, report)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				require.Nil(t, ack)
				require.Zero(t, inventory.count())
				return
			}
			require.NoError(t, err)
			require.Len(t, ack.GetResults(), 1)
			require.Equal(t, instancev1.ItemStatus_ITEM_STATUS_REFUSED, ack.GetResults()[0].GetStatus())
			require.Equal(t, tt.wantReason, ack.GetResults()[0].GetReason())
			require.Equal(t, report.Devices[0].GetToken(), ack.GetResults()[0].GetToken())
			require.Equal(t, report.Devices[0].GetName(), ack.GetResults()[0].GetName())
			require.Zero(t, inventory.count())
			require.Equal(t, 1, recorder.count())
			require.Equal(t, domain.EventReasonInstanceDeviceRefused, recorder.events[0].event.Reason)
		})
	}
}

func TestIngestReportRejectsOversizedReports(t *testing.T) {
	orgID := uuid.New()
	parentOrgID := uuid.New()
	inventory := newFakeInventory()
	ingestor := newTestIngestor(t, inventory, nil)
	child := testChild(orgID, parentOrgID)

	tooMany := make([]*instancev1.DeviceProjection, 0, MaxReportDevices+1)
	for index := 0; index <= MaxReportDevices; index++ {
		projection := validProjection(orgID)
		projection.Fingerprint = "fingerprint-" + string(rune('a'+index%26)) + string(rune('a'+index/26))
		tooMany = append(tooMany, projection)
	}
	_, err := ingestor.IngestReport(context.Background(), child, &instancev1.DeviceReport{
		Organization: orgID.String(),
		Devices:      tooMany,
	})
	require.ErrorIs(t, err, ErrTooManyDevices)

	large := validProjection(orgID)
	large.StatusJson = []byte(`{"blob":"` + strings.Repeat("x", MaxReportBytes) + `"}`)
	_, err = ingestor.IngestReport(context.Background(), child, &instancev1.DeviceReport{
		Organization: orgID.String(),
		Devices:      []*instancev1.DeviceProjection{large},
	})
	require.ErrorIs(t, err, ErrReportTooLarge)
	require.Zero(t, inventory.count())
}

func TestIngestReportMixedBatchCommitsValidItems(t *testing.T) {
	orgID := uuid.New()
	parentOrgID := uuid.New()
	inventory := newFakeInventory()
	recorder := &eventRecorder{}
	ingestor := newTestIngestor(t, inventory, recorder)
	child := testChild(orgID, parentOrgID)

	valid := validProjection(orgID)
	valid.Token = 11
	valid.Name = "device-valid"
	invalid := validProjection(orgID)
	invalid.Fingerprint = "fingerprint-2"
	invalid.Token = 12
	invalid.Name = "device-invalid"
	invalid.StatusJson = []byte(`{"password":"secret"}`)

	ack, err := ingestor.IngestReport(context.Background(), child, &instancev1.DeviceReport{
		ReportId:     "report-mixed",
		Organization: orgID.String(),
		Devices:      []*instancev1.DeviceProjection{valid, invalid},
	})
	require.NoError(t, err)
	require.Len(t, ack.GetResults(), 2)
	require.Equal(t, instancev1.ItemStatus_ITEM_STATUS_ACCEPTED, ack.GetResults()[0].GetStatus())
	require.Equal(t, int64(11), ack.GetResults()[0].GetToken())
	require.Equal(t, "device-valid", ack.GetResults()[0].GetName())
	require.Equal(t, instancev1.ItemStatus_ITEM_STATUS_REFUSED, ack.GetResults()[1].GetStatus())
	require.Equal(t, ReasonForbiddenField, ack.GetResults()[1].GetReason())
	require.Equal(t, int64(12), ack.GetResults()[1].GetToken())
	require.Equal(t, "device-invalid", ack.GetResults()[1].GetName())

	stored, err := inventory.Find(context.Background(), parentOrgID, "fingerprint-1")
	require.NoError(t, err)
	require.NotNil(t, stored)
	missing, err := inventory.Find(context.Background(), parentOrgID, "fingerprint-2")
	require.NoError(t, err)
	require.Nil(t, missing)
	require.Equal(t, 1, recorder.count())
}

func TestIngestReportMixedBatchEchoesTokenAndName(t *testing.T) {
	orgID := uuid.New()
	parentOrgID := uuid.New()
	inventory := newFakeInventory()
	recorder := &eventRecorder{}
	ingestor := newTestIngestor(t, inventory, recorder)
	child := testChild(orgID, parentOrgID)
	ctx := context.Background()

	seed := func(fingerprint, sourceInstance, sourceOrg string, isLocal bool) {
		require.NoError(t, inventory.Upsert(ctx, &model.FederatedDevice{
			OrgID:          parentOrgID,
			Fingerprint:    fingerprint,
			Name:           fingerprint,
			SourceInstance: sourceInstance,
			SourceOrg:      sourceOrg,
			IsLocal:        isLocal,
			Labels:         model.MakeJSONMap(map[string]string{}),
			LastReceivedAt: time.Now(),
		}))
	}
	seed("fingerprint-tombstoned", "child-1", orgID.String(), false)
	seed("fingerprint-local", "parent-1", orgID.String(), true)

	accepted := validProjection(orgID)
	accepted.Fingerprint = "fingerprint-accepted"
	accepted.Name = "device-accepted"
	accepted.Token = 31
	refused := validProjection(orgID)
	refused.Fingerprint = "fingerprint-refused"
	refused.Name = "device-refused"
	refused.Token = 32
	refused.StatusJson = []byte(`{"password":"secret"}`)

	ack, err := ingestor.IngestReport(ctx, child, &instancev1.DeviceReport{
		ReportId:     "report-mixed-identities",
		Organization: orgID.String(),
		Devices:      []*instancev1.DeviceProjection{accepted, refused},
		Tombstones: []*instancev1.DeviceTombstone{
			{Fingerprint: "fingerprint-tombstoned", Token: 33},
			{Fingerprint: "fingerprint-local", Token: 34},
		},
	})
	require.NoError(t, err)
	require.Len(t, ack.GetResults(), 4)

	require.Equal(t, instancev1.ItemStatus_ITEM_STATUS_ACCEPTED, ack.GetResults()[0].GetStatus())
	require.Equal(t, int64(31), ack.GetResults()[0].GetToken())
	require.Equal(t, "device-accepted", ack.GetResults()[0].GetName())

	require.Equal(t, instancev1.ItemStatus_ITEM_STATUS_REFUSED, ack.GetResults()[1].GetStatus())
	require.Equal(t, ReasonForbiddenField, ack.GetResults()[1].GetReason())
	require.Equal(t, int64(32), ack.GetResults()[1].GetToken())
	require.Equal(t, "device-refused", ack.GetResults()[1].GetName())

	require.Equal(t, instancev1.ItemStatus_ITEM_STATUS_ACCEPTED, ack.GetResults()[2].GetStatus())
	require.True(t, ack.GetResults()[2].GetDeleted())
	require.Equal(t, int64(33), ack.GetResults()[2].GetToken())
	require.Equal(t, "fingerprint-tombstoned", ack.GetResults()[2].GetName())

	require.Equal(t, instancev1.ItemStatus_ITEM_STATUS_REFUSED, ack.GetResults()[3].GetStatus())
	require.Equal(t, ReasonTombstoneNotAuthorized, ack.GetResults()[3].GetReason())
	require.Equal(t, int64(34), ack.GetResults()[3].GetToken())
	require.Equal(t, "fingerprint-local", ack.GetResults()[3].GetName())
}

func TestIngestReportIsIdempotent(t *testing.T) {
	orgID := uuid.New()
	parentOrgID := uuid.New()
	inventory := newFakeInventory()
	ingestor := newTestIngestor(t, inventory, nil)
	child := testChild(orgID, parentOrgID)
	report := &instancev1.DeviceReport{
		ReportId:     "report-1",
		Organization: orgID.String(),
		Devices:      []*instancev1.DeviceProjection{validProjection(orgID)},
	}

	for attempt := 0; attempt < 2; attempt++ {
		ack, err := ingestor.IngestReport(context.Background(), child, report)
		require.NoError(t, err)
		require.Equal(t, instancev1.ItemStatus_ITEM_STATUS_ACCEPTED, ack.GetResults()[0].GetStatus())
	}
	require.Equal(t, 1, inventory.count())

	updated := validProjection(orgID)
	updated.Labels = map[string]string{"revision": "2"}
	ack, err := ingestor.IngestReport(context.Background(), child, &instancev1.DeviceReport{
		ReportId:     "report-2",
		Organization: orgID.String(),
		Devices:      []*instancev1.DeviceProjection{updated},
	})
	require.NoError(t, err)
	require.Equal(t, instancev1.ItemStatus_ITEM_STATUS_ACCEPTED, ack.GetResults()[0].GetStatus())
	require.Equal(t, 1, inventory.count())
	stored, err := inventory.Find(context.Background(), parentOrgID, "fingerprint-1")
	require.NoError(t, err)
	require.Equal(t, "2", stored.Labels["revision"])
}

func TestIngestReportForwardedDevices(t *testing.T) {
	orgID := uuid.New()
	parentOrgID := uuid.New()
	inventory := newFakeInventory()
	ingestor := newTestIngestor(t, inventory, nil)
	child := testChild(orgID, parentOrgID)

	forwarded := validProjection(orgID)
	forwarded.Fingerprint = "fingerprint-forwarded"
	forwarded.SourceInstance = "grandchild-1"
	forwarded.SourceOrg = "grandchild-org"

	ack, err := ingestor.IngestReport(context.Background(), child, &instancev1.DeviceReport{
		Organization: orgID.String(),
		Devices:      []*instancev1.DeviceProjection{forwarded},
	})
	require.NoError(t, err)
	require.Equal(t, instancev1.ItemStatus_ITEM_STATUS_ACCEPTED, ack.GetResults()[0].GetStatus())
	stored, err := inventory.Find(context.Background(), parentOrgID, "fingerprint-forwarded")
	require.NoError(t, err)
	require.Equal(t, "grandchild-1", stored.SourceInstance)
	require.Equal(t, "grandchild-org", stored.SourceOrg)
}

func TestIngestReportTombstones(t *testing.T) {
	orgID := uuid.New()
	parentOrgID := uuid.New()
	inventory := newFakeInventory()
	recorder := &eventRecorder{}
	ingestor := newTestIngestor(t, inventory, recorder)
	child := testChild(orgID, parentOrgID)
	ctx := context.Background()

	seed := func(fingerprint, sourceInstance, sourceOrg string, isLocal bool) {
		require.NoError(t, inventory.Upsert(ctx, &model.FederatedDevice{
			OrgID:          parentOrgID,
			Fingerprint:    fingerprint,
			Name:           fingerprint,
			SourceInstance: sourceInstance,
			SourceOrg:      sourceOrg,
			IsLocal:        isLocal,
			Labels:         model.MakeJSONMap(map[string]string{}),
			LastReceivedAt: time.Now(),
		}))
	}
	seed("fingerprint-1", "child-1", orgID.String(), false)
	seed("fingerprint-2", "child-1", orgID.String(), false)
	seed("fingerprint-local", "parent-1", orgID.String(), true)
	seed("fingerprint-other", "other-child", orgID.String(), false)

	ack, err := ingestor.IngestReport(ctx, child, &instancev1.DeviceReport{
		Organization: orgID.String(),
		Tombstones: []*instancev1.DeviceTombstone{
			{Fingerprint: "fingerprint-1", Token: 21},
			{Fingerprint: "fingerprint-missing", Token: 22},
			{Fingerprint: "fingerprint-local", Token: 23},
			{Fingerprint: "fingerprint-other", Token: 24},
		},
	})
	require.NoError(t, err)
	require.Len(t, ack.GetResults(), 4)
	require.Equal(t, instancev1.ItemStatus_ITEM_STATUS_ACCEPTED, ack.GetResults()[0].GetStatus())
	require.True(t, ack.GetResults()[0].GetDeleted())
	require.Equal(t, int64(21), ack.GetResults()[0].GetToken())
	require.Equal(t, "fingerprint-1", ack.GetResults()[0].GetName())
	require.Equal(t, instancev1.ItemStatus_ITEM_STATUS_ACCEPTED, ack.GetResults()[1].GetStatus(), "an unknown tombstone is idempotent")
	require.Equal(t, int64(22), ack.GetResults()[1].GetToken())
	require.Equal(t, "fingerprint-missing", ack.GetResults()[1].GetName())
	require.Equal(t, instancev1.ItemStatus_ITEM_STATUS_REFUSED, ack.GetResults()[2].GetStatus(), "a local row must not be deleted")
	require.Equal(t, ReasonTombstoneNotAuthorized, ack.GetResults()[2].GetReason())
	require.Equal(t, int64(23), ack.GetResults()[2].GetToken())
	require.Equal(t, "fingerprint-local", ack.GetResults()[2].GetName())
	require.Equal(t, instancev1.ItemStatus_ITEM_STATUS_REFUSED, ack.GetResults()[3].GetStatus(), "another child's row must not be deleted")
	require.Equal(t, int64(24), ack.GetResults()[3].GetToken())
	require.Equal(t, "fingerprint-other", ack.GetResults()[3].GetName())

	remaining, err := inventory.Find(ctx, parentOrgID, "fingerprint-1")
	require.NoError(t, err)
	require.Nil(t, remaining)
	remaining, err = inventory.Find(ctx, parentOrgID, "fingerprint-2")
	require.NoError(t, err)
	require.NotNil(t, remaining)
	remaining, err = inventory.Find(ctx, parentOrgID, "fingerprint-local")
	require.NoError(t, err)
	require.NotNil(t, remaining)
	remaining, err = inventory.Find(ctx, parentOrgID, "fingerprint-other")
	require.NoError(t, err)
	require.NotNil(t, remaining)
	require.Equal(t, 2, recorder.count())
}

func TestIngestReportHeartbeat(t *testing.T) {
	inventory := newFakeInventory()
	ingestor := newTestIngestor(t, inventory, nil)
	child := testChild(uuid.New(), uuid.New())

	ack, err := ingestor.IngestReport(context.Background(), child, &instancev1.DeviceReport{ReportId: "heartbeat"})
	require.NoError(t, err)
	require.Empty(t, ack.GetResults())
	require.Zero(t, inventory.count())
}

func TestRemoveChildAndGrant(t *testing.T) {
	orgID := uuid.New()
	otherOrgID := uuid.New()
	parentOrgID := uuid.New()
	otherParentOrgID := uuid.New()
	inventory := newFakeInventory()
	ingestor := newTestIngestor(t, inventory, nil)
	ctx := context.Background()

	seed := func(orgID, sourceOrg uuid.UUID, fingerprint, sourceInstance string, isLocal bool) {
		require.NoError(t, inventory.Upsert(ctx, &model.FederatedDevice{
			OrgID:          orgID,
			Fingerprint:    fingerprint,
			Name:           fingerprint,
			SourceInstance: sourceInstance,
			SourceOrg:      sourceOrg.String(),
			IsLocal:        isLocal,
			Labels:         model.MakeJSONMap(map[string]string{}),
			LastReceivedAt: time.Now(),
		}))
	}
	seed(parentOrgID, orgID, "fingerprint-1", "child-1", false)
	seed(otherParentOrgID, otherOrgID, "fingerprint-2", "child-1", false)
	seed(parentOrgID, orgID, "fingerprint-local", "parent-1", true)
	seed(parentOrgID, orgID, "fingerprint-other", "child-2", false)

	require.NoError(t, ingestor.RemoveGrant(ctx, parentOrgID, "child-1", otherOrgID.String()))
	require.NoError(t, ingestor.ProcessRemovals(ctx))
	require.Equal(t, 4, inventory.count(), "a grant for another child organization must not remove rows")

	require.NoError(t, ingestor.RemoveGrant(ctx, parentOrgID, "child-1", orgID.String()))
	require.NoError(t, ingestor.ProcessRemovals(ctx))
	require.Equal(t, 3, inventory.count())
	_, err := inventory.Find(ctx, parentOrgID, "fingerprint-1")
	require.NoError(t, err)

	require.NoError(t, ingestor.RemoveChild(ctx, "child-1"))
	require.NoError(t, ingestor.ProcessRemovals(ctx))
	require.Equal(t, 2, inventory.count())
	remaining, err := inventory.Find(ctx, parentOrgID, "fingerprint-local")
	require.NoError(t, err)
	require.NotNil(t, remaining)
	remaining, err = inventory.Find(ctx, parentOrgID, "fingerprint-other")
	require.NoError(t, err)
	require.NotNil(t, remaining)
}

func TestRunRemovalsProcessesQueuedRequests(t *testing.T) {
	orgID := uuid.New()
	parentOrgID := uuid.New()
	inventory := newFakeInventory()
	ingestor := newTestIngestor(t, inventory, nil)
	ctx := context.Background()

	for _, fingerprint := range []string{"fingerprint-1", "fingerprint-2"} {
		require.NoError(t, inventory.Upsert(ctx, &model.FederatedDevice{
			OrgID:          parentOrgID,
			Fingerprint:    fingerprint,
			Name:           fingerprint,
			SourceInstance: "child-1",
			SourceOrg:      orgID.String(),
			Labels:         model.MakeJSONMap(map[string]string{}),
			LastReceivedAt: time.Now(),
		}))
	}
	require.NoError(t, inventory.Upsert(ctx, &model.FederatedDevice{
		OrgID:          parentOrgID,
		Fingerprint:    "fingerprint-local",
		Name:           "fingerprint-local",
		SourceInstance: "parent-1",
		SourceOrg:      orgID.String(),
		IsLocal:        true,
		Labels:         model.MakeJSONMap(map[string]string{}),
		LastReceivedAt: time.Now(),
	}))

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- ingestor.RunRemovals(runCtx)
	}()

	require.NoError(t, ingestor.RemoveChild(ctx, "child-1"))
	require.Eventually(t, func() bool {
		return inventory.count() == 1
	}, 5*time.Second, 5*time.Millisecond)
	remaining, err := inventory.Find(ctx, parentOrgID, "fingerprint-local")
	require.NoError(t, err)
	require.NotNil(t, remaining)

	cancel()
	require.NoError(t, <-done)
}

func TestIngestReportRejectsParentAsSource(t *testing.T) {
	orgID := uuid.New()
	parentOrgID := uuid.New()
	inventory := newFakeInventory()
	ingestor, err := NewIngestor(inventory, nil, logrus.New(), WithLocalInstanceID("parent-1"))
	require.NoError(t, err)
	child := testChild(orgID, parentOrgID)
	projection := validProjection(orgID)
	projection.SourceInstance = "parent-1"

	ack, err := ingestor.IngestReport(context.Background(), child, &instancev1.DeviceReport{
		Organization: orgID.String(),
		Devices:      []*instancev1.DeviceProjection{projection},
	})
	require.NoError(t, err)
	require.Equal(t, instancev1.ItemStatus_ITEM_STATUS_REFUSED, ack.GetResults()[0].GetStatus())
	require.Equal(t, ReasonSourceInstanceNotAuthorized, ack.GetResults()[0].GetReason())
}

func TestIngestReportEmptyOrganizationRefusesItems(t *testing.T) {
	orgID := uuid.New()
	parentOrgID := uuid.New()
	inventory := newFakeInventory()
	recorder := &eventRecorder{}
	ingestor := newTestIngestor(t, inventory, recorder)
	child := testChild(orgID, parentOrgID)
	projection := validProjection(orgID)

	ack, err := ingestor.IngestReport(context.Background(), child, &instancev1.DeviceReport{
		Devices: []*instancev1.DeviceProjection{projection},
	})
	require.NoError(t, err)
	require.Len(t, ack.GetResults(), 1)
	require.Equal(t, ReasonNotGranted, ack.GetResults()[0].GetReason())
	require.Zero(t, inventory.count())
	require.Equal(t, 1, recorder.count())
}

func TestIngestReportInvalidGrantConfiguration(t *testing.T) {
	orgID := uuid.New()
	inventory := newFakeInventory()
	ingestor := newTestIngestor(t, inventory, nil)
	child := testChild(orgID, uuid.New())
	child.Grants[0].ParentOrganization = "not-a-uuid"

	_, err := ingestor.IngestReport(context.Background(), child, &instancev1.DeviceReport{
		Organization: orgID.String(),
		Devices:      []*instancev1.DeviceProjection{validProjection(orgID)},
	})
	require.ErrorContains(t, err, "invalid parent organization")
	require.Zero(t, inventory.count())
}

func TestChildFromHello(t *testing.T) {
	grants := []*instancev1.Grant{
		nil,
		{ChildOrgId: "child-org", ParentOrgId: "parent-org", GrantId: "grant-1"},
	}
	hello := &instancev1.Hello{
		InstanceId: "spoofed-child",
		InstancesBelow: &instancev1.InstanceList{Instances: []*instancev1.InstanceOrigin{
			nil,
			{InstanceId: ""},
			{InstanceId: "grandchild-1", Organizations: []*instancev1.ProposedOrganization{
				nil,
				{Id: ""},
				{Id: "grandchild-org"},
			}},
		}},
	}

	child := ChildFromHello("authenticated-child", true, grants, hello)
	require.Equal(t, "authenticated-child", child.InstanceID)
	require.True(t, child.Approved)
	require.Equal(t, []Grant{{ChildOrganization: "child-org", ParentOrganization: "parent-org", GrantID: "grant-1"}}, child.Grants)
	require.Equal(t, []Descendant{{InstanceID: "grandchild-1", Organizations: []string{"grandchild-org"}}}, child.Descendants)

	empty := ChildFromHello("child", false, nil, nil)
	require.False(t, empty.Approved)
	require.Empty(t, empty.Grants)
	require.Empty(t, empty.Descendants)
}

func TestProjectionReferenceValidation(t *testing.T) {
	t.Run("When a catalog reference is not an object it should refuse it", func(t *testing.T) {
		_, err := joinReferenceRecords("catalog_refs", [][]byte{[]byte(`[1,2]`)})
		require.ErrorContains(t, err, "must contain valid JSON")
	})
	t.Run("When a catalog reference is null it should refuse it", func(t *testing.T) {
		_, err := joinReferenceRecords("catalog_refs", [][]byte{[]byte(`null`)})
		require.ErrorContains(t, err, "must be a JSON object")
	})
	t.Run("When references are empty it should return nil", func(t *testing.T) {
		refs, err := joinReferenceRecords("catalog_refs", nil)
		require.NoError(t, err)
		require.Nil(t, refs)
	})
	t.Run("When references are objects it should join them into an array", func(t *testing.T) {
		refs, err := joinReferenceRecords("catalog_refs", [][]byte{[]byte(`{"item":"a"}`), []byte(`{"item":"b"}`)})
		require.NoError(t, err)
		var decoded []map[string]any
		require.NoError(t, json.Unmarshal(refs.Data, &decoded))
		require.Len(t, decoded, 2)
	})
}
