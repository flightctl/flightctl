package status

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/agent/client"
	"github.com/flightctl/flightctl/internal/agent/config"
	deviceerrors "github.com/flightctl/flightctl/internal/agent/device/errors"
	"github.com/flightctl/flightctl/pkg/log"
	"github.com/mohae/deepcopy"
)

const (
	MaxMessageLength      = 250
	statusUpdateTimeout   = 60 * time.Second
	maxStatusPushAttempts = 3
)

// ErrFirmwareReportUnavailable omits firmware from status writes while collection retries.
var ErrFirmwareReportUnavailable = errors.New("firmware report unavailable")

var _ Manager = (*StatusManager)(nil)

// NewManager creates a new device status manager.
func NewManager(
	deviceName string,
	log *log.PrefixLogger,
	opts ...ManagerOption,
) *StatusManager {
	status := v1beta1.NewDeviceStatus()
	mgr := &StatusManager{
		deviceName: deviceName,
		device: &v1beta1.Device{
			ApiVersion: v1beta1.DeviceAPIVersion,
			Kind:       v1beta1.DeviceKind,
			Metadata: v1beta1.ObjectMeta{
				Name: &deviceName,
			},
			Status: &status,
		},
		log: log,
	}
	for _, opt := range opts {
		opt(mgr)
	}
	return mgr
}

// CriticalChangeNotifier returns a callback that components should call when
// their status changes in a way that warrants an immediate PATCH push. If no
// critical channel was provided via WithCriticalCh, returns a no-op.
func (m *StatusManager) CriticalChangeNotifier() func() {
	if m.criticalCh == nil {
		return func() {}
	}
	return func() {
		select {
		case m.criticalCh <- struct{}{}:
		default:
		}
	}
}

// StatusManager aggregates device status from various exporters.
type StatusManager struct {
	mu                   sync.Mutex
	deviceName           string
	managementClient     client.Management
	exporters            []Exporter
	criticalExporters    []Exporter
	criticalCh           chan struct{}
	device               *v1beta1.Device
	lastStatus           *v1beta1.DeviceStatus
	acknowledgedFirmware *v1beta1.FirmwareStatus
	omitFirmware         bool
	contractUnsupported  bool
	versionState         *VersionState
	observeStatusVersion func(int64)

	log *log.PrefixLogger
}

// ManagerOption configures optional StatusManager behavior.
type ManagerOption func(*StatusManager)

// WithCriticalCh injects the channel used to signal critical status changes.
// The StatusManager wraps its write-end in CriticalChangeNotifier().
func WithCriticalCh(ch chan struct{}) ManagerOption {
	return func(m *StatusManager) {
		m.criticalCh = ch
	}
}

// WithStatusVersionState injects the persisted status version range state.
func WithStatusVersionState(state *VersionState) ManagerOption {
	return func(m *StatusManager) {
		m.versionState = state
	}
}

// WithStatusVersionObserver records the status version accepted by the server.
func WithStatusVersionObserver(observe func(int64)) ManagerOption {
	return func(m *StatusManager) {
		m.observeStatusVersion = observe
	}
}

type Exporter interface {
	// Status collects status information and updates the device status.
	Status(context.Context, *v1beta1.DeviceStatus, ...CollectorOpt) error
}

type Getter interface {
	// Get returns the device status and is safe to call without a management client.
	Get(context.Context) *v1beta1.DeviceStatus
}

