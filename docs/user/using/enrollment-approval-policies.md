# Using enrollment approval policies

Use an `EnrollmentApprovalPolicy` to approve enrollment requests automatically when a device reports a known identity. Automatic approval avoids approving devices one at a time while keeping approval limited to a specific enrollment credential, an optional TPM check, an optional issuance window, and a lifetime approval quota.

An approval policy can also seal device labels at approval. The seal places the device in the intended fleet and prevents the agent from selecting a different fleet with labels that the policy does not allow.

## How automatic approval works

An `EnrollmentApprovalPolicy` is scoped to one organization and bound to one enrollment credential. The policy applies only to Enrollment Requests that the server authenticated with that credential. Requests authenticated with another credential, including another credential issued to the same device, are not eligible for that policy.

When a device creates or updates an Enrollment Request, Flight Control evaluates the enabled policies that are bound to the request's enrollment credential. Flight Control also re-evaluates pending requests when a policy is created, updated, or deleted.

A request receives automatic approval when one policy passes all of these checks:

1. The enrollment credential is issued, currently valid, and not revoked.
2. At least one enabled policy expression matches the reported system information.
3. The policy's TPM requirement is satisfied, if the policy requires TPM verification.
4. The policy's issuance window contains the current time, if the policy sets a window.
5. The policy has remaining approval quota.
6. Flight Control can sign the device management certificate.

If exactly one policy passes all checks, Flight Control approves the request. The request records the approving policy in `status.enrollmentPolicyName` and `status.enrollmentPolicyResourceVersion`. The approval actor is `service:enrollment-approval-policy`, and the `Approved` condition has reason `AutomaticallyApproved`.

If no policy passes the matching and gate checks, the request stays pending. It remains available for manual approval with the `flightctl approve` command. If more than one policy passes all checks, the request stays pending with reason `AmbiguousPolicyMatch`, and the condition message lists the matching policy names. If the enrollment credential is revoked, the revocation worker denies pending requests that it processes with reason `EnrollmentCredentialRevoked`. A manual approval can still commit before the worker processes the request.

A policy expression that fails evaluation does not prevent another policy from matching. If no policy matches and at least one expression failed, the request stays pending with reason `PolicyEvaluationFailed`. Flight Control evaluates at most 32 enabled policies for one enrollment credential. If the credential has more than 32 enabled policies, the request stays pending with reason `PolicyCandidateLimitExceeded`.

## Before you begin

Before you create an enrollment approval policy, verify the following requirements:

