package flterrors

import (
	"errors"
)

var (
	ErrResourceIsNil                       = errors.New("resource is nil")
	ErrResourceNameIsNil                   = errors.New("metadata.name is not set")
	ErrResourceOwnerIsNil                  = errors.New("metadata.owner not set")
	ErrOwnerNotFound                       = errors.New("the owner does not exist")
	ErrResourceNotFound                    = errors.New("resource not found")
	ErrParentResourceNotFound              = errors.New("parent resource not found")
	ErrUpdatingResourceWithOwnerNotAllowed = errors.New("updating the resource is not allowed because it has an owner")
	ErrDeletingResourceWithOwnerNotAllowed = errors.New("deleting the resource is not allowed because it has an owner")
	ErrResourceNotEmpty                    = errors.New("resource cannot be deleted because it contains child resources")
	ErrResourceInUse                       = errors.New("resource cannot be modified or deleted because it is in use by devices")
	ErrDuplicateName                       = errors.New("a resource with this name already exists")
	ErrLabelSyncConflict                   = errors.New("label key is already reserved by a mapping")
	ErrManagedLabelConflict                = errors.New("cannot edit a managed label owned by a mapping")
	ErrResourceVersionConflict             = errors.New("the object has been modified; please apply your changes to the latest version and try again")
	ErrIllegalResourceVersionFormat        = errors.New("resource version does not match the required integer format")
	ErrNoRowsUpdated                       = errors.New("no rows were updated; assuming resource version was updated or resource was deleted")
	ErrFieldSelectorSyntax                 = errors.New("invalid field selector syntax")
	ErrFieldSelectorParseFailed            = errors.New("failed to parse field selector")
	ErrFieldSelectorUnknownSelector        = errors.New("unknown or unsupported selector")
	ErrLabelSelectorSyntax                 = errors.New("invalid label selector syntax")
	ErrLabelSelectorParseFailed            = errors.New("failed to parse label selector")
	ErrAnnotationSelectorSyntax            = errors.New("invalid annotation selector syntax")
	ErrAnnotationSelectorParseFailed       = errors.New("failed to parse annotation selector")

	// devices
	ErrTemplateVersionIsNil              = errors.New("spec.templateVersion not set")
	ErrInvalidTemplateVersion            = errors.New("device's templateVersion is not valid")
	ErrNoRenderedVersion                 = errors.New("no rendered version for device")
	ErrDecommission                      = errors.New("decommissioned device cannot be created or updated")
	ErrDeviceAwaitingReconnect           = errors.New("device is awaiting reconnection after restore")
	ErrDeviceConflictPaused              = errors.New("device is paused due to conflicts")
	ErrOsTargetNotSupportedOnPackageMode = errors.New("OS target is not supported on package-mode devices")
	ErrStaleStatusVersion                = errors.New("device status version is stale")

	// csr
	ErrInvalidPEMBlock               = errors.New("not a valid PEM block")
	ErrUnknownPEMType                = errors.New("unknown PEM type")
	ErrCNLength                      = errors.New("CN must be at least 16 chars")
	ErrCSRParse                      = errors.New("could not parse CSR")
	ErrCSRInvalid                    = errors.New("invalid CSR")
	ErrSignature                     = errors.New("signature error")
	ErrSignCert                      = errors.New("error signing certificate")
	ErrParseCert                     = errors.New("could not parse certificate")
	ErrEncodeCert                    = errors.New("error encoding certificate")
	ErrRevocationConsequencesPending = errors.New("enrollment credential revocation consequences are still pending")

	// enrollment approval policies
	ErrImmutableCertificateBinding  = errors.New("certificateName is immutable")
	ErrEnrollmentCredentialRetained = errors.New("enrollment credential is retained by policy bindings or audit history")

	// certificate extensions
	ErrExtensionNotFound = errors.New("certificate extension not found")

	// authentication/authorization
	ErrInvalidTokenClaims    = errors.New("invalid token claims")
	ErrMissingTokenClaims    = errors.New("missing required token claims")
	ErrNoMappedIdentity      = errors.New("unable to get mapped identity from context")
	ErrNoOrganizations       = errors.New("user belongs to no organizations")
	ErrAmbiguousOrganization = errors.New("user belongs to multiple organizations but no organization specified")
	ErrInvalidOrgID          = errors.New("invalid organization ID format")
	ErrNotOrgMember          = errors.New("access denied to organization")

	// authprovider
	ErrDuplicateOIDCProvider       = errors.New("an OIDC auth provider with the same issuer and clientId already exists")
	ErrDuplicateOAuth2Provider     = errors.New("an OAuth2 auth provider with the same userinfoUrl and clientId already exists")
	ErrDuplicateDeltaStorageTarget = errors.New("an OCI repository with deltaStorageTarget already exists in this organization")

	// database encoding
	ErrUnsupportedUnicode = errors.New("unsupported Unicode escape sequence")
)

func IsClientAuthError(err error) bool {
	switch {
	case errors.Is(err, ErrInvalidTokenClaims):
		return true
	case errors.Is(err, ErrMissingTokenClaims):
		return true
	default:
		return false
	}
}
