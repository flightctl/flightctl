package repository

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/service/events"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

const seedRegistry = "registry.redhat.io"
const seedName = "installation-registry-redhat-io"

var seedAuth = domain.DockerAuth{AuthType: domain.OciAuthTypeDocker, Username: "seed-user", Password: "seed-secret"}

func TestSeedInstallationRegistryCreation(t *testing.T) {
	ctx, orgID := context.Background(), uuid.New()
	h, _, ev := newTestHandler()
	registries := []string{seedRegistry, "registry.example.com", "registry.example.com:5000", "registry-example.com:5000"}
	names := map[string]string{}
	for _, registry := range registries {
		require.NoError(t, h.SeedInstallationRegistry(ctx, orgID, registry, seedAuth))
	}
	repos, status := h.ListRepositories(ctx, orgID, domain.ListRepositoriesParams{})
	require.Equal(t, statusSuccessCode, status.Code)
	require.Len(t, repos.Items, len(registries))
	for _, repo := range repos.Items {
		spec, err := repo.Spec.AsOciRepoSpec()
		require.NoError(t, err)
		name := lo.FromPtr(repo.Metadata.Name)
		require.Regexp(t, `^[a-z][a-z0-9-]{0,61}[a-z0-9]$`, name)
		require.Contains(t, registries, spec.Registry)
		require.Equal(t, spec.Registry, lo.FromPtr(repo.Metadata.Annotations)[domain.RepositoryAnnotationInstallationSeed])
		require.Equal(t, domain.OciRepoSpecTypeOci, spec.Type)
		require.Equal(t, lo.ToPtr(domain.OciRepoAccessModeRead), spec.AccessMode)
		require.Equal(t, lo.ToPtr(true), spec.DevicePullAccess)
		require.Nil(t, spec.Namespace)
		require.Nil(t, spec.Repository)
		require.NotNil(t, spec.OciAuth)
		credential, err := spec.OciAuth.AsDockerAuth()
		require.NoError(t, err)
		require.Equal(t, seedAuth, credential)
		names[spec.Registry] = name
	}
	require.Len(t, names, len(registries))
	require.Equal(t, seedName, names[seedRegistry])
	require.Len(t, ev.created, len(registries))
	for _, event := range ev.created {
		require.Equal(t, domain.EventReasonResourceCreated, event.Reason)
		assertSeedEventHasNoAuth(t, event)
	}

	for _, registry := range registries {
		name := names[registry]
		require.Equal(t, statusSuccessCode, h.DeleteRepository(ctx, orgID, name).Code)
		require.NoError(t, h.SeedInstallationRegistry(ctx, orgID, registry, seedAuth))
		_, status := h.GetRepository(ctx, orgID, name)
		require.Equal(t, statusSuccessCode, status.Code)
	}
}

func TestCreateInstallationRegistrySeed(t *testing.T) {
	for _, tc := range []struct {
		name       string
		occupied   bool
		markedSeed bool
	}{
		{name: "When the name is free it should create a device-deliverable seed"},
		{name: "When a modified seed occupies the name it should preserve the resource", occupied: true, markedSeed: true},
		{name: "When an ordinary Repository occupies the name it should preserve the resource", occupied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, orgID := t.Context(), uuid.New()
			store := newFakeRepositoryStore()
			ev := &fakeEventsService{}
			h := NewServiceHandler(seedReadErrorStore{store, errors.New("unexpected read")}, ev, logrus.New())
			var expected *domain.Repository
			if tc.occupied {
				repo := existingInstallationSeed(t, seedRegistry)
				repo.Metadata.ResourceVersion = lo.ToPtr("12")
				if !tc.markedSeed {
					repo.Metadata.Annotations = nil
				}
				spec, err := repo.Spec.AsOciRepoSpec()
				require.NoError(t, err)
				spec.DevicePullAccess = lo.ToPtr(false)
				var editedAuth domain.OciAuth
				require.NoError(t, editedAuth.FromDockerAuth(domain.DockerAuth{AuthType: domain.OciAuthTypeDocker, Username: "edited", Password: "edited-secret"}))
				spec.OciAuth = &editedAuth
				require.NoError(t, repo.Spec.FromOciRepoSpec(spec))
				expected = &repo
				_, err = store.Create(ctx, orgID, &repo)
				require.NoError(t, err)
			}

			require.NoError(t, h.CreateInstallationRegistrySeed(ctx, orgID, seedRegistry, seedAuth))
			stored, err := store.Get(ctx, orgID, seedName)
			require.NoError(t, err)
			if tc.occupied {
				require.Equal(t, expected, stored)
				require.Empty(t, ev.created)
				return
			}
			expectedSeed := existingInstallationSeed(t, seedRegistry)
			spec, err := expectedSeed.Spec.AsOciRepoSpec()
			require.NoError(t, err)
			spec.DevicePullAccess = lo.ToPtr(true)
			spec.AccessMode = lo.ToPtr(domain.OciRepoAccessModeRead)
			require.NoError(t, expectedSeed.Spec.FromOciRepoSpec(spec))
			require.Equal(t, expectedSeed, *stored)
			require.Len(t, ev.created, 1)
			require.Equal(t, domain.EventReasonResourceCreated, ev.created[0].Reason)
			assertSeedEventHasNoAuth(t, ev.created[0])
		})
	}
}

