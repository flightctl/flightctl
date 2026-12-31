package reporter

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	instancev1 "github.com/flightctl/flightctl/api/grpc/instance/v1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/instance/projection"
	instancestore "github.com/flightctl/flightctl/internal/store/instance"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

const (
	maxReportDevices = 1000
	maxReportBytes   = 3 * 1024 * 1024
	reportPageSize   = 1000
	maxRefusalDelay  = time.Hour
)

type pendingReportItem struct {
	fingerprint string
	name        string
	token       int64
	deleted     bool
}

type pendingReport struct {
	id           string
	sequence     uint64
	organization string
	orgID        uuid.UUID
	items        []pendingReportItem
	heartbeat    bool
	proto        *instancev1.DeviceReport
}

type reportRefusal struct {
	fingerprint  string
	token        int64
	attempts     int
	next         time.Time
	reason       string
	name         string
	organization string
}

func reportKey(orgID, fingerprint string) string {
	return orgID + "\x00" + fingerprint
}

// deviceReportStore returns the optional reporting persistence. The instance
// store implements it in production; keeping it optional preserves the
// heartbeat-only behavior of embedders that provide only identity state.
func (r *Reporter) deviceReportStore() instancestore.DeviceReportStore {
	if r.deps.ReportStore != nil {
		return r.deps.ReportStore
	}
	if store, ok := r.deps.Store.(instancestore.DeviceReportStore); ok {
		return store
	}
	return nil
}

// setGrants records the latest grant set and wakes the report loop so a new
// organization is reported without waiting for the next cadence.
func (r *Reporter) setGrants(grants *instancev1.GrantSet) {
	next := make(map[string]string)
	var revision uint64
	if grants != nil {
		revision = grants.GetRevision()
		for _, grant := range grants.GetGrants() {
			if grant == nil || grant.GetChildOrgId() == "" {
				continue
			}
			next[grant.GetChildOrgId()] = grant.GetParentOrgId()
		}
	}
	r.grantMu.Lock()
	r.grants = next
	r.grantRevision = revision
	r.grantMu.Unlock()
	select {
	case r.grantChanged <- struct{}{}:
	default:
	}
}

func (r *Reporter) grantedOrganizations() []string {
	r.grantMu.RLock()
	organizations := make([]string, 0, len(r.grants))
	for organization := range r.grants {
		organizations = append(organizations, organization)
	}
	r.grantMu.RUnlock()
	sort.Strings(organizations)
	return organizations
}

func (r *Reporter) nextSequence() uint64 {
	r.sequence++
	return r.sequence
}

func (r *Reporter) newHeartbeat() *pendingReport {
	id := uuid.NewString()
	sequence := r.nextSequence()
	return &pendingReport{
		id:        id,
		sequence:  sequence,
		heartbeat: true,
		proto: &instancev1.DeviceReport{
			ReportId: id,
			Sequence: sequence,
		},
	}
}

// buildDeviceReport builds one report for the first granted organization that
// has eligible dirty rows. It returns nil when there is nothing to send; the
// caller uses an empty report as the heartbeat in that case.
func (r *Reporter) buildDeviceReport(ctx context.Context, now time.Time) (*pendingReport, error) {
	store := r.deviceReportStore()
	if store == nil {
		return nil, nil
	}
	for _, organization := range r.grantedOrganizations() {
		orgID, err := uuid.Parse(organization)
		if err != nil {
			r.deps.Log.WithError(err).WithField("organization", organization).Warn("Skipping report for invalid granted organization")
			continue
		}
		report, err := r.buildOrganizationReport(ctx, store, orgID, organization, now)
		if err != nil {
			return nil, err
		}
		if report != nil {
			return report, nil
		}
	}
	return nil, nil
}

