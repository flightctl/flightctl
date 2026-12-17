package firmware

import (
	"context"
	"encoding/json"
	"errors"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
)

func orinSelectionIntent(spec api.FirmwareSpec) ([]byte, error) {
	return json.Marshal(spec.Updater.Config["intent"])
}

type orinEvidenceProbe interface {
	ReadFirmwareEvidence(ctx context.Context, maxBytes int64) (json.RawMessage, error)
}

func attachOrinSelectionInput(ctx context.Context, call phaseInvocation, spec api.FirmwareSpec, probe orinEvidenceProbe, maxBytes int64) (phaseInvocation, error) {
	id := &call.request.Identity
	if id.Action != phasePrepare || call.source != nil || probe == nil || maxBytes <= 0 ||
		spec.Updater.Name != id.Name || spec.Updater.Version != id.Version || len(spec.Validate(false)) != 0 {
		return phaseInvocation{}, errors.New("FirmwareNotSupported")
	}
	config, err := json.Marshal(spec.Updater.Config)
	if err != nil || policy.Hash(config) != id.ConfigDigest {
		return phaseInvocation{}, errors.New("AttemptStateUnavailable")
	}
	intent, err := orinSelectionIntent(spec)
	if err != nil || len(intent) == 0 || intent[0] != '{' || int64(len(intent)) >= maxBytes {
		return phaseInvocation{}, errors.New("InvalidVersionConstraints")
	}
	intentDigest := policy.Hash(intent)
	if id.IntentDigest != "" && id.IntentDigest != intentDigest {
		return phaseInvocation{}, errors.New("AttemptStateUnavailable")
	}
	evidenceBytes, err := probe.ReadFirmwareEvidence(ctx, maxBytes-int64(len(intent)))
	if err != nil || len(evidenceBytes) == 0 || evidenceBytes[0] != '{' || int64(len(evidenceBytes)) > maxBytes-int64(len(intent)) {
		return phaseInvocation{}, errors.New("EvidenceUnavailable")
	}
	data, err := json.Marshal(phaseSelectionInput{Intent: intent, Evidence: evidenceBytes})
	if err != nil || int64(len(data)) > maxBytes {
		return phaseInvocation{}, errors.New("EvidenceUnavailable")
	}
	id.IntentDigest = intentDigest
	id.SelectionInputDigest = policy.Hash(data)
	call.request.SelectionInput = data
	return call, nil
}