func TestCreateInstallationRegistrySeedWriteFailure(t *testing.T) {
	ctx, orgID := t.Context(), uuid.New()
	stored := newFakeRepositoryStore()
	ev := &fakeEventsService{}
	h := NewServiceHandler(seedWriteErrorStore{fakeRepositoryStore: stored, t: t, orgID: orgID, createError: errors.New(seedAuth.Password)}, ev, logrus.New())

	require.EqualError(t, h.CreateInstallationRegistrySeed(ctx, orgID, seedRegistry, seedAuth), "cannot persist installation seed Repository")
	require.Empty(t, stored.items)
	require.Empty(t, ev.created)
}

func TestSeedInstallationRegistryRefresh(t *testing.T) {
	for _, tc := range []struct {
		name            string
		delivery        *bool
		rotatedPassword string
	}{
		{name: "When the password changes at the same length it should refresh and keep delivery enabled", delivery: lo.ToPtr(true), rotatedPassword: "seed-secreX"},
		{name: "When the password length changes it should refresh and keep delivery disabled", delivery: lo.ToPtr(false), rotatedPassword: "new-seed-secret"},
		{name: "When delivery is omitted it should stay omitted on refresh", rotatedPassword: "new-seed-secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, orgID := context.Background(), uuid.New()
			ev := &fakeEventsService{}
			h := NewServiceHandler(seedVersionedStore{newFakeRepositoryStore()}, ev, logrus.New())
			repo := existingInstallationSeed(t, seedRegistry)
			repo.Metadata.ResourceVersion = lo.ToPtr("12")
			repo.Metadata.Generation = lo.ToPtr(int64(1))
			repo.Metadata.Labels = &map[string]string{"keep": "labels"}
			repo.Status = &domain.RepositoryStatus{Conditions: []domain.Condition{{Type: domain.ConditionTypeRepositoryAccessible, Status: domain.ConditionStatusTrue}}}
			spec, err := repo.Spec.AsOciRepoSpec()
			require.NoError(t, err)
			spec.DevicePullAccess = tc.delivery
			spec.AccessMode = lo.ToPtr(domain.OciRepoAccessModeReadWrite)
			require.NoError(t, repo.Spec.FromOciRepoSpec(spec))
			_, status := h.CreateRepository(ctx, orgID, repo)
			require.Equal(t, statusCreatedCode, status.Code)

			require.NoError(t, h.SeedInstallationRegistry(ctx, orgID, seedRegistry, seedAuth))
			require.Len(t, ev.created, 1)
			unchanged, status := h.GetRepository(ctx, orgID, seedName)
			require.Equal(t, statusSuccessCode, status.Code)
			require.Equal(t, repo, *unchanged)

			rotated := seedAuth
			rotated.Password = tc.rotatedPassword
			require.NoError(t, h.SeedInstallationRegistry(ctx, orgID, seedRegistry, rotated))
			updated, status := h.GetRepository(ctx, orgID, seedName)
			require.Equal(t, statusSuccessCode, status.Code)
			var auth domain.OciAuth
			require.NoError(t, auth.FromDockerAuth(rotated))
			spec.OciAuth = &auth
			require.NoError(t, repo.Spec.FromOciRepoSpec(spec))
			repo.Metadata.ResourceVersion = lo.ToPtr("13")
			repo.Metadata.Generation = lo.ToPtr(int64(2))
			require.Equal(t, repo, *updated)
			require.Len(t, ev.created, 2)
			require.Equal(t, domain.EventReasonResourceUpdated, ev.created[1].Reason)
			assertSeedEventHasNoAuth(t, ev.created[1], rotated.Password)
		})
	}
}

