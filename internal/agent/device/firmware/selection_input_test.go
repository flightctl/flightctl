package firmware

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	policy "github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/test/util/firmwarecatalog"
	"github.com/flightctl/flightctl/updaters/nvidia"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
)

type testEvidenceProbe struct {
	calls    int
	err      error
	evidence nvidia.PlatformEvidence
}

func (p *testEvidenceProbe) ReadFirmwareEvidence(context.Context, int64) (nvidia.PlatformEvidence, error) {
	p.calls++
	return p.evidence, p.err
}

func TestAttachSelectionInput(t *testing.T) {
	m, d, request := orinSelectionProtocolFixture(t)
	request.Identity.Action = phasePrepare
	request.Identity.ObservationDigest = ""
	request.Observation = nil
	invocation := phaseInvocation{request: request}
	spec := domain.FirmwareSpec{
		Updater: domain.FirmwareUpdaterSpec{Name: d.Name, Version: d.Version, Config: map[string]any{"value": 1.25, "intent": map[string]any{"profile": "fixture"}}},
	}
	probe := &testEvidenceProbe{evidence: nvidia.PlatformEvidence{DMI: "fixture"}}
	intent, err := json.Marshal(spec.Updater.Config["intent"])
	require.NoError(t, err)
	invocation.request.Identity.IntentDigest = policy.Hash(intent)
	got, err := attachOrinSelectionInput(t.Context(), invocation, spec, probe, d.Limits.MaxRequestBytes)
	require.NoError(t, err)
	validation, err := newPhaseValidationContext(m, d, got.request, nil)
	require.NoError(t, err)
	_, err = validation.encodeRequest()
	require.NoError(t, err)
	spec.RetryGeneration = ptr.To(int64(4))
	retry, err := attachOrinSelectionInput(t.Context(), invocation, spec, probe, d.Limits.MaxRequestBytes)
	require.NoError(t, err)
	require.Equal(t, got.request.Identity.IntentDigest, retry.request.Identity.IntentDigest)
	require.Equal(t, got.request.SelectionInput, retry.request.SelectionInput)

	probe.err = errors.New("canary-private-probe-data")
	_, err = attachOrinSelectionInput(t.Context(), invocation, spec, probe, d.Limits.MaxRequestBytes)
	require.ErrorContains(t, err, "EvidenceUnavailable")
	require.NotContains(t, err.Error(), "canary-private-probe-data")

	invocation.request.Identity.Action = phaseVerify
	_, err = attachOrinSelectionInput(t.Context(), invocation, spec, probe, d.Limits.MaxRequestBytes)
	require.ErrorContains(t, err, "FirmwareNotSupported")
	require.Equal(t, 3, probe.calls)
}

func TestAttachSelectionInputRejectsInvalidLocalInputs(t *testing.T) {
	for _, tc := range []struct {
		name             string
		edit             func(*phaseInvocation, *domain.FirmwareSpec, **testEvidenceProbe, *int64)
		combinedByteCeil bool
		wantError        string
	}{
		{name: "When selection input is enabled for verify it should reject", edit: func(call *phaseInvocation, _ *domain.FirmwareSpec, _ **testEvidenceProbe, _ *int64) {
			call.request.Identity.Action = phaseVerify
		}, wantError: "FirmwareNotSupported"},
		{name: "When an artifact source is attached it should reject", edit: func(call *phaseInvocation, _ *domain.FirmwareSpec, _ **testEvidenceProbe, _ *int64) {
			call.source = &phaseSource{}
		}, wantError: "FirmwareNotSupported"},
		{name: "When no evidence probe is provided it should reject", edit: func(_ *phaseInvocation, _ *domain.FirmwareSpec, probe **testEvidenceProbe, _ *int64) {
			*probe = nil
		}, wantError: "FirmwareNotSupported"},
		{name: "When the request ceiling is not positive it should reject", edit: func(_ *phaseInvocation, _ *domain.FirmwareSpec, _ **testEvidenceProbe, maxBytes *int64) {
			*maxBytes = 0
		}, wantError: "FirmwareNotSupported"},
		{name: "When the authorized updater name differs it should reject", edit: func(_ *phaseInvocation, spec *domain.FirmwareSpec, _ **testEvidenceProbe, _ *int64) {
			spec.Updater.Name = "other"
		}, wantError: "FirmwareNotSupported"},
		{name: "When the authorized updater version differs it should reject", edit: func(_ *phaseInvocation, spec *domain.FirmwareSpec, _ **testEvidenceProbe, _ *int64) {
			spec.Updater.Version = "other"
		}, wantError: "FirmwareNotSupported"},
		{name: "When updater configuration differs from its digest it should reject", edit: func(_ *phaseInvocation, spec *domain.FirmwareSpec, _ **testEvidenceProbe, _ *int64) {
			spec.Updater.Config = map[string]any{"value": 2.0}
		}, wantError: "AttemptStateUnavailable"},
		{name: "When the supplied intent digest differs it should reject", edit: func(call *phaseInvocation, _ *domain.FirmwareSpec, _ **testEvidenceProbe, _ *int64) {
			call.request.Identity.IntentDigest = policy.Hash([]byte("different intent"))
		}, wantError: "AttemptStateUnavailable"},
		{name: "When canonical intent exceeds its budget it should reject before probing", edit: func(_ *phaseInvocation, _ *domain.FirmwareSpec, _ **testEvidenceProbe, maxBytes *int64) {
			*maxBytes = 1
		}, wantError: "InvalidVersionConstraints"},
		{name: "When serialized evidence exceeds its budget it should reject", edit: func(_ *phaseInvocation, _ *domain.FirmwareSpec, probe **testEvidenceProbe, maxBytes *int64) {
			(*probe).evidence.DMI = strings.Repeat("x", 4096)
			*maxBytes = 2048
		}, wantError: "EvidenceUnavailable"},
		{name: "When the combined input wrapper exceeds its budget it should reject", combinedByteCeil: true, wantError: "EvidenceUnavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, descriptor, request := orinSelectionProtocolFixture(t)
			request.Identity.Action = phasePrepare
			request.Identity.ObservationDigest = ""
			request.Observation = nil
			request.Identity.IntentDigest = ""
			invocation := phaseInvocation{request: request}
			spec := domain.FirmwareSpec{
				Updater: domain.FirmwareUpdaterSpec{Name: descriptor.Name, Version: descriptor.Version, Config: map[string]any{"value": 1.25, "intent": map[string]any{"profile": "fixture"}}},
			}
			probe := &testEvidenceProbe{evidence: nvidia.PlatformEvidence{DMI: "fixture"}}
			maxBytes := descriptor.Limits.MaxRequestBytes
			if tc.edit != nil {
				tc.edit(&invocation, &spec, &probe, &maxBytes)
			}
			if tc.combinedByteCeil {
				intent, err := json.Marshal(spec.Updater.Config["intent"])
				require.NoError(t, err)
				evidence, err := json.Marshal(probe.evidence)
				require.NoError(t, err)
				maxBytes = int64(len(intent) + len(evidence))
			}
			var evidenceProbe orinFixtureEvidenceProbe = probe
			if probe == nil {
				evidenceProbe = nil
			}
			_, err := attachOrinSelectionInput(t.Context(), invocation, spec, evidenceProbe, maxBytes)
			require.ErrorContains(t, err, tc.wantError)
		})
	}
}

