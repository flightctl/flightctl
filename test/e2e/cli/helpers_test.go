package cli_test

import (
	"os"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/harness/e2e"
	. "github.com/onsi/gomega"
	"github.com/samber/lo"
	"sigs.k8s.io/yaml"
)

// GenerateDeviceNameAndCSR generates a device name (deterministic, like the agent) together
// with a matching PEM-encoded CSR using the same keypair. This is reused by multiple tests.
func GenerateDeviceNameAndCSR() (string, []byte) {
	deviceName, csrPEM, err := e2e.GenerateDeviceNameAndCSR()
	Expect(err).ToNot(HaveOccurred())
	return deviceName, csrPEM
}

// Create TestCSR and write to temp file
func CreateTestCSRAndWriteToTempFile() (string, error) {
	csr := CreateTestCSR()
	csrData, err := yaml.Marshal(&csr)
	if err != nil {
		return "", err
	}
	tempFile, err := os.CreateTemp("", "csr-*.yaml")
	if err != nil {
		return "", err
	}
	_, err = tempFile.Write(csrData)
	if err != nil {
		return "", err
	}
	tempFile.Close()
	return tempFile.Name(), nil
}

// CreateTestERAndWriteToTempFile returns a minimal, valid EnrollmentRequest resource for use in tests.
func CreateTestERAndWriteToTempFile() (string, error) {
	er := CreateTestER()
	erData, err := yaml.Marshal(&er)
	if err != nil {
		return "", err
	}
	tempFile, err := os.CreateTemp("", "er-*.yaml")
	if err != nil {
		return "", err
	}
	_, err = tempFile.Write(erData)
	if err != nil {
		return "", err
	}
	tempFile.Close()
	return tempFile.Name(), nil
}

// CreateTestCSR returns a minimal, valid CertificateSigningRequest resource for use in tests.
func CreateTestCSR() api.CertificateSigningRequest {
	csr, err := e2e.NewTestCSR()
	Expect(err).ToNot(HaveOccurred())
	return csr
}

// CreateTestER returns a minimal, valid EnrollmentRequest resource for use in tests.
func CreateTestER() api.EnrollmentRequest {
	name, csrData := GenerateDeviceNameAndCSR()
	return api.EnrollmentRequest{
		ApiVersion: "v1beta1",
		Kind:       "EnrollmentRequest",
		Metadata: api.ObjectMeta{
			Name: lo.ToPtr(name),
			Labels: &map[string]string{
				"test": "e2e",
			},
		},
		Spec: api.EnrollmentRequestSpec{
			Csr: string(csrData),
		},
	}
}
