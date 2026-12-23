package device

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/flightctl/flightctl/internal/store"
	catalogstore "github.com/flightctl/flightctl/internal/store/catalog"
	devicestore "github.com/flightctl/flightctl/internal/store/device"
	fleetstore "github.com/flightctl/flightctl/internal/store/fleet"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/samber/lo"
)

// deepCopyDevice mirrors internal/service/teststore_framework_test.go's deepCopy helper,
// scoped to *domain.Device. internal/service/device cannot reuse that helper (or TestStore)
// directly - it is unexported and defined in a _test.go file in a different package - so this
// is a lightweight, package-local equivalent.
func deepCopyDevice(src *domain.Device) *domain.Device {
	if src == nil {
		return nil
	}
	data, err := json.Marshal(src)
	if err != nil {
		panic(fmt.Sprintf("deepCopyDevice failed in test: %v", err))
	}
	dst := &domain.Device{}
	if err := json.Unmarshal(data, dst); err != nil {
		panic(fmt.Sprintf("deepCopyDevice failed in test: %v", err))
	}
	// Status.LastSeen is tagged `json:"-"` (the real store persists it as its own DB
	// column, not as part of the JSON status blob), so it doesn't survive the JSON
	// round trip above; copy it explicitly to mirror real persistence.
	if src.Status != nil && dst.Status != nil {
		dst.Status.LastSeen = src.Status.LastSeen
	}
	return dst
}

// fakeStore is a plain test-only container grouping the fake deviceStore/fleetStore this
// package's DeviceServiceHandler now takes as two separate narrow constructor params. It
// implements no store interface itself - just a convenience holder so handler_test.go's many
// call sites can keep referencing st.device/st.fleet unchanged.
type fakeStore struct {
	device  *fakeDeviceStore
	catalog *fakeCatalogStore
	fleet   *fakeFleetStore
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		device: &fakeDeviceStore{
			devices:  map[string]*domain.Device{},
			rendered: map[string]*devicestore.DeviceRendered{},
			repoRefs: map[string][]string{},
			lastSeen: map[string]*time.Time{},
		},
		catalog: &fakeCatalogStore{items: map[string]*domain.CatalogItem{}},
		fleet:   &fakeFleetStore{fleets: map[string]*domain.Fleet{}},
	}
}

// fakeDeviceStore is a minimal in-memory stand-in for devicestore.Store, implementing only the
// methods this package's handler_test.go exercises.
type fakeDeviceStore struct {
	devicestore.Store
	lastListParams    devicestore.DeviceListParams
	devices           map[string]*domain.Device
	deviceCredentials map[string]string
	rendered          map[string]*devicestore.DeviceRendered
	repoRefs          map[string][]string
	lastSeen          map[string]*time.Time
	healthcheckCalls  []healthcheckCall
	healthcheckErr    error
	selectorErr       error
	getCalls          int
	getRenderedCalls  int
	getRenderedErr    error
	mutateErr         error
	// repoRefWrites counts the reference sets written together with a device.
	repoRefWrites int
	// repoRefsWriteErr fails reference writes, after the device write they
	// accompany, to exercise rollback.
	repoRefsWriteErr  error
	fleetRefs         map[string][]model.DependencyRef
	fleetRefsWriteErr error
	// mutateCalls counts Mutate calls. beforeMutate, when set, runs at the
	// start of each call, before the device is loaded, so a test can change
	// the stored device between two mutations.
	mutateCalls  int
	beforeMutate func(call int)
	// deviceWrites counts the device writes that Mutate persisted.
	deviceWrites int
}

func (s *fakeDeviceStore) setEnrollmentCredential(deviceName, credentialName string) {
	if s.deviceCredentials == nil {
		s.deviceCredentials = map[string]string{}
	}
	s.deviceCredentials[deviceName] = credentialName
}

