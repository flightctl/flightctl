package domain

import (
	v1alpha1 "github.com/flightctl/flightctl/api/core/v1alpha1"
	v1beta1 "github.com/flightctl/flightctl/api/core/v1beta1"
)

// Status represents an API response status.
type Status = v1beta1.Status

// StatusDetails carries machine-readable recovery state for a rejected write.
type StatusDetails = v1beta1.StatusDetails

const StatusReasonFirmwareAttemptMissing = v1beta1.StatusReasonFirmwareAttemptMissing

const StatusReasonStaleStatusVersion = v1beta1.StatusReasonStaleStatusVersion

const StatusReasonEnrollmentHookTransitionConflict = v1beta1.StatusReasonEnrollmentHookTransitionConflict

// MaxAgentStatusVersion is the largest status version an agent can represent
// exactly in JSON.
const MaxAgentStatusVersion = v1beta1.MaxAgentStatusVersion

// MaxEnrollmentHookOutcomeMessageLength is the maximum length of an
// enrollment hook outcome message.
const MaxEnrollmentHookOutcomeMessageLength = v1beta1.MaxEnrollmentHookOutcomeMessageLength

// Status constructors
var (
	StatusOK                      = v1beta1.StatusOK
	StatusCreated                 = v1beta1.StatusCreated
	StatusNoContent               = v1beta1.StatusNoContent
	StatusBadRequest              = v1beta1.StatusBadRequest
	StatusUnprocessableEntity     = v1beta1.StatusUnprocessableEntity
	StatusUnauthorized            = v1beta1.StatusUnauthorized
	StatusForbidden               = v1beta1.StatusForbidden
	StatusResourceNotFound        = v1beta1.StatusResourceNotFound
	StatusConflict                = v1beta1.StatusConflict
	StatusResourceVersionConflict = v1beta1.StatusResourceVersionConflict
	StatusInternalServerError     = v1beta1.StatusInternalServerError
	StatusNotImplemented          = v1beta1.StatusNotImplemented
	StatusTooManyRequests         = v1beta1.StatusTooManyRequests
	StatusAuthNotConfigured       = v1beta1.StatusAuthNotConfigured
	StatusServiceUnavailable      = v1beta1.StatusServiceUnavailable
)

// Status helper functions
var (
	NewSuccessStatus = v1beta1.NewSuccessStatus
	NewFailureStatus = v1beta1.NewFailureStatus
)

// PatchRequest represents an RFC 6902 JSON Patch request.
type PatchRequest = v1beta1.PatchRequest
type PatchRequestOp = v1beta1.PatchRequestOp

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