type Manager interface {
	Getter
	// Sync collects status information from all exporters and updates the device status.
	Sync(context.Context) error
	// Collect gathers status information from all exporters and is safe to call without a management client.
	Collect(context.Context, ...CollectorOpt) error
	// RegisterStatusExporter registers an exporter to be called when collecting status.
	RegisterStatusExporter(Exporter)
	// RegisterCriticalExporter registers an exporter whose output is used
	// for diff-based PATCH updates when a status change is signaled.
	// Critical exporters use the same Exporter interface as collectors;
	// the diff determines which fields changed.
	RegisterCriticalExporter(Exporter)
	// Update updates the device status with the given update functions.
	Update(ctx context.Context, updateFuncs ...UpdateStatusFn) (*v1beta1.DeviceStatus, error)
	// UpdateCondition updates the device status with the given condition.
	UpdateCondition(context.Context, v1beta1.Condition) error
	// RecordEnrollmentHookOutcome stores an agent-owned enrollment hook
	// outcome locally. The next regular status write reports it, and the
	// server applies it to the service-owned EnrollmentHooks condition.
	RecordEnrollmentHookOutcome(v1beta1.EnrollmentHookOutcome) error
	// ClearEnrollmentHookOutcome drops a locally recorded outcome that has
	// not been accepted by the server.
	ClearEnrollmentHookOutcome()
	// UpdateCritical runs registered patchers on a snapshot of the current
	// status, diffs the result to produce JSON Patch ops (RFC 6902), and
	// sends them via PatchDeviceStatus. Returns nil if no fields changed.
	UpdateCritical(ctx context.Context) error
	// CriticalChangeNotifier returns a callback for components to call when
	// their status changes in a way that warrants an immediate PATCH push.
	CriticalChangeNotifier() func()
	// SetClient sets the management client for the status manager.
	SetClient(client.Management)
	// InvalidateLastStatus clears the in-memory last pushed status so the next Sync will push again.
	InvalidateLastStatus()
	// WipeStatusVersion removes the persisted agent status version and stops
	// further writes to it, so decommissioning can empty the data directory.
	WipeStatusVersion() error
}

func (m *StatusManager) SetClient(managementClient client.Management) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.managementClient = managementClient
}

func (m *StatusManager) InvalidateLastStatus() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastStatus = nil
	m.acknowledgedFirmware = nil
}

func (m *StatusManager) WipeStatusVersion() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.versionState == nil {
		return nil
	}
	return m.versionState.Wipe()
}

// AcknowledgedFirmwareReport returns the last successfully published firmware
// report. Callers must still verify that its boot and qualification are current.
func (m *StatusManager) AcknowledgedFirmwareReport() *v1beta1.FirmwareStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.acknowledgedFirmware == nil {
		return nil
	}
	report, _ := deepcopy.Copy(m.acknowledgedFirmware).(*v1beta1.FirmwareStatus)
	return report
}

func (m *StatusManager) Get(ctx context.Context) *v1beta1.DeviceStatus {
	m.mu.Lock()
	defer m.mu.Unlock()

	// ensure status is immutable
	statusCopy := *m.device.Status
	return &statusCopy
}

// reset assumes the lock is held
func (m *StatusManager) reset() {
	m.device.Status.Applications = m.device.Status.Applications[:0]
}

func (m *StatusManager) RegisterStatusExporter(exporter Exporter) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.exporters = append(m.exporters, exporter)
}

func (m *StatusManager) RegisterCriticalExporter(exporter Exporter) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.criticalExporters = append(m.criticalExporters, exporter)
}

func (m *StatusManager) Collect(ctx context.Context, opts ...CollectorOpt) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.collect(ctx, opts...)
}

// collect assumes the lock is held
func (m *StatusManager) collect(ctx context.Context, opts ...CollectorOpt) error {
	m.reset()
	m.omitFirmware = m.contractUnsupported

	errs := []error{}
	for _, export := range m.exporters {
		if err := export.Status(ctx, m.device.Status, opts...); err != nil {
			if errors.Is(err, ErrFirmwareReportUnavailable) {
				m.omitFirmware = true
				m.log.Warn(err)
				continue
			}
			if errors.Is(err, context.Canceled) {
				return nil
			}
			errs = append(errs, err)
		}
	}

	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	return nil
}

// ReloadCollect collects status information from all exporters in the case that
// the agent receives a SIGHUP signal.
func (m *StatusManager) ReloadCollect(ctx context.Context, _ *config.Config) error {
	// collect all status information from all exporters
	if err := m.Collect(ctx, WithForceCollect()); err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}

	return nil
}

