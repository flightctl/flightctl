package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
)

var ErrFirmwareRenderUnavailable = errors.New("firmware acquisition render unavailable")

// GetAcquisitionRender reads the current full target before local selection or cancellation.
func (m *management) GetAcquisitionRender(ctx context.Context, name string) (*api.Device, error) {
	if name == "" {
		return nil, ErrFirmwareRenderUnavailable
	}
	response, err := m.client.GetRenderedDevice(ctx, name, nil, func(_ context.Context, req *http.Request) error {
		req.Header.Set("Cache-Control", "no-cache, no-store")
		req.Header.Del("If-None-Match")
		req.Header.Del("If-Modified-Since")
		return nil
	})
	if err != nil {
		return nil, ErrFirmwareRenderUnavailable
	}
	// The response body is read-only; a close error cannot change the rendered
	// target validated below.
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, ErrFirmwareRenderUnavailable
	}
	const maxRenderBytes = 16 << 20
	data, err := io.ReadAll(io.LimitReader(response.Body, maxRenderBytes+1))
	if err != nil || len(data) > maxRenderBytes {
		return nil, ErrFirmwareRenderUnavailable
	}
	var target api.Device
	if err := json.Unmarshal(data, &target); err != nil || target.Metadata.Name == nil ||
		*target.Metadata.Name != name || target.Spec == nil || target.Version() == "" {
		return nil, ErrFirmwareRenderUnavailable
	}
	if target.Metadata.Annotations != nil && (*target.Metadata.Annotations)[api.DeviceAnnotationRenderedConsoleOnly] == "true" {
		return nil, ErrFirmwareRenderUnavailable
	}
	return &target, nil
}
