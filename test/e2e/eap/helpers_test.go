package eap

import (
	"fmt"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	apiclient "github.com/flightctl/flightctl/internal/api/client"
	"github.com/flightctl/flightctl/test/harness/e2e"
	. "github.com/onsi/ginkgo/v2"
	"github.com/samber/lo"
)

// createEnrollmentCredential requests a per-test enrollment credential and
// returns its CSR name and generated agent config path.
func createEnrollmentCredential(harness *e2e.Harness, testID string) (string, string, error) {
	return harness.CreateEnrollmentCredential(testID)
}

// createPolicy creates an EnrollmentApprovalPolicy with the supplied mutations.
func createPolicy(harness *e2e.Harness, name, credentialName string, mutate func(*api.EnrollmentApprovalPolicy)) (*api.EnrollmentApprovalPolicy, error) {
	testID := harness.GetTestIDFromContext()
	policy := api.EnrollmentApprovalPolicy{
		ApiVersion: api.EnrollmentApprovalPolicyAPIVersion,
		Kind:       api.EnrollmentApprovalPolicyKind,
		Metadata: api.ObjectMeta{
			Name:   lo.ToPtr(name),
			Labels: &map[string]string{"test-id": testID},
		},
		Spec: api.EnrollmentApprovalPolicySpec{
			CertificateName: credentialName,
			MatchExpression: "true",
			DeviceLabels:    map[string]string{},
		},
	}
	if mutate != nil {
		mutate(&policy)
	}
	created, err := harness.CreateEnrollmentApprovalPolicy(policy)
	if err != nil {
		return nil, err
	}
	DeferCleanup(func() {
		_ = harness.DeleteEnrollmentApprovalPolicy(name)
	})
	return created, nil
}

// submitEnrollmentRequest submits an ER with optional system info and labels
// through the supplied enrollment-authenticated client.
func submitEnrollmentRequest(harness *e2e.Harness, enrollmentClient *apiclient.ClientWithResponses, name string, csrPEM []byte, systemInfo *api.DeviceSystemInfo, labels map[string]string) (*apiclient.CreateEnrollmentRequestResponse, error) {
	request := api.EnrollmentRequest{
		ApiVersion: api.EnrollmentRequestAPIVersion,
		Kind:       api.EnrollmentRequestKind,
		Metadata:   api.ObjectMeta{Name: lo.ToPtr(name)},
		Spec: api.EnrollmentRequestSpec{
			Csr: string(csrPEM),
		},
	}
	if systemInfo != nil {
		request.Spec.DeviceStatus = &api.DeviceStatus{SystemInfo: *systemInfo}
	}
	if labels != nil {
		request.Spec.Labels = &labels
	}
	return enrollmentClient.CreateEnrollmentRequestWithResponse(harness.Context, request)
}

// getEnrollmentRequest reads an EnrollmentRequest by name.
func getEnrollmentRequest(harness *e2e.Harness, name string) (*api.EnrollmentRequest, error) {
	resp, err := harness.Client.GetEnrollmentRequestWithResponse(harness.Context, name)
	if err != nil {
		return nil, fmt.Errorf("getting enrollment request %s: %w", name, err)
	}
	if resp == nil || resp.JSON200 == nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode()
		}
		return nil, fmt.Errorf("getting enrollment request %s returned status %d", name, status)
	}
	return resp.JSON200, nil
}

// getDevice reads a Device by name.
func getDevice(harness *e2e.Harness, name string) (*api.Device, error) {
	resp, err := harness.Client.GetDeviceWithResponse(harness.Context, name)
	if err != nil {
		return nil, fmt.Errorf("getting device %s: %w", name, err)
	}
	if resp == nil || resp.JSON200 == nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode()
		}
		return nil, fmt.Errorf("getting device %s returned status %d", name, status)
	}
	return resp.JSON200, nil
}
