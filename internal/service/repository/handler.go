package repository

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/flterrors"
	"github.com/flightctl/flightctl/internal/oci"
	"github.com/flightctl/flightctl/internal/registryconfig"
	"github.com/flightctl/flightctl/internal/service/common"
	"github.com/flightctl/flightctl/internal/service/events"
	repositorystore "github.com/flightctl/flightctl/internal/store/repository"
	"github.com/flightctl/flightctl/internal/store/selector"
	"github.com/flightctl/flightctl/internal/util/validation"
	"github.com/google/uuid"
	"github.com/samber/lo"
	"github.com/sirupsen/logrus"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/errcode"
)

type ServiceHandler struct {
	store  repositorystore.Store
	events events.Service
	log    logrus.FieldLogger
}

// NewServiceHandler creates a new repository ServiceHandler instance.
func NewServiceHandler(store repositorystore.Store, events events.Service, log logrus.FieldLogger) *ServiceHandler {
	return &ServiceHandler{store: store, events: events, log: log}
}

var _ Service = (*ServiceHandler)(nil)

// SanitizeRepository clears status and managed metadata from an untrusted repository document
// (HTTP body).
func SanitizeRepository(repository *domain.Repository) {
	if repository == nil {
		return
	}
	repository.Status = nil
	common.NilOutManagedObjectMetaProperties(&repository.Metadata)
}

// CreateRepositoryFromUntrusted sanitizes an untrusted repository document, then creates it.
func CreateRepositoryFromUntrusted(ctx context.Context, svc Service, orgId uuid.UUID, repository domain.Repository) (*domain.Repository, domain.Status) {
	if _, marked := lo.FromPtr(repository.Metadata.Annotations)[api.RepositoryAnnotationInstallationSeed]; marked {
		return nil, installationSeedAnnotationError()
	}
	SanitizeRepository(&repository)
	return svc.CreateRepository(ctx, orgId, repository)
}

// ReplaceRepositoryFromUntrusted sanitizes an untrusted repository document, then replaces it.
func ReplaceRepositoryFromUntrusted(ctx context.Context, svc Service, orgId uuid.UUID, name string, repository domain.Repository) (*domain.Repository, domain.Status) {
	origin, marked := lo.FromPtr(repository.Metadata.Annotations)[api.RepositoryAnnotationInstallationSeed]
	SanitizeRepository(&repository)
	if marked {
		// Retain the caller's origin claim for validation against the stored Repository.
		repository.Metadata.Annotations = &map[string]string{api.RepositoryAnnotationInstallationSeed: origin}
	}
	return svc.ReplaceRepository(ctx, orgId, name, repository)
}

func installationSeedAnnotationError() domain.Status {
	return domain.StatusBadRequest(api.RepositoryAnnotationInstallationSeed + " is a server-managed annotation")
}

func (h *ServiceHandler) CreateRepository(ctx context.Context, orgId uuid.UUID, repository domain.Repository) (*domain.Repository, domain.Status) {
	if errs := repository.Validate(); len(errs) > 0 {
		return nil, domain.StatusBadRequest(errors.Join(errs...).Error())
	}
	if err := h.rejectDuplicateDeltaStorageTarget(ctx, orgId, repository); err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.RepositoryKind, repository.Metadata.Name)
	}

	result, err := h.store.Create(ctx, orgId, &repository)
	h.callbackRepositoryUpdated(ctx, domain.RepositoryKind, orgId, lo.FromPtr(repository.Metadata.Name), nil, result, true, err)
	return result, common.StoreErrorToApiStatus(err, true, domain.RepositoryKind, repository.Metadata.Name)
}

func (h *ServiceHandler) rejectDuplicateDeltaStorageTarget(ctx context.Context, orgId uuid.UUID, repo domain.Repository) error {
	specType, err := repo.Spec.Discriminator()
	if err != nil {
		return nil
	}
	if specType != string(domain.RepoSpecTypeOci) {
		return nil
	}
	ociSpec, err := repo.Spec.AsOciRepoSpec()
	if err != nil {
		return err
	}
	if ociSpec.DeltaStorageTarget == nil || !*ociSpec.DeltaStorageTarget {
		return nil
	}
	existing, err := h.store.GetDeltaStorageTarget(ctx, orgId)
	if err != nil {
		return err
	}
	if existing == nil {
		return nil
	}
	if lo.FromPtr(existing.Metadata.Name) == lo.FromPtr(repo.Metadata.Name) {
		return nil
	}
	return flterrors.ErrDuplicateDeltaStorageTarget
}

