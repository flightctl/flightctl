package tasks

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/flightctl/flightctl/internal/domain"
	dependencyrefservice "github.com/flightctl/flightctl/internal/service/dependencyref"
	deviceservice "github.com/flightctl/flightctl/internal/service/device"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/flightctl/flightctl/internal/util"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

func populateDependencyRefs(ctx context.Context, orgId uuid.UUID, event domain.Event, fleetSvc fleetservice.Service, deviceSvc deviceservice.Service, dependencyrefSvc dependencyrefservice.Service, log logrus.FieldLogger) error {
	logic := NewPopulateDependencyRefsLogic(log, fleetSvc, deviceSvc, dependencyrefSvc, orgId)

	if event.Reason == domain.EventReasonResourceDeleted {
		return logic.HandleDeletion(ctx, event)
	}

	switch event.InvolvedObject.Kind {
	case domain.FleetKind:
		return logic.PopulateForFleet(ctx, event.InvolvedObject.Name)
	case domain.DeviceKind:
		return logic.PopulateForDevice(ctx, event.InvolvedObject.Name)
	default:
		return nil
	}
}

type PopulateDependencyRefsLogic struct {
	log              logrus.FieldLogger
	fleetSvc         fleetservice.Service
	deviceSvc        deviceservice.Service
	dependencyrefSvc dependencyrefservice.Service
	orgId            uuid.UUID
}

func NewPopulateDependencyRefsLogic(log logrus.FieldLogger, fleetSvc fleetservice.Service, deviceSvc deviceservice.Service, dependencyrefSvc dependencyrefservice.Service, orgId uuid.UUID) PopulateDependencyRefsLogic {
	return PopulateDependencyRefsLogic{log: log, fleetSvc: fleetSvc, deviceSvc: deviceSvc, dependencyrefSvc: dependencyrefSvc, orgId: orgId}
}

func (p PopulateDependencyRefsLogic) PopulateForFleet(ctx context.Context, fleetName string) error {
	fleet, st := p.fleetSvc.GetFleet(ctx, p.orgId, fleetName, domain.GetFleetParams{})
	if st.Code != http.StatusOK {
		return fmt.Errorf("failed getting fleet %s: %s", fleetName, st.Message)
	}

	refs := collectConfigRefs(p.log, fleet.Spec.Template.Spec.Config, fleetName, "")
	if err := linkToFleet(refs, fleetRef(fleet)); err != nil {
		return err
	}
	if st := p.dependencyrefSvc.ReplaceDependencyRefsByFleet(ctx, p.orgId, fleetName, refs); st.Code != http.StatusOK {
		return fmt.Errorf("replacing dependency refs for fleet %s: %s", fleetName, st.Message)
	}
	return nil
}

func (p PopulateDependencyRefsLogic) PopulateForDevice(ctx context.Context, deviceName string) error {
	device, st := p.deviceSvc.GetDevice(ctx, p.orgId, deviceName)
	if st.Code != http.StatusOK {
		return fmt.Errorf("failed getting device %s: %s", deviceName, st.Message)
	}

	if isFleetOwned(device) {
		// Clean up any leftover standalone refs from before the device was
		// adopted by a fleet. Fleet-owned devices get their refs from
		// fleet validation (non-parameterized) or fleet rollout (parameterized).
		if st := p.dependencyrefSvc.ReplaceStandaloneDeviceDependencyRefs(ctx, p.orgId, deviceName, nil); st.Code != http.StatusOK {
			return fmt.Errorf("cleaning standalone refs for fleet-owned device %s: %s", deviceName, st.Message)
		}
		return nil
	}

	var config *[]domain.ConfigProviderSpec
	if device.Spec != nil {
		config = device.Spec.Config
	}

	refs := collectConfigRefs(p.log, config, "", deviceName)
	if st := p.dependencyrefSvc.ReplaceStandaloneDeviceDependencyRefs(ctx, p.orgId, deviceName, refs); st.Code != http.StatusOK {
		return fmt.Errorf("replacing dependency refs for standalone device %s: %s", deviceName, st.Message)
	}
	return nil
}

