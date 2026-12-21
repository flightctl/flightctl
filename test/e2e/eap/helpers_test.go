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
	response, err := createPolicyResponse(harness, name, credentialName, mutate)
	if err != nil {
		return nil, err
	}
	if response.StatusCode() != 201 || response.JSON201 == nil {
		return nil, fmt.Errorf("creating enrollment approval policy %s returned status %d: %s", name, response.StatusCode(), string(response.Body))
	}
	DeferCleanup(func() {
		_ = harness.DeleteEnrollmentApprovalPolicy(name)
	})
	return response.JSON201, nil
}

// createPolicyResponse creates an EnrollmentApprovalPolicy and returns the raw
// response so negative cases can assert the server status code.
func createPolicyResponse(harness *e2e.Harness, name, credentialName string, mutate func(*api.EnrollmentApprovalPolicy)) (*apiclient.CreateEnrollmentApprovalPolicyResponse, error) {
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
	if policy.Spec.DeviceLabels == nil {
		policy.Spec.DeviceLabels = map[string]string{}
	}
	policy.Spec.DeviceLabels["test-id"] = testID
	return harness.Client.CreateEnrollmentApprovalPolicyWithResponse(harness.Context, policy)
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
		request.Spec.DeviceStatus = &api.DeviceStatus{
			SystemInfo:          *systemInfo,
			Applications:        []api.DeviceApplicationStatus{},
			ApplicationsSummary: api.DeviceApplicationsSummaryStatus{Status: api.ApplicationsSummaryStatusNoApplications},
			Conditions:          []api.Condition{},
			Resources:           api.DeviceResourceStatus{Cpu: api.DeviceResourceStatusUnknown, Disk: api.DeviceResourceStatusUnknown, Memory: api.DeviceResourceStatusUnknown},
			Integrity:           api.DeviceIntegrityStatus{Status: api.DeviceIntegrityStatusUnknown},
			Lifecycle:           api.DeviceLifecycleStatus{Status: api.DeviceLifecycleStatusUnknown},
			Summary:             api.DeviceSummaryStatus{Status: api.DeviceSummaryStatusUnknown},
			Updated:             api.DeviceUpdatedStatus{Status: api.DeviceUpdatedStatusUnknown},
		}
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