func (h *ServiceHandler) ListRepositories(ctx context.Context, orgId uuid.UUID, params domain.ListRepositoriesParams) (*domain.RepositoryList, domain.Status) {
	listParams, status := common.PrepareListParams(params.Continue, params.LabelSelector, params.FieldSelector, params.Limit)
	if status != domain.StatusOK() {
		return nil, status
	}

	result, err := h.store.List(ctx, orgId, *listParams)
	if err == nil {
		return result, domain.StatusOK()
	}

	var se *selector.SelectorError

	switch {
	case selector.AsSelectorError(err, &se):
		return nil, domain.StatusBadRequest(se.Error())
	default:
		return nil, domain.StatusInternalServerError(err.Error())
	}
}

func (h *ServiceHandler) GetRepository(ctx context.Context, orgId uuid.UUID, name string) (*domain.Repository, domain.Status) {
	result, err := h.store.Get(ctx, orgId, name)
	return result, common.StoreErrorToApiStatus(err, false, domain.RepositoryKind, &name)
}

func (h *ServiceHandler) ReplaceRepository(ctx context.Context, orgId uuid.UUID, name string, repository domain.Repository) (*domain.Repository, domain.Status) {
	if errs := repository.Validate(); len(errs) > 0 {
		return nil, domain.StatusBadRequest(errors.Join(errs...).Error())
	}
	if name != *repository.Metadata.Name {
		return nil, domain.StatusBadRequest("resource name specified in metadata does not match name in path")
	}
	if err := h.rejectDuplicateDeltaStorageTarget(ctx, orgId, repository); err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.RepositoryKind, &name)
	}

	existingRepo, err := h.store.Get(ctx, orgId, name)
	if origin, marked := lo.FromPtr(repository.Metadata.Annotations)[api.RepositoryAnnotationInstallationSeed]; marked {
		if err != nil {
			if errors.Is(err, flterrors.ErrResourceNotFound) {
				return nil, installationSeedAnnotationError()
			}
			return nil, common.StoreErrorToApiStatus(err, false, domain.RepositoryKind, &name)
		}
		storedOrigin, storedMarked := lo.FromPtr(existingRepo.Metadata.Annotations)[api.RepositoryAnnotationInstallationSeed]
		if !storedMarked || storedOrigin != origin {
			return nil, installationSeedAnnotationError()
		}
		repository.Metadata.Annotations = nil
	}

	// Preserve sensitive data from existing repository if the new one contains masked placeholders
	if err == nil {
		if preserveErr := repository.PreserveSensitiveData(existingRepo); preserveErr != nil {
			return nil, domain.StatusInternalServerError(preserveErr.Error())
		}
	}

	result, oldRepo, created, err := h.store.CreateOrUpdate(ctx, orgId, &repository)
	h.callbackRepositoryUpdated(ctx, domain.RepositoryKind, orgId, name, oldRepo, result, created, err)
	return result, common.StoreErrorToApiStatus(err, created, domain.RepositoryKind, &name)
}

func (h *ServiceHandler) DeleteRepository(ctx context.Context, orgId uuid.UUID, name string) domain.Status {
	referers, err := h.firmwareRepositoryReferers(ctx, orgId, name)
	if err != nil {
		return common.StoreErrorToApiStatus(err, false, domain.RepositoryKind, &name)
	}
	deleted, err := h.store.Delete(ctx, orgId, name)
	if err == nil && deleted != nil {
		h.callbackRepositoryDeleted(ctx, orgId, name, deleted)
		for _, resource := range referers {
			h.events.CreateEvent(ctx, orgId, common.GetReferencedRepositoryUpdatedEvent(ctx, domain.ResourceKind(resource.Kind), resource.Name, name))
		}
	}
	return common.StoreErrorToApiStatus(err, false, domain.RepositoryKind, &name)
}

