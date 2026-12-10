package agentlink

import (
	"encoding/json"
	"fmt"

	"github.com/flightctl/flightctl/internal/agentlink/protocol"
	"github.com/flightctl/flightctl/internal/agentlink/wirepb"
	"github.com/flightctl/flightctl/internal/kvstore"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
)

// The stream between replicas is JSON and the agent-facing wire is not, so
// the two typed messages that cross it -- the request going out and each
// response coming back -- are rendered with protojson rather than re-modelled
// by hand. One schema, two encodings, translated here and nowhere else: a
// hand-written mirror of these messages is what would let the two
// representations drift apart without anything failing.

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
	RequestID        string    `json:"requestId"`
	OrgID            uuid.UUID `json:"orgId"`
	DeviceName       string    `json:"deviceName"`
	LinkID           string    `json:"linkId"`
	ServingReplicaID string    `json:"servingReplicaId"`
	// Request is the link request, including its arm and trace context,
	// rendered as JSON. It is the same message the link carries in binary.
	Request json.RawMessage `json:"request"`
}

// EncodeLinkRequest renders a link request for the forwarding stream.
func EncodeLinkRequest(req *wirepb.Request) (json.RawMessage, error) {
	raw, err := protojson.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encoding link request: %w", err)
	}
	return raw, nil
}

// LinkRequest reads the forwarded request back into the message the link
// sends. A request that does not read back is refused rather than forwarded
// as something else.
func (r ForwardedRequest) LinkRequest() (*wirepb.Request, error) {
	var req wirepb.Request
	if err := protojson.Unmarshal(r.Request, &req); err != nil {
		return nil, fmt.Errorf("decoding forwarded link request %s: %w", r.RequestID, err)
	}
	return &req, nil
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
	if req.RequestID == "" || req.DeviceName == "" || req.LinkID == "" || len(req.Request) == 0 {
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
	// RecordData carries one non-terminal response for the request.
	RecordData RecordKind = "data"
	// RecordResult fixes the request's outcome and is the terminal record.
	RecordResult RecordKind = "result"
)

// Record is one entry on a response key.
type Record struct {
	Kind RecordKind `json:"kind"`
	// Payload is set on a data record: the link's non-terminal response
	// rendered as JSON.
	Payload json.RawMessage `json:"payload,omitempty"`
	// Status is set on a result record and fixes the outcome.
	Status *Status `json:"status,omitempty"`
	// Message explains a refusal. It is diagnostic only.
	Message string `json:"message,omitempty"`
}

// Status is a request's terminal outcome as it travels between replicas.
//
// The code is carried by its schema name rather than its number, so a record
// stays readable in the key-value store and an unrecognised value cannot be
// mistaken for a defined outcome by arriving as a plausible integer.
type Status struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

// NewStatus renders an outcome for the response key.
func NewStatus(code protocol.Code, message string) *Status {
	return &Status{Code: protocol.CodeName(code), Message: message}
}

// ResultCode reads the outcome back. An unrecognised name is reported as the
// generic failure rather than guessed at: a code this replica does not know
// is one it cannot act on, and reading it as success would be worse than
// reporting a failure.
func (s *Status) ResultCode() protocol.Code {
	if s == nil {
		return protocol.CodeRetrievalFailed
	}
	for _, code := range protocol.DefinedCodes() {
		if protocol.CodeName(code) == s.Code {
			return code
		}
	}
	return protocol.CodeRetrievalFailed
}

// EncodeLinkResponse renders one non-terminal response for the response key.
func EncodeLinkResponse(resp *wirepb.Response) (json.RawMessage, error) {
	raw, err := protojson.Marshal(resp)
	if err != nil {
		return nil, fmt.Errorf("encoding link response: %w", err)
	}
	return raw, nil
}

// LinkResponse reads a data record back into the message the link sent.
func (r Record) LinkResponse() (*wirepb.Response, error) {
	var resp wirepb.Response
	if err := protojson.Unmarshal(r.Payload, &resp); err != nil {
		return nil, fmt.Errorf("decoding response record: %w", err)
	}
	return &resp, nil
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