func TestSeedInstallationRegistryRepairsAuth(t *testing.T) {
	var malformed domain.OciAuth
	require.NoError(t, json.Unmarshal([]byte(`{"authType":"docker","username":"unreadable-user","password":{"invalid":"unreadable-secret"}}`), &malformed))
	for _, tc := range []struct {
		name string
		auth *domain.OciAuth
	}{
		{name: "When auth is missing it should restore it"},
		{name: "When auth cannot be decoded it should warn and repair it", auth: &malformed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, orgID := t.Context(), uuid.New()
			ev := &fakeEventsService{}
			stored := seedVersionedStore{newFakeRepositoryStore()}
			logger, hook := test.NewNullLogger()
			h := NewServiceHandler(stored, ev, logger)
			repo := existingInstallationSeed(t, seedRegistry)
			repo.Metadata.ResourceVersion = lo.ToPtr("12")
			repo.Metadata.Generation = lo.ToPtr(int64(1))
			spec, err := repo.Spec.AsOciRepoSpec()
			require.NoError(t, err)
			spec.OciAuth = tc.auth
			require.NoError(t, repo.Spec.FromOciRepoSpec(spec))
			_, err = stored.Create(ctx, orgID, &repo)
			require.NoError(t, err)

			require.NoError(t, h.SeedInstallationRegistry(ctx, orgID, seedRegistry, seedAuth))
			updated, status := h.GetRepository(ctx, orgID, seedName)
			require.Equal(t, statusSuccessCode, status.Code)
			updatedSpec, err := updated.Spec.AsOciRepoSpec()
			require.NoError(t, err)
			require.NotNil(t, updatedSpec.OciAuth)
			auth, err := updatedSpec.OciAuth.AsDockerAuth()
			require.NoError(t, err)
			require.Equal(t, seedAuth, auth)
			require.Len(t, ev.created, 1)
			require.Equal(t, domain.EventReasonResourceUpdated, ev.created[0].Reason)
			assertSeedEventHasNoAuth(t, ev.created[0], "unreadable-user", "unreadable-secret")
			if tc.auth == nil {
				require.Empty(t, hook.AllEntries())
				return
			}
			require.Len(t, hook.AllEntries(), 1)
			entry := hook.LastEntry()
			require.Equal(t, logrus.WarnLevel, entry.Level)
			require.Contains(t, entry.Message, "Cannot decode stored installation registry credential")
			require.Equal(t, logrus.Fields{"orgId": orgID, "repository": seedName, "registry": seedRegistry}, entry.Data)
			require.NotContains(t, entry.Message, "unreadable-user")
			require.NotContains(t, entry.Message, "unreadable-secret")
			require.NotContains(t, entry.Message, seedAuth.Password)
		})
	}
}