// Capture affected firmware renders before deletion cascades to the reference
// rows. The normal dependency update event withdraws the rendered bindings.
func (h *ServiceHandler) firmwareRepositoryReferers(ctx context.Context, orgID uuid.UUID, name string) ([]domain.ObjectReference, error) {
	repo, err := h.store.Get(ctx, orgID, name)
	if errors.Is(err, flterrors.ErrResourceNotFound) {
		return nil, nil
	}
	if err != nil || repo == nil {
		return nil, err
	}
	kind, _ := repo.Spec.Discriminator()
	if kind != string(domain.HttpRepoSpecTypeHttp) {
		return nil, nil
	}
	devices, err := h.store.GetDeviceRefs(ctx, orgID, name)
	if err != nil {
		return nil, err
	}
	fleets, err := h.store.GetFleetRefs(ctx, orgID, name)
	if err != nil {
		return nil, err
	}
	var referers []domain.ObjectReference
	if devices != nil {
		for _, device := range devices.Items {
			if device.Spec != nil && device.Spec.Firmware != nil && lo.FromPtr(device.Metadata.Name) != "" {
				referers = append(referers, domain.ObjectReference{Kind: domain.DeviceKind, Name: *device.Metadata.Name})
			}
		}
	}
	if fleets != nil {
		for _, fleet := range fleets.Items {
			if fleet.Spec.Template.Spec.Firmware != nil && lo.FromPtr(fleet.Metadata.Name) != "" {
				referers = append(referers, domain.ObjectReference{Kind: domain.FleetKind, Name: *fleet.Metadata.Name})
			}
		}
	}
	return referers, nil
}

func (h *ServiceHandler) PatchRepository(ctx context.Context, orgId uuid.UUID, name string, patch domain.PatchRequest) (*domain.Repository, domain.Status) {
	currentObj, err := h.store.Get(ctx, orgId, name)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.RepositoryKind, &name)
	}

	newObj := &domain.Repository{}
	err = common.ApplyJSONPatch(ctx, currentObj, newObj, patch, "/repositories/"+name)
	if err != nil {
		return nil, domain.StatusBadRequest(err.Error())
	}

	currentOrigin, currentMarked := lo.FromPtr(currentObj.Metadata.Annotations)[api.RepositoryAnnotationInstallationSeed]
	newOrigin, newMarked := lo.FromPtr(newObj.Metadata.Annotations)[api.RepositoryAnnotationInstallationSeed]
	if newMarked != currentMarked || newOrigin != currentOrigin {
		return nil, installationSeedAnnotationError()
	}

	if errs := newObj.Validate(); len(errs) > 0 {
		return nil, domain.StatusBadRequest(errors.Join(errs...).Error())
	}

	if errs := currentObj.ValidateUpdate(newObj); len(errs) > 0 {
		return nil, domain.StatusBadRequest(errors.Join(errs...).Error())
	}
	if err := h.rejectDuplicateDeltaStorageTarget(ctx, orgId, *newObj); err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.RepositoryKind, &name)
	}

	// Preserve sensitive data from existing repository if the new one contains masked placeholders
	if preserveErr := newObj.PreserveSensitiveData(currentObj); preserveErr != nil {
		return nil, domain.StatusInternalServerError(preserveErr.Error())
	}

	common.NilOutManagedObjectMetaProperties(&newObj.Metadata)
	newObj.Metadata.ResourceVersion = nil

	result, oldRepo, err := h.store.Update(ctx, orgId, newObj)
	h.callbackRepositoryUpdated(ctx, domain.RepositoryKind, orgId, name, oldRepo, result, false, err)
	return result, common.StoreErrorToApiStatus(err, false, domain.RepositoryKind, &name)
}