func TestSelectionFailureEvidence(t *testing.T) {
	for _, tc := range []struct{ raw, reason, component string }{
		{`{"reason":"NoCompatibleArtifact","component":"system"}`, "NoCompatibleArtifact", "system"},
		{`{"reason":"EvidenceUnavailable","raw":"canary-private-probe-data"}`, "FirmwareNotSupported", ""},
		{`{"reason":"canary-private-probe-data"}`, "FirmwareNotSupported", ""},
	} {
		err := orinSelectionFailure(phaseResult{Kind: phaseFailed, Evidence: json.RawMessage(tc.raw)})
		var failure *nvidia.SelectionError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, tc.reason, failure.Reason)
		require.Equal(t, tc.component, failure.Component)
		require.NotContains(t, err.Error(), "canary-private-probe-data")
	}
}

func TestPrepareSelectionRequiresApprovedCheckpointCapability(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		selfContainedCheckpoints bool
		wantError                string
	}{
		{name: "When native checkpoints are disabled it should fail closed", wantError: "FirmwareNotSupported"},
		{name: "When the approved descriptor is unavailable it should fail closed", selfContainedCheckpoints: true, wantError: "FirmwareNotSupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := phaseRunner{selfContainedCheckpoints: tc.selfContainedCheckpoints}
			_, err := prepareOrinFixture(t.Context(), &runner, phaseInvocation{}, domain.FirmwareSpec{}, nil)
			require.ErrorContains(t, err, tc.wantError)
		})
	}
}

func TestPrepareSelectionPropagatesLocalInputRejection(t *testing.T) {
	const schemaPath = "../../../../updaters/nvidia/schemas/v1"
	catalog, err := firmwarecatalog.NewOrin(os.DirFS(schemaPath))
	require.NoError(t, err)
	release := catalog.Releases[0]
	descriptor, err := json.Marshal(release)
	require.NoError(t, err)
	binding := policy.Binding{
		Name: release.Name, Version: release.Version, Descriptor: descriptor, DescriptorDigest: policy.Hash(descriptor),
	}
	call := phaseInvocation{binding: binding, request: phaseRequest{Identity: phaseIdentity{
		Protocol: SupportedProtocol, Action: phasePrepare, Name: release.Name, Version: release.Version,
	}}}
	runner := phaseRunner{selfContainedCheckpoints: true}

	_, err = prepareOrinFixture(t.Context(), &runner, call, domain.FirmwareSpec{}, nil)
	require.ErrorContains(t, err, "FirmwareNotSupported")
}

func orinSelectionProtocolFixture(t *testing.T) (*Manifest, *policy.ReleaseDescriptor, phaseRequest) {
	t.Helper()
	m, d, request := phaseProtocolFixture(t)
	schema := phaseSchemaFixture(`{"type":"object","additionalProperties":false,"required":["value","intent"],"properties":{"value":{"type":"number"},"intent":{"type":"object"}}}`)
	d.Schemas.Config = schema
	m.Schemas.Config = schema.Digest
	request.Identity.Schemas.Config = schema.Digest
	request.Config = []byte(`{"intent":{"profile":"fixture"},"value":1.25}`)
	request.Identity.ConfigDigest = policy.Hash(request.Config)
	return m, d, request
}
