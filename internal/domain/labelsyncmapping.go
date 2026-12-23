package domain

import v1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"

type LabelSyncMapping = v1beta1.LabelSyncMapping
type LabelSyncMappingList = v1beta1.LabelSyncMappingList
type LabelSyncMappingSpec = v1beta1.LabelSyncMappingSpec
type LabelSyncMappingStatus = v1beta1.LabelSyncMappingStatus
type LabelSyncMappingResourceType = v1beta1.LabelSyncMappingSpecResourceType
type ListLabelSyncMappingsParams = v1beta1.ListLabelSyncMappingsParams

const (
	LabelSyncMappingDevice               = v1beta1.LabelSyncMappingSpecResourceTypeDevice
	LabelSyncMappingKindLabelSyncMapping = v1beta1.LabelSyncMappingKindLabelSyncMapping
)