func TestSeedInstallationRegistrySkipsConflicts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, repo *domain.Repository)
	}{
		{name: "When the marker is missing it should leave the ordinary repository intact", change: func(_ *testing.T, repo *domain.Repository) { repo.Metadata.Annotations = nil }},
		{name: "When the marker differs it should leave the repository intact", change: func(_ *testing.T, repo *domain.Repository) {
			repo.Metadata.Annotations = &map[string]string{domain.RepositoryAnnotationInstallationSeed: "other.example.com"}
		}},
		{name: "When the type differs it should leave the repository intact", change: func(t *testing.T, repo *domain.Repository) {
			require.NoError(t, repo.Spec.FromGitRepoSpec(domain.GitRepoSpec{Url: "https://example.com/git", Type: domain.GitRepoSpecTypeGit}))
		}},
		{name: "When the registry differs it should leave the repository intact", change: func(t *testing.T, repo *domain.Repository) {
			require.NoError(t, repo.Spec.FromOciRepoSpec(domain.OciRepoSpec{Registry: "other.example.com", Type: domain.OciRepoSpecTypeOci}))
		}},
		{name: "When a namespace is set it should leave the repository intact", change: func(t *testing.T, repo *domain.Repository) {
			require.NoError(t, repo.Spec.FromOciRepoSpec(domain.OciRepoSpec{Registry: seedRegistry, Type: domain.OciRepoSpecTypeOci, Namespace: lo.ToPtr("team")}))
		}},
		{name: "When a repository path is set it should leave the repository intact", change: func(t *testing.T, repo *domain.Repository) {
			require.NoError(t, repo.Spec.FromOciRepoSpec(domain.OciRepoSpec{Registry: seedRegistry, Type: domain.OciRepoSpecTypeOci, Repository: lo.ToPtr("team/app")}))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, orgID := context.Background(), uuid.New()
			h, _, ev := newTestHandler()
			logger, hook := test.NewNullLogger()
			h.log = logger
			repo := existingInstallationSeed(t, seedRegistry)
			tc.change(t, &repo)
			_, status := h.CreateRepository(ctx, orgID, repo)
			require.Equal(t, statusCreatedCode, status.Code)
			rotated := seedAuth
			rotated.Password = "new-seed-secret"
			require.NoError(t, h.SeedInstallationRegistry(ctx, orgID, seedRegistry, rotated))
			stored, status := h.GetRepository(ctx, orgID, seedName)
			require.Equal(t, statusSuccessCode, status.Code)
			require.Equal(t, repo, *stored)
			require.Len(t, ev.created, 1)
			require.Len(t, hook.AllEntries(), 1)
			entry := hook.LastEntry()
			require.Equal(t, seedName, entry.Data["repository"])
			require.NotContains(t, entry.Message, seedAuth.Password)
			require.NotContains(t, entry.Message, rotated.Password)
		})
	}
}

type seedVersionedStore struct{ *fakeRepositoryStore }

func (s seedVersionedStore) Update(ctx context.Context, orgID uuid.UUID, repo *domain.Repository) (*domain.Repository, *domain.Repository, error) {
	repo.Metadata.Generation = lo.ToPtr(int64(2))
	repo.Metadata.ResourceVersion = lo.ToPtr("13")
	return s.fakeRepositoryStore.Update(ctx, orgID, repo)
}

type seedCancelAfterUpdateStore struct {
	seedVersionedStore
	cancel context.CancelFunc
}

func (s seedCancelAfterUpdateStore) Update(ctx context.Context, orgID uuid.UUID, repo *domain.Repository) (*domain.Repository, *domain.Repository, error) {
	updated, previous, err := s.seedVersionedStore.Update(ctx, orgID, repo)
	if err == nil {
		s.cancel()
	}
	return updated, previous, err
}

func TestSeedInstallationRegistryEmitsEventAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	orgID := uuid.New()
	stored := seedCancelAfterUpdateStore{seedVersionedStore{newFakeRepositoryStore()}, cancel}
	repo := existingInstallationSeed(t, seedRegistry)
	repo.Metadata.ResourceVersion = lo.ToPtr("12")
	repo.Metadata.Generation = lo.ToPtr(int64(1))
	_, err := stored.Create(ctx, orgID, &repo)
	require.NoError(t, err)

	ev := events.NewMockService(gomock.NewController(t))
	ev.EXPECT().CreateEvent(gomock.Any(), orgID, gomock.Any()).Do(func(eventCtx context.Context, _ uuid.UUID, event *domain.Event) {
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		require.NoError(t, eventCtx.Err())
		_, bounded := eventCtx.Deadline()
		require.True(t, bounded)
		require.Equal(t, domain.EventReasonResourceUpdated, event.Reason)
	})
	h := NewServiceHandler(stored, ev, logrus.New())
	rotated := seedAuth
	rotated.Password = "new-seed-secret"
	require.NoError(t, h.SeedInstallationRegistry(ctx, orgID, seedRegistry, rotated))
}

type seedReadErrorStore struct {
	*fakeRepositoryStore
	err error
}

func (s seedReadErrorStore) Get(context.Context, uuid.UUID, string) (*domain.Repository, error) {
	return nil, s.err
}

func TestInstallationSeedReadFailurePreventsWrites(t *testing.T) {
	ctx, orgID := t.Context(), uuid.New()
	stored := newFakeRepositoryStore()
	ev := &fakeEventsService{}
	h := NewServiceHandler(seedReadErrorStore{stored, errors.New(seedAuth.Password)}, ev, logrus.New())

	err := h.SeedInstallationRegistry(ctx, orgID, seedRegistry, seedAuth)
	require.EqualError(t, err, "cannot read installation seed Repository")
	repo, status := ReplaceRepositoryFromUntrusted(ctx, h, orgID, seedName, existingInstallationSeed(t, seedRegistry))
	require.EqualValues(t, 500, status.Code)
	require.Nil(t, repo)
	require.Empty(t, stored.items)
	require.Empty(t, ev.created)
}

