package device

import (
	"errors"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/samber/lo"
)

var (
	errFirmwareReadinessNotReportedByDevice = errors.New("firmware acquisition readiness must be reported by the Device")
	errFirmwareStatusUnsupportedPublic      = errors.New("status.firmware is not supported in v1beta1")
)

func reportsAcquisitionReady(report *domain.FirmwareStatus) bool {
	return report != nil && report.Support != nil && report.Support.ApiVersion == 2 && lo.FromPtr(report.Support.AcquisitionReady)
}

func firmwareStatusWriteError(err error) domain.Status {
	if errors.Is(err, errFirmwareReadinessNotReportedByDevice) {
		return domain.StatusForbidden(err.Error())
	}
	return domain.StatusBadRequest(err.Error())
}