- You are logged in as a Flight Control administrator. The default operator and viewer roles can read policies but cannot create, update, or delete them.
- The enrollment credential that the policy will use is issued, currently valid, and not revoked.
- The Flight Control worker has a valid device enrollment signing CA certificate and key. Automatic approval cannot complete without a signer.
- The devices that the policy should match report the system information that the policy expression uses. See [Configuring built-in system info collectors](../installing/installing-agent.md#built-in-system-info-collectors) and [Custom system info collectors](../installing/installing-agent.md#custom-system-info-collectors).
- For a policy that requires TPM verification, the agent has TPM enabled and the service trusts the TPM manufacturer CA certificates. See [TPM device authentication](../installing/configuring-device-attestation.md).

## Authoring an approval policy

The following example approves devices that report one of two product names, requires TPM verification, seals labels for a production site, and limits the policy to 500 automatic approvals during the first 30 days after the enrollment credential was issued.

Save the policy as `enrollment-approval-policy.yaml`:

```yaml
apiVersion: flightctl.io/v1beta1
kind: EnrollmentApprovalPolicy
metadata:
  name: berlin-production
spec:
  enabled: true
  certificateName: berlin-installer
  matchExpression: 'systemInfo.productName in ["Precision 5680", "ThinkPad T16 Gen 2"] && systemInfo.architecture == "amd64"'
  requireTPMVerification: true
  deviceLabels:
    environment: production
    site: berlin
  allowedIncomingLabels:
    - hostname
  approvalLimit: 500
  autoApprovalWindowDays: 30
```

Replace `berlin-installer` with the name of an issued enrollment credential CSR in the organization. The resource name in `metadata.name` must be unique in the organization and can contain lowercase letters, numbers, hyphens, and periods.

Apply the policy:

```console
flightctl apply -f enrollment-approval-policy.yaml
```

The following table describes the policy fields.

| Field | Required | Description |
|-------|----------|-------------|
| `spec.enabled` | No | Whether the policy participates in automatic approval. The default is `false`. A disabled policy is a draft and does not approve requests. |
| `spec.certificateName` | Yes | Name of the enrollment credential CSR that the policy applies to. You cannot change this value after you create the policy. An enabled policy requires a currently valid, issued, unrevoked credential. |
| `spec.matchExpression` | Yes | Boolean CEL expression that selects requests by reported system information. |
| `spec.requireTPMVerification` | No | Whether the request must have a server-verified TPM proof bound to the current enrollment credential. The default is `false`. |
| `spec.deviceLabels` | Yes | Static labels that Flight Control assigns to devices that the policy approves. The map can be empty. Static values take precedence over incoming labels that use the same key. |
| `spec.allowedIncomingLabels` | No | Exact label keys from `spec.labels` on the Enrollment Request that the policy copies to the device. Unlisted incoming keys are dropped. |
| `spec.approvalLimit` | No | Lifetime maximum number of automatic approvals that the policy can commit. Omit the field or set it to `null` for no limit. Set it to `0` to block automatic approval. |
| `spec.autoApprovalWindowDays` | No | Number of whole days after the enrollment credential was issued during which the policy can approve requests. Values must be from 1 to 106751. An enabled policy with a window requires authoritative credential issuance time. |
| `status.enrollmentCount` | Read-only | Number of automatic approvals that the policy has committed. Flight Control initializes the count to zero and keeps it after you disable or delete the policy. |

When you create a disabled policy, the server validates the required fields but does not compile `spec.matchExpression`. The server compiles and validates the expression when you create an enabled policy, enable a saved policy, or change the expression of an enabled policy. An invalid expression returns an `InvalidPolicy` response that identifies `spec.matchExpression` and reports the line and column of each problem. If CEL truncates the diagnostic list, the response also reports how many problems were omitted.

## Writing match expressions

`spec.matchExpression` is a restricted CEL expression that returns `true` or `false`. The expression can read the system information that the agent reports in `spec.deviceStatus.systemInfo` on the Enrollment Request. The root object is `systemInfo`.

Use the field names from the reported system information. You can use a period and a field name for a nested field, or brackets with a quoted key when a field name contains punctuation. Use a non-negative integer index to select a list item. When the agent reports custom collector values, the values are available under `systemInfo.customInfo`.

The following operators are supported:

- `==` compares a reported value with a literal of the same type.
- `in` tests a reported value against a literal list of values of the same type.
- `&&` combines two supported predicates.
- Parentheses group predicates.
- The boolean literals `true` and `false` are valid expressions.

The following features are not supported:

- The `||`, `!=`, `<`, `>`, `<=`, and `>=` operators.
- Regular expressions, string functions, macros, and variables other than `systemInfo`.
- Comparisons with `null`, including for optional fields that a device can omit.
- References to labels, annotations, request metadata, or fleet selectors.

Use the exact CEL type of the reported field. For example, compare a string field with a string literal and a boolean field with a boolean literal.

The following expressions are valid examples.

Match one of several product names and require the `amd64` architecture:

```cel
systemInfo.productName in ["Precision 5680", "ThinkPad T16 Gen 2"] && systemInfo.architecture == "amd64"
```

Match one of several hardware serial numbers:

```cel
systemInfo["productSerial"] in ["SN-001", "SN-002", "SN-003"]
```

Match a custom collector value:

```cel
systemInfo["customInfo"]["site"] == "berlin"
```

Match a list item:

```cel
systemInfo.gpus[0].vendor == "NVIDIA"
```

Match a boolean field:

```cel
systemInfo.deltaEligible == true
```

The server limits an expression to 1,000 Unicode code points and 256 expression nodes. Each evaluation has a budget of 10,000 CEL cost units. If an expression reads a missing field or list item, reads a reported string longer than 4,096 bytes, or exceeds the cost budget, that expression fails evaluation. Another expression for the same credential can still match.

Labels are not available to the expression. To select labels for approved devices, use `spec.deviceLabels` and `spec.allowedIncomingLabels`.

## Controlling labels and fleet placement

Flight Control seals labels when an approval policy approves a request. The device receives the labels in `spec.deviceLabels` plus the incoming labels whose exact keys appear in `spec.allowedIncomingLabels`. The approval sets `replaceLabels` to `true`, so the sealed set is the complete device label set and agent-provided labels outside the allowlist are discarded.

Static policy labels take precedence when an incoming allowlisted label uses the same key. This behavior prevents the agent from changing a protected placement label, even when the key is allowlisted for other uses.

For example, the following fleet selects devices by the labels that the policy seals:

```yaml
apiVersion: flightctl.io/v1beta1
kind: Fleet
metadata:
  name: berlin-production
spec:
  selector:
    matchLabels:
      environment: production
      site: berlin
  template:
    spec:
      os:
        image: quay.io/example/device-os:latest
```

If a device sends `environment: staging` or `site: factory-b` during enrollment, the policy does not copy those labels unless the exact keys are in `allowedIncomingLabels`. If they are allowlisted, the static values `production` and `berlin` still win because they exist in `deviceLabels`.

Devices with the sealed labels are selected by the fleet and receive its rendered configuration. If the fleet selector also matches another fleet, the normal multiple-owner rules apply.

Fleet membership also waits for enrollment hooks. When an `EnrollmentHookPolicy` applies, the device stays excluded from fleet matching and configuration delivery while its `EnrollmentHooks` condition is `False`. See [Using enrollment hooks](enrollment-hooks.md).

The seal applies only at approval. Later label synchronization and authorized label edits follow the normal device rules. Enrollment hook retries and other approval retries preserve the labels that were committed with the approval.

## Requiring TPM verification

Set `spec.requireTPMVerification` to `true` to approve only requests with a server-verified TPM identity:

```yaml
spec:
  enabled: true
  certificateName: secure-installer
  matchExpression: 'systemInfo.productName == "Secure Edge Gateway"'
  requireTPMVerification: true
  deviceLabels:
    security-tier: hardware-rooted
```

The TPM check is separate from the enrollment credential check. A request satisfies a TPM-required policy only when its `TPMVerified` condition is `True` with reason `TPMChallengeSucceeded`, and the proof is bound to the current Enrollment Request, device CSR, organization, and enrollment credential. Missing, incomplete, failed, or stale TPM evidence cannot satisfy the gate. Flight Control records the proof only after it rechecks those bindings and confirms that the authenticated enrollment credential is still valid and unrevoked.

After approval, the request keeps its `TPMVerified` condition as part of the decision record.

A device that does not have a TPM can still use a policy that does not require TPM verification. A TPM-less request under a TPM-required policy stays pending with reason `TPMVerificationRequired` and is not reported as verified.

If no policy passes and a matching policy reaches the TPM check with a proof that was recorded for a different enrollment credential, Flight Control resets `TPMVerified` to `False` with reason `TPMChallengeRequired` and requests a new challenge. If another matching policy can approve without a fresh proof, the request can be approved without resetting the condition. Automatic evaluation also waits while the agent has not completed a TPM challenge.

For prerequisites and troubleshooting, see [TPM device authentication](../installing/configuring-device-attestation.md).

## Limiting approvals and issuance windows

Use `spec.approvalLimit` to limit the number of devices that the policy can approve without a separate action. The limit counts committed automatic approvals for the lifetime of the policy. Manual approvals do not count against the limit.

- Omit `spec.approvalLimit` or set it to `null` for unlimited automatic approval by this policy.
- Set it to `0` to block automatic approval by this policy. Another matching policy that passes its checks can still approve the request.
- A request that matches this policy's expression but has no remaining quota cannot be approved by this policy. If no other policy passes, the request stays pending with reason `PolicyApprovalLimitReached`.
- Lowering the limit below the current count blocks new automatic approvals by this policy without changing the count.
- Raising the limit allows this policy to approve automatically again until the new limit is reached.
- Disabling or deleting the policy does not reset the count. The server retains the count and reserves the policy name after deletion, so you cannot create a new policy with the same name.

Use `spec.autoApprovalWindowDays` to limit automatic approval by this policy to a period that starts when the enrollment credential was issued. Flight Control uses the authoritative `status.issuedAt` value on the enrollment credential CSR. If the issuance time is unavailable or is later than the current time, this policy cannot approve the request. If no other policy passes, the request stays pending with reason `CredentialIssuanceTimeUnavailable`. After the window closes, this policy cannot approve the request and reports `PolicyApprovalWindowExpired`; another matching policy can still approve it.

The window controls when this policy can approve a request. It does not change the lifetime of the device management certificate. Flight Control does not commit an automatic approval from this policy after the window has closed.

## Managing approval policies

Use the following commands to inspect and change policies. The resource type is `enrollmentapprovalpolicy`, `enrollmentapprovalpolicies`, or the short name `eap`.

List the policies in your organization:

```console
flightctl get enrollmentapprovalpolicies
```

The `ENROLLMENTS` column shows the committed count and the configured limit. An unlimited policy shows `count/∞`.

Inspect one policy:

```console
flightctl get eap/berlin-production -o yaml
```

Update a policy in your editor:

```console
flightctl edit eap/berlin-production
```

You can also update a policy by changing its file and running `flightctl apply -f`. You cannot change `metadata.name` or `spec.certificateName` on an existing policy, and the server rejects changes to `status`. To bind a policy to a different credential, create a policy with a new name.

Disable a policy without deleting its accounting:

```console
flightctl edit eap/berlin-production
```

Set `spec.enabled` to `false` and save the policy. A disabled policy does not participate in automatic approval.

To resume automatic approval, set `spec.enabled` to `true`. The server validates the credential and the expression again before it enables the policy.

Delete a policy:

```console
flightctl delete eap/berlin-production
```

Deleting a policy stops future automatic approvals by that policy. Other policies can still approve pending requests, including after deletion resolves an ambiguous match. Flight Control keeps the policy name, credential binding, and lifetime enrollment count, and you cannot reuse the name.

For command syntax and flags, see [Managing enrollment approval policies](../references/cli-commands.md#managing-enrollment-approval-policies).

## Checking an automatic decision

List pending and completed enrollment requests:

```console
flightctl get enrollmentrequests
```

The default list can show `Pending` for a request that the revocation worker already denied, because the `APPROVAL` column reads `status.approval`. Before you approve a pending row, inspect the request YAML and check for a `Denied=True` condition with reason `EnrollmentCredentialRevoked`.

An automatically approved request shows `Approved` in the `APPROVAL` column and `service:enrollment-approval-policy` in the `APPROVER` column.

Inspect the request to see the policy that approved it and the conditions that Flight Control recorded:

```console
flightctl get enrollmentrequest/<request_name> -o yaml
```

For an automatic approval, the status includes the following fields:

- `status.approval.approvedBy` is `service:enrollment-approval-policy`.
- `status.enrollmentPolicyName` is the policy that approved the request.
- `status.enrollmentPolicyResourceVersion` is the policy revision that Flight Control evaluated.
- The `Approved` condition is `True` with reason `AutomaticallyApproved`.

Inspect the approval events for the request:

```console
flightctl get events --field-selector="involvedObject.kind=EnrollmentRequest,involvedObject.name=<request_name>"
```

The `EnrollmentRequestApproved` event records the approving policy in the `flightctl.io/enrollment-policy-name` annotation, the policy revision in the `flightctl.io/enrollment-policy-resource-version` annotation, and the enrollment credential in the `flightctl.io/enrollment-certificate-name` annotation. See [Automatic approval events](../references/events.md#resource-lifecycle-events).

## Troubleshooting automatic approval

A pending request stays available for manual approval, so you can approve it explicitly when automatic approval does not occur for an expected reason.

Inspect the `AutoApprovalPending` condition and the `TPMVerified` condition on the Enrollment Request first:

```console
flightctl get enrollmentrequest/<request_name> -o yaml
```

The following table maps condition reasons to operator actions.

| Condition and reason | Meaning | Action |
|----------------------|---------|--------|
| `AutoApprovalPending` with `NoMatchingPolicy` | No enabled policy expression matched, or no enabled policy is bound to the credential. | Check `spec.matchExpression` against `spec.deviceStatus.systemInfo` on the request. Confirm that an enabled policy is bound to the request's `status.enrollmentCertificateName`. |
| `AutoApprovalPending` with `PolicyEvaluationFailed` | An expression referenced missing or invalid system information, or exceeded a runtime limit, and no policy matched. | Confirm that the agent reports every field that the expression reads. Check custom collector output and string lengths. Fix the expression or agent configuration. |
| `AutoApprovalPending` with `PolicyCandidateLimitExceeded` | More than 32 enabled policies are bound to the credential. | Disable or delete policies for the credential until at most 32 remain enabled. |
| `AutoApprovalPending` with `AmbiguousPolicyMatch` | More than one policy passed all checks. The message lists the policy names. | Make the expressions disjoint, or disable one policy. |
| `AutoApprovalPending` with `TPMVerificationRequired` | A matching policy requires TPM verification, but the request does not have a current verified proof. | Check `TPMVerified` and the agent TPM configuration. Ensure that the service trusts the TPM manufacturer CA certificates. Use a policy without the TPM requirement only when the security model permits it. |
| `TPMVerified` is `False` with `TPMChallengeRequired` | The agent has not completed a challenge for the current credential. | Wait for the agent challenge to complete. If it does not complete, check the agent logs and the TPM CA configuration. |
| `TPMVerified` is `False` with `TPMVerificationFailed` or `TPMChallengeFailed` | TPM verification failed. | Check the TPM hardware, the agent TPM configuration, and the TPM CA certificates. A policy that does not require TPM can still approve the request. |
| `AutoApprovalPending` with `CredentialIssuanceTimeUnavailable` | The policy uses an issuance window, but the credential has no authoritative issuance time or the issuance time is in the future. | Remove the window, or use a credential with a recorded issuance time. |
| `AutoApprovalPending` with `PolicyApprovalWindowExpired` | The current time is at or after the end of the policy's issuance window. | Issue a new enrollment credential and create a policy that uses it, or remove the window if the credential remains valid. |
| `AutoApprovalPending` with `PolicyApprovalLimitReached` | The policy has no remaining approval quota. | Raise or remove `spec.approvalLimit`, or create a policy with a new name and a new limit. |
| `AutoApprovalPending` with `PolicyAccountingUnavailable` | Flight Control cannot read or update the policy count. | Retry after the service recovers, check service logs, or approve the request manually. |
| `AutoApprovalPending` with `EnrollmentCredentialUnavailable` | The request has no resolvable enrollment credential, the credential did not use the device enrollment signer, or the service cannot read the credential. | Confirm that the request was created through authenticated enrollment with an issued credential. Inspect the credential CSR and the service logs. |
| `AutoApprovalPending` with `EnrollmentCredentialInvalid` | The credential is not issued or approved, is expired or revoked, or its certificate does not match its CSR. | Inspect the credential CSR with `flightctl get csr/<credential_name> -o yaml` and issue a new credential when needed. |
| `Denied` is `True` with `EnrollmentCredentialRevoked` | Revocation denied the request. | The denial is final for this request. Delete the Enrollment Request and enroll the device again with a credential that has not been revoked. |

If the request remains pending and no condition explains the result, inspect the service and worker logs for enrollment signing and admission errors. The worker requires a valid enrollment signer at startup, so a missing or invalid signer prevents automatic approval even when a policy matches.

## Security model and trade-offs

Automatic approval moves the approval decision from a person to a policy. The policy matches system information that the agent reports, so the reported identity fields are only as trustworthy as the agent and its provisioning. A policy expression does not prove hardware identity. Use `spec.requireTPMVerification` when approval must depend on a server-verified hardware identity.

The policy boundary is the enrollment credential. The server sets the credential binding from the authenticated mTLS session, and a policy cannot approve a request that used a different credential. An enabled policy requires a currently valid, issued, unrevoked credential. Missing, invalid, or revoked credential state fails closed and leaves the request pending or denied rather than approving it.

The label seal prevents the agent from selecting a fleet with unlisted labels. Static labels and the incoming-label allowlist are the complete policy-controlled label set. Keep placement labels static, and allowlist only keys that the agent must supply, such as `hostname`.

Revoking the enrollment credential is not an eviction mechanism. Revocation blocks new enrollment with the credential, disables the enabled policies that are bound to it, asynchronously denies pending requests processed by the revocation worker, and flags eligible managed devices whose Enrollment Request still records the credential. Manual approval does not check revocation, so an approval that commits before the worker processes the request stays approved and its device is flagged. Devices that are already managed stay managed and can continue to renew their management certificates. To remove a managed device, decommission it instead. See [Revoking enrollment credentials](managing-devices.md#revoking-enrollment-credentials) and [Enrollment credential trust and revocation](../references/certificate-architecture.md#enrollment-credential-trust-and-revocation).

Set an approval limit or an issuance window when a credential is used for a bounded rollout. A limit controls the total number of automatic approvals. A window controls how long the credential can approve new devices after issuance. Both controls reduce the effect of a leaked or misplaced enrollment credential, but neither control replaces revocation.

## Further information

- [Managing devices](managing-devices.md)
- [Revoking enrollment credentials](managing-devices.md#revoking-enrollment-credentials)
- [Enrollment credential trust and revocation](../references/certificate-architecture.md#enrollment-credential-trust-and-revocation)
- [TPM device authentication](../installing/configuring-device-attestation.md)
- [Flight Control events](../references/events.md)
- [Managing enrollment approval policies](../references/cli-commands.md#managing-enrollment-approval-policies)