// update pushes the current device status to the management server. A locally
// recorded enrollment hook outcome makes the write require the status
// contract. General status stays on the versioned write against an old server
// because its JSON decoder ignores the version. On failure, lastStatus is left
// unchanged to allow retry.
func (m *StatusManager) update(ctx context.Context) error {
	outcomePending := m.device.Status.EnrollmentHooks != nil && m.device.Status.EnrollmentHooks.Outcome != nil

	device := *m.device
	applyWriteConstraints := func() {
		device = *m.device
		if m.omitFirmware || m.contractUnsupported {
			status := *device.Status
			status.Firmware = nil
			device.Status = &status
		}
	}
	applyWriteConstraints()
	if !outcomePending && reflect.DeepEqual(m.lastStatus, device.Status) && reflect.DeepEqual(m.acknowledgedFirmware, device.Status.Firmware) {
		return nil
	}
	if m.contractUnsupported {
		// A reserved VersionState skips the stored-version read, so check the
		// contract explicitly to notice a server upgrade. Keep this probe off
		// the idle path; a real status change still checks before writing.
		if _, err := m.readStoredStatusVersion(ctx); err != nil && !errors.Is(err, client.ErrStatusContractUnsupported) {
			return fmt.Errorf("read agent status version: %w", err)
		}
		applyWriteConstraints()
	}
	ctx, cancel := context.WithTimeout(ctx, statusUpdateTimeout)
	defer cancel()

	attempts := 0
	outcomeWritten := outcomePending
	device, version, err := m.pushStatus(ctx, device, &attempts, outcomePending)
	if device.Status.Firmware != nil && errors.Is(err, client.ErrFirmwareAttemptMissing) && attempts < maxStatusPushAttempts {
		m.omitFirmware = true
		report := device.Status.Firmware
		status := *device.Status
		status.Firmware = nil
		device.Status = &status
		device, version, err = m.pushStatus(ctx, device, &attempts, outcomePending)
		if err == nil {
			m.retainStoredFirmwareAttempt(ctx, report)
		}
	}
	if errors.Is(err, client.ErrStatusContractUnsupported) && outcomePending {
		// The server cannot accept the typed outcome. Write the general status
		// without it, then report the contract gap so bootstrap can use the
		// 1.4 condition patch.
		status := *device.Status
		clearEnrollmentHookOutcome(&status)
		device.Status = &status
		outcomeWritten = false
		device, version, err = m.pushStatus(ctx, device, &attempts, false)
	}
	if err != nil {
		m.log.Warnf("Failed to update device status: %v", err)
		return fmt.Errorf("%w: %w", deviceerrors.ErrFailedToPushStatus, err)
	}
	if err := m.recordStatusWrite(device, version, outcomeWritten); err != nil {
		return err
	}
	if outcomePending && !outcomeWritten {
		return client.ErrStatusContractUnsupported
	}
	return nil
}

// recordStatusWrite updates the local acknowledgement state after a successful
// write. The outcome is cleared only when the write actually carried it.
func (m *StatusManager) recordStatusWrite(device v1beta1.Device, version int64, outcomeWritten bool) error {
	st, ok := deepcopy.Copy(device.Status).(*v1beta1.DeviceStatus)
	if !ok {
		m.log.Warn("Failed to deep copy device status")
		return deviceerrors.ErrFailedToPushStatus
	}
	m.lastStatus = st
	m.acknowledgedFirmware = st.Firmware
	if outcomeWritten {
		clearEnrollmentHookOutcome(st)
		clearEnrollmentHookOutcome(m.device.Status)
	}
	m.device.Status.AgentStatusVersion = nil
	if version > 0 {
		m.device.Status.AgentStatusVersion = &version
	}
	return nil
}

// clearEnrollmentHookOutcome drops a one-shot hook outcome after the server
// accepted it so later status writes do not replay it.
func clearEnrollmentHookOutcome(status *v1beta1.DeviceStatus) {
	if status == nil || status.EnrollmentHooks == nil || status.EnrollmentHooks.Outcome == nil {
		return
	}
	hooks := *status.EnrollmentHooks
	hooks.Outcome = nil
	status.EnrollmentHooks = &hooks
}

