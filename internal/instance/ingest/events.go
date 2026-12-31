package ingest

import (
	"context"
	"fmt"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/org"
	"github.com/google/uuid"
)

const instanceResourceKind domain.ResourceKind = "Instance"

// recordRefusal writes a per-device refusal event. The event carries the
// reporting instance, organization, fingerprint, and reason; it never carries
// the rejected payload. When no grant maps the child organization, the event
// is written to the default organization, like other instance events.
func (i *Ingestor) recordRefusal(ctx context.Context, parentOrgID uuid.UUID, child Child, childOrg, fingerprint, reason, detail string) {
	if i.events == nil {
		return
	}
	if parentOrgID == uuid.Nil {
		parentOrgID = org.DefaultID
	}
	message := fmt.Sprintf("Device %q reported by instance %q for organization %q was refused: %s",
		fingerprint, child.InstanceID, childOrg, reason)
	if detail != "" && detail != reason {
		message += ": " + detail
	}
	event := domain.GetBaseEvent(ctx, instanceResourceKind, child.InstanceID, domain.EventReasonInstanceDeviceRefused, message, nil)
	i.events.CreateEvent(ctx, parentOrgID, event)
}