type seedWriteErrorStore struct {
	*fakeRepositoryStore
	t           *testing.T
	orgID       uuid.UUID
	createError error
	updateError error
}

func (s seedWriteErrorStore) Create(_ context.Context, orgID uuid.UUID, _ *domain.Repository) (*domain.Repository, error) {
	require.Equal(s.t, s.orgID, orgID)
	require.Error(s.t, s.createError, "unexpected fallback create")
	return nil, s.createError
}

func (s seedWriteErrorStore) Update(_ context.Context, orgID uuid.UUID, repo *domain.Repository) (*domain.Repository, *domain.Repository, error) {
	require.Equal(s.t, s.orgID, orgID)
	require.Equal(s.t, lo.ToPtr("12"), repo.Metadata.ResourceVersion)
	require.Error(s.t, s.updateError, "unexpected fallback update")
	return nil, nil, s.updateError
}

func TestSeedInstallationRegistryWriteErrors(t *testing.T) {
	for _, tc := range []struct {
		name      string
		createErr error
		updateErr error
		wantError bool
	}{
		{name: "When another writer creates first it should warn and skip", createErr: flterrors.ErrDuplicateName},
		{name: "When the version changes before update it should warn and skip", updateErr: flterrors.ErrResourceVersionConflict},
		{name: "When the repository disappears before update it should warn and skip", updateErr: flterrors.ErrResourceNotFound},
		{name: "When an update fails it should return a sanitized failure", updateErr: errors.New(seedAuth.Password), wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, orgID := context.Background(), uuid.New()
			stored := newFakeRepositoryStore()
			events := &fakeEventsService{}
			logger, hook := test.NewNullLogger()
			if tc.updateErr != nil {
				repo := existingInstallationSeed(t, seedRegistry)
				repo.Metadata.ResourceVersion = lo.ToPtr("12")
				_, err := stored.Create(ctx, orgID, &repo)
				require.NoError(t, err)
			}
			h := NewServiceHandler(seedWriteErrorStore{stored, t, orgID, tc.createErr, tc.updateErr}, events, logger)
			rotated := seedAuth
			rotated.Password = "new-seed-secret"
			err := h.SeedInstallationRegistry(ctx, orgID, seedRegistry, rotated)
			if tc.wantError {
				require.Error(t, err)
				require.NotContains(t, err.Error(), seedAuth.Password)
			} else {
				require.NoError(t, err)
				require.Len(t, hook.AllEntries(), 1)
			}
			require.Empty(t, events.created)
			if tc.updateErr != nil {
				repo, status := h.GetRepository(ctx, orgID, seedName)
				require.Equal(t, statusSuccessCode, status.Code)
				spec, err := repo.Spec.AsOciRepoSpec()
				require.NoError(t, err)
				auth, err := spec.OciAuth.AsDockerAuth()
				require.NoError(t, err)
				require.Equal(t, seedAuth, auth)
			} else {
				_, status := h.GetRepository(ctx, orgID, seedName)
				require.Equal(t, statusNotFoundCode, status.Code)
			}
		})
	}
}

func existingInstallationSeed(t *testing.T, registry string) domain.Repository {
	t.Helper()
	repo := newOciRepository(t, seedName, registry)
	repo.Metadata.Annotations = &map[string]string{domain.RepositoryAnnotationInstallationSeed: registry}
	var auth domain.OciAuth
	require.NoError(t, auth.FromDockerAuth(seedAuth))
	require.NoError(t, repo.Spec.FromOciRepoSpec(domain.OciRepoSpec{Type: domain.OciRepoSpecTypeOci, Registry: registry, OciAuth: &auth}))
	return repo
}

func assertSeedEventHasNoAuth(t *testing.T, event *domain.Event, extraValues ...string) {
	t.Helper()
	data, err := json.Marshal(event)
	require.NoError(t, err)
	require.NotContains(t, string(data), seedAuth.Username)
	require.NotContains(t, string(data), seedAuth.Password)
	for _, value := range extraValues {
		require.NotContains(t, string(data), value)
	}
}