func (s *fakeDeviceStore) FlagDevicesForRevokedEnrollmentCredential(ctx context.Context, orgId uuid.UUID, credentialName string, _ int) (int64, error) {
	var count int64
	for name, stored := range s.devices {
		if s.deviceCredentials[name] != credentialName {
			continue
		}
		if stored.Status == nil {
			stored.Status = &domain.DeviceStatus{}
		}
		if stored.Status.EnrollmentCredential == nil {
			stored.Status.EnrollmentCredential = &domain.DeviceEnrollmentCredentialStatus{}
		}
		alreadyRevoked := stored.Status.EnrollmentCredential.Revoked
		condition := domain.FindStatusCondition(stored.Status.Conditions, domain.ConditionTypeDeviceEnrollmentCredentialRevoked)
		if alreadyRevoked && condition != nil && condition.Status == domain.ConditionStatusTrue {
			continue
		}
		device := deepCopyDevice(stored)
		device.Status.EnrollmentCredential.Revoked = true
		domain.SetStatusCondition(&device.Status.Conditions, domain.Condition{
			Type:    domain.ConditionTypeDeviceEnrollmentCredentialRevoked,
			Status:  domain.ConditionStatusTrue,
			Reason:  domain.EnrollmentCredentialRevokedReason,
			Message: domain.EnrollmentCredentialRevokedMessage,
		})
		s.devices[name] = device
		count++
	}
	return count, nil
}

// WithTransaction runs fn and, when it fails, restores the devices and
// references it changed, as a rolled back store transaction would.
func (s *fakeDeviceStore) WithTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	writesBefore := s.deviceWrites
	devices := map[string]*domain.Device{}
	for name, device := range s.devices {
		devices[name] = deepCopyDevice(device)
	}
	repoRefs := map[string][]string{}
	for name, refs := range s.repoRefs {
		repoRefs[name] = append([]string{}, refs...)
	}
	fleetRefs, err := store.CloneJSON(&s.fleetRefs)
	if err != nil {
		return err
	}
	rendered := map[string]*devicestore.DeviceRendered{}
	for name, value := range s.rendered {
		copy, err := store.CloneJSON(value)
		if err != nil {
			return err
		}
		rendered[name] = copy
	}
	lastSeen := map[string]*time.Time{}
	for name, value := range s.lastSeen {
		if value == nil {
			lastSeen[name] = nil
		} else {
			copy := *value
			lastSeen[name] = &copy
		}
	}
	if err := fn(ctx); err != nil {
		if s.deviceWrites != writesBefore || len(s.devices) != len(devices) {
			s.devices, s.repoRefs, s.rendered, s.lastSeen, s.fleetRefs = devices, repoRefs, rendered, lastSeen, *fleetRefs
		}
		return err
	}
	return nil
}

func (s *fakeDeviceStore) rememberLastSeen(name string, device *domain.Device) {
	if s.lastSeen == nil {
		s.lastSeen = map[string]*time.Time{}
	}
	if device != nil && device.Status != nil && device.Status.LastSeen != nil {
		ls := *device.Status.LastSeen
		s.lastSeen[name] = &ls
	}
}

func (s *fakeDeviceStore) attachLastSeen(name string, device *domain.Device) {
	if device == nil || device.Status == nil {
		return
	}
	if ls, ok := s.lastSeen[name]; ok && ls != nil {
		cp := *ls
		device.Status.LastSeen = &cp
	}
}

func (s *fakeDeviceStore) Create(ctx context.Context, orgId uuid.UUID, device *domain.Device, rendered *devicestore.DeviceRendered) (*domain.Device, error) {
	name := lo.FromPtr(device.Metadata.Name)
	if _, exists := s.devices[name]; exists {
		return nil, flterrors.ErrDuplicateName
	}
	d := deepCopyDevice(device)
	s.devices[name] = d
	s.rememberLastSeen(name, d)
	if rendered != nil {
		if s.rendered == nil {
			s.rendered = map[string]*devicestore.DeviceRendered{}
		}
		cp := *rendered
		s.rendered[name] = &cp
	}
	return deepCopyDevice(d), nil
}

func (s *fakeDeviceStore) Get(ctx context.Context, orgId uuid.UUID, name string) (*domain.Device, error) {
	s.getCalls++
	return s.get(name)
}

func (s *fakeDeviceStore) get(name string) (*domain.Device, error) {
	d, ok := s.devices[name]
	if !ok {
		return nil, flterrors.ErrResourceNotFound
	}
	return deepCopyDevice(d), nil
}

func (s *fakeDeviceStore) GetWithTimestamp(ctx context.Context, orgId uuid.UUID, name string) (*domain.Device, error) {
	d, err := s.Get(ctx, orgId, name)
	if err != nil {
		return nil, err
	}
	s.attachLastSeen(name, d)
	return d, nil
}

func (s *fakeDeviceStore) GetWithTimestampAndStash(ctx context.Context, orgId uuid.UUID, name string) (*domain.Device, *domain.ApplicationSummaryStash, error) {
	d, err := s.GetWithTimestamp(ctx, orgId, name)
	if err != nil {
		return nil, nil, err
	}
	return d, nil, nil
}

