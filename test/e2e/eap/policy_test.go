package eap

import (
	"fmt"
	"net/http"

	api "github.com/flightctl/flightctl/api/core/v1beta1"
	apiclient "github.com/flightctl/flightctl/internal/api/client"
	"github.com/flightctl/flightctl/test/harness/e2e"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Enrollment auto-approval policy matching and limits", Label("eap", "enrollment-policy"), func() {
	It("validates supported expressions and matches reported identifiers", func() {
		harness := e2e.GetWorkerHarness()
		testID := harness.GetTestIDFromContext()

		By("creating a per-test enrollment credential")
		credentialName, configPath, err := createEnrollmentCredential(harness, testID)
		Expect(err).NotTo(HaveOccurred())
		enrollmentClient, err := harness.EnrollmentClientForCredential(configPath)
		Expect(err).NotTo(HaveOccurred())

		westName := fmt.Sprintf("west-%s", testID)
		eastName := fmt.Sprintf("east-%s", testID)
		overlapName := fmt.Sprintf("overlap-%s", testID)

		By("creating disjoint exact-match policies")
		_, err = createPolicy(harness, westName, credentialName, func(policy *api.EnrollmentApprovalPolicy) {
			policy.Spec.Enabled = true
			policy.Spec.MatchExpression = `systemInfo.productSerial == "WEST-001"`
			policy.Spec.DeviceLabels = map[string]string{"site": "west"}
		})
		Expect(err).NotTo(HaveOccurred())
		_, err = createPolicy(harness, eastName, credentialName, func(policy *api.EnrollmentApprovalPolicy) {
			policy.Spec.Enabled = true
			policy.Spec.MatchExpression = `systemInfo.productSerial == "EAST-001"`
			policy.Spec.DeviceLabels = map[string]string{"site": "east"}
		})
		Expect(err).NotTo(HaveOccurred())

		By("documenting current validation behavior for overlapping and unsupported expressions")
		_, err = createPolicy(harness, overlapName, credentialName, func(policy *api.EnrollmentApprovalPolicy) {
			policy.Spec.Enabled = true
			policy.Spec.MatchExpression = `systemInfo.productSerial == "WEST-001"`
			policy.Spec.DeviceLabels = map[string]string{"site": "overlap"}
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(harness.DeleteEnrollmentApprovalPolicy(overlapName)).To(Succeed())

		prefixResp, err := createPolicyResponse(harness, fmt.Sprintf("prefix-%s", testID), credentialName, func(policy *api.EnrollmentApprovalPolicy) {
			policy.Spec.Enabled = true
			policy.Spec.MatchExpression = `systemInfo.productSerial.startsWith("WEST-")`
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(prefixResp.StatusCode()).To(Equal(http.StatusBadRequest))

		orResp, err := createPolicyResponse(harness, fmt.Sprintf("or-%s", testID), credentialName, func(policy *api.EnrollmentApprovalPolicy) {
			policy.Spec.Enabled = true
			policy.Spec.MatchExpression = `systemInfo.productSerial == "WEST-001" || systemInfo.productSerial == "EAST-001"`
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(orResp.StatusCode()).To(Equal(http.StatusBadRequest))

		_, err = createPolicy(harness, fmt.Sprintf("uuid-%s", testID), credentialName, func(policy *api.EnrollmentApprovalPolicy) {
			policy.Spec.Enabled = true
			policy.Spec.MatchExpression = `systemInfo.productUuid == "uuid-1"`
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(harness.DeleteEnrollmentApprovalPolicy(fmt.Sprintf("uuid-%s", testID))).To(Succeed())

		missingResp, err := createPolicyResponse(harness, fmt.Sprintf("missing-%s", testID), "does-not-exist", func(policy *api.EnrollmentApprovalPolicy) {
			policy.Spec.Enabled = true
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(missingResp.StatusCode()).To(BeElementOf(http.StatusBadRequest, http.StatusNotFound))

		By("approving a WEST request with the WEST policy only")
		westERName, err := submitSystemInfoEnrollment(harness, enrollmentClient, testID, map[string]string{"productSerial": "WEST-001"}, nil, map[string]string{"test-id": testID})
		Expect(err).NotTo(HaveOccurred())
		westER, err := harness.WaitForEnrollmentRequestCondition(westERName, api.ConditionTypeEnrollmentRequestApproved, api.ConditionStatusTrue, "AutomaticallyApproved", TIMEOUT, POLLING)
		Expect(err).NotTo(HaveOccurred())
		Expect(westER.Status.EnrollmentPolicyName).To(HaveValue(Equal(westName)))
		westPolicy, err := harness.WaitForEnrollmentApprovalPolicyCount(westName, 1, TIMEOUT, POLLING)
		Expect(err).NotTo(HaveOccurred())
		Expect(westPolicy.Status.EnrollmentCount).To(Equal(int64(1)))

		By("approving an EAST request with the EAST policy only")
		eastERName, err := submitSystemInfoEnrollment(harness, enrollmentClient, testID, map[string]string{"productSerial": "EAST-001"}, nil, map[string]string{"test-id": testID})
		Expect(err).NotTo(HaveOccurred())
		eastER, err := harness.WaitForEnrollmentRequestCondition(eastERName, api.ConditionTypeEnrollmentRequestApproved, api.ConditionStatusTrue, "AutomaticallyApproved", TIMEOUT, POLLING)
		Expect(err).NotTo(HaveOccurred())
		Expect(eastER.Status.EnrollmentPolicyName).To(HaveValue(Equal(eastName)))
		eastPolicy, err := harness.WaitForEnrollmentApprovalPolicyCount(eastName, 1, TIMEOUT, POLLING)
		Expect(err).NotTo(HaveOccurred())
		Expect(eastPolicy.Status.EnrollmentCount).To(Equal(int64(1)))

		By("requiring every operand of an AND expression")
		andName := fmt.Sprintf("and-%s", testID)
		_, err = createPolicy(harness, andName, credentialName, func(policy *api.EnrollmentApprovalPolicy) {
			policy.Spec.Enabled = true
			policy.Spec.MatchExpression = `systemInfo.productSerial == "AND-001" && systemInfo.customInfo["site"] == "west"`
			policy.Spec.DeviceLabels = map[string]string{"site": "and"}
		})
		Expect(err).NotTo(HaveOccurred())
		andERName, err := submitSystemInfoEnrollment(harness, enrollmentClient, testID, map[string]string{"productSerial": "AND-001"}, map[string]string{"site": "west"}, map[string]string{"test-id": testID})
		Expect(err).NotTo(HaveOccurred())
		andER, err := harness.WaitForEnrollmentRequestCondition(andERName, api.ConditionTypeEnrollmentRequestApproved, api.ConditionStatusTrue, "AutomaticallyApproved", TIMEOUT, POLLING)
		Expect(err).NotTo(HaveOccurred())
		Expect(andER.Status.EnrollmentPolicyName).To(HaveValue(Equal(andName)))

		By("leaving requests pending when an AND operand is present but does not match")
		missingOperandER, err := submitSystemInfoEnrollment(harness, enrollmentClient, testID, map[string]string{"productSerial": "AND-001"}, map[string]string{"site": "east"}, map[string]string{"test-id": testID})
		Expect(err).NotTo(HaveOccurred())
		_, err = harness.WaitForEnrollmentRequestCondition(missingOperandER, api.ConditionTypeEnrollmentRequestAutoApprovalPending, api.ConditionStatusTrue, "NoMatchingPolicy", TIMEOUT, POLLING)
		Expect(err).NotTo(HaveOccurred())

		By("surfacing a missing customInfo key as a candidate evaluation failure")
		missingKeyER, err := submitSystemInfoEnrollment(harness, enrollmentClient, testID, map[string]string{"productSerial": "AND-001"}, nil, map[string]string{"test-id": testID})
		Expect(err).NotTo(HaveOccurred())
		_, err = harness.WaitForEnrollmentRequestCondition(missingKeyER, api.ConditionTypeEnrollmentRequestAutoApprovalPending, api.ConditionStatusTrue, "PolicyEvaluationFailed", TIMEOUT, POLLING)
		Expect(err).NotTo(HaveOccurred())

		By("matching case-sensitively")
		caseER, err := submitSystemInfoEnrollment(harness, enrollmentClient, testID, map[string]string{"productSerial": "west-001"}, nil, map[string]string{"test-id": testID})
		Expect(err).NotTo(HaveOccurred())
		_, err = harness.WaitForEnrollmentRequestCondition(caseER, api.ConditionTypeEnrollmentRequestAutoApprovalPending, api.ConditionStatusTrue, "NoMatchingPolicy", TIMEOUT, POLLING)
		Expect(err).NotTo(HaveOccurred())
		Expect(harness.DeleteEnrollmentApprovalPolicy(andName)).To(Succeed())

		By("matching a productUuid group")
		uuidGroupName := fmt.Sprintf("uuid-group-%s", testID)
		_, err = createPolicy(harness, uuidGroupName, credentialName, func(policy *api.EnrollmentApprovalPolicy) {
			policy.Spec.Enabled = true
			policy.Spec.MatchExpression = `systemInfo.productUuid in ["uuid-1", "uuid-2"]`
			policy.Spec.DeviceLabels = map[string]string{"site": "uuid"}
		})
		Expect(err).NotTo(HaveOccurred())
		uuidERName, err := submitSystemInfoEnrollment(harness, enrollmentClient, testID, map[string]string{"productUuid": "uuid-2"}, nil, map[string]string{"test-id": testID})
		Expect(err).NotTo(HaveOccurred())
		uuidER, err := harness.WaitForEnrollmentRequestCondition(uuidERName, api.ConditionTypeEnrollmentRequestApproved, api.ConditionStatusTrue, "AutomaticallyApproved", TIMEOUT, POLLING)
		Expect(err).NotTo(HaveOccurred())
		Expect(uuidER.Status.EnrollmentPolicyName).To(HaveValue(Equal(uuidGroupName)))
	})

	It("enforces lifetime quotas and validates issuance-window configuration", func() {
		harness := e2e.GetWorkerHarness()
		testID := harness.GetTestIDFromContext()

		By("creating a per-test enrollment credential")
		credentialName, configPath, err := createEnrollmentCredential(harness, testID)
		Expect(err).NotTo(HaveOccurred())
		enrollmentClient, err := harness.EnrollmentClientForCredential(configPath)
		Expect(err).NotTo(HaveOccurred())

		policyName := fmt.Sprintf("quota-%s", testID)
		By("creating an unlimited policy and approving the first request")
		_, err = createPolicy(harness, policyName, credentialName, func(policy *api.EnrollmentApprovalPolicy) {
			policy.Spec.Enabled = true
		})
		Expect(err).NotTo(HaveOccurred())
		firstER, err := submitSystemInfoEnrollment(harness, enrollmentClient, testID, nil, nil, map[string]string{"test-id": testID})
		Expect(err).NotTo(HaveOccurred())
		_, err = harness.WaitForEnrollmentRequestCondition(firstER, api.ConditionTypeEnrollmentRequestApproved, api.ConditionStatusTrue, "AutomaticallyApproved", TIMEOUT, POLLING)
		Expect(err).NotTo(HaveOccurred())
		policy, err := harness.WaitForEnrollmentApprovalPolicyCount(policyName, 1, TIMEOUT, POLLING)
		Expect(err).NotTo(HaveOccurred())
		Expect(policy.Status.EnrollmentCount).To(Equal(int64(1)))

		By("blocking a request when the finite limit is reached")
		policy.Spec.ApprovalLimit = int32Pointer(1)
		_, err = harness.ReplaceEnrollmentApprovalPolicy(policyName, *policy)
		Expect(err).NotTo(HaveOccurred())
		limitedER, err := submitSystemInfoEnrollment(harness, enrollmentClient, testID, nil, nil, map[string]string{"test-id": testID})
		Expect(err).NotTo(HaveOccurred())
		limited, err := harness.WaitForEnrollmentRequestCondition(limitedER, api.ConditionTypeEnrollmentRequestAutoApprovalPending, api.ConditionStatusTrue, "PolicyApprovalLimitReached", TIMEOUT, POLLING)
		Expect(err).NotTo(HaveOccurred())
		Expect(limited.Status.Certificate).To(BeNil())
		condition := api.FindStatusCondition(limited.Status.Conditions, api.ConditionTypeEnrollmentRequestAutoApprovalPending)
		Expect(condition).NotTo(BeNil())
		Expect(condition.Message).To(Equal("auto-approve passed but was not approved due to limit"))

		By("keeping manual approval outside the policy quota")
		status, err := harness.ApproveEnrollmentRequestWithLabels(limitedER, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(status).To(Equal(http.StatusOK))
		policy, err = harness.GetEnrollmentApprovalPolicy(policyName)
		Expect(err).NotTo(HaveOccurred())
		Expect(policy.Status.EnrollmentCount).To(Equal(int64(1)))

		By("blocking new automatic approvals with a zero limit")
		policy.Spec.ApprovalLimit = int32Pointer(0)
		policy, err = harness.ReplaceEnrollmentApprovalPolicy(policyName, *policy)
		Expect(err).NotTo(HaveOccurred())
		zeroER, err := submitSystemInfoEnrollment(harness, enrollmentClient, testID, nil, nil, map[string]string{"test-id": testID})
		Expect(err).NotTo(HaveOccurred())
		_, err = harness.WaitForEnrollmentRequestCondition(zeroER, api.ConditionTypeEnrollmentRequestAutoApprovalPending, api.ConditionStatusTrue, "PolicyApprovalLimitReached", TIMEOUT, POLLING)
		Expect(err).NotTo(HaveOccurred())

		By("removing the zero-limit request before lifting the limit")
		deleteResp, err := harness.Client.DeleteEnrollmentRequestWithResponse(harness.Context, zeroER)
		Expect(err).NotTo(HaveOccurred())
		Expect(deleteResp.StatusCode()).To(Equal(http.StatusOK))

		By("removing the limit and preserving the cumulative count")
		policy.Spec.ApprovalLimit = nil
		_, err = harness.ReplaceEnrollmentApprovalPolicy(policyName, *policy)
		Expect(err).NotTo(HaveOccurred())
		unlimitedER, err := submitSystemInfoEnrollment(harness, enrollmentClient, testID, nil, nil, map[string]string{"test-id": testID})
		Expect(err).NotTo(HaveOccurred())
		_, err = harness.WaitForEnrollmentRequestCondition(unlimitedER, api.ConditionTypeEnrollmentRequestApproved, api.ConditionStatusTrue, "AutomaticallyApproved", TIMEOUT, POLLING)
		Expect(err).NotTo(HaveOccurred())
		policy, err = harness.WaitForEnrollmentApprovalPolicyCount(policyName, 2, TIMEOUT, POLLING)
		Expect(err).NotTo(HaveOccurred())
		Expect(policy.Status.EnrollmentCount).To(Equal(int64(2)))

		By("removing the quota policy before creating the window policy")
		Expect(harness.DeleteEnrollmentApprovalPolicy(policyName)).To(Succeed())

		By("validating issuance-window configuration")
		windowName := fmt.Sprintf("window-%s", testID)
		_, err = createPolicy(harness, windowName, credentialName, func(policy *api.EnrollmentApprovalPolicy) {
			policy.Spec.Enabled = true
			policy.Spec.AutoApprovalWindowDays = int32Pointer(1)
		})
		Expect(err).NotTo(HaveOccurred())
		windowER, err := submitSystemInfoEnrollment(harness, enrollmentClient, testID, nil, nil, map[string]string{"test-id": testID})
		Expect(err).NotTo(HaveOccurred())
		_, err = harness.WaitForEnrollmentRequestCondition(windowER, api.ConditionTypeEnrollmentRequestApproved, api.ConditionStatusTrue, "AutomaticallyApproved", TIMEOUT, POLLING)
		Expect(err).NotTo(HaveOccurred())

		badWindowResp, err := createPolicyResponse(harness, fmt.Sprintf("bad-window-%s", testID), credentialName, func(policy *api.EnrollmentApprovalPolicy) {
			policy.Spec.Enabled = true
			policy.Spec.AutoApprovalWindowDays = int32Pointer(0)
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(badWindowResp.StatusCode()).To(Equal(http.StatusBadRequest))
		overflowWindowResp, err := createPolicyResponse(harness, fmt.Sprintf("overflow-window-%s", testID), credentialName, func(policy *api.EnrollmentApprovalPolicy) {
			policy.Spec.Enabled = true
			policy.Spec.AutoApprovalWindowDays = int32Pointer(106752)
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(overflowWindowResp.StatusCode()).To(Equal(http.StatusBadRequest))
	})

	It("leaves a request pending when multiple policies match", func() {
		harness := e2e.GetWorkerHarness()
		testID := harness.GetTestIDFromContext()

		credentialName, configPath, err := createEnrollmentCredential(harness, testID)
		Expect(err).NotTo(HaveOccurred())
		enrollmentClient, err := harness.EnrollmentClientForCredential(configPath)
		Expect(err).NotTo(HaveOccurred())

		firstName := fmt.Sprintf("ambiguous-a-%s", testID)
		secondName := fmt.Sprintf("ambiguous-b-%s", testID)
		for _, name := range []string{firstName, secondName} {
			_, err = createPolicy(harness, name, credentialName, func(policy *api.EnrollmentApprovalPolicy) {
				policy.Spec.Enabled = true
				policy.Spec.MatchExpression = `systemInfo.productSerial == "AMBIGUOUS-001"`
			})
			Expect(err).NotTo(HaveOccurred())
		}

		erName, err := submitSystemInfoEnrollment(harness, enrollmentClient, testID, map[string]string{"productSerial": "AMBIGUOUS-001"}, nil, map[string]string{"test-id": testID})

		Expect(err).NotTo(HaveOccurred())
		_, err = harness.WaitForEnrollmentRequestCondition(
			erName,
			api.ConditionTypeEnrollmentRequestAutoApprovalPending,
			api.ConditionStatusTrue,
			"AmbiguousPolicyMatch",
			TIMEOUT,
			POLLING,
		)
		Expect(err).NotTo(HaveOccurred())

		Expect(harness.DeleteEnrollmentApprovalPolicy(secondName)).To(Succeed())
		enrollmentRequest, err := harness.WaitForEnrollmentRequestCondition(
			erName,
			api.ConditionTypeEnrollmentRequestApproved,
			api.ConditionStatusTrue,
			"AutomaticallyApproved",
			TIMEOUT,
			POLLING,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(enrollmentRequest.Status.EnrollmentPolicyName).To(HaveValue(Equal(firstName)))
	})
})

// submitSystemInfoEnrollment submits an ER with controlled system info and
// returns its name, or an error if creation fails. The test-id label is always
// applied so suite cleanup can find the request and any resulting Device.
func submitSystemInfoEnrollment(harness *e2e.Harness, enrollmentClient *apiclient.ClientWithResponses, testID string, systemInfo map[string]string, customInfo map[string]string, labels map[string]string) (string, error) {
	name, csrPEM, err := e2e.GenerateDeviceNameAndCSR()
	if err != nil {
		return "", err
	}
	var info *api.DeviceSystemInfo
	if systemInfo != nil || customInfo != nil {
		info = &api.DeviceSystemInfo{}
		if systemInfo != nil {
			info.AdditionalProperties = systemInfo
		}
		if customInfo != nil {
			info.CustomInfo = &api.CustomDeviceInfo{}
			for key, value := range customInfo {
				(*info.CustomInfo)[key] = value
			}
		}
	}
	if labels == nil {
		labels = map[string]string{}
	}
	if _, found := labels["test-id"]; !found {
		labels["test-id"] = testID
	}
	resp, err := submitEnrollmentRequest(harness, enrollmentClient, name, csrPEM, info, labels)
	if err != nil {
		return "", err
	}
	if resp.StatusCode() != http.StatusCreated {
		return "", fmt.Errorf("creating enrollment request %s returned status %d: %s", name, resp.StatusCode(), string(resp.Body))
	}
	return name, nil
}

// int32Pointer returns a pointer to value.
func int32Pointer(value int32) *int32 {
	return &value
}