func (h *ServiceHandler) ReplaceRepositoryStatusByError(ctx context.Context, orgId uuid.UUID, name string, repository domain.Repository, err error) (*domain.Repository, domain.Status) {
	if name != lo.FromPtr(repository.Metadata.Name) {
		return nil, domain.StatusBadRequest("resource name specified in metadata does not match name in path")
	}

	// This is the only Condition for Repository
	changed := domain.SetStatusConditionByError(&repository.Status.Conditions, domain.ConditionTypeRepositoryAccessible, "Accessible", "Inaccessible", err)
	if !changed {
		// Nothing to do
		return &repository, domain.StatusOK()
	}

	result, oldRepo, err := h.store.UpdateStatus(ctx, orgId, &repository)
	h.callbackRepositoryUpdated(ctx, domain.RepositoryKind, orgId, name, oldRepo, result, false, err)
	return result, common.StoreErrorToApiStatus(err, false, domain.RepositoryKind, &name)
}

func (h *ServiceHandler) GetRepositoryFleetReferences(ctx context.Context, orgId uuid.UUID, name string) (*domain.FleetList, domain.Status) {
	result, err := h.store.GetFleetRefs(ctx, orgId, name)
	return result, common.StoreErrorToApiStatus(err, false, domain.RepositoryKind, &name)
}

func (h *ServiceHandler) GetRepositoryDeviceReferences(ctx context.Context, orgId uuid.UUID, name string) (*domain.DeviceList, domain.Status) {
	result, err := h.store.GetDeviceRefs(ctx, orgId, name)
	return result, common.StoreErrorToApiStatus(err, false, domain.RepositoryKind, &name)
}

// callbackRepositoryUpdated is the repository-specific callback that handles repository update events
func (h *ServiceHandler) callbackRepositoryUpdated(ctx context.Context, resourceKind domain.ResourceKind, orgId uuid.UUID, name string, oldResource, newResource interface{}, created bool, err error) {
	common.SafeEventCallback(h.log, func() {
		if err != nil {
			status := common.StoreErrorToApiStatus(err, created, domain.RepositoryKind, &name)
			h.events.CreateEvent(ctx, orgId, common.GetResourceCreatedOrUpdatedFailureEvent(ctx, created, domain.RepositoryKind, name, status, nil))
			return
		}

		var (
			oldRepository, newRepository *domain.Repository
			ok                           bool
		)
		if oldRepository, newRepository, ok = common.CastResources[domain.Repository](oldResource, newResource); !ok {
			return
		}

		// Emit success event for create/update
		if created {
			event := common.GetResourceCreatedOrUpdatedSuccessEvent(ctx, created, domain.RepositoryKind, name, nil, h.log, nil)
			h.setOCIScopeDetails(event, nil, nil, newRepository)
			h.events.CreateEvent(ctx, orgId, event)
		} else if oldRepository != nil && newRepository != nil {
			// Check if the Accessible condition changed
			var oldConditions, newConditions []domain.Condition
			if oldRepository.Status != nil {
				oldConditions = oldRepository.Status.Conditions
			}
			if newRepository.Status != nil {
				newConditions = newRepository.Status.Conditions
			}

			oldAccessible := domain.FindStatusCondition(oldConditions, domain.ConditionTypeRepositoryAccessible)
			newAccessible := domain.FindStatusCondition(newConditions, domain.ConditionTypeRepositoryAccessible)

			if common.HasConditionChanged(oldAccessible, newAccessible) {
				if domain.IsStatusConditionTrue(newConditions, domain.ConditionTypeRepositoryAccessible) {
					h.events.CreateEvent(ctx, orgId, common.GetRepositoryAccessibleEvent(ctx, name))
				} else {
					message := "Repository access failed"
					if newAccessible != nil && newAccessible.Message != "" {
						message = newAccessible.Message
					}
					h.events.CreateEvent(ctx, orgId, common.GetRepositoryInaccessibleEvent(ctx, name, message))
				}
			}

			updateDetails := common.ComputeResourceUpdatedDetails(oldRepository.Metadata, newRepository.Metadata)

			// Also emit the standard update event
			event := common.GetResourceCreatedOrUpdatedSuccessEvent(ctx, created, domain.RepositoryKind, name, updateDetails, h.log, nil)
			if updateDetails != nil && slices.Contains(updateDetails.UpdatedFields, domain.Spec) {
				h.setOCIScopeDetails(event, updateDetails, oldRepository, newRepository)
			}
			h.events.CreateEvent(ctx, orgId, event)
		}
	})
}

