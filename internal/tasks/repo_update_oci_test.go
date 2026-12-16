package tasks

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	deviceendpointservice "github.com/flightctl/flightctl/internal/service/deviceendpoint"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestRepositoryOCIChangeEndpoints(t *testing.T) {
	for _, tc := range []struct {
		name      string
		kind      domain.ResourceKind
		reason    domain.EventReason
		fields    []domain.ResourceUpdatedDetailsUpdatedFields
		old, next string
		want      []string
	}{
		{"when created use the new location", domain.RepositoryKind, domain.EventReasonResourceCreated, nil, "", "Quay.io:5000/one", []string{"quay.io:5000"}},
		{"when moved use both endpoints", domain.RepositoryKind, domain.EventReasonResourceUpdated, []domain.ResourceUpdatedDetailsUpdatedFields{domain.Spec}, "quay.io:5000/one", "quay.io:5001/two", []string{"quay.io:5000", "quay.io:5001"}},
		{"when namespaced use the one normalized endpoint", domain.RepositoryKind, domain.EventReasonResourceUpdated, []domain.ResourceUpdatedDetailsUpdatedFields{domain.Spec}, "index.docker.io/one", "docker.io/two", []string{"docker.io"}},
		{"when deleted use the former location", domain.RepositoryKind, domain.EventReasonResourceDeleted, nil, "quay.io:5000/one", "", []string{"quay.io:5000"}},
		{"when one location is malformed use the other", domain.RepositoryKind, domain.EventReasonResourceUpdated, []domain.ResourceUpdatedDetailsUpdatedFields{domain.Spec}, "/one", "quay.io:5001/two", []string{"quay.io:5001"}},
		{"when only labels change skip", domain.RepositoryKind, domain.EventReasonResourceUpdated, []domain.ResourceUpdatedDetailsUpdatedFields{domain.Labels}, "a.example", "b.example", nil},
		{"when a delete event has no details skip", domain.RepositoryKind, domain.EventReasonResourceDeleted, nil, "", "", nil},
		{"when a generic spec update has no OCI scopes skip", domain.RepositoryKind, domain.EventReasonResourceUpdated, []domain.ResourceUpdatedDetailsUpdatedFields{domain.Spec}, "", "", nil},
		{"when deletion failed skip", domain.RepositoryKind, domain.EventReasonResourceDeletionFailed, nil, "a.example", "", nil},
		{"when another kind changes skip", domain.DeviceKind, domain.EventReasonResourceCreated, nil, "", "b.example", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event := createTestEvent(tc.kind, tc.reason, "repo")
			if tc.old != "" || tc.next != "" {
				event.Details = &domain.EventDetails{}
				if tc.reason == domain.EventReasonResourceUpdated {
					require.NoError(t, event.Details.FromRepositoryUpdatedDetails(domain.RepositoryUpdatedDetails{
						UpdatedFields: tc.fields, PreviousOCIScope: lo.EmptyableToPtr(tc.old), NewOCIScope: lo.EmptyableToPtr(tc.next),
					}))
				} else {
					require.NoError(t, event.Details.FromRepositoryLifecycleDetails(domain.RepositoryLifecycleDetails{
						PreviousOCIScope: lo.EmptyableToPtr(tc.old), NewOCIScope: lo.EmptyableToPtr(tc.next),
					}))
				}
			} else if tc.reason == domain.EventReasonResourceUpdated {
				event.Details = createResourceUpdatedDetails(t, tc.fields...)
			}
			require.Equal(t, tc.want, repositoryOCIChangeEndpoints(event, logrus.New()))
		})
	}
}

func TestRepositoryOCIUpdatePagesEventsAndSignalsDeliveryFailure(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("delivery-error=%t", fail), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			targets, devices := deviceendpointservice.NewMockService(ctrl), deviceservice.NewMockService(ctrl)
			orgID := uuid.New()
			keys := []string{"quay.io:5000", "quay.io:5001"}
			names := make([]string, ociRepositoryTargetPageSize)
			for i := range names {
				names[i] = fmt.Sprintf("device-%03d", i)
			}
			var previousCtx context.Context
			checkContext := func(ctx context.Context) {
				_, bounded := ctx.Deadline()
				require.True(t, bounded)
				require.NoError(t, ctx.Err())
				if previousCtx != nil {
					require.ErrorIs(t, previousCtx.Err(), context.Canceled)
				}
				previousCtx = ctx
			}
			gomock.InOrder(
				targets.EXPECT().ListOCIDeviceNames(gomock.Any(), orgID, keys, "", ociRepositoryTargetPageSize).
					DoAndReturn(func(ctx context.Context, _ uuid.UUID, _ []string, _ string, _ int) ([]string, error) {
						checkContext(ctx)
						return names, nil
					}),
				targets.EXPECT().ListOCIDeviceNames(gomock.Any(), orgID, keys, names[len(names)-1], ociRepositoryTargetPageSize).
					DoAndReturn(func(ctx context.Context, _ uuid.UUID, _ []string, _ string, _ int) ([]string, error) {
						checkContext(ctx)
						return []string{"last"}, nil
					}),
			)
			var queued []string
			publishErr := errors.New("queue unavailable")
			devices.EXPECT().RequestOCIRepositoryReconcile(gomock.Any(), orgID, gomock.Any()).Times(len(names) + 1).
				DoAndReturn(func(ctx context.Context, _ uuid.UUID, name string) error {
					checkContext(ctx)
					queued = append(queued, name)
					if fail && name == "last" {
						return publishErr
					}
					return nil
				})
			err := repositoryOCIUpdate(context.Background(), orgID, keys, targets, devices)
			if fail {
				require.ErrorIs(t, err, publishErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, append(names, "last"), queued)
		})
	}
}
