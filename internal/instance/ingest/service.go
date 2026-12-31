package ingest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	instancev1 "github.com/flightctl/flightctl/api/grpc/instance/v1"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"google.golang.org/protobuf/proto"
)

const (
	// MaxReportDevices is the maximum number of projections and tombstones in
	// one report.
	MaxReportDevices = 1000
	// MaxReportBytes is the maximum serialized size of one report.
	MaxReportBytes = 3 * 1024 * 1024
	// DefaultRemovalBatchSize bounds one background delete statement.
	DefaultRemovalBatchSize = 500
)

// Refusal reasons returned in DeviceResult.reason. They are stable,
// machine-readable codes; the human-readable detail is recorded in the
// refusal event on the parent.
const (
	ReasonNotGranted                  = "NotGranted"
	ReasonInvalidOrganization         = "InvalidOrganization"
	ReasonInvalidFingerprint          = "InvalidFingerprint"
	ReasonInvalidName                 = "InvalidName"
	ReasonInvalidLabels               = "InvalidLabels"
	ReasonInvalidProjection           = "InvalidProjection"
	ReasonForbiddenField              = "ForbiddenField"
	ReasonProjectionTooLarge          = "ProjectionTooLarge"
	ReasonSourceInstanceRequired      = "SourceInstanceRequired"
	ReasonSourceInstanceNotAuthorized = "SourceInstanceNotAuthorized"
	ReasonSourceOrgRequired           = "SourceOrgRequired"
	ReasonSourceOrgNotAuthorized      = "SourceOrgNotAuthorized"
	ReasonSourceOrgMismatch           = "SourceOrgMismatch"
	ReasonTombstoneNotAuthorized      = "TombstoneNotAuthorized"
)

var (
	// ErrChildIdentityRequired means the caller did not provide the identity
	// derived from the authenticated instance certificate.
	ErrChildIdentityRequired = errors.New("authenticated child identity is required")
	// ErrChildNotApproved means the reporting instance has not been approved.
	ErrChildNotApproved = errors.New("child instance is not approved")
	// ErrNilReport means the report payload is missing.
	ErrNilReport = errors.New("device report is required")
	// ErrReportTooLarge means the serialized report exceeds MaxReportBytes.
	ErrReportTooLarge = errors.New("device report exceeds 3 MiB")
	// ErrTooManyDevices means the report exceeds MaxReportDevices.
	ErrTooManyDevices = errors.New("device report exceeds 1000 items")
)

// Grant maps one child organization to a parent organization. It mirrors the
// grant stored by the instance service; names are never matched implicitly.
type Grant struct {
	ChildOrganization  string
	ParentOrganization string
	GrantID            string
}

// Descendant is an instance below the reporting child, as advertised in the
// child's Hello message. Organizations contains the organizations that report
// on that descendant; it may be empty when the child did not report them.
type Descendant struct {
	InstanceID    string
	Organizations []string
}

// Child is the authenticated reporting child and the state the parent has
// approved for it. InstanceID must come from the instance certificate, not
// from the report payload.
type Child struct {
	InstanceID  string
	Approved    bool
	Grants      []Grant
	Descendants []Descendant
}

func (c Child) grantFor(childOrg string) (Grant, bool) {
	for _, grant := range c.Grants {
		if grant.ChildOrganization == childOrg {
			return grant, true
		}
	}
	return Grant{}, false
}

func (c Child) descendant(instanceID string) (Descendant, bool) {
	for _, descendant := range c.Descendants {
		if descendant.InstanceID == instanceID {
			return descendant, true
		}
	}
	return Descendant{}, false
}

// ownsSource reports whether the child may write rows for the given source
// instance: its own devices and devices forwarded from reported descendants.
func (c Child) ownsSource(instanceID string) bool {
	if instanceID == c.InstanceID {
		return true
	}
	_, ok := c.descendant(instanceID)
	return ok
}

// resultIdentity is the part of a reported item that must be echoed in its
// DeviceResult so the child can match the acknowledgement to the exact token
// it sent, even when the same fingerprint is reported more than once.
type resultIdentity struct {
	fingerprint string
	name        string
	token       int64
}

