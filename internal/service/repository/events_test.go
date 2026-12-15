package repository

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
)

func TestRepositoryEventsPreserveOCIScopes(t *testing.T) {
	ctx, orgID := context.Background(), uuid.New()
	h, _, ev := newTestHandler()
	repo := newOciRepository(t, "repo", "quay.io:5000")
	repo.Metadata.Generation = lo.ToPtr(int64(1))
	spec, err := repo.Spec.AsOciRepoSpec()
	require.NoError(t, err)
	spec.Namespace = lo.ToPtr("team")
	auth := domain.OciAuth{}
	require.NoError(t, auth.FromDockerAuth(domain.DockerAuth{AuthType: domain.Docker, Username: "account-sentinel", Password: "secret-sentinel"}))
	spec.OciAuth = &auth
	require.NoError(t, repo.Spec.FromOciRepoSpec(spec))

	check := func(reason domain.EventReason, previous, next string) {
		t.Helper()
		require.Len(t, ev.created, 1)
		event := ev.created[0]
		require.Equal(t, reason, event.Reason)
		require.NotNil(t, event.Details)
		if reason == domain.EventReasonResourceUpdated {
			legacy, err := event.Details.AsResourceUpdatedDetails()
			require.NoError(t, err)
			if previous == "" && next == "" {
				require.Equal(t, domain.ResourceUpdated, legacy.DetailType)
				require.Equal(t, []domain.ResourceUpdatedDetailsUpdatedFields{domain.Labels}, legacy.UpdatedFields)
			} else {
				details, err := event.Details.AsRepositoryUpdatedDetails()
				require.NoError(t, err)
				require.Equal(t, domain.RepositoryUpdated, details.DetailType)
				require.Contains(t, legacy.UpdatedFields, domain.Spec)
				require.Equal(t, previous, lo.FromPtr(details.PreviousOCIScope))
				require.Equal(t, next, lo.FromPtr(details.NewOCIScope))
			}
		} else {
			details, err := event.Details.AsRepositoryLifecycleDetails()
			require.NoError(t, err)
			require.Equal(t, domain.RepositoryLifecycle, details.DetailType)
			require.Equal(t, previous, lo.FromPtr(details.PreviousOCIScope))
			require.Equal(t, next, lo.FromPtr(details.NewOCIScope))
			if reason == domain.EventReasonResourceCreated {
				require.Nil(t, details.PreviousOCIScope)
			} else {
				require.Nil(t, details.NewOCIScope)
			}
		}
		data, err := json.Marshal(event)
		require.NoError(t, err)
		require.NotContains(t, string(data), "account-sentinel")
		require.NotContains(t, string(data), "secret-sentinel")
		ev.created = nil
	}

	_, status := h.CreateRepository(ctx, orgID, repo)
	require.Equal(t, statusCreatedCode, status.Code)
	check(domain.EventReasonResourceCreated, "", "quay.io:5000/team")

	repo.Metadata.Generation = lo.ToPtr(int64(2))
	spec.Registry, spec.Namespace, spec.Repository = "quay.io:5001", nil, lo.ToPtr("other/app")
	require.NoError(t, repo.Spec.FromOciRepoSpec(spec))
	_, status = h.ReplaceRepository(ctx, orgID, "repo", repo)
	require.Equal(t, statusSuccessCode, status.Code)
	check(domain.EventReasonResourceUpdated, "quay.io:5000/team", "quay.io:5001/other/app")

	repo.Metadata.Labels = &map[string]string{"env": "test"}
	_, status = h.ReplaceRepository(ctx, orgID, "repo", repo)
	require.Equal(t, statusSuccessCode, status.Code)
	check(domain.EventReasonResourceUpdated, "", "")

	status = h.DeleteRepository(ctx, orgID, "repo")
	require.Equal(t, statusSuccessCode, status.Code)
	check(domain.EventReasonResourceDeleted, "quay.io:5001/other/app", "")
	status = h.DeleteRepository(ctx, orgID, "repo")
	require.Equal(t, statusSuccessCode, status.Code)
	require.Empty(t, ev.created)
}

func TestCallbackRepositoryUpdated(t *testing.T) {
	t.Run("When err is non-nil it should emit a failure event", func(t *testing.T) {
		h, _, ev := newTestHandler()
		h.callbackRepositoryUpdated(context.Background(), domain.RepositoryKind, uuid.New(), "r1", nil, nil, false, errors.New("boom"))
		require.Len(t, ev.created, 1)
		require.Equal(t, domain.EventReasonResourceUpdateFailed, ev.created[0].Reason)
	})

	t.Run("When created it should emit a resource-created event", func(t *testing.T) {
		h, _, ev := newTestHandler()
		repo := &domain.Repository{Metadata: domain.ObjectMeta{Name: lo.ToPtr("r1")}}
		h.callbackRepositoryUpdated(context.Background(), domain.RepositoryKind, uuid.New(), "r1", nil, repo, true, nil)
		require.Len(t, ev.created, 1)
		require.Equal(t, domain.EventReasonResourceCreated, ev.created[0].Reason)
	})

	t.Run("When the Accessible condition becomes true it should emit a RepositoryAccessible event", func(t *testing.T) {
		h, _, ev := newTestHandler()
		name := "r1"
		oldRepo := &domain.Repository{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(name)},
			Status: &domain.RepositoryStatus{Conditions: []domain.Condition{
				{Type: domain.ConditionTypeRepositoryAccessible, Status: domain.ConditionStatusFalse},
			}},
		}
		newRepo := &domain.Repository{
			Metadata: domain.ObjectMeta{Name: lo.ToPtr(name)},
			Status: &domain.RepositoryStatus{Conditions: []domain.Condition{
				{Type: domain.ConditionTypeRepositoryAccessible, Status: domain.ConditionStatusTrue},
			}},
		}
		h.callbackRepositoryUpdated(context.Background(), domain.RepositoryKind, uuid.New(), name, oldRepo, newRepo, false, nil)
		var reasons []domain.EventReason
		for _, e := range ev.created {
			reasons = append(reasons, e.Reason)
		}
		require.Contains(t, reasons, domain.EventReasonRepositoryAccessible)
	})
}
