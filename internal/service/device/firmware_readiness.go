package device

import (
	"errors"
	"net/http"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/firmware"
	"github.com/samber/lo"
)

var (
	errFirmwareReportSequenceConflict       = errors.New("status.firmware: stale report or conflicting report sequence")
	errFirmwareReadinessNotReportedByDevice = errors.New("firmware acquisition readiness must be reported by the Device")
)

func reportsAcquisitionReady(report *domain.FirmwareStatus) bool {
	return report != nil && report.Support != nil && report.Support.ApiVersion == 2 && lo.FromPtr(report.Support.AcquisitionReady)
}

func checkFirmwareReportSequence(stored, reported *domain.FirmwareStatus) error {
	if stored == nil || reported == nil || stored.ReportSequence == nil || reported.ReportSequence == nil {
		return nil
	}
	current, next := *stored.ReportSequence, *reported.ReportSequence
	if next < current || (next == current && !firmware.FirmwareStatusEqual(stored, reported)) {
		return errFirmwareReportSequenceConflict
	}
	return nil
}

func firmwareStatusWriteError(err error) domain.Status {
	if errors.Is(err, errFirmwareReadinessNotReportedByDevice) {
		return domain.StatusForbidden(err.Error())
	}
	if errors.Is(err, errFirmwareReportSequenceConflict) {
		return domain.NewFailureStatus(http.StatusConflict, domain.StatusReasonFirmwareReportSequenceConflict, err.Error())
	}
	return domain.StatusBadRequest(err.Error())
}