// callbackRepositoryDeleted is the repository-specific callback that handles repository deletion events
func (h *ServiceHandler) callbackRepositoryDeleted(ctx context.Context, orgId uuid.UUID, name string, deleted *domain.Repository) {
	common.SafeEventCallback(h.log, func() {
		event := common.GetResourceDeletedSuccessEvent(ctx, domain.RepositoryKind, name)
		if h.setOCIScopeDetails(event, nil, deleted, nil) {
			h.events.CreateEvent(ctx, orgId, event)
			return
		}
		h.events.HandleGenericResourceDeletedEvents(ctx, domain.RepositoryKind, orgId, name, deleted, nil, false, nil)
	})
}

func (h *ServiceHandler) setOCIScopeDetails(event *domain.Event, update *domain.ResourceUpdatedDetails, before, after *domain.Repository) bool {
	if event == nil {
		return false
	}
	previous, next := lo.EmptyableToPtr(h.ociScopeLocation(before)), lo.EmptyableToPtr(h.ociScopeLocation(after))
	if previous == nil && next == nil {
		return false
	}

	change := domain.RepositoryChangeDetails{PreviousOCIScope: previous, NewOCIScope: next}
	if update != nil {
		change.UpdatedFields = update.UpdatedFields
		change.PreviousOwner = update.PreviousOwner
		change.NewOwner = update.NewOwner
	}
	var details domain.EventDetails
	if err := details.FromRepositoryChangeDetails(change); err != nil {
		h.log.WithError(err).Error("Failed to serialize OCI Repository event details")
		return false
	}
	event.Details = &details
	return true
}

func (h *ServiceHandler) ociScopeLocation(repo *domain.Repository) string {
	if repo == nil {
		return ""
	}
	kind, err := repo.Spec.Discriminator()
	if err != nil {
		h.log.WithField("repository", lo.FromPtr(repo.Metadata.Name)).Warn("Unable to read Repository type for OCI change event")
		return ""
	}
	if kind != string(domain.OciRepoSpecTypeOci) {
		return ""
	}
	spec, err := repo.Spec.AsOciRepoSpec()
	if err != nil {
		h.log.WithField("repository", lo.FromPtr(repo.Metadata.Name)).Warn("Unable to decode OCI Repository spec for change event")
		return ""
	}
	location, err := registryconfig.RepositoryScopeLocation(spec)
	if err != nil {
		h.log.WithField("repository", lo.FromPtr(repo.Metadata.Name)).Warn("Invalid OCI Repository scope for change event")
		return ""
	}
	return location
}

func (h *ServiceHandler) CheckRepositoryOciTag(ctx context.Context, orgId uuid.UUID, repositoryName, imageName, tag string) (*domain.OciRegistryCheckResult, domain.Status) {
	if !validation.OciImageNameRegexp.MatchString(imageName) {
		return nil, domain.StatusBadRequest(fmt.Sprintf("invalid imageName %q: must not include a tag or digest and must match %s", imageName, validation.OciImageNameFmt))
	}
	if !validation.OciImageTagRegexp.MatchString(tag) {
		return nil, domain.StatusBadRequest(fmt.Sprintf("invalid tag %q: must match %s", tag, validation.OciImageTagFmt))
	}

	repoRef, status := h.resolveOciRepoRef(ctx, orgId, repositoryName, imageName)
	if repoRef == nil {
		return nil, status
	}

	h.log.WithField("repository", repositoryName).
		WithField("imageName", imageName).
		WithField("tag", tag).
		Debug("checking tag in OCI registry")

	resolveCtx, resolveCancel := context.WithTimeout(ctx, 30*time.Second)
	defer resolveCancel()
	_, err := repoRef.Resolve(resolveCtx, tag)
	if err != nil {
		code, msg := extractOciError(err)
		h.log.WithField("repository", repositoryName).WithError(err).Debug("tag not accessible in registry")
		return &domain.OciRegistryCheckResult{Accessible: false, ErrorCode: code, ErrorMessage: msg}, domain.StatusOK()
	}

	return &domain.OciRegistryCheckResult{Accessible: true}, domain.StatusOK()
}

