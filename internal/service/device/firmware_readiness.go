package device

import (
	"errors"
	"net/http"

	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/service/common"
)

var errFirmwareReportSequenceConflict = errors.New("status.firmware: stale report or conflicting report sequence")

func checkFirmwareReportSequence(stored, reported *domain.FirmwareStatus) error {
	if stored == nil || reported == nil || stored.ReportSequence == nil || reported.ReportSequence == nil {
		return nil
	}
	current, next := *stored.ReportSequence, *reported.ReportSequence
	if next < current || (next == current && !common.FirmwareStatusEqual(stored, reported)) {
		return errFirmwareReportSequenceConflict
	}
	return nil
}

func firmwareStatusWriteError(err error) domain.Status {
	if errors.Is(err, errFirmwareReportSequenceConflict) {
		return domain.NewFailureStatus(http.StatusConflict, domain.StatusReasonFirmwareReportSequenceConflict, err.Error())
	}
	return domain.StatusBadRequest(err.Error())
}
