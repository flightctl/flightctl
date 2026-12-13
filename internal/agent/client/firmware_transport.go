package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	agentclient "github.com/flightctl/flightctl/internal/api/client/agent"
	"github.com/flightctl/flightctl/internal/firmwaretransport"
)

var ErrFirmwareTransportUnavailable = errors.New("firmware acquisition transport unavailable")

func (m *management) GetFirmwareTransport(ctx context.Context, name string, params agentclient.GetFirmwareTransportParams) (firmwaretransport.Binding, error) {
	if name == "" || params.RenderedVersion == "" || params.FirmwareBootID == "" ||
		params.FirmwareReportSequence <= 0 || len(params.Repository) == 0 {
		return firmwaretransport.Binding{}, ErrFirmwareTransportUnavailable
	}
	response, err := m.client.GetFirmwareTransport(ctx, name, &params, func(_ context.Context, req *http.Request) error {
		req.Header.Set("Cache-Control", "no-cache, no-store")
		req.Header.Del("If-None-Match")
		req.Header.Del("If-Modified-Since")
		return nil
	})
	if err != nil {
		return firmwaretransport.Binding{}, ErrFirmwareTransportUnavailable
	}
	defer func() { _ = response.Body.Close() }()
	cacheControl := strings.Join(response.Header.Values("Cache-Control"), ",")
	if response.StatusCode != http.StatusOK || !slices.ContainsFunc(strings.Split(cacheControl, ","), func(directive string) bool {
		return strings.EqualFold(strings.TrimSpace(directive), "no-store")
	}) {
		return firmwaretransport.Binding{}, ErrFirmwareTransportUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, firmwaretransport.MaxBindingBytes+1))
	if err != nil {
		return firmwaretransport.Binding{}, ErrFirmwareTransportUnavailable
	}
	binding, err := firmwaretransport.Decode(data)
	if err != nil || len(binding.Sources) != len(params.Repository) {
		return firmwaretransport.Binding{}, ErrFirmwareTransportUnavailable
	}
	for _, source := range binding.Sources {
		if !slices.Contains(params.Repository, source.Repository) {
			return firmwaretransport.Binding{}, ErrFirmwareTransportUnavailable
		}
	}
	return binding, nil
}
