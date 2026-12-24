package transportv1beta1

import (
	"fmt"
	"net/http"

	"github.com/flightctl/flightctl/internal/domain"
)

// The public transport must never return a partial resource when a stored
// private config resource cannot be represented in the public contract.
// Conversion failures therefore replace the response with an error instead of
// silently omitting the offending entry.

func (h *TransportHandler) setDeviceResponse(w http.ResponseWriter, body *domain.Device, status domain.Status) {
	result, err := h.converter.Device().FromDomainE(body)
	if err != nil {
		h.SetResponse(w, nil, domain.StatusInternalServerError(fmt.Sprintf("converting device response: %v", err)))
		return
	}
	h.SetResponse(w, result, status)
}

func (h *TransportHandler) setDeviceListResponse(w http.ResponseWriter, body *domain.DeviceList, status domain.Status) {
	result, err := h.converter.Device().ListFromDomainE(body)
	if err != nil {
		h.SetResponse(w, nil, domain.StatusInternalServerError(fmt.Sprintf("converting device list response: %v", err)))
		return
	}
	h.SetResponse(w, result, status)
}

func (h *TransportHandler) setFleetResponse(w http.ResponseWriter, body *domain.Fleet, status domain.Status) {
	result, err := h.converter.Fleet().FromDomainE(body)
	if err != nil {
		h.SetResponse(w, nil, domain.StatusInternalServerError(fmt.Sprintf("converting fleet response: %v", err)))
		return
	}
	h.SetResponse(w, result, status)
}

func (h *TransportHandler) setFleetListResponse(w http.ResponseWriter, body *domain.FleetList, status domain.Status) {
	result, err := h.converter.Fleet().ListFromDomainE(body)
	if err != nil {
		h.SetResponse(w, nil, domain.StatusInternalServerError(fmt.Sprintf("converting fleet list response: %v", err)))
		return
	}
	h.SetResponse(w, result, status)
}

func (h *TransportHandler) setTemplateVersionResponse(w http.ResponseWriter, body *domain.TemplateVersion, status domain.Status) {
	result, err := h.converter.TemplateVersion().FromDomainE(body)
	if err != nil {
		h.SetResponse(w, nil, domain.StatusInternalServerError(fmt.Sprintf("converting template version response: %v", err)))
		return
	}
	h.SetResponse(w, result, status)
}

func (h *TransportHandler) setTemplateVersionListResponse(w http.ResponseWriter, body *domain.TemplateVersionList, status domain.Status) {
	result, err := h.converter.TemplateVersion().ListFromDomainE(body)
	if err != nil {
		h.SetResponse(w, nil, domain.StatusInternalServerError(fmt.Sprintf("converting template version list response: %v", err)))
		return
	}
	h.SetResponse(w, result, status)
}