// HandleDeletion cleans up all dependency_refs for a deleted fleet or device.
func (p PopulateDependencyRefsLogic) HandleDeletion(ctx context.Context, event domain.Event) error {
	name := event.InvolvedObject.Name
	switch event.InvolvedObject.Kind {
	case domain.FleetKind:
		if st := p.dependencyrefSvc.DeleteDependencyRefsByFleet(ctx, p.orgId, name); st.Code != http.StatusOK {
			return fmt.Errorf("deleting dependency refs for fleet %s: %s", name, st.Message)
		}
	case domain.DeviceKind:
		// DeleteByDevice removes ALL refs for this device — both standalone
		// (fleet_name='') and fleet-rollout refs (fleet_name='some-fleet').
		if st := p.dependencyrefSvc.DeleteDependencyRefsByDevice(ctx, p.orgId, name); st.Code != http.StatusOK {
			return fmt.Errorf("deleting dependency refs for device %s: %s", name, st.Message)
		}
	}
	return nil
}

func linkToFleet(refs []model.DependencyRef, fleet domain.OwnerRef) error {
	if fleet.UID == "" {
		// A fleet without a UID has no identity to link, so its references stay unlinked.
		return nil
	}
	uid, err := uuid.Parse(fleet.UID)
	if err != nil {
		return fmt.Errorf("parse UID %q of fleet %s: %w", fleet.UID, fleet.Name, err)
	}
	for i := range refs {
		refs[i].FleetUID = &uid
	}
	return nil
}

func isFleetOwned(device *domain.Device) bool {
	if device.Metadata.Owner == nil {
		return false
	}
	ownerType, _, err := util.GetResourceOwner(device.Metadata.Owner)
	if err != nil {
		return false
	}
	return ownerType == domain.FleetKind
}

