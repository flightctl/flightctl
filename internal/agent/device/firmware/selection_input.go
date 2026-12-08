package firmware

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"regexp"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/firmwareupdater/nvidia"
)

// FirmwareEvidenceProbe reads a bounded snapshot from fixed, approved platform inputs.
type FirmwareEvidenceProbe interface {
	ReadFirmwareEvidence(ctx context.Context, maxBytes int64) (nvidia.PlatformEvidence, error)
}

func attachSelectionInput(ctx context.Context, call phaseInvocation, spec api.FirmwareSpec, probe FirmwareEvidenceProbe, maxBytes int64) (phaseInvocation, error) {
	id := &call.request.Identity
	if id.Action != phasePrepare || call.source != nil || probe == nil || maxBytes <= 0 ||
		spec.Updater.Name != id.Name || spec.Updater.Version != id.Version || len(spec.Validate(false)) != 0 {
		return phaseInvocation{}, &nvidia.SelectionError{Reason: "FirmwareNotSupported"}
	}
	config, err := json.Marshal(spec.Updater.Config)
	if err != nil || policy.Hash(config) != id.ConfigDigest {
		return phaseInvocation{}, &nvidia.SelectionError{Reason: "AttemptStateUnavailable"}
	}
	intent, err := json.Marshal(nvidia.SelectionIntent{Profile: spec.Profile, Components: spec.Components, Overlays: spec.Overlays})
	if err != nil || int64(len(intent)) >= maxBytes {
		return phaseInvocation{}, &nvidia.SelectionError{Reason: "InvalidVersionConstraints"}
	}
	intentDigest := policy.Hash(intent)
	if id.IntentDigest != "" && id.IntentDigest != intentDigest {
		return phaseInvocation{}, &nvidia.SelectionError{Reason: "AttemptStateUnavailable"}
	}
	evidence, err := probe.ReadFirmwareEvidence(ctx, maxBytes-int64(len(intent)))
	if err != nil {
		return phaseInvocation{}, &nvidia.SelectionError{Reason: "EvidenceUnavailable"}
	}
	evidenceBytes, err := json.Marshal(evidence)
	if err != nil || int64(len(evidenceBytes)) > maxBytes-int64(len(intent)) {
		return phaseInvocation{}, &nvidia.SelectionError{Reason: "EvidenceUnavailable"}
	}
	data, err := json.Marshal(phaseSelectionInput{Intent: intent, Evidence: evidenceBytes})
	if err != nil || int64(len(data)) > maxBytes {
		return phaseInvocation{}, &nvidia.SelectionError{Reason: "EvidenceUnavailable"}
	}
	id.IntentDigest = intentDigest
	id.SelectionInputDigest = policy.Hash(data)
	call.request.SelectionInput = data
	return call, nil
}

func (r *phaseRunner) prepareSelection(ctx context.Context, call phaseInvocation, spec api.FirmwareSpec, probe FirmwareEvidenceProbe) (phaseResult, error) {
	if !r.selfContainedCheckpoints {
		return phaseResult{}, &nvidia.SelectionError{Reason: "FirmwareNotSupported"}
	}
	descriptor, err := policy.DecodeDescriptor(call.binding)
	if err != nil {
		return phaseResult{}, &nvidia.SelectionError{Reason: "FirmwareNotSupported"}
	}
	call, err = attachSelectionInput(ctx, call, spec, probe, descriptor.Limits.MaxRequestBytes)
	if err != nil {
		return phaseResult{}, err
	}
	result, err := r.runPhase(ctx, call)
	if err != nil {
		return phaseResult{}, err
	}
	if failure := selectionFailure(result); failure != nil {
		evidence, err := json.Marshal(failure)
		if err != nil {
			evidence = []byte(`{"reason":"FirmwareNotSupported"}`)
		}
		return phaseResult{Identity: result.Identity, Kind: phaseFailed, Evidence: evidence}, failure
	}
	return result, nil
}

var downgradeMessage = regexp.MustCompile(`^in-band downgrade is unsupported: installed [0-9]{1,10}\.[0-9]{1,10}\.[0-9]{1,10}, maximum allowed [0-9]{1,10}\.[0-9]{1,10}\.[0-9]{1,10}$`)

func selectionFailure(result phaseResult) *nvidia.SelectionError {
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
