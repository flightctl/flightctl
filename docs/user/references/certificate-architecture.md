# Flight Control Certificate Architecture

Flight Control uses X.509 certificates with mTLS for all agent-service communication. All certificates use ECDSA P-256/SHA-256 and require TLS 1.3+.

## Certificate Chain of Trust

```text
Flight Control Root CA (10yr)
├── Server Certificates (2yr)
├── Client-Signer CA (10yr, intermediate)
│   └── Client Certificates (7d - 1yr)
└── PAM Issuer Token Signer CA (10yr, intermediate)
```

For TPM attestation certificates, see [Configuring Device Attestation](../installing/configuring-device-attestation.md).

## Certificate Matrix

| Certificate                   | Purpose                  | Validity | Signed By                |
| ----------------------------- | ------------------------ | -------- | ------------------------ |
| Flight Control Root CA        | Root of trust            | 10 years | Auto generated (self-signed) |
| Client-Signer CA              | Signs client certs       | 10 years | Root CA                  |
| [API Server](../../../internal/crypto/signer/signer_server_svc.go) | API TLS                  | 2 years  | Root CA                  |
| [Telemetry Gateway](../../../internal/crypto/signer/signer_server_svc.go)             | Metrics TLS              | 2 years  | Root CA                  |
| [Alertmanager Proxy](../../../internal/crypto/signer/signer_server_svc.go)            | Alerts TLS               | 2 years  | Root CA                  |
| [Device Enrollment](../../../internal/crypto/signer/signer_device_enrollment.go)                    | Device enrollment        | 1 year   | Client-Signer CA         |
| [Device Management](../../../internal/crypto/signer/signer_device_management.go)             | Device operations        | 1 year   | Client-Signer CA         |
| [Device Management Renewal](../../../internal/crypto/signer/signer_device_management_renewal.go)             | Device operations        | 1 year   | Client-Signer CA         |
| [Device Services](../../../internal/crypto/signer/signer_device_svc_client.go)    | Device services    | 1 year   | Client-Signer CA |
| Remote Access Server *        | Application console TLS  | 2 years  | Root CA                  |
| UI Server *                   | UI TLS                   | 2 years  | Root CA                  |
| CLI Artifacts Server *        | CLI Artifacts TLS        | 2 years  | Root CA                  |
| PAM Issuer Token Signer CA *  | Signs JWT tokens         | 10 years | Root CA                  |
| PAM Issuer Server *           | PAM Issuer TLS           | 2 years  | Root CA                  |

\* on Linux only

## File Locations

### Kubernetes/OpenShift

| Secret                                      | Contents                |
| ------------------------------------------- | ----------------------- |
| `flightctl-ca`                            | Root CA                 |
| `flightctl-client-signer-ca`              | Intermediate CA         |
| `flightctl-api-server-tls`                | API server cert         |
| `flightctl-telemetry-gateway-server-tls`  | Telemetry gateway cert  |
| `flightctl-alertmanager-proxy-server-tls` | Alertmanager proxy cert |
| `flightctl-ca-bundle`                     | CA bundle               |

Generation controlled by `global.generateCertificates` in Helm `values.yaml`: `auto`, `cert-manager`, `builtin`, or `none`

### Linux