func collectConfigRefs(log logrus.FieldLogger, config *[]domain.ConfigProviderSpec, fleetName string, deviceName string) []model.DependencyRef {
	if config == nil {
		return nil
	}

	refs := make(map[string]model.DependencyRef)
	seenNames := make(map[string]struct{})
	warnedNames := make(map[string]struct{})
	for i := range *config {
		configItem := (*config)[i]
		configType, err := configItem.Type()
		if err != nil {
			log.WithError(err).Warn("skipping config item with unknown type during dependency ref collection")
			continue
		}
		switch configType {
		case domain.GitConfigProviderType:
			gitSpec, err := configItem.AsGitConfigProviderSpec()
			if err != nil {
				log.WithError(err).Warn("skipping git config item that failed to decode")
				continue
			}
			if isParameterized(gitSpec.GitRef.TargetRevision) {
				continue
			}
			warnDuplicateConfigName(log, seenNames, warnedNames, gitSpec.Name, i, fleetName, deviceName)
			key := fmt.Sprintf("git:%s/%s", gitSpec.GitRef.Repository, gitSpec.GitRef.TargetRevision)
			if _, exists := refs[key]; exists {
				existing := refs[key]
				existing.AddConfigProviderName(gitSpec.Name)
				refs[key] = existing
				continue
			}
			fn := fleetName
			dn := deviceName
			refs[key] = model.DependencyRef{
				FleetName:           &fn,
				DeviceName:          &dn,
				RefType:             "git",
				ResourceKey:         key,
				RepositoryName:      &gitSpec.GitRef.Repository,
				Revision:            &gitSpec.GitRef.TargetRevision,
				ConfigProviderName:  gitSpec.Name,
				ConfigProviderNames: model.StringArray{gitSpec.Name},
			}
		case domain.HttpConfigProviderType:
			httpSpec, err := configItem.AsHttpConfigProviderSpec()
			if err != nil {
				log.WithError(err).Warn("skipping HTTP config item that failed to decode")
				continue
			}
			suffix := ""
			if httpSpec.HttpRef.Suffix != nil {
				suffix = *httpSpec.HttpRef.Suffix
			}
			if isParameterized(suffix) {
				continue
			}
			warnDuplicateConfigName(log, seenNames, warnedNames, httpSpec.Name, i, fleetName, deviceName)
			key := httpResourceKey(httpSpec.HttpRef.Repository, suffix)
			if _, exists := refs[key]; exists {
				existing := refs[key]
				existing.AddConfigProviderName(httpSpec.Name)
				refs[key] = existing
				continue
			}
			fn := fleetName
			dn := deviceName
			refs[key] = model.DependencyRef{
				FleetName:           &fn,
				DeviceName:          &dn,
				RefType:             "http",
				ResourceKey:         key,
				RepositoryName:      &httpSpec.HttpRef.Repository,
				HTTPSuffix:          httpSpec.HttpRef.Suffix,
				ConfigProviderName:  httpSpec.Name,
				ConfigProviderNames: model.StringArray{httpSpec.Name},
			}
		case domain.KubernetesSecretProviderType:
			k8sSpec, err := configItem.AsKubernetesSecretProviderSpec()
			if err != nil {
				log.WithError(err).Warn("skipping K8s secret config item that failed to decode")
				continue
			}
			if isParameterized(k8sSpec.SecretRef.Namespace) || isParameterized(k8sSpec.SecretRef.Name) {
				continue
			}
			warnDuplicateConfigName(log, seenNames, warnedNames, k8sSpec.Name, i, fleetName, deviceName)
			key := fmt.Sprintf("secret:%s/%s", k8sSpec.SecretRef.Namespace, k8sSpec.SecretRef.Name)
			if _, exists := refs[key]; exists {
				existing := refs[key]
				existing.AddConfigProviderName(k8sSpec.Name)
				refs[key] = existing
				continue
			}
			fn := fleetName
			dn := deviceName
			refs[key] = model.DependencyRef{
				FleetName:           &fn,
				DeviceName:          &dn,
				RefType:             "secret",
				ResourceKey:         key,
				SecretName:          &k8sSpec.SecretRef.Name,
				SecretNamespace:     &k8sSpec.SecretRef.Namespace,
				ConfigProviderName:  k8sSpec.Name,
				ConfigProviderNames: model.StringArray{k8sSpec.Name},
			}
		}
	}

	result := make([]model.DependencyRef, 0, len(refs))
	for _, ref := range refs {
		result = append(result, ref)
	}
	return result
}

// warnDuplicateConfigName logs a single warning per unique duplicate name to
// surface pre-existing specs that have not yet been corrected. The warnedNames
// map ensures each name is warned about at most once per call to collectConfigRefs,
// preventing log spam on repeated invocations for the same spec.
func warnDuplicateConfigName(log logrus.FieldLogger, seenNames, warnedNames map[string]struct{}, name string, idx int, fleetName, deviceName string) {
	if _, seen := seenNames[name]; seen {
		if _, alreadyWarned := warnedNames[name]; !alreadyWarned {
			log.WithField("duplicate_config_name", name).Warnf(
				"config[%d] has duplicate name %q (fleet=%q device=%q); dependency sync may be unreliable until the spec is corrected",
				idx, name, fleetName, deviceName)
			warnedNames[name] = struct{}{}
		}
	}
	seenNames[name] = struct{}{}
}

func isParameterized(s string) bool {
	return strings.Contains(s, "{{") && strings.Contains(s, "}}")
}

func shouldPopulateDependencyRefs(_ context.Context, event domain.Event, log logrus.FieldLogger) bool {
	switch event.InvolvedObject.Kind {
	case domain.FleetKind:
		switch event.Reason {
		case domain.EventReasonResourceCreated:
			return true
		case domain.EventReasonResourceUpdated:
			return hasUpdatedFields(event.Details, log, domain.SpecTemplate)
		case domain.EventReasonResourceDeleted:
			return true
		}
	case domain.DeviceKind:
		switch event.Reason {
		case domain.EventReasonResourceCreated:
			return true
		case domain.EventReasonResourceUpdated:
			return hasUpdatedFields(event.Details, log, domain.Spec)
		case domain.EventReasonResourceDeleted:
			return true
		}
	}
	return false
}