func (s *fakeDeviceStore) GetApplicationSummaryStash(context.Context, uuid.UUID, string) (*domain.ApplicationSummaryStash, error) {
	return nil, nil
}

func (s *fakeDeviceStore) Mutate(ctx context.Context, orgId uuid.UUID, name string, previous *domain.Device, apply devicestore.DeviceApplyFunc, opts ...devicestore.MutateOption) (*domain.Device, *domain.Device, bool, error) {
	if s.mutateErr != nil {
		return nil, nil, false, s.mutateErr
	}
	s.mutateCalls++
	if s.beforeMutate != nil {
		s.beforeMutate(s.mutateCalls)
	}
	old, ok := s.devices[name]
	creating := !ok
	var before *domain.Device
	var current *domain.Device
	if !creating {
		before = deepCopyDevice(old)
		current = deepCopyDevice(old)
		if devicestore.HasWithTimestamp(opts...) {
			s.attachLastSeen(name, before)
			s.attachLastSeen(name, current)
		}
	}
	mutation := &devicestore.DeviceMutation{Device: current, StoredRendered: func() (*devicestore.DeviceRendered, error) {
		return s.rendered[name], nil
	}}
	if apply != nil {
		if err := apply(mutation); err != nil {
			if errors.Is(err, store.ErrMutateSkipWrite) {
				if mutation.Device == nil {
					return nil, before, false, nil
				}
				return deepCopyDevice(mutation.Device), before, false, nil
			}
			return nil, nil, false, err
		}
	}
	if mutation.Device == nil {
		return nil, nil, false, flterrors.ErrResourceIsNil
	}
	if mutation.FleetDependencyRefs != nil && s.fleetRefsWriteErr != nil {
		return nil, nil, false, s.fleetRefsWriteErr
	}
	if mutation.RepositoryRefs != nil && s.repoRefsWriteErr != nil {
		return nil, nil, false, s.repoRefsWriteErr
	}
	if mutation.FleetDependencyRefs != nil {
		if s.fleetRefs == nil {
			s.fleetRefs = map[string][]model.DependencyRef{}
		}
		s.fleetRefs[name] = append([]model.DependencyRef{}, (*mutation.FleetDependencyRefs)...)
	}
	if mutation.RepositoryRefs != nil {
		if s.repoRefsWriteErr != nil {
			return nil, nil, false, s.repoRefsWriteErr
		}
		s.repoRefs[name] = append([]string{}, (*mutation.RepositoryRefs)...)
		s.repoRefWrites++
	}
	d := deepCopyDevice(mutation.Device)
	s.devices[name] = d
	s.deviceWrites++
	s.rememberLastSeen(name, d)
	if mutation.Rendered != nil {
		if s.rendered == nil {
			s.rendered = map[string]*devicestore.DeviceRendered{}
		}
		cp := *mutation.Rendered
		s.rendered[name] = &cp
	}
	return deepCopyDevice(d), before, creating, nil
}

func (s *fakeDeviceStore) UpdateStatus(ctx context.Context, orgId uuid.UUID, device *domain.Device, previous *domain.Device, opts ...devicestore.UpdateStatusOption) (*domain.Device, *domain.Device, error) {
	name := lo.FromPtr(device.Metadata.Name)
	merge := devicestore.StatusMergeOf(opts...)
	statusAndStash := devicestore.StatusAndStashMergeOf(opts...)
	mergeServiceConditions := devicestore.ServiceConditionsOf(opts...)
	updated, before, _, err := s.Mutate(ctx, orgId, name, previous, func(m *devicestore.DeviceMutation) error {
		if err := m.RequireExisting(); err != nil {
			return err
		}

		storedVersion := int64(0)
		if m.Device.Status != nil && m.Device.Status.AgentStatusVersion != nil {
			storedVersion = *m.Device.Status.AgentStatusVersion
		}
		if device.Status != nil && device.Status.AgentStatusVersion != nil && *device.Status.AgentStatusVersion <= storedVersion {
			return flterrors.ErrStaleStatusVersion
		}

		status := device.Status
		if statusAndStash != nil {
			mergedStatus, _, err := statusAndStash(deepCopyDevice(m.Device), nil)
			if err != nil {
				return err
			}
			status = mergedStatus
		} else if merge != nil {
			mergedStatus, err := merge(deepCopyDevice(m.Device))
			if err != nil {
				return err
			}
			status = mergedStatus
		}
		if status == nil {
			empty := domain.NewDeviceStatus()
			status = &empty
		}
		statusCopy := *status
		status = &statusCopy
		if device.Status != nil && device.Status.AgentStatusVersion != nil {
			version := *device.Status.AgentStatusVersion
			status.AgentStatusVersion = &version
		} else if m.Device.Status != nil && m.Device.Status.AgentStatusVersion != nil {
			version := *m.Device.Status.AgentStatusVersion
			status.AgentStatusVersion = &version
		}

		var serviceConditions []domain.Condition
		if mergeServiceConditions != nil {
			mergedConditions, err := mergeServiceConditions(deepCopyDevice(m.Device), status)
			if err != nil {
				return err
			}
			serviceConditions = mergedConditions
		}
		m.Device.Status = mergeFakeDeviceStatus(m.Device.Status, status, serviceConditions, mergeServiceConditions != nil)
		return nil
	})
	if err == nil {
		s.rememberLastSeen(name, device)
	}
	return updated, before, err
}