// pushStatus sends one full status write with the next agent status version.
// A stale-version conflict re-reads the stored version and retries, bounded by
// maxStatusPushAttempts for the whole sync. A server without the status
// contract still receives the versioned write for general status, without
// firmware, because its JSON decoder ignores the version. A write that requires
// the contract, such as the typed hook outcome, reports
// ErrStatusContractUnsupported instead.
func (m *StatusManager) pushStatus(ctx context.Context, device v1beta1.Device, attempts *int, requireContract bool) (v1beta1.Device, int64, error) {
	if m.versionState == nil {
		if requireContract {
			return device, 0, client.ErrStatusContractUnsupported
		}
		(*attempts)++
		return device, 0, m.managementClient.UpdateDeviceStatus(ctx, m.deviceName, device)
	}
	for {
		var version int64
		var err error
		switch {
		case requireContract:
			// A reserved VersionState skips the stored-version read, so read
			// explicitly to detect a server rollback before the outcome write.
			var stored int64
			stored, err = m.readStoredStatusVersion(ctx)
			if errors.Is(err, client.ErrStatusContractUnsupported) {
				return device, 0, client.ErrStatusContractUnsupported
			}
			if err != nil {
				return device, 0, fmt.Errorf("reserve agent status version: %w", err)
			}
			version, err = m.versionState.Next(ctx, func(context.Context) (int64, error) { return stored, nil })
		case m.contractUnsupported:
			// The read already established that the server has no status
			// contract. Reserve locally and keep the versioned write.
			version, err = m.versionState.Next(ctx, func(context.Context) (int64, error) { return 0, nil })
		default:
			version, err = m.versionState.Next(ctx, m.readStoredStatusVersion)
			if errors.Is(err, client.ErrStatusContractUnsupported) {
				m.omitFirmware = true
				m.log.Warn("Status contract is unsupported by the server; writing status without firmware")
				continue
			}
		}
		if err != nil {
			return device, 0, fmt.Errorf("reserve agent status version: %w", err)
		}

		status := *device.Status
		status.AgentStatusVersion = &version
		if m.contractUnsupported {
			status.Firmware = nil
		}
		device.Status = &status

		(*attempts)++
		err = m.managementClient.UpdateDeviceStatus(ctx, m.deviceName, device)
		if err == nil {
			if m.observeStatusVersion != nil {
				m.observeStatusVersion(version)
			}
			return device, version, nil
		}
		if *attempts >= maxStatusPushAttempts {
			return device, 0, err
		}
		if errors.Is(err, client.ErrStatusWriteBadRequest) {
			// An older server can reject fields it does not recognize after a rollback.
			// Only fall back if the status read confirms the contract is unavailable.
			if _, readErr := m.readStoredStatusVersion(ctx); errors.Is(readErr, client.ErrStatusContractUnsupported) {
				m.omitFirmware = true
				m.versionState.ForceReserve()
				continue
			}
		}
		if errors.Is(err, client.ErrStatusContractUnsupported) && !requireContract {
			// The server accepted the write but did not return the firmware it
			// stored, so it cannot support the firmware contract. Retry the
			// general status without firmware and leave the report unacknowledged.
			if _, readErr := m.readStoredStatusVersion(ctx); readErr != nil && !errors.Is(readErr, client.ErrStatusContractUnsupported) {
				m.log.Warnf("Read status contract after firmware was dropped: %v", readErr)
			}
			m.omitFirmware = true
			status := *device.Status
			status.Firmware = nil
			device.Status = &status
			continue
		}
		if !errors.Is(err, client.ErrStaleStatusVersion) {
			return device, 0, err
		}
		m.versionState.ForceReserve()
	}
}

// readStoredStatusVersion reads the last accepted status version. The status
// endpoint, not the rendered endpoint, is the source of truth for the version.
func (m *StatusManager) readStoredStatusVersion(ctx context.Context) (int64, error) {
	device, _, err := m.managementClient.GetDeviceStatus(ctx, m.deviceName)
	if err != nil {
		if errors.Is(err, client.ErrStatusContractUnsupported) {
			m.contractUnsupported = true
		}
		return 0, err
	}
	m.contractUnsupported = false
	if device == nil || device.Status == nil || device.Status.AgentStatusVersion == nil {
		return 0, nil
	}
	return *device.Status.AgentStatusVersion, nil
}