func projectionIdentity(projection *instancev1.DeviceProjection) resultIdentity {
	fingerprint := strings.TrimSpace(projection.GetFingerprint())
	name := strings.TrimSpace(projection.GetName())
	if name == "" {
		name = fingerprint
	}
	return resultIdentity{
		fingerprint: fingerprint,
		name:        name,
		token:       projection.GetToken(),
	}
}

func tombstoneIdentity(tombstone *instancev1.DeviceTombstone) resultIdentity {
	fingerprint := strings.TrimSpace(tombstone.GetFingerprint())
	return resultIdentity{
		fingerprint: fingerprint,
		name:        fingerprint,
		token:       tombstone.GetToken(),
	}
}

// InventoryStore is the all_devices persistence used by ingestion. The
// federated device store implements it. No method touches the local devices
// table.
type InventoryStore interface {
	Upsert(ctx context.Context, device *model.FederatedDevice) error
	Find(ctx context.Context, orgID uuid.UUID, fingerprint string) (*model.FederatedDevice, error)
	Delete(ctx context.Context, orgID uuid.UUID, fingerprint string) (bool, error)
	ListOrganizationsBySourceInstance(ctx context.Context, instance string) ([]uuid.UUID, error)
	DeleteByInstanceBatch(ctx context.Context, orgID uuid.UUID, instance string, limit int) (int64, error)
	DeleteBySourceBatch(ctx context.Context, orgID uuid.UUID, instance, sourceOrg string, limit int) (int64, error)
}

// Service ingests child reports and removes inventory when a child or grant
// is removed.
type Service interface {
	IngestReport(ctx context.Context, child Child, report *instancev1.DeviceReport) (*instancev1.ReportAck, error)
	RemoveChild(ctx context.Context, instanceID string) error
	RemoveGrant(ctx context.Context, parentOrgID uuid.UUID, childInstanceID, childOrgID string) error
}

// Ingestor validates and applies child device reports.
type Ingestor struct {
	inventory InventoryStore
	events    events.Service
	log       logrus.FieldLogger
	now       func() time.Time
	remover   *Remover

	localInstanceID string
}

// Option configures an Ingestor.
type Option func(*Ingestor)

// WithClock overrides the clock used for last-received timestamps.
func WithClock(now func() time.Time) Option {
	return func(i *Ingestor) {
		if now != nil {
			i.now = now
		}
	}
}

// WithLocalInstanceID sets this parent's instance identity. A report that
// names the parent as a source is refused, which breaks forwarding loops.
func WithLocalInstanceID(instanceID string) Option {
	return func(i *Ingestor) {
		i.localInstanceID = strings.TrimSpace(instanceID)
	}
}

// WithRemovalBatchSize overrides the background delete batch size.
func WithRemovalBatchSize(size int) Option {
	return func(i *Ingestor) {
		if size > 0 {
			i.remover.batchSize = size
		}
	}
}

// NewIngestor creates a parent-side report ingestor. The inventory store must
// be the all_devices store; eventService may be nil to disable refusal events.
func NewIngestor(inventory InventoryStore, eventService events.Service, log logrus.FieldLogger, opts ...Option) (*Ingestor, error) {
	if inventory == nil {
		return nil, errors.New("federated inventory store is required")
	}
	if log == nil {
		log = logrus.New()
	}
	ingestor := &Ingestor{
		inventory: inventory,
		events:    eventService,
		log:       log,
		now:       func() time.Time { return time.Now().UTC() },
	}
	ingestor.remover = NewRemover(inventory, log, DefaultRemovalBatchSize)
	for _, opt := range opts {
		opt(ingestor)
	}
	return ingestor, nil
}

// New is an alias for NewIngestor.
func New(inventory InventoryStore, eventService events.Service, log logrus.FieldLogger, opts ...Option) (*Ingestor, error) {
	return NewIngestor(inventory, eventService, log, opts...)
}

