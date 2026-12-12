package firmware

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"regexp"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/updaters/nvidia"
)

func prepareOrinFixture(ctx context.Context, r *phaseRunner, call phaseInvocation, spec api.FirmwareSpec, probe orinEvidenceProbe) (phaseResult, error) {
	if !r.selfContainedCheckpoints {
		return phaseResult{}, &nvidia.SelectionError{Reason: "FirmwareNotSupported"}
	}
	descriptor, err := policy.DecodeDescriptor(call.binding)
	if err != nil {
		return phaseResult{}, &nvidia.SelectionError{Reason: "FirmwareNotSupported"}
	}
	call, err = attachOrinSelectionInput(ctx, call, spec, probe, descriptor.Limits.MaxRequestBytes)
	if err != nil {
		return phaseResult{}, err
	}
	result, err := r.runPhase(ctx, call)
	if err != nil {
		return phaseResult{}, err
	}
	if failure := orinSelectionFailure(result); failure != nil {
		evidence, err := json.Marshal(failure)
		if err != nil {
			evidence = []byte(`{"reason":"FirmwareNotSupported"}`)
		}
		return phaseResult{Identity: result.Identity, Kind: phaseFailed, Evidence: evidence}, failure
	}
	return result, nil
}

var downgradeMessage = regexp.MustCompile(`^in-band downgrade is unsupported: installed [0-9]{1,10}\.[0-9]{1,10}\.[0-9]{1,10}, maximum allowed [0-9]{1,10}\.[0-9]{1,10}\.[0-9]{1,10}$`)

func orinSelectionFailure(result phaseResult) *nvidia.SelectionError {
	if result.Kind != phaseFailed {
		return nil
	}
	var detail nvidia.SelectionError
	if err := jsonv2.Unmarshal(result.Evidence, &detail, jsonv2.RejectUnknownMembers(true)); err != nil {
		return &nvidia.SelectionError{Reason: "FirmwareNotSupported"}
	}
	switch detail.Reason {
	case "InvalidVersionConstraints", "NoCompatibleArtifact", "AmbiguousArtifact",
		"FirmwareNotSupported", "EvidenceUnavailable", "AttemptStateUnavailable":
	default:
		return &nvidia.SelectionError{Reason: "FirmwareNotSupported"}
	}
	if detail.Reason != "NoCompatibleArtifact" || !downgradeMessage.MatchString(detail.Message) {
		detail.Message = ""
	}
	sanitized := detail.Sanitized()
	return &sanitized
}
