package tasks

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/registryconfig"
	"github.com/flightctl/flightctl/internal/store/deviceendpoint"
	"github.com/google/uuid"
	"github.com/samber/lo"
)

type deviceEndpointRecorder interface {
	Begin(context.Context, uuid.UUID, *domain.Device, string, []string) (uuid.UUID, error)
	Record(context.Context, uuid.UUID, *domain.Device, string, uuid.UUID, []string, bool) error
}

func (t *DeviceRenderLogic) WithDeviceEndpointRecorder(recorder deviceEndpointRecorder) *DeviceRenderLogic {
	t.deviceEndpoints = recorder
	return t
}

func (t *deviceRenderState) seedRegistryEndpoints(ctx context.Context, spec *domain.DeviceSpec) error {
	if t.deviceEndpoints == nil {
		return nil
	}
	var seeds []string
	if spec != nil {
		var osImage string
		if spec.Os != nil && spec.Os.CatalogItemRef == nil {
			osImage = spec.Os.Image
		}
		needs, _ := t.collectRegistryPullNeeds(lo.FromPtr(spec.Applications), osImage, "", true)
		seeds, _ = endpointsFromPullNeeds(needs)
	}
	attempt, err := t.deviceEndpoints.Begin(ctx, t.orgId, t.device, deviceendpoint.OCI, seeds)
	if err != nil {
		return fmt.Errorf("seeding desired OCI endpoints: %w", err)
	}
	t.endpointAttempt = attempt
	return nil
}

func (t *deviceRenderState) stageRegistryEndpoints(ctx context.Context, needs []registryconfig.PullNeed, complete bool) error {
	if t.endpointAttempt == uuid.Nil {
		return nil
	}
	endpoints, parsed := endpointsFromPullNeeds(needs)
	if complete && parsed && !t.endpointDiscoveryIncomplete {
		// Keep the full set, including an empty set, for pruning after render acceptance.
		t.registryEndpointsToKeep = &endpoints
	}
	if len(endpoints) == 0 {
		return nil
	}
	if err := t.deviceEndpoints.Record(ctx, t.orgId, t.device, deviceendpoint.OCI, t.endpointAttempt, endpoints, false); err != nil {
		return fmt.Errorf("recording desired OCI endpoints: %w", err)
	}
	return nil
}

func (t *deviceRenderState) pruneRegistryEndpoints(ctx context.Context) error {
	if t.registryEndpointsToKeep == nil {
		return nil
	}
	if err := t.deviceEndpoints.Record(ctx, t.orgId, t.device, deviceendpoint.OCI, t.endpointAttempt, *t.registryEndpointsToKeep, true); err != nil {
		return fmt.Errorf("pruning stale OCI endpoints: %w", err)
	}
	return nil
}

func endpointsFromPullNeeds(needs []registryconfig.PullNeed) ([]string, bool) {
	endpoints := make(map[string]struct{})
	complete := true
	for _, need := range needs {
		endpoint, err := registryconfig.PullEndpoint(need)
		if err != nil {
			complete = false
			continue
		}
		endpoints[endpoint] = struct{}{}
	}
	return slices.Sorted(maps.Keys(endpoints)), complete
}
