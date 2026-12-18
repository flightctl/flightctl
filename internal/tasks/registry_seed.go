package tasks

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/registryseed"
	"github.com/flightctl/flightctl/internal/service/organization"
	"github.com/flightctl/flightctl/internal/service/repository"
	"github.com/flightctl/flightctl/pkg/k8sclient"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
)

// ResolveInstallationRegistrySnapshot reads the configured source once for the life of the worker.
func ResolveInstallationRegistrySnapshot(ctx context.Context, cfg *config.RegistryCredentialsConfig,
	k8sClient k8sclient.K8SClient, log logrus.FieldLogger,
) map[string]api.DockerAuth {
	if cfg == nil || !cfg.Seed.Enabled || ctx.Err() != nil {
		return nil
	}
	return registryseed.ResolveStartup(ctx, cfg.Seed, func() (k8sclient.K8SClient, error) {
		if k8sClient == nil {
			return nil, errors.New("Kubernetes client is unavailable")
		}
		return k8sClient, nil
	}, log)
}

// ReconcileInstallationRepositoriesAtStartup applies the snapshot to existing organizations.
func ReconcileInstallationRepositoriesAtStartup(ctx context.Context, snapshot map[string]api.DockerAuth,
	orgs organization.Service, repos repository.Service, log logrus.FieldLogger,
) {
	if len(snapshot) == 0 || ctx.Err() != nil {
		return
	}

	orgList, status := orgs.ListAllOrganizations(ctx, domain.ListOrganizationsParams{})
	if status.Code != http.StatusOK {
		log.WithField("code", status.Code).Warn("Cannot list organizations for installation registry seeding")
		return
	}
	registries := slices.Sorted(maps.Keys(snapshot))
	for _, org := range orgList.Items {
		orgID, err := uuid.Parse(lo.FromPtr(org.Metadata.Name))
		if err != nil {
			log.Warn("Installation credential skipped: invalid organization ID")
			continue
		}
		for _, registry := range registries {
			if ctx.Err() != nil {
				return
			}
			if err := repos.SeedInstallationRegistry(ctx, orgID, registry, snapshot[registry]); err != nil {
				log.WithFields(logrus.Fields{"orgId": orgID, "registry": registry}).WithError(err).Warn("Installation credential seeding failed")
			}
		}
	}
}

func seedNewOrganization(ctx context.Context, orgID uuid.UUID, snapshot map[string]api.DockerAuth, repos repository.Service, log logrus.FieldLogger) {
	for _, registry := range slices.Sorted(maps.Keys(snapshot)) {
		if err := repos.CreateInstallationRegistrySeed(ctx, orgID, registry, snapshot[registry]); err != nil {
			log.WithFields(logrus.Fields{"orgId": orgID, "registry": registry}).Warn("Cannot create installation seed Repository for new organization")
		}
	}
}