// NewService is an alias for NewIngestor.
func NewService(inventory InventoryStore, eventService events.Service, log logrus.FieldLogger, opts ...Option) (*Ingestor, error) {
	return NewIngestor(inventory, eventService, log, opts...)
}

var _ Service = (*Ingestor)(nil)

// IngestReport validates one child report and applies it to all_devices.
// Report-level failures (missing authenticated identity, unapproved child,
// oversized report) return an error and write nothing. Item-level failures
// are returned in the acknowledgement while valid items commit.
func (i *Ingestor) IngestReport(ctx context.Context, child Child, report *instancev1.DeviceReport) (*instancev1.ReportAck, error) {
	if strings.TrimSpace(child.InstanceID) == "" {
		return nil, ErrChildIdentityRequired
	}
	if !child.Approved {
		return nil, ErrChildNotApproved
	}
	if report == nil {
		return nil, ErrNilReport
	}
	if proto.Size(report) > MaxReportBytes {
		return nil, ErrReportTooLarge
	}
	if len(report.GetDevices())+len(report.GetTombstones()) > MaxReportDevices {
		return nil, ErrTooManyDevices
	}

	i.log.WithFields(logrus.Fields{
		"report_id":    report.GetReportId(),
		"sequence":     report.GetSequence(),
		"instance":     child.InstanceID,
		"organization": report.GetOrganization(),
		"devices":      len(report.GetDevices()),
		"tombstones":   len(report.GetTombstones()),
	}).Debug("Received child device report")

	ack := &instancev1.ReportAck{
		ReportId: report.GetReportId(),
		Results:  make([]*instancev1.DeviceResult, 0, len(report.GetDevices())+len(report.GetTombstones())),
	}
	childOrg := strings.TrimSpace(report.GetOrganization())
	if childOrg == "" {
		// An empty report with no organization is the heartbeat. An item
		// without an organization can never be authorized.
		for _, projection := range report.GetDevices() {
			ack.Results = append(ack.Results, i.refuse(ctx, uuid.Nil, child, childOrg, projectionIdentity(projection), ReasonNotGranted, "report organization is required"))
		}
		for _, tombstone := range report.GetTombstones() {
			ack.Results = append(ack.Results, i.refuse(ctx, uuid.Nil, child, childOrg, tombstoneIdentity(tombstone), ReasonNotGranted, "report organization is required"))
		}
		return ack, nil
	}

	grant, granted := child.grantFor(childOrg)
	if !granted {
		for _, projection := range report.GetDevices() {
			ack.Results = append(ack.Results, i.refuse(ctx, uuid.Nil, child, childOrg, projectionIdentity(projection), ReasonNotGranted, "child organization is not granted"))
		}
		for _, tombstone := range report.GetTombstones() {
			ack.Results = append(ack.Results, i.refuse(ctx, uuid.Nil, child, childOrg, tombstoneIdentity(tombstone), ReasonNotGranted, "child organization is not granted"))
		}
		return ack, nil
	}

	parentOrgID, err := uuid.Parse(strings.TrimSpace(grant.ParentOrganization))
	if err != nil {
		return nil, fmt.Errorf("grant for child organization %q has invalid parent organization %q: %w", childOrg, grant.ParentOrganization, err)
	}

	for _, projection := range report.GetDevices() {
		result, err := i.ingestProjection(ctx, child, parentOrgID, childOrg, projection)
		if err != nil {
			return nil, err
		}
		ack.Results = append(ack.Results, result)
	}
	for _, tombstone := range report.GetTombstones() {
		result, err := i.ingestTombstone(ctx, child, parentOrgID, childOrg, tombstone)
		if err != nil {
			return nil, err
		}
		ack.Results = append(ack.Results, result)
	}
	return ack, nil
}