func (r *Reporter) buildOrganizationReport(ctx context.Context, store instancestore.DeviceReportStore, orgID uuid.UUID, organization string, now time.Time) (*pendingReport, error) {
	report := &pendingReport{
		id:           uuid.NewString(),
		sequence:     r.nextSequence(),
		organization: organization,
		orgID:        orgID,
	}
	protoReport := &instancev1.DeviceReport{
		ReportId:     report.id,
		Sequence:     report.sequence,
		Organization: organization,
	}

	estimatedSize := proto.Size(protoReport)
	after := ""
	for len(report.items) < maxReportDevices {
		states, err := store.ListDirtyDeviceReportStates(ctx, orgID, after, reportPageSize)
		if err != nil {
			return nil, err
		}
		if len(states) == 0 {
			break
		}
		for _, state := range states {
			after = state.Fingerprint
			if len(report.items) >= maxReportDevices {
				break
			}
			if !r.eligibleForReport(orgID, state, now) {
				continue
			}

			item, projection, tombstone, err := r.buildReportItem(ctx, store, orgID, organization, state)
			if err != nil {
				r.recordLocalRefusal(orgID, organization, state, err)
				continue
			}

			itemSize := 0
			if projection != nil {
				itemSize = proto.Size(projection)
			} else {
				itemSize = proto.Size(tombstone)
			}
			if estimatedSize+itemSize+16 > maxReportBytes {
				// Crossing the estimate is rare; check the exact serialized
				// size before deciding whether the item fits.
				candidate := proto.Clone(protoReport).(*instancev1.DeviceReport)
				if projection != nil {
					candidate.Devices = append(candidate.Devices, projection)
				} else {
					candidate.Tombstones = append(candidate.Tombstones, tombstone)
				}
				if proto.Size(candidate) > maxReportBytes {
					if len(report.items) == 0 {
						r.recordLocalRefusal(orgID, organization, state, fmt.Errorf("projection exceeds %d bytes", maxReportBytes))
						continue
					}
					break
				}
				protoReport = candidate
				estimatedSize = proto.Size(protoReport)
			} else {
				if projection != nil {
					protoReport.Devices = append(protoReport.Devices, projection)
				} else {
					protoReport.Tombstones = append(protoReport.Tombstones, tombstone)
				}
				estimatedSize += itemSize + 16
			}
			report.items = append(report.items, item)
		}
		if len(states) < reportPageSize {
			break
		}
	}

	if len(report.items) == 0 {
		return nil, nil
	}
	if size := proto.Size(protoReport); size > maxReportBytes {
		// The estimate is deliberately conservative. This is a final guard
		// for unusual protobuf varint boundaries.
		for len(report.items) > 0 && proto.Size(protoReport) > maxReportBytes {
			last := len(report.items) - 1
			removed := report.items[last]
			report.items = report.items[:last]
			if removed.deleted {
				protoReport.Tombstones = protoReport.Tombstones[:len(protoReport.Tombstones)-1]
			} else {
				protoReport.Devices = protoReport.Devices[:len(protoReport.Devices)-1]
			}
		}
		if len(report.items) == 0 {
			return nil, nil
		}
	}
	report.proto = protoReport
	return report, nil
}

func (r *Reporter) buildReportItem(ctx context.Context, store instancestore.DeviceReportStore, orgID uuid.UUID, organization string, state model.DeviceReportState) (pendingReportItem, *instancev1.DeviceProjection, *instancev1.DeviceTombstone, error) {
	item := pendingReportItem{
		fingerprint: state.Fingerprint,
		name:        state.Fingerprint,
		token:       state.CurrentToken,
		deleted:     state.Deleted,
	}
	if state.Deleted {
		return item, nil, &instancev1.DeviceTombstone{Fingerprint: state.Fingerprint}, nil
	}

	device, err := store.GetFederatedDevice(ctx, orgID, state.Fingerprint)
	if err != nil {
		return item, nil, nil, err
	}
	if device == nil {
		// The row disappeared after the dirty key was read. A tombstone is
		// safe: if the delete trigger advanced the token, the acknowledgement
		// CAS will not clear the newer state.
		item.deleted = true
		return item, nil, &instancev1.DeviceTombstone{Fingerprint: state.Fingerprint}, nil
	}

	projection, err := r.projectionBuilder().BuildDeviceProjection(device)
	if err != nil {
		return item, nil, nil, err
	}
	if device.IsLocal && r.instanceID != "" {
		// Local rows may have been projected before this instance had a
		// parent identity. The reporting child is always the owner of its
		// own devices on the wire.
		projection.SourceInstance = r.instanceID
		if projection.FleetRefJson != nil {
			projection.FleetRefJson = r.localFleetReference(projection.FleetRefJson)
		}
	}
	item.name = projection.GetName()
	return item, projection, nil, nil
}

func (r *Reporter) localFleetReference(raw []byte) []byte {
	var ref model.FederatedFleetRef
	if err := json.Unmarshal(raw, &ref); err != nil {
		return raw
	}
	if ref.SourceInstance != "" && ref.SourceInstance != projection.LocalInstance {
		return raw
	}
	ref.SourceInstance = r.instanceID
	updated, err := json.Marshal(ref)
	if err != nil {
		return raw
	}
	return updated
}