// mergeFakeDeviceStatus mirrors the real store's split of agent and service
// conditions so service tests see the same merged view as the API.
func mergeFakeDeviceStatus(current, incoming *domain.DeviceStatus, serviceConditions []domain.Condition, replaceServiceConditions bool) *domain.DeviceStatus {
	if incoming == nil {
		incoming = &domain.DeviceStatus{}
	}
	merged := *incoming
	merged.Conditions = lo.Filter(incoming.Conditions, func(c domain.Condition, _ int) bool {
		return !c.Type.IsServiceConditionType()
	})
	if replaceServiceConditions {
		merged.Conditions = append(merged.Conditions, serviceConditions...)
	} else if current != nil {
		merged.Conditions = append(merged.Conditions, lo.Filter(current.Conditions, func(c domain.Condition, _ int) bool {
			return c.Type.IsServiceConditionType()
		})...)
	}
	if current == nil {
		return &merged
	}
	merged.EnrollmentCredential = current.EnrollmentCredential
	merged.DependencySync = current.DependencySync
	merged.DeltaGeneration = current.DeltaGeneration
	merged.Os.DeltaSize = current.Os.DeltaSize
	if len(incoming.Applications) > 0 {
		merged.Applications = append([]domain.DeviceApplicationStatus(nil), incoming.Applications...)
		storedDeltaSizes := make(map[string]*string, len(current.Applications))
		for _, app := range current.Applications {
			storedDeltaSizes[app.Name] = app.DeltaSize
		}
		for i := range merged.Applications {
			if merged.Applications[i].DeltaSize == nil {
				merged.Applications[i].DeltaSize = storedDeltaSizes[merged.Applications[i].Name]
			}
		}
	}
	return &merged
}

func (s *fakeDeviceStore) ReplaceServiceOwnedStatus(ctx context.Context, orgId uuid.UUID, device *domain.Device) (*domain.Device, *domain.Device, error) {
	name := lo.FromPtr(device.Metadata.Name)
	updated, before, _, err := s.Mutate(ctx, orgId, name, nil, func(m *devicestore.DeviceMutation) error {
		if err := m.RequireExisting(); err != nil {
			return err
		}
		if device.Status == nil {
			return nil
		}
		if m.Device.Status == nil {
			m.Device.Status = &domain.DeviceStatus{}
		}
		m.Device.Status.Conditions = device.Status.Conditions
		m.Device.Status.DeltaGeneration = device.Status.DeltaGeneration
		return nil
	})
	return updated, before, err
}

// UpdateAnnotations mirrors devicestore.DeviceStore.UpdateAnnotations, including
// the merge option: the annotations to write are resolved against the device
// this attempt loaded, not against anything the caller read earlier.
func (s *fakeDeviceStore) UpdateAnnotations(ctx context.Context, orgId uuid.UUID, name string, annotations map[string]string, deleteKeys []string, opts ...devicestore.UpdateAnnotationsOption) error {
	merge := devicestore.AnnotationMergeOf(opts...)
	_, _, _, err := s.Mutate(ctx, orgId, name, nil, func(m *devicestore.DeviceMutation) error {
		if err := m.RequireExisting(); err != nil {
			return err
		}
		set, remove := annotations, deleteKeys
		if merge != nil {
			var err error
			if set, remove, err = merge(m.Device); err != nil {
				return err
			}
		}
		merged := store.MergeAnnotations(m.Device.Metadata.Annotations, set, remove)
		m.Device.Metadata.Annotations = &merged
		return nil
	})
	return err
}

