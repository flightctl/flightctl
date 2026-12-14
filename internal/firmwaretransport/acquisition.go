package firmwaretransport

import (
	"crypto/x509"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/netip"
	"slices"
)

const MaxSystemTrustBytes = 512 << 10
const MaxAcquisitionBytes = MaxBindingBytes + (MaxSystemTrustBytes+2)/3*4 + 32*1024
const MaxAcquisitionEndpoints = 256

// AcquisitionInput contains dispatch-private Repository credentials and the IP
// addresses admitted by the executor for each Repository's HTTPS origin.
type AcquisitionInput struct {
	Binding        Binding                 `json:"binding"`
	Dial           map[string][]netip.Addr `json:"dial"`
	WorkspaceBytes int64                   `json:"workspaceBytes"`
	SystemTrust    []byte                  `json:"systemTrust,omitempty"`
}

func (input AcquisitionInput) Marshal() ([]byte, error) {
	if err := input.validate(); err != nil {
		return nil, err
	}
	data, err := json.Marshal(input)
	if err != nil || len(data) > MaxAcquisitionBytes {
		return nil, errors.New("acquisition input exceeds its bound")
	}
	return data, nil
}

func DecodeAcquisitionInput(data []byte) (AcquisitionInput, error) {
	var input AcquisitionInput
	if len(data) > MaxAcquisitionBytes || jsonv2.Unmarshal(data, &input, jsonv2.RejectUnknownMembers(true)) != nil {
		return AcquisitionInput{}, errors.New("invalid acquisition input")
	}
	binding, err := normalize(input.Binding)
	if err != nil {
		return AcquisitionInput{}, err
	}
	input.Binding = binding
	return input, input.validate()
}

func (input AcquisitionInput) validate() error {
	if input.WorkspaceBytes <= 0 || input.WorkspaceBytes >= 1<<62 {
		return errors.New("invalid acquisition workspace byte limit")
	}
	if _, err := Canonicalize(input.Binding); err != nil {
		return err
	}
	if len(input.Dial) != len(input.Binding.Sources) {
		return errors.New("acquisition network admission does not match Repository binding")
	}
	count := 0
	needsSystemTrust := false
	for _, source := range input.Binding.Sources {
		needsSystemTrust = needsSystemTrust || source.CACrt == ""
		addresses := input.Dial[source.Repository]
		if len(addresses) == 0 {
			return errors.New("acquisition Repository has no admitted address")
		}
		for i, addr := range addresses {
			if !addr.IsGlobalUnicast() || addr.Is4In6() || addr.Zone() != "" || (i > 0 && !addresses[i-1].Less(addr)) {
				return errors.New("invalid acquisition Repository addresses")
			}
		}
		base, err := CanonicalURL(source.URL)
		if err != nil {
			return fmt.Errorf("invalid acquisition Repository URL: %w", err)
		}
		if literal, err := netip.ParseAddr(base.Hostname()); err == nil && !slices.Equal(addresses, []netip.Addr{literal.Unmap()}) {
			return errors.New("acquisition address differs from its literal Repository host")
		}
		count += len(addresses)
	}
	if count > MaxAcquisitionEndpoints {
		return errors.New("acquisition address count exceeds its bound")
	}
	if needsSystemTrust && (len(input.SystemTrust) > MaxSystemTrustBytes || !x509.NewCertPool().AppendCertsFromPEM(input.SystemTrust)) {
		return errors.New("acquisition system trust bundle is unavailable")
	}
	if !needsSystemTrust && len(input.SystemTrust) != 0 {
		return errors.New("unexpected acquisition system trust bundle")
	}
	return nil
}
