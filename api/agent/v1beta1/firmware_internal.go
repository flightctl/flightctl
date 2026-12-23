package v1beta1

// The firmware policy transport is retained internally while the agent API is
// redesigned. These types are deliberately absent from openapi.yaml and are
// not part of the served v1beta1 contract.
type FirmwarePolicy struct {
	Digest   string `json:"digest"`
	Document []byte `json:"document"`
	Revision int64  `json:"revision"`
}

// FirmwarePolicyReceipt acknowledges a durably retained policy view.
type FirmwarePolicyReceipt struct {
	Digest   string `json:"digest"`
	Revision int64  `json:"revision"`
}

// GetFirmwarePolicyParams defines the internal policy polling parameters.
type GetFirmwarePolicyParams struct {
	KnownRevision *int64  `form:"knownRevision,omitempty" json:"knownRevision,omitempty"`
	KnownDigest   *string `form:"knownDigest,omitempty" json:"knownDigest,omitempty"`
}

// AcknowledgeFirmwarePolicyJSONRequestBody defines the internal acknowledgement body.
type AcknowledgeFirmwarePolicyJSONRequestBody = FirmwarePolicyReceipt
