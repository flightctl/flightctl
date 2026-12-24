package agenttransportv1beta1

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/flightctl/flightctl/internal/api_server/middleware"
	"github.com/flightctl/flightctl/internal/consts"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/firmwarepolicy"
	"github.com/flightctl/flightctl/internal/service/enrollmentrequest"
	"github.com/flightctl/flightctl/internal/transport"
	"github.com/getkin/kin-openapi/openapi3"
	"github.com/go-chi/chi/v5"
)

// RegisterPrivateRoutes mounts the firmware-bearing agent transport. These
// routes are not part of the public OpenAPI contract and are only registered
// when the server firmware gate is enabled.
func (s *AgentTransportHandler) RegisterPrivateRoutes(r chi.Router) {
	r.Get("/devices/{name}/rendered", func(w http.ResponseWriter, r *http.Request) {
		s.GetRenderedDevicePrivate(w, r, chi.URLParam(r, "name"))
	})
	r.Put("/devices/{name}/status", func(w http.ResponseWriter, r *http.Request) {
		s.ReplaceDeviceStatusPrivate(w, r, chi.URLParam(r, "name"))
	})
	r.Get("/devices/{name}/firmwarepolicy", func(w http.ResponseWriter, r *http.Request) {
		params, err := firmwarePolicyPollParams(r)
		if err != nil {
			s.setPrivateResponse(w, nil, domain.StatusBadRequest("invalid firmware policy query"))
			return
		}
		s.GetFirmwarePolicy(w, r, chi.URLParam(r, "name"), params)
	})
	r.Put("/devices/{name}/firmwarepolicy", func(w http.ResponseWriter, r *http.Request) {
		s.AcknowledgeFirmwarePolicy(w, r, chi.URLParam(r, "name"))
	})
	r.Post("/enrollmentrequests", s.CreateEnrollmentRequestPrivate)
	r.Get("/enrollmentrequests/{name}", func(w http.ResponseWriter, r *http.Request) {
		s.GetEnrollmentRequestPrivate(w, r, chi.URLParam(r, "name"))
	})
}

func firmwarePolicyPollParams(r *http.Request) (firmwarepolicy.PollParams, error) {
	var params firmwarepolicy.PollParams
	if raw := r.URL.Query().Get("knownRevision"); raw != "" {
		revision, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return params, err
		}
		params.KnownRevision = &revision
	}
	if raw := r.URL.Query().Get("knownDigest"); raw != "" {
		params.KnownDigest = &raw
	}
	return params, nil
}

// GetRenderedDevicePrivate returns the complete private rendered device so
// firmware desired state reaches the agent.
func (s *AgentTransportHandler) GetRenderedDevicePrivate(w http.ResponseWriter, r *http.Request, name string) {
	if !s.authorizePolicyDevice(w, r, name) {
		return
	}
	params := domain.GetRenderedDeviceParams{}
	if known := r.URL.Query().Get("knownRenderedVersion"); known != "" {
		params.KnownRenderedVersion = &known
	}
	body, policyRequired, status := s.device.GetRenderedDeviceWithFirmwarePolicyCheck(r.Context(), transport.OrgIDFromContext(r.Context()), name, params)
	if policyRequired {
		w.Header().Set(firmwarepolicy.PolicyRequiredHeader, "true")
	}
	if body == nil {
		s.setPrivateResponse(w, nil, status)
		return
	}
	if body.Spec != nil && body.Spec.ConfigResources != nil {
		w.Header().Set("Cache-Control", "no-store")
	}
	s.setPrivateResponse(w, body, status)
}

// ReplaceDeviceStatusPrivate accepts the complete private status graph,
// including firmware, and returns private conflict details.
func (s *AgentTransportHandler) ReplaceDeviceStatusPrivate(w http.ResponseWriter, r *http.Request, name string) {
	fingerprint, auth := s.authenticateStatusDevice(w, r, name)
	if auth != agentIdentityOK {
		return
	}
	var device domain.Device
	if err := decodePrivateJSON(r.Body, &device, "PrivateDevice"); err != nil {
		s.setPrivateResponse(w, nil, domain.StatusBadRequest(fmt.Sprintf("can't decode JSON body: %v", err)))
		return
	}
	body, status := s.device.ReplaceDeviceStatus(r.Context(), transport.OrgIDFromContext(r.Context()), fingerprint, device, true)
	s.setPrivateResponse(w, body, status)
}

// CreateEnrollmentRequestPrivate accepts the private enrollment graph so the
// enrolling agent can report firmware status.
func (s *AgentTransportHandler) CreateEnrollmentRequestPrivate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if _, ok := ctx.Value(consts.IdentityCtxKey).(*middleware.EnrollmentIdentity); !ok {
		s.log.Error("enrollment identity is missing or invalid in context")
		s.setPrivateResponse(w, nil, domain.StatusUnauthorized(http.StatusText(http.StatusUnauthorized)))
		return
	}
	var request domain.EnrollmentRequest
	if err := decodePrivateJSON(r.Body, &request, "PrivateEnrollmentRequest"); err != nil {
		s.setPrivateResponse(w, nil, domain.StatusBadRequest(fmt.Sprintf("can't decode JSON body: %v", err)))
		return
	}
	body, status := enrollmentrequest.CreateEnrollmentRequestFromUntrusted(ctx, s.enrollmentrequest, transport.OrgIDFromContext(ctx), request)
	s.setPrivateResponse(w, body, status)
}