func (s *fakeDeviceStore) Delete(ctx context.Context, orgId uuid.UUID, name string, eventCallback store.EventCallback) (bool, error) {
	old, ok := s.devices[name]
	if !ok {
		return false, flterrors.ErrResourceNotFound
	}
	delete(s.devices, name)
	if eventCallback != nil {
		eventCallback(ctx, domain.DeviceKind, orgId, name, old, nil, false, nil)
	}
	return true, nil
}

func (s *fakeDeviceStore) OverwriteRepositoryRefs(ctx context.Context, orgId uuid.UUID, name string, repositoryNames ...string) error {
	if _, ok := s.devices[name]; !ok {
		return flterrors.ErrResourceNotFound
	}
	s.repoRefs[name] = repositoryNames
	return nil
}

func (s *fakeDeviceStore) ReplaceRepositoryRefsIfCurrent(ctx context.Context, orgId uuid.UUID, name string, generation int64, repositoryNames ...string) (bool, error) {
	device, ok := s.devices[name]
	if !ok {
		return false, flterrors.ErrResourceNotFound
	}
	if lo.FromPtr(device.Metadata.Generation) != generation || lo.FromPtr(device.Metadata.Owner) != "" {
		return false, nil
	}
	if s.repoRefsWriteErr != nil {
		return false, s.repoRefsWriteErr
	}
	s.repoRefs[name] = append([]string{}, repositoryNames...)
	s.repoRefWrites++
	return true, nil
}

func (s *fakeDeviceStore) GetRepositoryRefs(ctx context.Context, orgId uuid.UUID, name string) (*domain.RepositoryList, error) {
	if _, ok := s.devices[name]; !ok {
		return nil, flterrors.ErrResourceNotFound
	}
	items := make([]domain.Repository, 0, len(s.repoRefs[name]))
	for _, n := range s.repoRefs[name] {
		items = append(items, domain.Repository{Metadata: domain.ObjectMeta{Name: lo.ToPtr(n)}})
	}
	return &domain.RepositoryList{Items: items}, nil
}

func (s *fakeDeviceStore) ListDevicesByServiceCondition(ctx context.Context, orgId uuid.UUID, conditionType string, conditionStatus string, listParams store.ListParams) (*domain.DeviceList, error) {
	return &domain.DeviceList{}, nil
}

func (s *fakeDeviceStore) List(ctx context.Context, orgId uuid.UUID, listParams devicestore.DeviceListParams) (*domain.DeviceList, error) {
	s.lastListParams = listParams
	items := make([]domain.Device, 0, len(s.devices))
	for _, d := range s.devices {
		items = append(items, *deepCopyDevice(d))
	}
	return &domain.DeviceList{Items: items}, nil
}

func (s *fakeDeviceStore) ListConnectivityChanged(ctx context.Context, orgId uuid.UUID, listParams store.ListParams, cutoffTime time.Time) (*domain.DeviceList, error) {
	return &domain.DeviceList{}, nil
}

func (s *fakeDeviceStore) Count(ctx context.Context, orgId uuid.UUID, listParams store.ListParams) (int64, error) {
	if s.selectorErr != nil {
		return 0, s.selectorErr
	}
	return int64(len(s.devices)), nil
}

func (s *fakeDeviceStore) CountByLabels(ctx context.Context, orgId uuid.UUID, listParams store.ListParams, groupBy []string) ([]map[string]any, error) {
	if s.selectorErr != nil {
		return nil, s.selectorErr
	}
	return []map[string]any{}, nil
}

func (s *fakeDeviceStore) Labels(ctx context.Context, orgId uuid.UUID, listParams store.ListParams) (domain.LabelList, error) {
	if s.selectorErr != nil {
		return domain.LabelList{}, s.selectorErr
	}
	return domain.LabelList{}, nil
}

func (s *fakeDeviceStore) Summary(ctx context.Context, orgId uuid.UUID, listParams store.ListParams) (*domain.DevicesSummary, error) {
	if s.selectorErr != nil {
		return nil, s.selectorErr
	}
	return &domain.DevicesSummary{}, nil
}

func (s *fakeDeviceStore) CompletionCounts(ctx context.Context, orgId uuid.UUID, owner string, templateVersion string, updateTimeout *time.Duration) ([]domain.DeviceCompletionCount, error) {
	return []domain.DeviceCompletionCount{}, nil
}

func (s *fakeDeviceStore) UnmarkRolloutSelection(ctx context.Context, orgId uuid.UUID, fleetName string) error {
	return nil
}

