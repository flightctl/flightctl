package protocol

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
)

// The protobuf decoder resolves two things silently that this profile must
// not resolve silently.
//
// A oneof encoded with more than one arm set keeps the last arm on the wire
// and discards the others, so a sender that set both a journal source and a
// file source would have one of them erased and the receiver would act on a
// request the sender never made. And an unrecognised field number is retained
// as an opaque unknown field, so a request naming an operation this build does
// not implement would decode as a request naming no operation at all.
//
// Both are decided here, on the encoded bytes, before the decode runs. The
// walk is driven by a fixed description of the schema rather than by
// reflection over the parsed message, because the facts it needs -- how many
// arms were on the wire, and which numbers were present -- do not survive the
// decode.

// shape describes one message type: the field numbers it defines, which of
// those carry nested messages, and which groups of them are mutually
// exclusive.
type shape struct {
	name   string
	known  map[protowire.Number]bool
	nested map[protowire.Number]*shape
	unions []union
	// armsAreOpen marks a message whose unrecognised field numbers are future
	// arms rather than malformed members. Only the two variant carriers are
	// open: everywhere else an unknown number is a member this profile never
	// defined.
	armsAreOpen bool
}

type union struct {
	name string
	arms []protowire.Number
}

func numbers(ns ...protowire.Number) map[protowire.Number]bool {
	m := make(map[protowire.Number]bool, len(ns))
	for _, n := range ns {
		m[n] = true
	}
	return m
}

// The schema as this build implements it. Field numbers are part of the wire
// contract, so they are written out here rather than derived: a number that
// changed meaning would be a new subprotocol token, not a new entry.
var (
	fileParamsShape = &shape{
		name:  "file",
		known: numbers(1),
	}

	journalParamsShape = &shape{
		name:  "journal",
		known: numbers(1, 2, 3, 4, 5, 6),
		unions: []union{
			{name: "since", arms: []protowire.Number{4, 5}},
		},
	}

	logRequestShape = &shape{
		name:  "log",
		known: numbers(1, 2, 3, 4, 5, 6),
		nested: map[protowire.Number]*shape{
			1: journalParamsShape,
			2: fileParamsShape,
		},
		unions: []union{
			{name: "source", arms: []protowire.Number{1, 2}},
		},
	}

	traceContextShape = &shape{
		name:  "trace",
		known: numbers(1, 2),
	}

	requestShape = &shape{
		name:  "request",
		known: numbers(1, 2),
		nested: map[protowire.Number]*shape{
			1: traceContextShape,
			2: logRequestShape,
		},
		unions: []union{
			{name: "kind", arms: []protowire.Number{2}},
		},
		armsAreOpen: true,
	}

	resultShape = &shape{
		name:  "result",
		known: numbers(1, 2),
	}

	logResponseShape = &shape{
		name:  "log",
		known: numbers(1, 2, 3, 4),
	}

	responseShape = &shape{
		name:  "response",
		known: numbers(1, 2),
		nested: map[protowire.Number]*shape{
			1: resultShape,
			2: logResponseShape,
		},
		unions: []union{
			{name: "kind", arms: []protowire.Number{1, 2}},
		},
		armsAreOpen: true,
	}

	cancelShape = &shape{
		name:  "cancel",
		known: numbers(1, 2),
	}

	envelopeShape = &shape{
		name:  "envelope",
		known: numbers(1, 2, 3, 4, 5),
		nested: map[protowire.Number]*shape{
			3: requestShape,
			4: responseShape,
			5: cancelShape,
		},
		unions: []union{
			{name: "body", arms: []protowire.Number{3, 4, 5}},
		},
	}
)

// wireReport is what the walk found. Each finding is reported rather than
// acted on here, because the same structural fault is scoped differently
// depending on where it sits: one in the envelope's own body leaves the
// message unattributable, while one inside a request body fails only that
// request.
type wireReport struct {
	// bodyArms counts the envelope body arms present, so a body that is absent
	// entirely is distinguishable from one present exactly once and from a
	// conflict.
	bodyArms int
	// conflict is the first union conflict found, including one in the
	// envelope's own body.
	conflict string
	// conflictInBody marks a conflict that sits in the envelope's body arm,
	// which leaves the message unattributable.
	conflictInBody bool
	// futureRequestArm is set when the request carried exactly one
	// unrecognised field number and no recognised arm.
	futureRequestArm bool
	// futureResponseArm is set when the response carried exactly one
	// unrecognised field number and no recognised arm.
	futureResponseArm bool
	// malformed is the first member fault that is neither of the above.
	malformed string
	// malformedInEnvelope marks a member fault in the envelope itself rather
	// than inside one of its bodies, which leaves the message unattributable.
	malformedInEnvelope bool
}

func (r *wireReport) ok() bool { return r.conflict == "" && r.malformed == "" }

