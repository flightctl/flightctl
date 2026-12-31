package localprojection

import (
	"context"
	"errors"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

type fakeStore struct {
	dirty        []model.FederatedDeviceDirty
	devices      map[string]*model.Device
	fleets       map[string]*domain.Fleet
	catalogItems map[string]*domain.CatalogItem
	repositories map[string]*domain.Repository
	locked       map[string]*model.FederatedDeviceDirty
	deletedKeys  []string
	missing      int64
	orphaned     int64
	reconcileErr error
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		devices: make(map[string]*model.Device),
		locked:  make(map[string]*model.FederatedDeviceDirty),
	}
}

func dirtyKeyID(orgID uuid.UUID, fingerprint string) string {
	return orgID.String() + "/" + fingerprint
}

func (f *fakeStore) WithTransaction(ctx context.Context, fn func(context.Context) error) error {
	return fn(ctx)
}

func (f *fakeStore) ListDirty(_ context.Context, limit int) ([]model.FederatedDeviceDirty, error) {
	if limit <= 0 || limit > len(f.dirty) {
		limit = len(f.dirty)
	}
	return append([]model.FederatedDeviceDirty(nil), f.dirty[:limit]...), nil
}

func (f *fakeStore) LockDirty(_ context.Context, orgID uuid.UUID, fingerprint string) (*model.FederatedDeviceDirty, error) {
	key, ok := f.locked[dirtyKeyID(orgID, fingerprint)]
	if !ok {
		return nil, nil
	}
	copy := *key
	return &copy, nil
}

func (f *fakeStore) DeleteDirty(_ context.Context, orgID uuid.UUID, fingerprint string) error {
	f.deletedKeys = append(f.deletedKeys, dirtyKeyID(orgID, fingerprint))
	delete(f.locked, dirtyKeyID(orgID, fingerprint))
	return nil
}

func (f *fakeStore) GetDevice(_ context.Context, orgID uuid.UUID, name string) (*model.Device, error) {
	device, ok := f.devices[dirtyKeyID(orgID, name)]
	if !ok {
		return nil, nil
	}
	copy := *device
	return &copy, nil
}

func (f *fakeStore) GetFleet(_ context.Context, orgID uuid.UUID, name string) (*domain.Fleet, error) {
	fleet, ok := f.fleets[dirtyKeyID(orgID, name)]
	if !ok {
		return nil, nil
	}
	copy := *fleet
	return &copy, nil
}

func (f *fakeStore) GetCatalogItem(_ context.Context, orgID uuid.UUID, catalogName, itemName string) (*domain.CatalogItem, error) {
	item, ok := f.catalogItems[dirtyKeyID(orgID, catalogName+"/"+itemName)]
	if !ok {
		return nil, nil
	}
	copy := *item
	return &copy, nil
}

func (f *fakeStore) GetRepository(_ context.Context, orgID uuid.UUID, name string) (*domain.Repository, error) {
	repo, ok := f.repositories[dirtyKeyID(orgID, name)]
	if !ok {
		return nil, nil
	}
	copy := *repo
	return &copy, nil
}

func (f *fakeStore) ReconcileLocalKeys(context.Context) (int64, int64, error) {
	return f.missing, f.orphaned, f.reconcileErr
}

type fakeInventory struct {
	upserted  []*model.FederatedDevice
	deleted   []string
	upsertErr error
}

func (f *fakeInventory) Upsert(_ context.Context, device *model.FederatedDevice) error {
	if f.upsertErr != nil {
		return f.upsertErr
	}
	copy := *device
	f.upserted = append(f.upserted, &copy)
	return nil
}

func (f *fakeInventory) Delete(_ context.Context, orgID uuid.UUID, fingerprint string) (bool, error) {
	f.deleted = append(f.deleted, dirtyKeyID(orgID, fingerprint))
	return true, nil
}

func testLocalDevice(orgID uuid.UUID, name string) *model.Device {
	status := domain.NewDeviceStatus()
	status.Summary.Status = domain.DeviceSummaryStatusOnline
	return &model.Device{
		Resource: model.Resource{
			OrgID:  orgID,
			Name:   name,
			Labels: model.MakeJSONMap(map[string]string{"site": "lab"}),
		},
		Status: model.MakeJSONField(status),
	}
}