// errStopTagList is a sentinel used to stop ORAS tag-list pagination after the first page.
var errStopTagList = errors.New("stop tag list")

func (h *ServiceHandler) CheckRepositoryOciImage(ctx context.Context, orgId uuid.UUID, repositoryName, imageName string) (*domain.OciRegistryCheckResult, domain.Status) {
	if !validation.OciImageNameRegexp.MatchString(imageName) {
		return nil, domain.StatusBadRequest(fmt.Sprintf("invalid imageName %q: must not include a tag or digest and must match %s", imageName, validation.OciImageNameFmt))
	}

	repoRef, status := h.resolveOciRepoRef(ctx, orgId, repositoryName, imageName)
	if repoRef == nil {
		return nil, status
	}

	h.log.WithField("repository", repositoryName).
		WithField("imageName", imageName).
		Debug("checking OCI image repository accessibility")

	// Request at most one page to confirm the repository is accessible without fetching all tags.
	repoRef.TagListPageSize = 1
	tagsCtx, tagsCancel := context.WithTimeout(ctx, 30*time.Second)
	defer tagsCancel()
	err := repoRef.Tags(tagsCtx, "", func(_ []string) error { return errStopTagList })
	if err != nil && !errors.Is(err, errStopTagList) {
		code, msg := extractOciError(err)
		h.log.WithField("repository", repositoryName).WithError(err).Debug("OCI image repository not accessible")
		return &domain.OciRegistryCheckResult{Accessible: false, ErrorCode: code, ErrorMessage: msg}, domain.StatusOK()
	}

	return &domain.OciRegistryCheckResult{Accessible: true}, domain.StatusOK()
}

// extractOciError extracts the HTTP status code and human-readable message from an OCI registry error.
// Returns (0, err.Error()) when the error is not an HTTP-level response (e.g. network timeout).
func extractOciError(err error) (int, string) {
	var errResp *errcode.ErrorResponse
	if errors.As(err, &errResp) {
		msg := errResp.Errors.Error()
		if msg == "<nil>" || msg == "" {
			msg = http.StatusText(errResp.StatusCode)
		}
		return errResp.StatusCode, msg
	}
	if errors.Is(err, errdef.ErrNotFound) {
		return http.StatusNotFound, "not found"
	}
	return 0, err.Error()
}

// resolveOciRepoRef fetches the Repository resource and builds a configured ORAS remote.Repository.
func (h *ServiceHandler) resolveOciRepoRef(ctx context.Context, orgId uuid.UUID, repositoryName, imageName string) (*remote.Repository, domain.Status) {
	repo, err := h.store.Get(ctx, orgId, repositoryName)
	if err != nil {
		if errors.Is(err, flterrors.ErrResourceNotFound) {
			return nil, domain.StatusResourceNotFound(domain.RepositoryKind, repositoryName)
		}
		return nil, domain.StatusInternalServerError(fmt.Sprintf("failed to get Repository %q: %v", repositoryName, err))
	}

	repoType, err := repo.Spec.Discriminator()
	if err != nil {
		return nil, domain.StatusInternalServerError(fmt.Sprintf("failed to determine repository type for %q: %v", repositoryName, err))
	}
	if repoType != string(domain.OciRepoSpecTypeOci) {
		return nil, domain.StatusBadRequest(fmt.Sprintf("repository %q is of type %q, not OCI", repositoryName, repoType))
	}

	ociSpecVal, err := repo.Spec.AsOciRepoSpec()
	if err != nil {
		return nil, domain.StatusInternalServerError(fmt.Sprintf("failed to decode OCI spec for repository %q: %v", repositoryName, err))
	}
	ociSpec := &ociSpecVal

	fullRef, err := oci.RegistryObjectRef(ociSpec, imageName)
	if err != nil {
		return nil, domain.StatusBadRequest(err.Error())
	}
	repoRef, err := oci.BuildOciRepoRef(ctx, ociSpec, fullRef)
	if err != nil {
		return nil, domain.StatusBadRequest(fmt.Sprintf("invalid repository reference %q: %v", fullRef, err))
	}
	return repoRef, domain.StatusOK()
}
