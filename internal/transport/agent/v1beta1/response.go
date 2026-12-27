package agenttransportv1beta1

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/transport"
)

// SetResponse writes an HTTP response, converting domain.Status to the
// v1beta1 API Status via the handler's converter.
// For 2xx responses, body is encoded; for non-2xx, the converted status is encoded.
// UIDs are left out, because they are not part of the agent API.
func (s *AgentTransportHandler) SetResponse(w http.ResponseWriter, body any, status domain.Status) {
	apiStatus := s.converter.Common().StatusFromDomain(status)
	transport.WriteJSONResponse(w, withoutUIDs(body), apiStatus, int(status.Code))
}

// withoutUIDs returns a copy of a resource without its UIDs, or any other body unchanged.
func withoutUIDs(body any) any {
	switch resource := body.(type) {
	case *api.Device:
		if resource != nil {
			result := *resource
			clearUIDs(&result.Metadata)
			return &result
		}
	case *api.EnrollmentRequest:
		if resource != nil {
			result := *resource
			clearUIDs(&result.Metadata)
			if resource.Status != nil {
				status := *resource.Status
				status.EnrollmentCertificateUid, status.EnrollmentPolicyUid = nil, nil
				result.Status = &status
			}
			return &result
		}
	case *api.CertificateSigningRequest:
		if resource != nil {
			result := *resource
			clearUIDs(&result.Metadata)
			return &result
		}
	}
	return body
}

func clearUIDs(meta *api.ObjectMeta) {
	meta.Uid = nil
	meta.OwnerUid = nil
}

// SetParseFailureResponse writes an error response for JSON decode failures.
func (s *AgentTransportHandler) SetParseFailureResponse(w http.ResponseWriter, err error) {
	// kin-openapi's format:byte regex allows base64url chars (-_) that Go's
	// encoding/json rejects when decoding []byte fields (strict standard base64).
	// This can be removed once kin-openapi supports OpenAPI 3.1 contentEncoding: base64,
	// which would validate base64 at the middleware layer before reaching json.Decode.
	var b64err base64.CorruptInputError
	if errors.As(err, &b64err) {
		s.SetResponse(w, nil, domain.StatusBadRequest(fmt.Sprintf("can't decode JSON body: %v", err)))
		return
	}
	// A decode failure not caught by OpenAPI validation indicates an uncaught
	// validation gap -- report as 500 so it surfaces for investigation.
	s.SetResponse(w, nil, domain.StatusInternalServerError(fmt.Sprintf("can't decode JSON body: %v", err)))
}
