package agentlink

import (
	"sync"

	"github.com/flightctl/flightctl/internal/agentlink/link"
	"github.com/google/uuid"
)

// Holder is this replica's table of the agent links its own process
// terminates.
//
// It answers one question and only one: does this process hold an open link
// for this device under exactly this linkId, and if so which endpoint is it?
// That is what lets a request resolved to this replica skip the forwarding hop
// entirely, and it is what lets a forwarded request fence against the exact
// connection it was resolved for.
//
// It is deliberately not a lifetime owner. Requests already running hold their
// own handles, so removing a link here never reaches them: the table gates new
// starts, exactly as the dispatch registration does, and a superseded link
// keeps serving what it already accepted.
type Holder struct {
	mu    sync.RWMutex
	links map[string]heldLink
}

type heldLink struct {
	linkID   string
	endpoint *link.Endpoint
}

// NewHolder returns an empty holder.
func NewHolder() *Holder {
	return &Holder{links: map[string]heldLink{}}
}

func holderKey(orgID uuid.UUID, deviceName string) string {
	return orgID.String() + "/" + deviceName
}

// Add records a link this process now terminates and returns the function
// that removes it.
//
// The newest link wins here exactly as it does in the dispatch registration.
// The returned remover is fenced on linkId, so a link closing after it has
// been replaced removes nothing and can never unregister its successor --
// which is what keeps a graceful handoff inside one process from leaving the
// device unreachable the moment the old connection drains.
func (h *Holder) Add(orgID uuid.UUID, deviceName, linkID string, endpoint *link.Endpoint) func() {
	key := holderKey(orgID, deviceName)

	h.mu.Lock()
	h.links[key] = heldLink{linkID: linkID, endpoint: endpoint}
	h.mu.Unlock()

	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if held, ok := h.links[key]; ok && held.linkID == linkID {
			delete(h.links, key)
		}
	}
}

// Lookup returns the endpoint for a device only when this process holds that
// device's link under exactly the given linkId.
//
// The linkId match is the fence. A registration naming a link this process
// once held, or holds no longer, must not resolve to whatever connection
// happens to be current now: that would start a request on a link it was never
// authorized against.
func (h *Holder) Lookup(orgID uuid.UUID, deviceName, linkID string) (*link.Endpoint, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	held, ok := h.links[holderKey(orgID, deviceName)]
	if !ok || held.linkID != linkID {
		return nil, false
	}
	return held.endpoint, true
}

// Len reports how many devices this process currently holds a link for.
func (h *Holder) Len() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.links)
}