// RecordEnrollmentHookOutcome stores an agent-owned enrollment hook outcome
// locally. The next regular status write reports it, and the server applies
// it to the service-owned EnrollmentHooks condition.
func (m *StatusManager) RecordEnrollmentHookOutcome(outcome v1beta1.EnrollmentHookOutcome) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	hooks := &v1beta1.DeviceEnrollmentHooksStatus{}
	if existing := m.device.Status.EnrollmentHooks; existing != nil {
		copied, ok := deepcopy.Copy(existing).(*v1beta1.DeviceEnrollmentHooksStatus)
		if !ok {
			return fmt.Errorf("failed to deep copy enrollment hooks status")
		}
		hooks = copied
	}
	hooks.Outcome = &outcome
	m.device.Status.EnrollmentHooks = hooks
	return nil
}

// ClearEnrollmentHookOutcome drops a locally recorded outcome that has not
// been accepted by the server.
func (m *StatusManager) ClearEnrollmentHookOutcome() {
	m.mu.Lock()
	defer m.mu.Unlock()
	clearEnrollmentHookOutcome(m.device.Status)
}

func (m *StatusManager) Sync(ctx context.Context) error {
	if m.managementClient == nil {
		m.log.Warn("management client not set")
		return nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.collect(ctx); err != nil {
		return err
	}

	return m.update(ctx)
}

func (m *StatusManager) UpdateCondition(ctx context.Context, condition v1beta1.Condition) error {
	if m.managementClient == nil {
		return fmt.Errorf("management client not set")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.collect(ctx); err != nil {
		return err
	}

	changed := v1beta1.SetStatusCondition(&m.device.Status.Conditions, condition)
	changed = clearUpdateContext(m.device.Status, condition) || changed
	if !changed {
		return nil
	}

	return m.update(ctx)
}

// UpdateCritical runs registered patchers on a deep copy of the current status,
// diffs the result against the last status the server holds to generate RFC
// 6902 JSON Patch replace ops, and sends them via PatchDeviceStatus. Returns
// nil if no fields changed.
func (m *StatusManager) UpdateCritical(ctx context.Context) error {
	m.mu.Lock()
	if len(m.criticalExporters) == 0 {
		m.mu.Unlock()
		return nil
	}

	if m.managementClient == nil {
		m.mu.Unlock()
		return fmt.Errorf("management client not set")
	}

	before, ok := deepcopy.Copy(m.device.Status).(*v1beta1.DeviceStatus)
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("failed to deep copy device status for patch")
	}
	after, ok := deepcopy.Copy(m.device.Status).(*v1beta1.DeviceStatus)
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("failed to deep copy device status for patch")
	}
	// The outcome belongs to the regular full status write. A critical patch
	// must neither publish it nor clear an outcome the server already holds.
	clearEnrollmentHookOutcome(before)
	clearEnrollmentHookOutcome(after)

	for _, p := range m.criticalExporters {
		if err := p.Status(ctx, after); err != nil {
			m.mu.Unlock()
			return fmt.Errorf("critical exporter failed: %w", err)
		}
	}
	// The patch has to move the server from what it currently holds, so diff
	// against the last successfully pushed status. Diffing against the
	// collected in-memory status instead would drop an edge that follows a
	// pushed opposite edge — a critical alert resolving right after its
	// firing was pushed looks like no change, because the collect still
	// holds the pre-alert state. Before anything was pushed there is no
	// server state to diff against, so fall back to the collected status.
	baseline := m.lastStatus
	if m.omitFirmware {
		after.Firmware = nil
	}
	m.mu.Unlock()
	if baseline == nil {
		baseline = before
	} else {
		baselineCopy, ok := deepcopy.Copy(baseline).(*v1beta1.DeviceStatus)
		if !ok {
			return fmt.Errorf("failed to deep copy baseline status for patch")
		}
		clearEnrollmentHookOutcome(baselineCopy)
		baseline = baselineCopy
	}

	ops, err := diffStatusToPatch("/status", baseline, after)
	if err != nil {
		return fmt.Errorf("generating patch ops: %w", err)
	}
	if len(ops) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, statusUpdateTimeout)
	defer cancel()
	if err := m.managementClient.PatchDeviceStatus(ctx, m.deviceName, ops); err != nil {
		return err
	}

	// Update lastStatus so the next periodic Sync sees the patched state
	// and skips a redundant PUT for fields that were already pushed.
	m.mu.Lock()
	m.lastStatus = after
	m.mu.Unlock()
	return nil
}