| Path                                                      | Contents                        |
| --------------------------------------------------------- | ------------------------------- |
| `/etc/flightctl/pki/ca.crt`                             | Root CA                         |
| `/etc/flightctl/pki/ca.key`                             | Root CA key                     |
| `/etc/flightctl/pki/ca-bundle.crt`                      | CA bundle                       |
| `/etc/flightctl/pki/flightctl-api/client-signer.crt`    | Client-Signer CA                |
| `/etc/flightctl/pki/flightctl-api/client-signer.key`    | Client-Signer CA key            |
| `/etc/flightctl/pki/flightctl-api/server.crt`           | API server cert                 |
| `/etc/flightctl/pki/flightctl-api/server.key`           | API server key                  |
| `/etc/flightctl/pki/flightctl-remote-access/server.crt` | Remote access server cert       |
| `/etc/flightctl/pki/flightctl-remote-access/server.key` | Remote access server key        |
| `/etc/flightctl/pki/flightctl-ui/server.crt`            | UI server cert                  |
| `/etc/flightctl/pki/flightctl-ui/server.key`            | UI server key                   |
| `/etc/flightctl/pki/flightctl-cli-artifacts/server.crt` | CLI Artifacts server cert       |
| `/etc/flightctl/pki/flightctl-cli-artifacts/server.key` | CLI Artifacts server key        |
| `/etc/flightctl/pki/flightctl-pam-issuer/token-signer.crt` | PAM Issuer Token Signer CA   |
| `/etc/flightctl/pki/flightctl-pam-issuer/token-signer.key` | PAM Issuer Token Signer CA key |
| `/etc/flightctl/pki/flightctl-pam-issuer/server.crt`   | PAM Issuer server cert          |
| `/etc/flightctl/pki/flightctl-pam-issuer/server.key`   | PAM Issuer server key           |
| `/etc/flightctl/pki/flightctl-telemetry-gateway/server.crt` | Telemetry gateway cert      |
| `/etc/flightctl/pki/flightctl-telemetry-gateway/server.key` | Telemetry gateway key       |
| `/etc/flightctl/pki/flightctl-grafana/server.crt`      | Grafana server cert             |
| `/etc/flightctl/pki/flightctl-grafana/server.key`      | Grafana server key              |
| `/etc/flightctl/pki/flightctl-prometheus/server.crt`   | Prometheus server cert          |
| `/etc/flightctl/pki/flightctl-prometheus/server.key`   | Prometheus server key           |
| `/etc/flightctl/pki/flightctl-userinfo-proxy/server.crt` | UserInfo proxy cert           |
| `/etc/flightctl/pki/flightctl-userinfo-proxy/server.key` | UserInfo proxy key            |

Generation controlled by `global.generateCertificates` in `service-config.yaml`: `builtin` or `none`