func (i *Ingestor) ingestProjection(ctx context.Context, child Child, parentOrgID uuid.UUID, childOrg string, projection *instancev1.DeviceProjection) (*instancev1.DeviceResult, error) {
	identity := projectionIdentity(projection)
	fingerprint := identity.fingerprint
	if err := validateFingerprint(fingerprint); err != nil {
		return i.refuse(ctx, parentOrgID, child, childOrg, identity, ReasonInvalidFingerprint, err.Error()), nil
	}
	name := identity.name
	if err := validateName(name); err != nil {
		return i.refuse(ctx, parentOrgID, child, childOrg, identity, ReasonInvalidName, err.Error()), nil
	}
	if err := i.validateSource(child, childOrg, projection.GetSourceInstance(), projection.GetSourceOrg()); err != nil {
		return i.refuse(ctx, parentOrgID, child, childOrg, identity, sourceReason(err), err.Error()), nil
	}

	device := &model.FederatedDevice{
		OrgID:          parentOrgID,
		Fingerprint:    fingerprint,
		Name:           name,
		SourceInstance: strings.TrimSpace(projection.GetSourceInstance()),
		SourceOrg:      strings.TrimSpace(projection.GetSourceOrg()),
		IsLocal:        false,
		Labels:         model.MakeJSONMap(copyLabels(projection.GetLabels())),
		LastReceivedAt: i.now().UTC(),
	}
	if err := validateLabels(device.Labels); err != nil {
		return i.refuse(ctx, parentOrgID, child, childOrg, identity, ReasonInvalidLabels, err.Error()), nil
	}
	if len(projection.GetStatusJson()) > 0 {
		device.Status = model.MakeJSONField(appendJSON(projection.GetStatusJson()))
	}
	if len(projection.GetFleetRefJson()) > 0 {
		device.FleetRef = model.MakeJSONField(appendJSON(projection.GetFleetRefJson()))
	}
	catalogRefs, err := joinReferenceRecords("catalog_refs", projection.GetCatalogRefsJson())
	if err != nil {
		return i.refuse(ctx, parentOrgID, child, childOrg, identity, ReasonInvalidProjection, err.Error()), nil
	}
	device.CatalogRefs = catalogRefs
	repositoryRefs, err := joinReferenceRecords("repository_refs", projection.GetRepositoryRefsJson())
	if err != nil {
		return i.refuse(ctx, parentOrgID, child, childOrg, identity, ReasonInvalidProjection, err.Error()), nil
	}
	device.RepositoryRefs = repositoryRefs

	if err := device.Validate(); err != nil {
		return i.refuse(ctx, parentOrgID, child, childOrg, identity, classifyProjectionError(err), err.Error()), nil
	}
	if err := i.inventory.Upsert(ctx, device); err != nil {
		return nil, fmt.Errorf("upsert device %s: %w", fingerprint, err)
	}
	return &instancev1.DeviceResult{
		Fingerprint: fingerprint,
		Status:      instancev1.ItemStatus_ITEM_STATUS_ACCEPTED,
		Token:       identity.token,
		Name:        identity.name,
	}, nil
}

func (i *Ingestor) ingestTombstone(ctx context.Context, child Child, parentOrgID uuid.UUID, childOrg string, tombstone *instancev1.DeviceTombstone) (*instancev1.DeviceResult, error) {
	identity := tombstoneIdentity(tombstone)
	fingerprint := identity.fingerprint
	if err := validateFingerprint(fingerprint); err != nil {
		return i.refuse(ctx, parentOrgID, child, childOrg, identity, ReasonInvalidFingerprint, err.Error()), nil
	}

	existing, err := i.inventory.Find(ctx, parentOrgID, fingerprint)
	if err != nil {
		return nil, fmt.Errorf("find tombstoned device %s: %w", fingerprint, err)
	}
	if existing != nil {
		// A child may only remove inventory it owns. Local rows and rows
		// owned by another child are never deleted by a tombstone.
		if existing.IsLocal || !child.ownsSource(existing.SourceInstance) ||
			(existing.SourceInstance == child.InstanceID && existing.SourceOrg != childOrg) {
			return i.refuse(ctx, parentOrgID, child, childOrg, identity, ReasonTombstoneNotAuthorized, "tombstone names a device owned by another source"), nil
		}
		if _, err := i.inventory.Delete(ctx, parentOrgID, fingerprint); err != nil {
			return nil, fmt.Errorf("delete device %s: %w", fingerprint, err)
		}
	}
	return &instancev1.DeviceResult{
		Fingerprint: fingerprint,
		Status:      instancev1.ItemStatus_ITEM_STATUS_ACCEPTED,
		Deleted:     true,
		Token:       identity.token,
		Name:        identity.name,
	}, nil
}