func (r *Reporter) projectionBuilder() *projection.Builder {
	r.projectionOnce.Do(func() {
		r.projection = projection.NewBuilder()
	})
	return r.projection
}

func (r *Reporter) eligibleForReport(orgID uuid.UUID, state model.DeviceReportState, now time.Time) bool {
	key := reportKey(orgID.String(), state.Fingerprint)
	refusal, ok := r.refusals[key]
	if !ok {
		return true
	}
	if refusal.token != state.CurrentToken {
		// A later device change makes the device eligible immediately.
		delete(r.refusals, key)
		return true
	}
	return !now.Before(refusal.next)
}

func (r *Reporter) recordLocalRefusal(orgID uuid.UUID, organization string, state model.DeviceReportState, reason error) {
	r.refusals[reportKey(orgID.String(), state.Fingerprint)] = &reportRefusal{
		fingerprint:  state.Fingerprint,
		token:        state.CurrentToken,
		attempts:     1,
		next:         r.deps.Clock.Now().Add(r.refusalDelay(1)),
		reason:       reason.Error(),
		name:         state.Fingerprint,
		organization: organization,
	}
}

func (r *Reporter) noteRefusal(orgID uuid.UUID, organization string, item pendingReportItem, name, reason string, now time.Time) {
	key := reportKey(orgID.String(), item.fingerprint)
	attempts := 1
	if previous, ok := r.refusals[key]; ok && previous.token == item.token {
		attempts = previous.attempts + 1
	}
	if name == "" {
		name = item.fingerprint
	}
	r.refusals[key] = &reportRefusal{
		fingerprint:  item.fingerprint,
		token:        item.token,
		attempts:     attempts,
		next:         now.Add(r.refusalDelay(attempts)),
		reason:       reason,
		name:         name,
		organization: organization,
	}
}

func (r *Reporter) refusalDelay(attempt int) time.Duration {
	base := r.cfg.ReportInterval
	if base <= 0 {
		base = defaultReportInterval
	}
	delay := base
	for i := 1; i < attempt; i++ {
		delay *= 2
		if delay >= maxRefusalDelay {
			return maxRefusalDelay
		}
	}
	if delay > maxRefusalDelay {
		return maxRefusalDelay
	}
	return delay
}

func (r *Reporter) applyReportAck(ctx context.Context, report *pendingReport, ack *instancev1.ReportAck, now time.Time) error {
	if report == nil || report.heartbeat {
		return nil
	}
	store := r.deviceReportStore()
	if store == nil {
		return nil
	}
	items := make(map[string]pendingReportItem, len(report.items))
	for _, item := range report.items {
		items[item.fingerprint] = item
	}
	for _, result := range ack.GetResults() {
		item, ok := items[result.GetFingerprint()]
		if !ok {
			continue
		}
		delete(items, result.GetFingerprint())

		switch result.GetStatus() {
		case instancev1.ItemStatus_ITEM_STATUS_ACCEPTED:
			if _, err := store.AcknowledgeDeviceReport(ctx, report.orgID, item.fingerprint, item.token); err != nil {
				return err
			}
			delete(r.refusals, reportKey(report.orgID.String(), item.fingerprint))
		case instancev1.ItemStatus_ITEM_STATUS_REFUSED, instancev1.ItemStatus_ITEM_STATUS_UNSPECIFIED:
			r.noteRefusal(report.orgID, report.organization, item, item.name, result.GetReason(), now)
		}
	}
	return nil
}

func (r *Reporter) applyRefusalState(state *model.InstanceExportState) {
	if state == nil {
		return
	}
	items := make([]domain.ParentConnectionRefusedItem, 0, len(r.refusals))
	for _, refusal := range r.refusals {
		next := refusal.next
		items = append(items, domain.ParentConnectionRefusedItem{
			Fingerprint:  refusal.fingerprint,
			Name:         refusal.name,
			Organization: refusal.organization,
			Reason:       refusal.reason,
			NextTryTime:  &next,
		})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Organization != items[j].Organization {
			return items[i].Organization < items[j].Organization
		}
		return items[i].Fingerprint < items[j].Fingerprint
	})
	state.RefusedItemCount = len(items)
	state.RefusedItems = model.JSONField[[]domain.ParentConnectionRefusedItem]{Data: items}
}
