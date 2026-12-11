package repository

import (
	"context"
	"errors"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/instrumentation/encryption"
	"github.com/flightctl/flightctl/internal/registryconfig"
	"github.com/samber/lo"
)

func ociSelectionChanged(ctx context.Context, before, after *domain.Repository) (bool, error) {
	oldSpec, err := ociSpec(before)
	if err != nil {
		return false, err
	}
	newSpec, err := ociSpec(after)
	if err != nil {
		return false, err
	}
	if oldSpec == nil || newSpec == nil {
		return oldSpec != newSpec, nil
	}
	if !sameScope(*oldSpec, *newSpec) ||
		lo.FromPtrOr(oldSpec.AccessMode, domain.OciRepoAccessModeRead) != lo.FromPtrOr(newSpec.AccessMode, domain.OciRepoAccessModeRead) ||
		lo.FromPtr(oldSpec.DevicePullAccess) != lo.FromPtr(newSpec.DevicePullAccess) ||
		lo.FromPtrOr(oldSpec.Scheme, domain.OciRepoSchemeHttps) != lo.FromPtrOr(newSpec.Scheme, domain.OciRepoSchemeHttps) ||
		lo.FromPtr(oldSpec.SkipServerVerification) != lo.FromPtr(newSpec.SkipServerVerification) ||
		lo.FromPtr(oldSpec.CaCrt) != lo.FromPtr(newSpec.CaCrt) {
		return true, nil
	}
	return ociAuthChanged(ctx, oldSpec.OciAuth, newSpec.OciAuth)
}

func ociSpec(repo *domain.Repository) (*domain.OciRepoSpec, error) {
	if repo == nil {
		return nil, nil
	}
	kind, err := repo.Spec.Discriminator()
	if err != nil {
		return nil, errors.New("decoding Repository type for OCI selection")
	}
	if kind != string(domain.OciRepoSpecTypeOci) {
		return nil, nil
	}
	spec, err := repo.Spec.AsOciRepoSpec()
	if err != nil {
		return nil, errors.New("decoding Repository OCI selection inputs")
	}
	return &spec, nil
}

func sameScope(before, after domain.OciRepoSpec) bool {
	oldRegistry, oldPath, oldErr := registryconfig.RepositoryScope(before)
	newRegistry, newPath, newErr := registryconfig.RepositoryScope(after)
	if oldErr == nil && newErr == nil {
		return oldRegistry == newRegistry && oldPath == newPath
	}
	// Compare stored scope fields so legacy entries can be repaired or edited.
	return before.Registry == after.Registry && lo.FromPtr(before.Namespace) == lo.FromPtr(after.Namespace) && lo.FromPtr(before.Repository) == lo.FromPtr(after.Repository)
}

func ociAuthChanged(ctx context.Context, before, after *domain.OciAuth) (bool, error) {
	if before == nil || after == nil {
		return before != after, nil
	}
	oldAuth, err := before.AsDockerAuth()
	if err != nil {
		return false, errors.New("decoding Repository OCI authentication")
	}
	newAuth, err := after.AsDockerAuth()
	if err != nil {
		return false, errors.New("decoding Repository OCI authentication")
	}
	if oldAuth.AuthType != newAuth.AuthType || oldAuth.Username != newAuth.Username {
		return true, nil
	}
	if oldAuth.Password == newAuth.Password {
		return false, nil
	}
	oldPassword, err := ociPassword(ctx, oldAuth.Password)
	if err != nil {
		return false, err
	}
	newPassword, err := ociPassword(ctx, newAuth.Password)
	return oldPassword != newPassword, err
}

func ociPassword(ctx context.Context, value string) (string, error) {
	if !encryption.IsEncrypted([]byte(value)) {
		return value, nil
	}
	plain, _, err := encryption.Decrypt(ctx, encryption.Ciphertext(value))
	if err != nil {
		return "", errors.New("decrypting Repository OCI authentication for comparison")
	}
	return string(plain), nil
}
