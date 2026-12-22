package eap

import (
	"fmt"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	apiclient "github.com/flightctl/flightctl/internal/api/client"
	"github.com/flightctl/flightctl/test/harness/e2e"
	. "github.com/onsi/ginkgo/v2"
	"github.com/samber/lo"
)

const (
	testIDLabel                      = "test-id"
	reasonNoMatchingPolicy           = "NoMatchingPolicy"
	reasonPolicyApprovalLimitReached = "PolicyApprovalLimitReached"
	reasonAmbiguousPolicyMatch       = "AmbiguousPolicyMatch"
	reasonPolicyEvaluationFailed     = "PolicyEvaluationFailed"
	reasonAutomaticallyApproved      = "AutomaticallyApproved"
)

// policyOptions describes the policy fields used by the e2e scenarios.
type policyOptions struct {
	enabled                bool
	matchExpression        string
	deviceLabels           map[string]string
	allowedIncomingLabels  *[]string
	approvalLimit          *int32
	autoApprovalWindowDays *int32
	requireTPMVerification bool
}

// createPolicy creates an EnrollmentApprovalPolicy with the supplied options.
func createPolicy(harness *e2e.Harness, name, credentialName string, opts policyOptions) (*api.EnrollmentApprovalPolicy, error) {
	response, err := createPolicyResponse(harness, name, credentialName, opts)
	if err != nil {
		return nil, err
	}
	if response.StatusCode() != 201 || response.JSON201 == nil {
		return nil, fmt.Errorf("creating enrollment approval policy %s returned status %d: %s", name, response.StatusCode(), string(response.Body))
	}
	DeferCleanup(deleteEnrollmentApprovalPolicy, harness, name)
	return response.JSON201, nil
}

// createPolicyResponse creates an EnrollmentApprovalPolicy and returns the raw
// response so negative cases can assert the server status code.
func createPolicyResponse(harness *e2e.Harness, name, credentialName string, opts policyOptions) (*apiclient.CreateEnrollmentApprovalPolicyResponse, error) {
	testID := harness.GetTestIDFromContext()
	policy := api.EnrollmentApprovalPolicy{
		ApiVersion: api.EnrollmentApprovalPolicyAPIVersion,
		Kind:       api.EnrollmentApprovalPolicyKind,
		Metadata: api.ObjectMeta{
			Name:   lo.ToPtr(name),
			Labels: &map[string]string{testIDLabel: testID},
		},
		Spec: api.EnrollmentApprovalPolicySpec{
			CertificateName:        credentialName,
			Enabled:                opts.enabled,
			MatchExpression:        "true",
			DeviceLabels:           map[string]string{},
			RequireTPMVerification: opts.requireTPMVerification,
		},
	}
	if opts.matchExpression != "" {
		policy.Spec.MatchExpression = opts.matchExpression
	}
	if opts.deviceLabels != nil {
		policy.Spec.DeviceLabels = opts.deviceLabels
	}
	if opts.allowedIncomingLabels != nil {
		policy.Spec.AllowedIncomingLabels = opts.allowedIncomingLabels
	}
	if opts.approvalLimit != nil {
		policy.Spec.ApprovalLimit = opts.approvalLimit
	}
	if opts.autoApprovalWindowDays != nil {
		policy.Spec.AutoApprovalWindowDays = opts.autoApprovalWindowDays
	}
	policy.Spec.DeviceLabels[testIDLabel] = testID
	return harness.Client.CreateEnrollmentApprovalPolicyWithResponse(harness.Context, policy)
}

// deleteEnrollmentApprovalPolicy removes a policy during cleanup.
func deleteEnrollmentApprovalPolicy(harness *e2e.Harness, name string) {
	if err := harness.DeleteEnrollmentApprovalPolicy(name); err != nil {
		GinkgoWriter.Printf("deleting enrollment approval policy %s: %v\n", name, err)
	}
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

// deleteFleetIgnoreNotFound removes a fleet during cleanup.
func deleteFleetIgnoreNotFound(harness *e2e.Harness, name string) {
	if err := harness.DeleteFleetIgnoreNotFound(name); err != nil {
		GinkgoWriter.Printf("deleting fleet %s: %v\n", name, err)
	}
}
