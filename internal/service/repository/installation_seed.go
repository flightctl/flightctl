package repository

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"time"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/instrumentation/encryption"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
)

const installationSeedEventTimeout = 5 * time.Second

func installationSeedName(registry string) string {
	if registry == "registry.redhat.io" {
		return "installation-registry-redhat-io"
	}
	sum := sha256.Sum256([]byte(registry))
	return "installation-registry-" + hex.EncodeToString(sum[:20])
}

func (h *ServiceHandler) SeedInstallationRegistry(ctx context.Context, orgID uuid.UUID, registry string, auth domain.DockerAuth) error {
	name := installationSeedName(registry)
	log := h.log.WithFields(logrus.Fields{"orgId": orgID, "repository": name, "registry": registry})
	current, err := h.store.Get(ctx, orgID, name)
	create := errors.Is(err, flterrors.ErrResourceNotFound)
	if err != nil && !create {
		return errors.New("cannot read installation seed Repository")
	}

	repo := domain.Repository{
		ApiVersion: domain.RepositoryAPIVersion,
		Kind:       domain.RepositoryKind,
		Metadata: domain.ObjectMeta{
			Name:        &name,
			Annotations: &map[string]string{domain.RepositoryAnnotationInstallationSeed: registry},
		},
	}
	spec := domain.OciRepoSpec{
		Type:             domain.OciRepoSpecTypeOci,
		Registry:         registry,
		AccessMode:       lo.ToPtr(domain.OciRepoAccessModeRead),
		DevicePullAccess: lo.ToPtr(true),
	}
	if !create {
		storedSpec, specErr := current.Spec.AsOciRepoSpec()
		origin := lo.FromPtr(current.Metadata.Annotations)[domain.RepositoryAnnotationInstallationSeed]
		if specErr != nil || origin != registry || storedSpec.Type != domain.OciRepoSpecTypeOci ||
			storedSpec.Registry != registry || storedSpec.Namespace != nil || storedSpec.Repository != nil {
			log.Warn("Installation credential skipped: Repository origin or scope does not match")
			return nil
		}
		unchanged, err := matchesSeedCredential(ctx, storedSpec.OciAuth, auth, log)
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

	var encoded domain.OciAuth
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
		// Give a committed seed a bounded window to emit its event during shutdown.
		eventCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), installationSeedEventTimeout)
		defer cancel()
		h.callbackRepositoryUpdated(eventCtx, domain.RepositoryKind, orgID, name, previous, updated, create, nil)
		return nil
	case errors.Is(err, flterrors.ErrDuplicateName), errors.Is(err, flterrors.ErrResourceVersionConflict),
		errors.Is(err, flterrors.ErrResourceNotFound), errors.Is(err, flterrors.ErrNoRowsUpdated):
		log.Warn("Installation credential skipped: Repository changed during startup seeding")
		return nil
	default:
		return errors.New("cannot persist installation seed Repository")
	}
}

func matchesSeedCredential(ctx context.Context, stored *domain.OciAuth, source domain.DockerAuth, log logrus.FieldLogger) (bool, error) {
	if stored == nil {
		return false, nil
	}
	auth, err := stored.AsDockerAuth()
	if err != nil {
		log.Warn("Cannot decode stored installation registry credential; refreshing from startup source")
		return false, nil
	}
	password := []byte(auth.Password)
	if encryption.IsEncrypted(password) {
		password, _, err = encryption.Decrypt(ctx, password)
		if err != nil {
			return false, errors.New("cannot decrypt stored installation registry credential")
		}
	}
	return auth.AuthType == source.AuthType && auth.Username == source.Username &&
		subtle.ConstantTimeCompare(password, []byte(source.Password)) == 1, nil
}
