package firmware

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/firmwareupdater/nvidia"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
)

type testEvidenceProbe struct {
	calls int
	err   error
}

func (p *testEvidenceProbe) ReadFirmwareEvidence(context.Context, int64) (nvidia.PlatformEvidence, error) {
	p.calls++
	return nvidia.PlatformEvidence{DMI: "fixture"}, p.err
}

func TestAttachSelectionInput(t *testing.T) {
	m, d, request := phaseProtocolFixture(t)
	request.Identity.Action = phasePrepare
	request.Identity.ObservationDigest = ""
	request.Observation = nil
	invocation := phaseInvocation{request: request}
	spec := api.FirmwareSpec{
		Profile: "fixture", Updater: api.FirmwareUpdaterSpec{Name: d.Name, Version: d.Version, Config: map[string]any{"value": 1.25}},
		Components: []api.FirmwareComponentSpec{{Name: "system", Version: api.FirmwareVersionConstraints{Latest: ptr.To(true)}}},
		Overlays:   []api.FirmwareOverlaySpec{},
	}
	probe := &testEvidenceProbe{}
	got, err := attachSelectionInput(t.Context(), invocation, spec, probe, d.Limits.MaxRequestBytes)
	require.NoError(t, err)
	validation, err := newPhaseValidationContext(m, d, got.request, nil)
	require.NoError(t, err)
	_, err = validation.encodeRequest()
	require.NoError(t, err)
	spec.RetryGeneration = ptr.To(int64(4))
	retry, err := attachSelectionInput(t.Context(), invocation, spec, probe, d.Limits.MaxRequestBytes)
	require.NoError(t, err)
	require.Equal(t, got.request.Identity.IntentDigest, retry.request.Identity.IntentDigest)
	require.Equal(t, got.request.SelectionInput, retry.request.SelectionInput)

	probe.err = errors.New("canary-private-probe-data")
	_, err = attachSelectionInput(t.Context(), invocation, spec, probe, d.Limits.MaxRequestBytes)
	require.ErrorContains(t, err, "EvidenceUnavailable")
	require.NotContains(t, err.Error(), "canary-private-probe-data")

	invocation.request.Identity.Action = phaseVerify
	_, err = attachSelectionInput(t.Context(), invocation, spec, probe, d.Limits.MaxRequestBytes)
	require.ErrorContains(t, err, "FirmwareNotSupported")
	require.Equal(t, 3, probe.calls)
}

func TestSelectionFailureEvidence(t *testing.T) {
	for _, tc := range []struct{ raw, reason, component string }{
		{`{"reason":"NoCompatibleArtifact","component":"system"}`, "NoCompatibleArtifact", "system"},
		{`{"reason":"EvidenceUnavailable","raw":"canary-private-probe-data"}`, "FirmwareNotSupported", ""},
		{`{"reason":"canary-private-probe-data"}`, "FirmwareNotSupported", ""},
	} {
		err := selectionFailure(phaseResult{Kind: phaseFailed, Evidence: json.RawMessage(tc.raw)})
		var failure *nvidia.SelectionError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, tc.reason, failure.Reason)
		require.Equal(t, tc.component, failure.Component)
		require.NotContains(t, err.Error(), "canary-private-probe-data")
	}
}