func (i *Ingestor) validateSource(child Child, childOrg, sourceInstance, sourceOrg string) error {
	sourceInstance = strings.TrimSpace(sourceInstance)
	sourceOrg = strings.TrimSpace(sourceOrg)
	if sourceInstance == "" {
		return &sourceError{reason: ReasonSourceInstanceRequired, message: "source_instance is required"}
	}
	if sourceOrg == "" {
		return &sourceError{reason: ReasonSourceOrgRequired, message: "source_org is required"}
	}
	if i.localInstanceID != "" && sourceInstance == i.localInstanceID {
		return &sourceError{reason: ReasonSourceInstanceNotAuthorized, message: "source_instance names the parent instance"}
	}
	if sourceInstance == child.InstanceID {
		if sourceOrg != childOrg {
			return &sourceError{reason: ReasonSourceOrgMismatch, message: "direct device source_org must be the reporting organization"}
		}
		return nil
	}
	descendant, ok := child.descendant(sourceInstance)
	if !ok {
		return &sourceError{reason: ReasonSourceInstanceNotAuthorized, message: "source_instance is not the reporting child or one of its descendants"}
	}
	if len(descendant.Organizations) > 0 && !contains(descendant.Organizations, sourceOrg) {
		return &sourceError{reason: ReasonSourceOrgNotAuthorized, message: "source_org is not an organization reported by the source instance"}
	}
	return nil
}

func (i *Ingestor) refuse(ctx context.Context, parentOrgID uuid.UUID, child Child, childOrg string, identity resultIdentity, reason, detail string) *instancev1.DeviceResult {
	i.log.WithFields(logrus.Fields{
		"instance":     child.InstanceID,
		"organization": childOrg,
		"fingerprint":  identity.fingerprint,
		"reason":       reason,
		"detail":       detail,
	}).Debug("Refused reported device")
	i.recordRefusal(ctx, parentOrgID, child, childOrg, identity.fingerprint, reason, detail)
	return &instancev1.DeviceResult{
		Fingerprint: identity.fingerprint,
		Status:      instancev1.ItemStatus_ITEM_STATUS_REFUSED,
		Reason:      reason,
		Token:       identity.token,
		Name:        identity.name,
	}
}

// RemoveChild schedules background removal of every all_devices row owned by
// the child. Local rows are never selected.
func (i *Ingestor) RemoveChild(_ context.Context, instanceID string) error {
	if strings.TrimSpace(instanceID) == "" {
		return errors.New("instance ID is required")
	}
	i.remover.EnqueueChild(instanceID)
	return nil
}

// RemoveGrant schedules background removal of the rows reported under one
// child organization grant.
func (i *Ingestor) RemoveGrant(_ context.Context, parentOrgID uuid.UUID, childInstanceID, childOrgID string) error {
	if strings.TrimSpace(childInstanceID) == "" {
		return errors.New("instance ID is required")
	}
	if strings.TrimSpace(childOrgID) == "" {
		return errors.New("child organization is required")
	}
	i.remover.EnqueueGrant(parentOrgID, childInstanceID, childOrgID)
	return nil
}

// ProcessRemovals drains the pending removal queue synchronously. Production
// callers use Remover.Run; tests use this to make removal deterministic.
func (i *Ingestor) ProcessRemovals(ctx context.Context) error {
	return i.remover.ProcessPending(ctx)
}

// RunRemovals processes background removals until ctx is cancelled.
func (i *Ingestor) RunRemovals(ctx context.Context) error {
	return i.remover.Run(ctx)
}

func copyLabels(labels map[string]string) map[string]string {
	if len(labels) == 0 {
		return nil
	}
	copied := make(map[string]string, len(labels))
	for key, value := range labels {
		copied[key] = value
	}
	return copied
}

func contains(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}