Certificates are auto-generated on first start when using `builtin`. To use your own CA, see [Custom Certificates](../installing/installing-service-on-linux.md#custom-certificates).

### Agent

Agent certificates can be provided via file paths or embedded directly in the config as PEM-encoded data.

**Default file locations:**

| Path                                               | Contents                                            |
| -------------------------------------------------- | --------------------------------------------------- |
| `/etc/flightctl/certs/ca.crt`                    | CA bundle (trusted CAs)                             |
| `/var/lib/flightctl/certs/client-enrollment.crt` | Enrollment certificate                              |
| `/var/lib/flightctl/certs/client-enrollment.key` | Enrollment key                                      |
| `/var/lib/flightctl/certs/agent.crt`             | Device management cert (generated after enrollment) |
| `/var/lib/flightctl/certs/agent.key`             | Device management key                               |

**Embedded certificates in config.yaml:**

Certificates can be embedded directly in the agent config. Use the CLI to generate a config with embedded enrollment credentials:

```bash
flightctl certificate request --signer=enrollment --expiration=365d --output=embedded > config.yaml
```

See [Provisioning Devices](../using/provisioning-devices.md) for details on using this with cloud-init.

## Configuration Overrides

Default certificate validity periods can be overridden:

**Enrollment certificates** - Use `--expiration` flag when requesting:

```bash
flightctl certificate request --signer=enrollment --expiration=30d --output=embedded > config.yaml
```

**Server certificates** - Configure in service config (`ca` section):

| Setting                      | Default  | Description                    |
| ---------------------------- | -------- | ------------------------------ |
| `certValidityDays`           | 3650     | CA certificate validity        |
| `clientBootstrapValidityDays`| 365      | Enrollment certificate validity|
| `serverCertValidityDays`     | 365      | Server certificate validity    |

## Certificate Rotation

### Agent-managed Certificates

The `flightctl-agent` automatically manages and rotates a subset of certificates used for device operation and communication.

#### Device Management Certificate

The device management certificate is **automatically rotated** by the `flightctl-agent` before expiration.

- Rotation is handled internally by the agent.
- A new certificate is issued using the `Device Management Renewal` signer.
- Rotation occurs based on the configured renewal policy and does **not** require re-enrollment.
- Rotation events are reflected in device status via managed system info fields: `managementCertSerial`, `managementCertNotAfter`.

#### Device Services Certificates

Certificates used for device services and issued using the `Device Services` signer are also agent-managed and **automatically rotated** by the `flightctl-agent` before expiration.

> [!IMPORTANT]
> Other Certificates are **not** automatically rotated. Administrators must track expiration dates and manually renew certificates before they expire.

## Enrollment credential trust and revocation

An enrollment credential is a `CertificateSigningRequest` resource with an issued certificate from the `Device Enrollment` signer. The agent presents the issued certificate as its mTLS client certificate while it enrolls. The certificate is a bootstrap credential: it authenticates enrollment traffic and is not the device management certificate that the agent uses after approval.

For the CSR condition precedence that distinguishes Pending, Denied, Failed, approved, and issued requests, see [Certificate signing requests](api-resources.md#certificate-signing-requests).

The server binds each Enrollment Request to the enrollment credential that authenticated the request. The credential name is recorded in `status.enrollmentCertificateName`, and the server sets it from the authenticated session. A client cannot choose a different credential by changing the request body.

An `EnrollmentApprovalPolicy` uses the same binding. The policy applies only to requests that were authenticated with the credential named in `spec.certificateName`. The credential must be issued by the device enrollment signer, currently valid, and not revoked. When Flight Control evaluates a request for automatic approval, it verifies that the issued certificate matches the public key in the credential CSR. If the credential is missing, invalid, expired, or revoked, automatic approval fails closed and the request stays pending or is denied.

Automatic approval also requires a valid device enrollment signing CA certificate and key on the worker. The worker signs the device management certificate only after the policy and credential checks pass. If the signer is unavailable, the request cannot be approved automatically.

TPM verification is a separate trust decision. A verified TPM proof shows that the server completed a challenge for the current request and credential, but it does not replace the enrollment credential check. A policy can require both a trusted credential and a verified TPM. See [TPM device authentication](../installing/configuring-device-attestation.md).

### Revocation consequences

Revoking an enrollment credential is a security action with these consequences:

- New enrollment with the credential is blocked.
- Enabled `EnrollmentApprovalPolicy` resources that are bound to the credential in the same organization are disabled. Each policy keeps its credential binding and lifetime enrollment count.
- The revocation worker denies pending Enrollment Requests that are bound to the credential. Each processed request receives a `Denied` condition with status `True` and reason `EnrollmentCredentialRevoked`, and that denial is final for the request. A manual approval can commit after revocation and before the worker processes the request; approval does not check credential revocation, so the request stays approved and the device that it creates is flagged with `EnrollmentCredentialRevoked`.
- The revocation worker flags eligible managed devices whose Enrollment Request still records the credential. Each flagged device receives `status.enrollmentCredential.revoked=true` and an `EnrollmentCredentialRevoked` condition. Devices whose Enrollment Request no longer records the credential, or whose flag was already dismissed, are not flagged by this pass.
- The credential CSR records `status.revocation.flaggingCompletedAt` after the worker finishes processing eligible requests and device records. This timestamp confirms that the pass completed; it does not guarantee that every historical device was found or flagged.
- The `flightctl get csr` table appends `Revoked` to the displayed state when `status.revocation` is set. Use `-o yaml` or `-o json` for the full revocation record.

Revocation does not evict devices that are already managed. It does not stop management certificate renewal, and it does not change service client authentication. A managed device can continue to operate and renew its management certificate after its admission credential is revoked.

The `EnrollmentCredentialRevoked` flag on a device is an audit marker. An administrator can dismiss the flag on one device without changing the credential revocation or any denial recorded on the associated Enrollment Request. See [Dismissing a revoked enrollment credential flag](../using/managing-devices.md#dismissing-a-revoked-enrollment-credential-flag).

To stop managing a device, decommission the device instead of revoking its enrollment credential. The `DeviceDecommissioning` condition reason `Completed` is written before the agent wipes its credentials and reboots. The agent reboots even when the wipe fails, and the control plane does not report the failure. Before deleting the Device, verify that the agent wiped its management credentials and removed the contents of the agent data directory. Confirm the reboot separately. See [Decommissioning Devices](../using/managing-devices.md#decommissioning-devices) for verification and recovery steps. Deleting the Device also deletes its Enrollment Request. If no Device was created, delete the Enrollment Request directly. Finally, enroll the device with a credential that has not been revoked.

For policy authoring, TPM gating, quotas, issuance windows, and label sealing, see [Using enrollment approval policies](../using/enrollment-approval-policies.md).

## Backup and Recovery

> [!NOTE]
> CA private keys (`ca.key`, `client-signer.key`) are critical for disaster recovery. If lost, all issued certificates become unverifiable and devices must be re-enrolled. Include certificate directories in your backup strategy alongside database backups.

For backup and restore procedures, see [Backup and Restore](../installing/backup-restore.md).

## See Also

* [Security Guidelines](security-guidelines.md)
* [Using enrollment approval policies](../using/enrollment-approval-policies.md)
* [Installing and configuring the Flight Control Agent](../installing/installing-agent.md)
* [Installing on Kubernetes](../installing/installing-service-on-kubernetes.md)
* [Installing on Linux](../installing/installing-service-on-linux.md)
* [Deploying the Observability Stack on Linux](../installing/deploying-observability-linux.md)
