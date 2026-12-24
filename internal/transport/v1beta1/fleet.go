package transportv1beta1

import (
	"encoding/json"
	"net/http"

	apiv1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/contextutil"
	"github.com/flightctl/flightctl/internal/domain"
	fleetservice "github.com/flightctl/flightctl/internal/service/fleet"
	"github.com/flightctl/flightctl/internal/transport"
)

// (POST /api/v1/fleets)
func (h *TransportHandler) CreateFleet(w http.ResponseWriter, r *http.Request) {
	var fleet apiv1beta1.Fleet
	if err := json.NewDecoder(r.Body).Decode(&fleet); err != nil {
		h.SetParseFailureResponse(w, err)
		return
	}

	domainFleet, err := h.converter.Fleet().ToDomainE(fleet)
	if err != nil {
		h.SetResponse(w, nil, domain.StatusBadRequest(err.Error()))
		return
	}
	ctx := contextutil.WithPublicV1Beta1(r.Context())
	body, status := fleetservice.CreateFleetFromUntrusted(ctx, h.fleet, transport.OrgIDFromContext(ctx), domainFleet)
	h.setFleetResponse(w, body, status)
}

// (GET /api/v1/fleets)
func (h *TransportHandler) ListFleets(w http.ResponseWriter, r *http.Request, params apiv1beta1.ListFleetsParams) {
	domainParams := h.converter.Fleet().ListParamsToDomain(params)
	body, status := h.fleet.ListFleets(r.Context(), transport.OrgIDFromContext(r.Context()), domainParams)
	h.setFleetListResponse(w, body, status)
}

// (GET /api/v1/fleets/{name})
func (h *TransportHandler) GetFleet(w http.ResponseWriter, r *http.Request, name string, params apiv1beta1.GetFleetParams) {
	domainParams := h.converter.Fleet().GetParamsToDomain(params)
	body, status := h.fleet.GetFleet(r.Context(), transport.OrgIDFromContext(r.Context()), name, domainParams)
	h.setFleetResponse(w, body, status)
}

// (PUT /api/v1/fleets/{name})
func (h *TransportHandler) ReplaceFleet(w http.ResponseWriter, r *http.Request, name string) {
	var fleet apiv1beta1.Fleet
	if err := json.NewDecoder(r.Body).Decode(&fleet); err != nil {
		h.SetParseFailureResponse(w, err)
		return
	}

	domainFleet, err := h.converter.Fleet().ToDomainE(fleet)
	if err != nil {
		h.SetResponse(w, nil, domain.StatusBadRequest(err.Error()))
		return
	}
	ctx := contextutil.WithPublicV1Beta1(r.Context())
	body, status := fleetservice.ReplaceFleetFromUntrusted(ctx, h.fleet, transport.OrgIDFromContext(ctx), name, domainFleet, true)
	h.setFleetResponse(w, body, status)
}

// (DELETE /api/v1/fleets/{name})
func (h *TransportHandler) DeleteFleet(w http.ResponseWriter, r *http.Request, name string) {
	status := h.fleet.DeleteFleet(r.Context(), transport.OrgIDFromContext(r.Context()), name, true)
	h.SetResponse(w, nil, status)
}

// (GET /api/v1/fleets/{name}/status)
func (h *TransportHandler) GetFleetStatus(w http.ResponseWriter, r *http.Request, name string) {
	body, status := h.fleet.GetFleetStatus(r.Context(), transport.OrgIDFromContext(r.Context()), name)
	h.setFleetResponse(w, body, status)
}

// (PUT /api/v1/fleets/{name}/status)
func (h *TransportHandler) ReplaceFleetStatus(w http.ResponseWriter, r *http.Request, name string) {
	var fleet apiv1beta1.Fleet
	if err := json.NewDecoder(r.Body).Decode(&fleet); err != nil {
		h.SetParseFailureResponse(w, err)
		return
	}

	domainFleet, err := h.converter.Fleet().ToDomainE(fleet)
	if err != nil {
		h.SetResponse(w, nil, domain.StatusBadRequest(err.Error()))
		return
	}
	body, status := h.fleet.ReplaceFleetStatus(r.Context(), transport.OrgIDFromContext(r.Context()), name, domainFleet)
	h.setFleetResponse(w, body, status)
}

// (PATCH /api/v1/fleets/{name})
func (h *TransportHandler) PatchFleet(w http.ResponseWriter, r *http.Request, name string) {
	var patch apiv1beta1.PatchRequest
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		h.SetParseFailureResponse(w, err)
		return
	}

	domainPatch := h.converter.Common().PatchRequestToDomain(patch)
	ctx := contextutil.WithPublicV1Beta1(r.Context())
	body, status := h.fleet.PatchFleet(ctx, transport.OrgIDFromContext(ctx), name, domainPatch, true)
	h.setFleetResponse(w, body, status)
}

// (PATCH /api/v1/fleets/{name}/status)
func (h *TransportHandler) PatchFleetStatus(w http.ResponseWriter, r *http.Request, name string) {
	status := domain.StatusNotImplemented("not yet implemented")
	h.SetResponse(w, nil, status)
}

// (POST /api/v1/fleets/{name}/applications/{appname}/actions/stop)
func (h *TransportHandler) StopFleetApplication(w http.ResponseWriter, r *http.Request, name string, appname string) {
	body, status := h.fleet.StopFleetApplication(r.Context(), transport.OrgIDFromContext(r.Context()), name, appname)
	h.setFleetResponse(w, body, status)
}

// (POST /api/v1/fleets/{name}/applications/{appname}/actions/start)
func (h *TransportHandler) StartFleetApplication(w http.ResponseWriter, r *http.Request, name string, appname string) {
	body, status := h.fleet.StartFleetApplication(r.Context(), transport.OrgIDFromContext(r.Context()), name, appname)
	h.setFleetResponse(w, body, status)
}