func (s *fakeDeviceStore) MarkRolloutSelection(ctx context.Context, orgId uuid.UUID, listParams store.ListParams, limit *int) error {
	if s.selectorErr != nil {
		return s.selectorErr
	}
	return nil
}

func (s *fakeDeviceStore) GetRendered(ctx context.Context, orgId uuid.UUID, name string, knownRenderedVersion *string, consoleGrpcEndpoint string) (*domain.Device, error) {
	s.getRenderedCalls++
	if s.getRenderedErr != nil {
		return nil, s.getRenderedErr
	}
	return s.get(name)
}

type healthcheckCall struct {
	orgId uuid.UUID
	names []string
}

func (s *fakeDeviceStore) Healthcheck(ctx context.Context, orgId uuid.UUID, names []string) error {
	s.healthcheckCalls = append(s.healthcheckCalls, healthcheckCall{orgId: orgId, names: names})
	return s.healthcheckErr
}

func (s *fakeDeviceStore) GetLastSeen(ctx context.Context, orgId uuid.UUID, name string) (*time.Time, error) {
	if _, ok := s.devices[name]; !ok {
		return nil, flterrors.ErrResourceNotFound
	}
	if ls, ok := s.lastSeen[name]; ok && ls != nil {
		cp := *ls
		return &cp, nil
	}
	return nil, nil
}

func (s *fakeDeviceStore) SetOutOfDate(ctx context.Context, orgId uuid.UUID, owner string) error {
	return nil
}

func (s *fakeDeviceStore) RemoveConflictPausedAnnotation(ctx context.Context, orgId uuid.UUID, listParams store.ListParams) (int64, []string, error) {
	if s.selectorErr != nil {
		return 0, nil, s.selectorErr
	}
	var ids []string
	for name, d := range s.devices {
		if d.Metadata.Annotations == nil {
			continue
		}
		if v, ok := (*d.Metadata.Annotations)[domain.DeviceAnnotationConflictPaused]; ok && v == "true" {
			newAnnotations := map[string]string{}
			for k, val := range *d.Metadata.Annotations {
				if k != domain.DeviceAnnotationConflictPaused {
					newAnnotations[k] = val
				}
			}
			d.Metadata.Annotations = &newAnnotations
			ids = append(ids, name)
		}
	}
	return int64(len(ids)), ids, nil
}

// fakeFleetStore is a minimal stand-in for fleetstore.Store, implementing only Get - the single
// call site common.UpdateServiceSideStatus reaches for managed-device status computation.
type fakeFleetStore struct {
	fleetstore.Store
	fleets   map[string]*domain.Fleet
	getCalls int
}

func (s *fakeFleetStore) Get(ctx context.Context, orgId uuid.UUID, name string, options ...fleetstore.GetOption) (*domain.Fleet, error) {
	s.getCalls++
	f, ok := s.fleets[name]
	if !ok {
		return nil, flterrors.ErrResourceNotFound
	}
	return f, nil
}

// fakeEvents records both post-commit and transaction-bound event writes.
type fakeEvents struct {
	events.Service
	created    []*domain.Event
	persisted  []*domain.Event
	persistErr error
}

func (f *fakeEvents) CreateEvent(ctx context.Context, orgId uuid.UUID, event *domain.Event) {
	f.created = append(f.created, event)
}

func (f *fakeEvents) CreateEventWithRetry(ctx context.Context, orgId uuid.UUID, event *domain.Event) error {
	f.CreateEvent(ctx, orgId, event)
	return nil
}

func (f *fakeEvents) PersistEvent(_ context.Context, _ uuid.UUID, event *domain.Event) error {
	if f.persistErr != nil {
		return f.persistErr
	}
	f.persisted = append(f.persisted, event)
	return nil
}

func (f *fakeEvents) HandleGenericResourceDeletedEvents(ctx context.Context, resourceKind domain.ResourceKind, orgId uuid.UUID, name string, oldResource, newResource interface{}, created bool, err error) {
}

// fakeCatalogStore is a minimal stand-in for catalogstore.Store, implementing only GetItem.
type fakeCatalogStore struct {
	catalogstore.Store
	items map[string]*domain.CatalogItem // key: "catalog/item"
}

func (s *fakeCatalogStore) GetItem(_ context.Context, _ uuid.UUID, catalogName string, itemName string) (*domain.CatalogItem, error) {
	key := catalogName + "/" + itemName
	item, ok := s.items[key]
	if !ok {
		return nil, flterrors.ErrResourceNotFound
	}
	return item, nil
}
