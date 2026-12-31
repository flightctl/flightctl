// Package federateddevice exposes the federated inventory store under the
// per-resource package path used by the other stores. The implementation
// lives in internal/store so it can reuse the shared query helpers.
package federateddevice

import (
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

type Store = store.FederatedDeviceStore
type FederatedDeviceStore = store.FederatedDeviceStore
type StoreAPI = store.FederatedDeviceStoreAPI
type ListParams = store.FederatedDeviceListParams
type FederatedDeviceListParams = store.FederatedDeviceListParams
type ListResult = store.FederatedDeviceList
type FederatedDeviceList = store.FederatedDeviceList
type FederatedDeviceListMetadata = store.FederatedDeviceListMetadata

type FederatedDevice = model.FederatedDevice
type AllDevice = model.FederatedDevice
type DeviceReportState = model.DeviceReportState
type FederatedDeviceDirty = model.FederatedDeviceDirty
type FederatedFleetRef = model.FederatedFleetRef
type FederatedCatalogItemRef = model.FederatedCatalogItemRef
type FederatedRepositoryRef = model.FederatedRepositoryRef

func NewStore(db *gorm.DB, log logrus.FieldLogger) *store.FederatedDeviceStore {
	return store.NewFederatedDeviceStore(db, log)
}

func NewFederatedDeviceStore(db *gorm.DB, log logrus.FieldLogger) *store.FederatedDeviceStore {
	return store.NewFederatedDeviceStore(db, log)
}
