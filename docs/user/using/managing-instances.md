# Managing child instance connections

## Overview

You can configure a Flight Control instance to report to a parent Flight Control instance. The child instance opens an outbound connection to the parent, registers, waits for approval, and sends periodic device reports. The parent does not need network access to the child.

Use instance reporting to manage multiple Flight Control instances from a central parent.

Reports contain only device information: device projections and device tombstones for one child organization. The child does not report fleets, catalogs, repositories, or other configuration objects. A report with no device changes is a heartbeat.

## Configuring instance reporting

Instance reporting is disabled by default. To enable it, add an `instanceReporting` section to the service configuration:

```yaml
instanceReporting:
  enabled: true
  parentUrl: https://parent.example.com:7445
  caBundle: /etc/flightctl/parent-ca.crt
  bootstrapCertificate: /etc/flightctl/bootstrap.crt
  bootstrapKey: /etc/flightctl/bootstrap.key
  reportInterval: 5m
  displayName: child-1
```

The configuration fields are:

* `enabled`: Enables or disables instance reporting.
* `parentUrl`: The HTTPS address of the parent instance. This field is required when reporting is enabled.
* `caBundle`: The CA certificate that signs the parent's serving certificate. This field is required when reporting is enabled.
* `bootstrapCertificate`: The certificate used to register and request approval. This field is optional after the parent approves the child.
* `bootstrapKey`: The private key for the bootstrap certificate. Supply `bootstrapCertificate` and `bootstrapKey` together.
* `reportInterval`: The interval between reports. The default is 5 minutes. The value must be between 1 minute and 1 hour.
* `displayName`: A human-readable name for the child instance.

Certificate, key, and CA values accept a file path or inline PEM content. Certificate, key, and CA values are redacted from service logs.

If the `instanceReporting` configuration is invalid, Flight Control disables reporting and continues normal local operation. The service does not fail because of an invalid `instanceReporting` section.

If credential files cannot be read or parsed, Flight Control keeps reporting enabled and retries loading the credentials. Reporting remains disconnected until the credentials are available. Local operation continues while the service retries.

## Registration and approval

The child instance creates its identity and private key once and stores them in its database. The private key is encrypted at rest and is never sent to the parent.

The child then uses the bootstrap certificate to register with the parent and request approval. It checks the approval state after 5 seconds, then uses exponential backoff with jitter, up to one minute between checks.

After the parent approves the registration, the child receives its instance certificate and uses only that certificate for reporting. You can remove the bootstrap certificate and key from the configuration after approval.

If the parent rejects the registration, the child stops reporting and records the rejection reason. You can view the reason with `flightctl get parentconnection`.

If the bootstrap certificate expires or is lost before approval, replace it in the configuration and restart the service. The child keeps the same identity and private key.

## Viewing connection status

Use the CLI to view the connection state:

```shell
flightctl get parentconnection
```

The output includes:

* The connection state
* The instance ID and display name
* The parent address
* The last successful report time
* The certificate expiration time
* The last error, if any
* The organizations proposed to the parent and whether the parent accepts each organization
* Devices that the parent refused, including the device fingerprint, name, organization, reason, and next retry time

The same information is available from the child API:

```text
GET /api/v1/parentconnection
```

The API reads only the child database. It does not contact the parent, so the response remains available when the parent is unreachable or the reporter has stopped.

Only administrators and organization administrators can read the connection. Organization administrators see only the organizations that they administer. The response never includes certificate or private key material.

## Connection states

| State | Meaning |
|-------|---------|
| `NotConfigured` | Instance reporting is not configured or is disabled. |
| `Pending` | The child registered and is waiting for approval. |
| `Connected` | The parent acknowledged a recent report. |
| `Disconnected` | The parent has not acknowledged reports within the expected interval, or the reporter recorded a connection or certificate error. |
| `Rejected` | The parent rejected the registration. The last error contains the reason. |

## Connection behavior

The child sends device reports at the configured interval even when nothing changed. A report with no device projections or tombstones is a heartbeat. If the parent is unreachable, the child retries with exponential backoff and jitter. The delay between retries never exceeds the configured report interval.

The reporter runs as a separate loop in the `flightctl-periodic` service. Local device management continues when the parent is unreachable or when reporting is disabled.

If the parent does not support the child's protocol version, the child stops reporting and records the supported versions in the last error.

## Identity and restored copies

The child identity is a random UUID and an ECDSA P-256 private key. The identity and key are created before the first registration and are stored in the `instance_identity` database table. The private key is encrypted with the Flight Control encryption key.

If the child database is replaced with an empty database, the child creates a new identity and registers as a new instance. Data for the old instance remains on the parent.

A restored backup contains the same identity and private key as the original instance. Do not run a restored copy with instance reporting enabled while the original instance is still reporting. Follow the restore procedure to isolate the restored host and disable reporting before reconnecting it. See [Backup and restore](../installing/backup-restore.md).
