package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/instrumentation/encryption"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
)

func installationSeedName(registry string) string {
	if registry == "registry.redhat.io" {
		return "installation-registry-redhat-io"
	}
	sum := sha256.Sum256([]byte(registry))
	return "installation-registry-" + hex.EncodeToString(sum[:20])
}

func (h *ServiceHandler) SeedInstallationRegistry(ctx context.Context, orgID uuid.UUID, registry string, auth api.DockerAuth) error {
	name := installationSeedName(registry)
	log := h.log.WithFields(logrus.Fields{"orgId": orgID, "repository": name, "registry": registry})
	current, err := h.store.Get(ctx, orgID, name)
	create := errors.Is(err, flterrors.ErrResourceNotFound)
	if err != nil && !create {
		return errors.New("cannot read installation seed Repository")
	}

	repo := domain.Repository{
		ApiVersion: api.RepositoryAPIVersion,
		Kind:       api.RepositoryKind,
		Metadata: domain.ObjectMeta{
			Name:        &name,
			Annotations: &map[string]string{api.RepositoryAnnotationInstallationSeed: registry},
		},
	}
	spec := api.OciRepoSpec{
		Type:             api.OciRepoSpecTypeOci,
		Registry:         registry,
		AccessMode:       lo.ToPtr(api.Read),
		DevicePullAccess: lo.ToPtr(true),
	}
	if !create {
		storedSpec, specErr := current.Spec.AsOciRepoSpec()
		origin := lo.FromPtr(current.Metadata.Annotations)[api.RepositoryAnnotationInstallationSeed]
		if specErr != nil || origin != registry || storedSpec.Type != api.OciRepoSpecTypeOci ||
			storedSpec.Registry != registry || storedSpec.Namespace != nil || storedSpec.Repository != nil {
			log.Warn("Installation credential skipped: Repository origin or scope does not match")
			return nil
		}
		unchanged, err := matchesSeedCredential(ctx, storedSpec.OciAuth, auth)
		if err != nil {
			return err
		}
		if unchanged {
			return nil
		}
		spec = storedSpec
		repo = *current
		repo.Metadata.Annotations = nil
	}

	var encoded api.OciAuth
	if err := encoded.FromDockerAuth(auth); err != nil {
		return errors.New("cannot encode installation registry credential")
	}
	spec.OciAuth = &encoded
	if err := repo.Spec.FromOciRepoSpec(spec); err != nil {
		return errors.New("cannot encode installation seed Repository spec")
	}

	var previous, updated *domain.Repository
	if create {
		if errs := repo.Validate(); len(errs) != 0 {
			return errors.New("invalid installation seed Repository")
		}
		updated, err = h.store.Create(ctx, orgID, &repo)
	} else {
		updated, previous, err = h.store.Update(ctx, orgID, &repo)
	}
	switch {
	case err == nil:
		h.callbackRepositoryUpdated(ctx, domain.RepositoryKind, orgID, name, previous, updated, create, nil)
		return nil
	case errors.Is(err, flterrors.ErrDuplicateName), errors.Is(err, flterrors.ErrResourceVersionConflict),
		errors.Is(err, flterrors.ErrResourceNotFound), errors.Is(err, flterrors.ErrNoRowsUpdated):
		log.Warn("Installation credential skipped: Repository changed during startup seeding")
		return nil
	default:
		return errors.New("cannot persist installation seed Repository")
	}
}

func matchesSeedCredential(ctx context.Context, stored *api.OciAuth, source api.DockerAuth) (bool, error) {
	if stored == nil {
		return false, nil
	}
	auth, err := stored.AsDockerAuth()
	if err != nil {
		return false, nil
	}
	if encryption.IsEncrypted([]byte(auth.Password)) {
		password, _, err := encryption.Decrypt(ctx, encryption.Ciphertext(auth.Password))
		if err != nil {
			return false, errors.New("cannot decrypt stored installation registry credential")
		}
		auth.Password = string(password)
	}
	return auth == source, nil
}
