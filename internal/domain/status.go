package domain

import (
	"net/http"

	v1alpha1 "github.com/flightctl/flightctl/api/core/v1alpha1"
	v1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
	apiversioning "github.com/flightctl/flightctl/api/versioning"
)

// Status represents an API response status.
type Status = PrivateStatus

// StatusDetails carries machine-readable recovery state for a rejected write.
type StatusDetails = PrivateStatusDetails

const StatusReasonFirmwareAttemptMissing = "FirmwareAttemptMissing"

const StatusReasonStaleStatusVersion = v1beta1.StatusReasonStaleStatusVersion

const StatusReasonEnrollmentHookTransitionConflict = v1beta1.StatusReasonEnrollmentHookTransitionConflict

// MaxAgentStatusVersion is the largest status version an agent can represent
// exactly in JSON.
const MaxAgentStatusVersion = v1beta1.MaxAgentStatusVersion

// MaxEnrollmentHookOutcomeMessageLength is the maximum length of an
// enrollment hook outcome message.
const MaxEnrollmentHookOutcomeMessageLength = v1beta1.MaxEnrollmentHookOutcomeMessageLength

// StatusFromPublic converts a public v1beta1 status into the private domain
// status, dropping any private recovery state.
func StatusFromPublic(s v1beta1.Status) Status {
	out := Status{
		ApiVersion: s.ApiVersion,
		Kind:       s.Kind,
		Code:       s.Code,
		Message:    s.Message,
		Reason:     s.Reason,
		Status:     s.Status,
	}
	if s.Details != nil {
		out.Details = &StatusDetails{
			AgentStatusVersion:       s.Details.AgentStatusVersion,
			EnrollmentHooksCondition: s.Details.EnrollmentHooksCondition,
		}
	}
	return out
}

// Status constructors
func NewSuccessStatus(code int32, reason string, message string) Status {
	return Status{
		ApiVersion: apiversioning.QualifiedV1Beta1,
		Kind:       v1beta1.StatusKind,
		Status:     "Success",
		Code:       code,
		Reason:     reason,
		Message:    message,
	}
}

func NewFailureStatus(code int32, reason string, message string) Status {
	return Status{
		ApiVersion: apiversioning.QualifiedV1Beta1,
		Kind:       v1beta1.StatusKind,
		Status:     "Failure",
		Code:       code,
		Reason:     reason,
		Message:    message,
	}
}

func StatusOK() Status {
	return NewSuccessStatus(http.StatusOK, http.StatusText(http.StatusOK), "")
}

func StatusCreated() Status {
	return NewSuccessStatus(http.StatusCreated, http.StatusText(http.StatusCreated), "")
}

func StatusNoContent() Status {
	return NewSuccessStatus(http.StatusNoContent, http.StatusText(http.StatusNoContent), "")
}

func StatusBadRequest(message string) Status {
	return NewFailureStatus(http.StatusBadRequest, http.StatusText(http.StatusBadRequest), message)
}

func StatusUnprocessableEntity(message string) Status {
	return NewFailureStatus(http.StatusUnprocessableEntity, http.StatusText(http.StatusUnprocessableEntity), message)
}

func StatusUnauthorized(message string) Status {
	return NewFailureStatus(http.StatusUnauthorized, http.StatusText(http.StatusUnauthorized), message)
}

func StatusForbidden(message string) Status {
	return NewFailureStatus(http.StatusForbidden, http.StatusText(http.StatusForbidden), message)
}

func StatusResourceNotFound(kind, name string) Status {
	return NewFailureStatus(http.StatusNotFound, http.StatusText(http.StatusNotFound), kind+" of name \""+name+"\" not found")
}

func StatusConflict(message string) Status {
	return NewFailureStatus(http.StatusConflict, http.StatusText(http.StatusConflict), message)
}

func StatusResourceVersionConflict(message string) Status {
	return NewFailureStatus(http.StatusConflict, http.StatusText(http.StatusConflict), message)
}

func StatusInternalServerError(message string) Status {
	return NewFailureStatus(http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError), message)
}

func StatusNotImplemented(message string) Status {
	return NewFailureStatus(http.StatusNotImplemented, http.StatusText(http.StatusNotImplemented), message)
}

func StatusAuthNotConfigured(message string) Status {
	return NewFailureStatus(http.StatusTeapot, "Auth not configured", message)
}

func StatusTooManyRequests(message string) Status {
	return NewFailureStatus(http.StatusTooManyRequests, http.StatusText(http.StatusTooManyRequests), message)
}

func StatusServiceUnavailable(message string) Status {
	return NewFailureStatus(http.StatusServiceUnavailable, http.StatusText(http.StatusServiceUnavailable), message)
}

// PatchRequest represents an RFC 6902 JSON Patch request.
type PatchRequest = v1beta1.PatchRequest
type PatchRequestOp = v1beta1.PatchRequestOp

const (
	Add     = v1beta1.Add
	Remove  = v1beta1.Remove
	Replace = v1beta1.Replace
	Test    = v1beta1.Test
)

const (
	PatchOpAdd     = v1beta1.Add
	PatchOpRemove  = v1beta1.Remove
	PatchOpReplace = v1beta1.Replace
	PatchOpTest    = v1beta1.Test
)

// GetSwagger returns the v1beta1 OpenAPI spec - re-exported for service layer access due to depguard rules
var GetSwagger = v1beta1.GetSpec

// GetV1Alpha1Swagger returns the v1alpha1 OpenAPI spec (for alpha-stage resources like Catalog)
var GetV1Alpha1Swagger = v1alpha1.GetSpec
