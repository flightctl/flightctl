package firmwarepolicy

// AcquisitionAuthorization scopes an administrator's acquisition qualification to one device and release.
type AcquisitionAuthorization struct {
	Organization     string `json:"organization"`
	Device           string `json:"device"`
	Profile          string `json:"profile"`
	ProfileRevision  string `json:"profileRevision"`
	DescriptorDigest string `json:"descriptorDigest"`
}
