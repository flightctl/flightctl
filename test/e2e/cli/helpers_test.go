package cli_test

import (
	"fmt"
	"os"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	"github.com/flightctl/flightctl/test/harness/e2e"
	. "github.com/onsi/ginkgo/v2"
	"github.com/samber/lo"
	"sigs.k8s.io/yaml"
)

const (
	enrollmentPolicyResource = "enrollmentapprovalpolicy/%s"
	testIDLabel              = "test-id"
	reasonNoMatchingPolicy   = "NoMatchingPolicy"
)

// deleteEnrollmentPolicyViaCLI removes a policy through the CLI during cleanup.
func deleteEnrollmentPolicyViaCLI(harness *e2e.Harness, policyName string) {
	out, err := harness.CLI("delete", fmt.Sprintf(enrollmentPolicyResource, policyName))
	if err != nil {
		GinkgoWriter.Printf("deleting enrollment approval policy %s: %v: %s\n", policyName, err, out)
	}
}

// waitForPolicyEvaluation waits until the service has recorded the first policy
// evaluation of a pending enrollment request. The evaluation runs in the
// background and updates the request, so a decision or a replacement submitted
// before it completes can correctly fail with a conflict. Do not use it for
// requests with an unfinished TPM challenge, which are not evaluated yet.
func waitForPolicyEvaluation(harness *e2e.Harness, name string) error {
	_, err := harness.WaitForEnrollmentRequestCondition(
		name,
		api.ConditionTypeEnrollmentRequestAutoApprovalPending,
		api.ConditionStatusTrue,
		"",
		TIMEOUT,
		POLLING,
	)
	if err != nil {
		return fmt.Errorf("waiting for policy evaluation of enrollment request %s: %w", name, err)
	}
	return nil
}

// CreateTestERAndWriteToTempFile returns a minimal, valid EnrollmentRequest resource for use in tests.
func CreateTestERAndWriteToTempFile() (string, error) {
	er, err := CreateTestER()
	if err != nil {
		return "", err
	}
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

// CreateTestER returns a minimal, valid EnrollmentRequest resource for use in tests.
func CreateTestER() (api.EnrollmentRequest, error) {
	name, csrData, err := e2e.GenerateDeviceNameAndCSR()
	if err != nil {
		return api.EnrollmentRequest{}, err
	}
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
	}, nil
}
