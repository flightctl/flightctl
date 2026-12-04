package agentlink

import (
	"encoding/json"
	"fmt"

	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/google/uuid"
)

// ForwardedRequest is one request on a replica's inbound request stream.
//
// It is internal plumbing between replicas and never reaches an agent. The
// requestId and the linkId both travel in it, and they are there for different
// reasons: the requestId so the response key is fully determined by the sender
// and both parties know the exact key before either waits on it, and the
// linkId so the owner can fence the request against the exact connection it
// was resolved for. Only the requestId ever appears on the agent-facing wire,
// as the envelope's id; the linkId stays internal.
type ForwardedRequest struct {
	RequestID        string            `json:"requestId"`
	OrgID            uuid.UUID         `json:"orgId"`
	DeviceName       string            `json:"deviceName"`
	LinkID           string            `json:"linkId"`
	ServingReplicaID string            `json:"servingReplicaId"`
	Method           string            `json:"method"`
	Params           json.RawMessage   `json:"params,omitempty"`
	Trace            map[string]string `json:"trace,omitempty"`
}

func (r ForwardedRequest) encode() ([]byte, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("encoding forwarded request %s: %w", r.RequestID, err)
	}
	return raw, nil
}

func decodeForwardedRequest(raw []byte) (*ForwardedRequest, error) {
	var req ForwardedRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, fmt.Errorf("decoding forwarded request: %w", err)
	}
	if req.RequestID == "" || req.DeviceName == "" || req.LinkID == "" {
		return nil, fmt.Errorf("decoding forwarded request: missing required field")
	}
	return &req, nil
}

// RecordKind distinguishes the records on a response key.
type RecordKind string

const (
	// RecordAccepted is the owner's internal acceptance record, written once
	// the claim is won and before any content exists.
	//
	// It is what lets the reader observe that an owner took responsibility,
	// and reading it is what stops the acceptance budget -- not the dispatch
	// lookup succeeding, and not the first content record. It is not atomic
	// with the send that follows it, and it never reaches the agent.
	RecordAccepted RecordKind = "accepted"
	// RecordRefused is the owner's report that it did not claim the request
	// and wrote nothing to any link.
	//
	// It is written only for a refusal the owner can prove is pre-accept. A
	// delivery that merely lost the claim to another delivery writes nothing
	// at all, because the winner owns this key and a refusal record there
	// would contradict the acceptance the reader is waiting for.
	RecordRefused RecordKind = "refused"
	// RecordData carries one content payload for the request.
	RecordData RecordKind = "data"
	// RecordResult fixes the request's outcome and is the terminal record.
	RecordResult RecordKind = "result"
)

// Record is one entry on a response key.
type Record struct {
	Kind RecordKind `json:"kind"`
	// Payload is set on a data record.
	Payload json.RawMessage `json:"payload,omitempty"`
	// Status is set on a result record and fixes the outcome.
	Status *protocol.Status `json:"status,omitempty"`
	// Message explains a refusal. It is diagnostic only.
	Message string `json:"message,omitempty"`
}

// Terminal reports whether this record fixes the request's outcome, after
// which no further record for it is meaningful.
func (r Record) Terminal() bool { return r.Kind == RecordResult }

func (r Record) encode() ([]byte, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("encoding %s record: %w", r.Kind, err)
	}
	return raw, nil
}

func decodeRecord(raw []byte) (*Record, error) {
	var rec Record
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("decoding response record: %w", err)
	}
	if rec.Kind == "" {
		return nil, fmt.Errorf("decoding response record: missing kind")
	}
	return &rec, nil
}

func responseKey(orgID uuid.UUID, deviceName, requestID string) string {
	k := kvstore.AgentLinkResponseKey{OrgID: orgID, DeviceName: deviceName, RequestID: requestID}
	return k.ComposeKey()
}

func requestStreamKey(replicaID string) string {
	k := kvstore.AgentLinkRequestStreamKey{ReplicaID: replicaID}
	return k.ComposeKey()
}