func TestProjectExistingDevice(t *testing.T) {
	orgID := uuid.New()
	key := model.FederatedDeviceDirty{OrgID: orgID, Fingerprint: "device-1"}
	store := newFakeStore()
	store.dirty = []model.FederatedDeviceDirty{key}
	store.locked[dirtyKeyID(orgID, key.Fingerprint)] = &key
	store.devices[dirtyKeyID(orgID, key.Fingerprint)] = testLocalDevice(orgID, key.Fingerprint)
	inventory := &fakeInventory{}

	worker, err := NewWorker(store, inventory, Config{SourceInstance: "parent-1"}, logrus.New())
	require.NoError(t, err)

	result, err := worker.Project(t.Context())
	require.NoError(t, err)
	require.Equal(t, ProjectionResult{Keys: 1, Projected: 1}, result)
	require.Len(t, inventory.upserted, 1)
	require.Equal(t, "parent-1", inventory.upserted[0].SourceInstance)
	require.Equal(t, orgID.String(), inventory.upserted[0].SourceOrg)
	require.True(t, inventory.upserted[0].IsLocal)
	require.Equal(t, []string{dirtyKeyID(orgID, key.Fingerprint)}, store.deletedKeys)
}

func TestProjectDeletedKey(t *testing.T) {
	orgID := uuid.New()
	key := model.FederatedDeviceDirty{OrgID: orgID, Fingerprint: "device-1", Deleted: true}
	store := newFakeStore()
	store.dirty = []model.FederatedDeviceDirty{key}
	store.locked[dirtyKeyID(orgID, key.Fingerprint)] = &key
	inventory := &fakeInventory{}

	worker, err := NewWorker(store, inventory, Config{}, logrus.New())
	require.NoError(t, err)

	result, err := worker.Project(t.Context())
	require.NoError(t, err)
	require.Equal(t, ProjectionResult{Keys: 1, Deleted: 1}, result)
	require.Empty(t, inventory.upserted)
	require.Equal(t, []string{dirtyKeyID(orgID, key.Fingerprint)}, inventory.deleted)
	require.Equal(t, []string{dirtyKeyID(orgID, key.Fingerprint)}, store.deletedKeys)
}

func TestProjectMissingDeviceRemovesProjection(t *testing.T) {
	orgID := uuid.New()
	key := model.FederatedDeviceDirty{OrgID: orgID, Fingerprint: "gone"}
	store := newFakeStore()
	store.dirty = []model.FederatedDeviceDirty{key}
	store.locked[dirtyKeyID(orgID, key.Fingerprint)] = &key
	inventory := &fakeInventory{}

	worker, err := NewWorker(store, inventory, Config{}, logrus.New())
	require.NoError(t, err)

	result, err := worker.Project(t.Context())
	require.NoError(t, err)
	require.Equal(t, ProjectionResult{Keys: 1, Deleted: 1}, result)
	require.Equal(t, []string{dirtyKeyID(orgID, "gone")}, inventory.deleted)
}

func TestProjectFailureLeavesDirtyKey(t *testing.T) {
	orgID := uuid.New()
	key := model.FederatedDeviceDirty{OrgID: orgID, Fingerprint: "device-1"}
	store := newFakeStore()
	store.dirty = []model.FederatedDeviceDirty{key}
	store.locked[dirtyKeyID(orgID, key.Fingerprint)] = &key
	store.devices[dirtyKeyID(orgID, key.Fingerprint)] = testLocalDevice(orgID, key.Fingerprint)
	inventory := &fakeInventory{upsertErr: errors.New("database unavailable")}

	worker, err := NewWorker(store, inventory, Config{}, logrus.New())
	require.NoError(t, err)

	result, err := worker.Project(t.Context())
	require.ErrorContains(t, err, "database unavailable")
	require.Equal(t, 1, result.Failed)
	require.Empty(t, store.deletedKeys)
}

func TestReconcileRecordsKeysAndProjects(t *testing.T) {
	orgID := uuid.New()
	key := model.FederatedDeviceDirty{OrgID: orgID, Fingerprint: "device-1"}
	store := newFakeStore()
	store.missing = 2
	store.orphaned = 1
	store.dirty = []model.FederatedDeviceDirty{key}
	store.locked[dirtyKeyID(orgID, key.Fingerprint)] = &key
	store.devices[dirtyKeyID(orgID, key.Fingerprint)] = testLocalDevice(orgID, key.Fingerprint)
	inventory := &fakeInventory{}

	worker, err := NewWorker(store, inventory, Config{}, logrus.New())
	require.NoError(t, err)

	result, err := worker.Reconcile(t.Context())
	require.NoError(t, err)
	require.Equal(t, int64(2), result.MissingKeys)
	require.Equal(t, int64(1), result.OrphanedKeys)
	require.Equal(t, 1, result.Projection.Projected)
}

func TestNewWorkerValidation(t *testing.T) {
	_, err := NewWorker(nil, &fakeInventory{}, Config{}, logrus.New())
	require.ErrorContains(t, err, "store is required")

	_, err = NewWorker(newFakeStore(), nil, Config{}, logrus.New())
	require.ErrorContains(t, err, "inventory store is required")
}