// unattributable reports whether the fault found leaves the message with no
// request it could be charged to.
func (r *wireReport) unattributable() bool {
	return r.conflictInBody || (r.malformed != "" && r.malformedInEnvelope)
}

// inspectEnvelope walks the encoded envelope and reports what the decoder
// would have resolved on its own.
//
// A parse fault is reported as a malformed finding rather than an error
// value: the bytes are not a protobuf message at all, which the caller scopes
// to the link.
func inspectEnvelope(msg []byte) *wireReport {
	report := &wireReport{}
	walk(msg, envelopeShape, envelopeShape.name, report)
	return report
}

// walk consumes one encoded message and records its findings.
//
// The scan runs before any recursion so a conflict in this message is
// reported ahead of anything inside the arms it was choosing between.
// Recursion is bounded by the shape tree, which is finite and acyclic, so a
// deeply nested input cannot drive it further than the schema goes.
func walk(b []byte, s *shape, path string, report *wireReport) {
	atEnvelope := s == envelopeShape
	setMalformed := func(detail string) {
		if report.malformed == "" {
			report.malformed = detail
			report.malformedInEnvelope = atEnvelope
		}
	}
	seen := make(map[protowire.Number]int, len(s.known))
	payloads := make(map[protowire.Number][]byte, len(s.nested))
	var unknown []protowire.Number

	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			setMalformed(fmt.Sprintf("%s is not a well-formed protobuf message", path))
			return
		}
		b = b[n:]

		if typ == protowire.StartGroupType || typ == protowire.EndGroupType {
			// Groups are a proto2 encoding this schema never emits. Rejecting
			// them keeps the walk from tracking group nesting to stay aligned.
			setMalformed(fmt.Sprintf("%s member %d uses the group encoding", path, num))
			return
		}

		value, n := consumeValue(b, typ)
		if n < 0 {
			setMalformed(fmt.Sprintf("%s carries a truncated member %d", path, num))
			return
		}
		b = b[n:]

		if !s.known[num] {
			unknown = append(unknown, num)
			continue
		}
		seen[num]++

		if _, nested := s.nested[num]; nested {
			if typ != protowire.BytesType {
				setMalformed(fmt.Sprintf("%s member %d is not a length-delimited message", path, num))
				return
			}
			// Keep the last occurrence: a repeated arm is already a conflict,
			// and a repeated non-arm message member is rejected below.
			payloads[num] = value
		}
	}

	for _, u := range s.unions {
		present := 0
		for _, arm := range u.arms {
			present += seen[arm]
		}
		if atEnvelope && u.name == "body" {
			report.bodyArms = present
		}
		if present > 1 {
			report.conflict = fmt.Sprintf("%s sets more than one %q arm", path, u.name)
			report.conflictInBody = atEnvelope
			return
		}
	}

	if len(unknown) > 0 {
		if !s.armsAreOpen {
			setMalformed(fmt.Sprintf("%s carries %s", path, describeUnknown(unknown)))
			return
		}
		// A future arm is tolerated only when it is the whole story: exactly
		// one unrecognised number and no recognised arm beside it. Anything
		// else is ambiguous about which operation was meant, and an ambiguous
		// message is refused rather than guessed.
		recognised := 0
		for _, u := range s.unions {
			for _, arm := range u.arms {
				recognised += seen[arm]
			}
		}
		if len(unknown) != 1 || recognised != 0 {
			setMalformed(fmt.Sprintf("%s carries %s beside its arm", path, describeUnknown(unknown)))
			return
		}
		switch s {
		case requestShape:
			report.futureRequestArm = true
		case responseShape:
			report.futureResponseArm = true
		}
		return
	}

	for num, child := range s.nested {
		payload, ok := payloads[num]
		if !ok {
			continue
		}
		walk(payload, child, path+"."+child.name, report)
		if !report.ok() {
			return
		}
	}
}

func describeUnknown(unknown []protowire.Number) string {
	parts := make([]string, 0, len(unknown))
	for _, n := range unknown {
		parts = append(parts, itoa(int64(n)))
	}
	if len(parts) == 1 {
		return "unknown member " + parts[0]
	}
	return "unknown members " + strings.Join(parts, ", ")
}

// consumeValue reads one field value and returns its payload. Only the
// length-delimited payload is used by the walk; the other wire types are
// consumed so the scan stays aligned.
func consumeValue(b []byte, typ protowire.Type) ([]byte, int) {
	switch typ {
	case protowire.BytesType:
		return protowire.ConsumeBytes(b)
	case protowire.VarintType:
		_, n := protowire.ConsumeVarint(b)
		return nil, n
	case protowire.Fixed32Type:
		_, n := protowire.ConsumeFixed32(b)
		return nil, n
	case protowire.Fixed64Type:
		_, n := protowire.ConsumeFixed64(b)
		return nil, n
	default:
		return nil, -1
	}
}