// diffStatusToPatch marshals before and after to flat JSON maps and produces
// RFC 6902 replace ops for every top-level field that changed. Uses only
// encoding/json from stdlib — no third-party dependencies.
func diffStatusToPatch(prefix string, before, after *v1beta1.DeviceStatus) (v1beta1.PatchRequest, error) {
	beforeJSON, err := json.Marshal(before)
	if err != nil {
		return nil, fmt.Errorf("marshal before: %w", err)
	}
	afterJSON, err := json.Marshal(after)
	if err != nil {
		return nil, fmt.Errorf("marshal after: %w", err)
	}

	var beforeMap map[string]json.RawMessage
	var afterMap map[string]json.RawMessage
	if err := json.Unmarshal(beforeJSON, &beforeMap); err != nil {
		return nil, fmt.Errorf("unmarshal before: %w", err)
	}
	if err := json.Unmarshal(afterJSON, &afterMap); err != nil {
		return nil, fmt.Errorf("unmarshal after: %w", err)
	}

	var ops v1beta1.PatchRequest
	for key, afterVal := range afterMap {
		beforeVal, exists := beforeMap[key]
		if !exists || string(beforeVal) != string(afterVal) {
			var val interface{}
			if err := json.Unmarshal(afterVal, &val); err != nil {
				return nil, fmt.Errorf("unmarshal field %s: %w", key, err)
			}
			ops = append(ops, struct {
				Op    v1beta1.PatchRequestOp `json:"op"`
				Path  string                 `json:"path"`
				Value interface{}            `json:"value,omitempty"`
			}{
				Op:    v1beta1.Replace,
				Path:  prefix + "/" + key,
				Value: val,
			})
		}
	}
	return ops, nil
}

type UpdateStatusFn func(status *v1beta1.DeviceStatus) error

func (m *StatusManager) Update(ctx context.Context, updateFuncs ...UpdateStatusFn) (*v1beta1.DeviceStatus, error) {
	if m.managementClient == nil {
		return nil, fmt.Errorf("management client not set")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.collect(ctx); err != nil {
		return nil, err
	}

	for _, update := range updateFuncs {
		if err := update(m.device.Status); err != nil {
			return nil, err
		}
	}

	// TODO: handle retries

	if err := m.update(ctx); err != nil {
		return nil, err
	}

	return m.device.Status, nil
}

func SetDeviceSummary(summaryStatus v1beta1.DeviceSummaryStatus) UpdateStatusFn {
	return func(status *v1beta1.DeviceStatus) error {
		status.Summary.Status = summaryStatus.Status
		status.Summary.Info = summaryStatus.Info
		return nil
	}
}

func SetConfig(configStatus v1beta1.DeviceConfigStatus) UpdateStatusFn {
	return func(status *v1beta1.DeviceStatus) error {
		status.Config.RenderedVersion = configStatus.RenderedVersion
		return nil
	}
}

func SetCondition(condition v1beta1.Condition) UpdateStatusFn {
	return func(status *v1beta1.DeviceStatus) error {
		v1beta1.SetStatusCondition(&status.Conditions, condition)
		clearUpdateContext(status, condition)
		return nil
	}
}

func clearUpdateContext(deviceStatus *v1beta1.DeviceStatus, condition v1beta1.Condition) bool {
	if condition.Type != v1beta1.ConditionTypeDeviceUpdating || deviceStatus.UpdateContext == nil {
		return false
	}
	if condition.Status != v1beta1.ConditionStatusTrue && condition.Reason != string(v1beta1.UpdateStateUpdated) {
		return false
	}
	deviceStatus.UpdateContext = nil
	return true
}

func SetOSImage(osStatus v1beta1.DeviceOsStatus) UpdateStatusFn {
	return func(status *v1beta1.DeviceStatus) error {
		status.Os.Image = osStatus.Image
		status.Os.ImageDigest = osStatus.ImageDigest
		return nil
	}
}

type CollectorOpts struct {
	// Force forces the collection of status information from all exporters.
	Force bool
}

type CollectorOpt func(*CollectorOpts)

// WithForceCollect forces the collection of status information from all exporters.
func WithForceCollect() CollectorOpt {
	return func(o *CollectorOpts) {
		o.Force = true
	}
}
