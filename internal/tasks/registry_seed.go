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

// SeedInstallationRepositoriesAtStartup resolves a credential snapshot and reconciles seeds in existing organizations.
func SeedInstallationRepositoriesAtStartup(ctx context.Context, cfg *config.RegistryCredentialsConfig,
	k8sClient k8sclient.K8SClient, orgs organization.Service, repos repository.Service, log logrus.FieldLogger,
) map[string]api.DockerAuth {
	if cfg == nil || !cfg.Seed.Enabled || ctx.Err() != nil {
		return nil
	}
	credentials := registryseed.ResolveStartup(ctx, cfg.Seed, func() (k8sclient.K8SClient, error) {
		if k8sClient == nil {
			return nil, errors.New("Kubernetes client is unavailable")
		}
		return k8sClient, nil
	}, log)
	if len(credentials) == 0 || ctx.Err() != nil {
		return credentials
	}

	orgList, status := orgs.ListAllOrganizations(ctx, domain.ListOrganizationsParams{})
	if status.Code != http.StatusOK {
		log.WithField("code", status.Code).Warn("Cannot list organizations for installation registry seeding")
		return credentials
	}
	registries := slices.Sorted(maps.Keys(credentials))
	for _, org := range orgList.Items {
		orgID, err := uuid.Parse(lo.FromPtr(org.Metadata.Name))
		if err != nil {
			log.Warn("Installation credential skipped: invalid organization ID")
			continue
		}
		for _, registry := range registries {
			if ctx.Err() != nil {
				return credentials
			}
			if err := repos.SeedInstallationRegistry(ctx, orgID, registry, credentials[registry]); err != nil {
				log.WithFields(logrus.Fields{"orgId": orgID, "registry": registry}).WithError(err).Warn("Installation credential seeding failed")
			}
		}
	}
	return credentials
}
