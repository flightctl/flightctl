package firmware

import (
	"context"
	"fmt"
	"time"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	agentclient "github.com/flightctl/flightctl/internal/api/client/agent"
)

const (
	firmwareReportSequenceRange = int64(1 << 32)
	// JSON Patch numbers pass through a float64 decoder.
	maxFirmwareReportSequence  = int64(1<<53 - 1)
	firmwareReportSequencePath = "/status/firmware/reportSequence"
)

type firmwareStatusPatcher interface {
	PatchDeviceStatusWithResult(context.Context, string, api.PatchRequest, ...agentclient.RequestEditorFn) (*api.Device, error)
}

// recoverFirmwareReportSequence reserves a higher range using a test operation
// against the stored watermark. Delayed reports from the previous range can
// never exceed the new watermark, even if the server never saw them before.
func recoverFirmwareReportSequence(ctx context.Context, name string, client firmwareStatusPatcher, readiness Readiness, persist func(int64) error) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	device, err := client.PatchDeviceStatusWithResult(ctx, name, api.PatchRequest{{
		Op: api.Test, Path: "/metadata/name", Value: name,
	}})
	if err != nil {
		return 0, fmt.Errorf("read stored firmware report sequence: %w", err)
	}
	// A full status test also checks for firmware absence. JSON Patch cannot
	// test for the absence of an individual object member.
	if device == nil || device.Status == nil {
		return 0, fmt.Errorf("missing device status during firmware report recovery")
	}
	checkPath, checkValue := "/status", any(device.Status)
	var previous int64
	if stored := device.Status.Firmware; stored != nil {
		checkPath, checkValue = "/status/firmware", stored
		if stored.ReportSequence != nil {
			previous = *stored.ReportSequence
		}
	}
	watermark := (previous/firmwareReportSequenceRange + 1) * firmwareReportSequenceRange
	if watermark <= previous || watermark >= maxFirmwareReportSequence {
		return 0, fmt.Errorf("firmware report sequence exhausted")
	}
	// A negative value means the range is pending. A restart must recover
	// again before using a sequence from that range.
	if err := persist(-watermark); err != nil {
		return 0, err
	}
	patch := api.PatchRequest{{Op: api.Test, Path: checkPath, Value: checkValue}}
	stored := device.Status.Firmware
	if stored == nil {
		patch = append(patch, api.PatchRequest{{Op: api.Add, Path: "/status/firmware", Value: api.FirmwareStatus{
			BootID: readiness.BootID, ObservedAt: readiness.ObservedAt,
			Components: []api.FirmwareComponentStatus{}, ReportSequence: &watermark,
		}}}...)
	} else {
		patch = append(patch, api.PatchRequest{
			{Op: api.Add, Path: firmwareReportSequencePath, Value: watermark},
			{Op: api.Replace, Path: "/status/firmware/bootID", Value: readiness.BootID},
			{Op: api.Replace, Path: "/status/firmware/observedAt", Value: readiness.ObservedAt},
		}...)
		if stored.Support != nil {
			patch = append(patch, api.PatchRequest{{Op: api.Remove, Path: "/status/firmware/support"}}...)
		}
	}
	device, err = client.PatchDeviceStatusWithResult(ctx, name, patch)
	if err != nil {
		return 0, fmt.Errorf("reserve firmware report sequence range: %w", err)
	}
	if device == nil || device.Status == nil || device.Status.Firmware == nil ||
		device.Status.Firmware.ReportSequence == nil || *device.Status.Firmware.ReportSequence != watermark {
		return 0, fmt.Errorf("firmware report sequence range was not reserved")
	}
	return watermark, nil
}
