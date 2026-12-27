package labelsyncmapping

import (
	"context"
	"sort"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/common"
	labelsyncmappingstore "github.com/flightctl/flightctl/internal/store/labelsyncmapping"
	"github.com/google/uuid"
)

func (h *ServiceHandler) GetDeviceLabelSyncProvenance(ctx context.Context, orgID uuid.UUID, deviceName string) (*domain.LabelSyncProvenanceList, domain.Status) {
	deviceSnapshot, err := h.deviceStore.GetLabelSnapshot(ctx, orgID, deviceName)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.DeviceKind, &deviceName)
	}
	mappingSnapshot, err := h.store.GetDeviceMappingsSnapshot(ctx, orgID)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.LabelSyncMappingKind, nil)
	}

	mappingNames := currentMappingNamesByID(mappingSnapshot)
	ownersByKey := make(map[string]map[string]uuid.UUID, len(deviceSnapshot.Labels))
	for _, label := range deviceSnapshot.Labels {
		if label.MappingID == nil {
			continue
		}
		mappingName, found := mappingNames[*label.MappingID]
		if !found {
			continue
		}
		if ownersByKey[label.Key] == nil {
			ownersByKey[label.Key] = make(map[string]uuid.UUID)
		}
		ownersByKey[label.Key][mappingName] = *label.MappingID
	}

	items := make([]domain.LabelSyncProvenanceItem, 0, len(ownersByKey))
	keys := make([]string, 0, len(ownersByKey))
	for key := range ownersByKey {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		items = append(items, provenanceItem(key, ownersByKey[key]))
	}
	return &domain.LabelSyncProvenanceList{Items: items}, domain.StatusOK()
}

func (h *ServiceHandler) GetLabelSyncProvenance(ctx context.Context, orgID uuid.UUID, labelKeys []string) (*domain.LabelSyncProvenanceList, domain.Status) {
	if len(labelKeys) == 0 || len(labelKeys) > MaxProvenanceLabelKeys {
		return nil, domain.StatusBadRequest("labelKeys must contain between 1 and 50 keys")
	}
	for _, key := range labelKeys {
		if key == "" {
			return nil, domain.StatusBadRequest("labelKeys must not contain empty keys")
		}
	}

	ownerIDsByKey, err := h.deviceStore.GetLabelSyncMappingIDsByKeys(ctx, orgID, labelKeys)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.LabelSyncMappingKind, nil)
	}
	mappingSnapshot, err := h.store.GetDeviceMappingsSnapshot(ctx, orgID)
	if err != nil {
		return nil, common.StoreErrorToApiStatus(err, false, domain.LabelSyncMappingKind, nil)
	}
	mappingNames := currentMappingNamesByID(mappingSnapshot)

	items := make([]domain.LabelSyncProvenanceItem, 0, len(labelKeys))
	for _, key := range labelKeys {
		owners := make(map[string]uuid.UUID, len(ownerIDsByKey[key]))
		for _, ownerID := range ownerIDsByKey[key] {
			if mappingName, found := mappingNames[ownerID]; found {
				owners[mappingName] = ownerID
			}
		}
		items = append(items, provenanceItem(key, owners))
	}
	return &domain.LabelSyncProvenanceList{Items: items}, domain.StatusOK()
}

func currentMappingNamesByID(snapshot labelsyncmappingstore.DeviceMappingsSnapshot) map[uuid.UUID]string {
	mappingNames := make(map[uuid.UUID]string, len(snapshot.Mappings))
	for _, mapping := range snapshot.Mappings {
		if mapping.Mapping.Metadata.DeletionTimestamp != nil || mapping.Mapping.Metadata.Name == nil {
			continue
		}
		mappingNames[mapping.ID] = *mapping.Mapping.Metadata.Name
	}
	return mappingNames
}

// provenanceItem lists the owners of a label by name. ownersByName has their UIDs.
func provenanceItem(key string, ownersByName map[string]uuid.UUID) domain.LabelSyncProvenanceItem {
	names := make([]string, 0, len(ownersByName))
	for name := range ownersByName {
		names = append(names, name)
	}
	sort.Strings(names)
	uids := make([]string, len(names))
	for i, name := range names {
		uids[i] = ownersByName[name].String()
	}
	return domain.LabelSyncProvenanceItem{Key: key, Owners: names, OwnerUIDs: uids}
}