// GetEnrollmentRequestPrivate returns the private enrollment graph.
func (s *AgentTransportHandler) GetEnrollmentRequestPrivate(w http.ResponseWriter, r *http.Request, name string) {
	ctx := r.Context()
	if _, ok := ctx.Value(consts.IdentityCtxKey).(*middleware.EnrollmentIdentity); !ok {
		s.log.Error("enrollment identity is missing or invalid in context")
		s.setPrivateResponse(w, nil, domain.StatusUnauthorized(http.StatusText(http.StatusUnauthorized)))
		return
	}
	body, status := s.enrollmentrequest.GetEnrollmentRequest(ctx, transport.OrgIDFromContext(ctx), name)
	s.setPrivateResponse(w, body, status)
}

// setPrivateResponse writes private domain bodies and status details without
// passing through the sanitizing public converter.
func (s *AgentTransportHandler) setPrivateResponse(w http.ResponseWriter, body any, status domain.Status) {
	transport.WriteJSONResponse(w, body, status, int(status.Code))
}

// decodePrivateJSON keeps the private transport as strict as the public
// OpenAPI validator: field names must match the private schema exactly, null
// is rejected for non-nullable fields, and unknown fields and trailing JSON
// values are rejected instead of being silently discarded.
func decodePrivateJSON(r io.Reader, target any, schemaName string) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if err := validatePrivateJSONShape(raw, schemaName); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return fmt.Errorf("request body must contain a single JSON object")
		}
		return err
	}
	return nil
}

// validatePrivateJSONShape checks the parts of OpenAPI decoding that
// encoding/json does not enforce: exact property-name case and non-nullable
// values. Required fields and value formats stay with the existing private
// domain validation, which intentionally accepts partial status updates.
func validatePrivateJSONShape(raw []byte, schemaName string) error {
	var document any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&document); err != nil {
		return err
	}
	spec, err := domain.GetPrivateSpec()
	if err != nil {
		return fmt.Errorf("failed to load the private API schema: %w", err)
	}
	schema := spec.Components.Schemas[schemaName]
	if schema == nil || schema.Value == nil {
		return fmt.Errorf("the private API schema has no %s definition", schemaName)
	}
	return validatePrivateJSONValue(document, []*openapi3.SchemaRef{schema}, schemaName)
}

func validatePrivateJSONValue(value any, refs []*openapi3.SchemaRef, path string) error {
	schemas := expandPrivateJSONSchemas(refs)
	if len(schemas) == 0 {
		return nil
	}
	if value == nil {
		return nil
	}

	switch typed := value.(type) {
	case map[string]any:
		return validatePrivateJSONObject(typed, schemas, path)
	case []any:
		var itemRefs []*openapi3.SchemaRef
		for _, schema := range schemas {
			if schema.Items != nil {
				itemRefs = append(itemRefs, schema.Items)
			}
			itemRefs = append(itemRefs, schema.PrefixItems...)
		}
		if len(itemRefs) == 0 {
			return nil
		}
		for i, item := range typed {
			if err := validatePrivateJSONValue(item, itemRefs, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

func validatePrivateJSONObject(object map[string]any, schemas []*openapi3.Schema, path string) error {
	properties := make(map[string][]*openapi3.SchemaRef)
	var additional []*openapi3.SchemaRef
	closed := false
	for _, schema := range schemas {
		for name, ref := range schema.Properties {
			properties[name] = append(properties[name], ref)
		}
		if schema.AdditionalProperties.Has != nil && !*schema.AdditionalProperties.Has {
			closed = true
		}
		if schema.AdditionalProperties.Schema != nil {
			additional = append(additional, schema.AdditionalProperties.Schema)
		}
	}

	for name, value := range object {
		if refs := properties[name]; len(refs) > 0 {
			if value == nil && privateJSONFirmwareSchema(refs) {
				return fmt.Errorf("%s.%s: null is not allowed", path, name)
			}
			if err := validatePrivateJSONValue(value, refs, path+"."+name); err != nil {
				return err
			}
			continue
		}
		for propertyName := range properties {
			if strings.EqualFold(name, propertyName) {
				return fmt.Errorf("%s: property %q is unsupported; use %q", path, name, propertyName)
			}
		}
		if closed {
			return fmt.Errorf("%s: property %q is unsupported", path, name)
		}
		if len(additional) > 0 {
			if err := validatePrivateJSONValue(value, additional, path+"."+name); err != nil {
				return err
			}
		}
	}
	return nil
}

func expandPrivateJSONSchemas(refs []*openapi3.SchemaRef) []*openapi3.Schema {
	seen := make(map[*openapi3.Schema]bool)
	var expanded []*openapi3.Schema
	var add func(*openapi3.SchemaRef)
	add = func(ref *openapi3.SchemaRef) {
		if ref == nil || ref.Value == nil || seen[ref.Value] {
			return
		}
		seen[ref.Value] = true
		expanded = append(expanded, ref.Value)
		for _, child := range ref.Value.AllOf {
			add(child)
		}
		for _, child := range ref.Value.AnyOf {
			add(child)
		}
		for _, child := range ref.Value.OneOf {
			add(child)
		}
	}
	for _, ref := range refs {
		add(ref)
	}
	return expanded
}

func privateJSONFirmwareSchema(refs []*openapi3.SchemaRef) bool {
	for _, schema := range refs {
		if schema == nil {
			continue
		}
		if strings.HasSuffix(schema.Ref, "/PrivateFirmwareSpec") || strings.HasSuffix(schema.Ref, "/PrivateFirmwareStatus") {
			return true
		}
	}
	return false
}
