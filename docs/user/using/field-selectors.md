# Field Selectors

Field selectors filter a list of Flight Control resources based on specific resource field values.
They follow the same syntax, principles, and operators as Kubernetes Field and Label selectors, with additional operators available for more advanced search use cases.

## Supported Fields

Flight Control resources provide a set of metadata fields that can be selected.

Each resource supports the following metadata fields:

- `metadata.name`
- `metadata.uid`
- `metadata.owner`
- `metadata.ownerUid`
- `metadata.creationTimestamp`

> [!NOTE]
> To query labels, use Label Selectors for advanced and flexible label filtering.

### List of Additional Supported Fields

In addition to the metadata fields, each resource has its own unique set of fields that can be selected, offering further flexibility in filtering and selection based on resource-specific attributes.

The following table lists the fields supported for filtering for each resource kind:

| Kind                            | Fields                                              |
|---------------------------------|-----------------------------------------------------|
| **Catalog Item**                | `metadata.name`<br/>`metadata.catalog`<br/>`metadata.catalogUid`<br/>`spec.category`<br/>`spec.type`<br/>`fleet` (only `in`)<br/>`fleetUid` (only `in`) |
| **Certificate Signing Request** | `enrollmentCredential`<br/>`status.certificate`     |
| **Device**                      | `status.summary.status`<br/>`status.applicationsSummary.status`<br/>`status.updated.status`<br/>`status.updateStage` (query only)<br/>`status.systemInfo.osMode`<br/>`status.capabilities.osMode` (deprecated)<br/>`lastSeen`<br/>`status.lifecycle.status`<br/>`enrollmentCertificateName`<br/>`enrollmentCertificateUid`<br/>`status.enrollmentCredential.revoked`<br/>`status.enrollmentCredential.override` |
| **Enrollment Request**          | `status.approval.approved`<br/>`status.certificate`<br/>`status.enrollmentCertificateName`<br/>`status.enrollmentCertificateUid` |
| **Enrollment Approval Policy**  | `spec.certificateName`<br/>`status.certificateUid`  |
| **Fleet**                       | `spec.template.spec.os.image`                       |
| **Repository**                  | `spec.type`<br/>`spec.url`                          |
| **Resource Sync**               | `spec.repository`<br/>`repositoryUid`               |

### Filtering by UID

A name can be used again after an object is deleted. To select objects by one specific object, use its unique identifier (UID) from `metadata.uid` instead of its name. Each field that contains the name of an object has a counterpart for the UID:

| Field with a name | Field with a UID |
|-------------------|------------------|
| `metadata.name` | `metadata.uid` |
| `metadata.owner` | `metadata.ownerUid` |
| `metadata.catalog` | `metadata.catalogUid` |
| `fleet` of catalog items | `fleetUid` |
| `spec.repository` of resource syncs | `repositoryUid` |
| `enrollmentCertificateName` of devices | `enrollmentCertificateUid` |
| `status.enrollmentCertificateName` of enrollment requests | `status.enrollmentCertificateUid` |
| `spec.certificateName` of enrollment approval policies | `status.certificateUid` |
| `spec.source.imageBuildRef` of image exports and image promotions | `imageBuildUid` |
| `involvedObject.name` of events | `involvedObject.uid` |

The following command lists the devices that belong to the fleet with the specified UID:

```bash
flightctl get devices --field-selector 'metadata.ownerUid=<fleet_uid>'
```

A UID in another organization, or one that does not exist, selects no objects.

### Examples

For Enrollment Requests, use `status.enrollmentCertificateName` to select requests with an enrollment credential CSR reference and `!status.enrollmentCertificateName` to select requests without one. This optional reference does not prove that the CSR still exists, is unrevoked, has a known issuance time, or meets approval policy requirements. Consumers must resolve the referenced CSR's current state before using it.

For Devices admitted with an enrollment credential, use `enrollmentCertificateName` to select devices by issuing credential. The filter resolves the credential name from the same-name Enrollment Request. Use `status.enrollmentCredential.revoked=true` to select devices with an active revocation flag and `status.enrollmentCredential.override` to find devices whose flag was dismissed.

For Certificate Signing Requests, use `enrollmentCredential=true` to select CSR resources that request the service's configured enrollment signer in `spec.signerName`. The signer name stays server-side, so the filter also works when the signer is customized. Use `enrollmentCredential=false` to select CSR resources that request any other signer:

```bash
# CSRs that request the configured enrollment signer
flightctl get csr --field-selector 'enrollmentCredential=true'
# CSRs that request any other signer
flightctl get csr --field-selector 'enrollmentCredential=false'
```

The `enrollmentCredential` selector supports only the `=`, `==`, and `!=` operators. The general Boolean `in`, `notin`, and existence operators do not apply to this derived selector.

For Enrollment Approval Policies, use `spec.certificateName` to select policies bound to a specific enrollment credential:

```bash
flightctl get enrollmentapprovalpolicies --field-selector 'spec.certificateName=my-credential'
```

For updating devices, use `status.updateStage=<value>` to select an active
stage. The allowed values are `Downloading` (preparing the update), `Staged`
(ready to apply), `Applying`, `Rebooting`, `RollingBack`, and `Unavailable`
(updating, but no supported stage can be confirmed). Use `in` to select any of
several stages. The filter runs before pagination and does not add a stage
field to device responses.
Devices disconnected beyond the timeout are excluded from stage results, even
if their last reported status and condition match the requested stage.
The timeout is five minutes. A device that takes longer than that to reboot
disappears from stage-filtered results until it reports status again; this does
not mean its update failed. The stage filter uses the reason reported by the
agent's `Updating` condition.

`status.updateStage` is supported only for device list queries. It cannot be
used for device counts, summaries, rollout selection, label lists, or resume
operations. Those requests return a bad request error when given this selector.

`Rebooting` selects devices whose active `Updating` condition reports
`Reason=Rebooting` and whose agent reports
`status.systemInfo.rebootDirectionSupported=true`. This capability confirms
that `Rebooting` means a forward update; a rollback reboot remains
`RollingBack`. The selector does not infer capability from the agent version,
including for release candidates. A device without confirmed capability is
included by `Unavailable` instead. To include every updating device, use
`status.updated.status=Updating`.

```bash
flightctl get devices --field-selector 'status.updateStage=Staged'
flightctl get devices --field-selector 'status.updateStage in (Staged,Unavailable)'
```

For catalog items, use `fleet in (fleet-a,fleet-b)` on `GET /api/v1/catalogitems` to list items referenced by either fleet. The filter includes OS images, application images, and application volume images. You can specify up to 100 fleet names, each at most 253 characters long. Use `fleetUid in (<uid_a>,<uid_b>)` to specify the fleets by UID.

#### Example 1: Excluding a Specific Device by Name

The following command filters out a specific device by its name:

```bash
flightctl get devices --field-selector 'metadata.name!=c3tkb18x9fw32fzx5l556n0p0dracwbl4uiojxu19g2'
```

#### Example 2: Filter by Owner, Labels, and Creation Timestamp

This command retrieves devices owned by `Fleet/pos-fleet`, located in the `us` region, and created in 2024:

```bash
flightctl get devices --field-selector 'metadata.owner=Fleet/pos-fleet, metadata.creationTimestamp >= 2024-01-01T00:00:00Z, metadata.creationTimestamp < 2025-01-01T00:00:00Z' -l 'region=us'
```

#### Example 3: Filter by Owner, Labels, and Device Status

This command retrieves devices owned by `Fleet/pos-fleet`, located in the `us` region, and with a `status.updated.status` of either `Unknown` or `OutOfDate`:

```bash
flightctl get devices --field-selector 'metadata.owner=Fleet/pos-fleet, status.updated.status in (Unknown, OutOfDate)' -l 'region=us'
```

#### Example 4: Filter by OS mode

This command retrieves devices that report package-mode OS management:

```bash
flightctl get devices --field-selector 'status.systemInfo.osMode=package'
```

Devices enrolled by older agents report the mode under the deprecated
`status.capabilities.osMode` field instead, and a given device reports only one
of the two fields. Do not put both conditions in a single `--field-selector`:
all conditions within one selector must match at the same time, so such a
query returns no devices. To cover both, run a separate query for each field
and combine the results yourself:

```bash
# Devices reporting the current field
flightctl get devices --field-selector 'status.systemInfo.osMode=package'

# Devices reporting the deprecated field (older agents)
flightctl get devices --field-selector 'status.capabilities.osMode=package'
```

#### Example 5: Filter by enrollment credential provenance

The following command retrieves devices admitted by a specific enrollment credential:

```bash
flightctl get devices --field-selector 'enrollmentCertificateName=factory-credential'
```

The following command retrieves devices with an active revoked credential flag:

```bash
flightctl get devices --field-selector 'status.enrollmentCredential.revoked=true'
```

The `=false` form selects devices that have a dismissed flag or a recorded unrevoked credential. The `!=true` form also includes devices without enrollment credential status. The `revoked` field in a dismissed Device's response still shows that its credential was revoked.

The following command retrieves devices with an override record for audit:

```bash
flightctl get devices --field-selector 'status.enrollmentCredential.override'
```

### Fields Discovery

Some Flight Control resources might expose additional supported fields. You can discover the supported fields by using `flightctl` with the `--field-selector` option. If you attempt to use an unsupported field, the error message will list the available supported fields.

For example:

```bash
flightctl get devices --field-selector='text'

Error: listing devices: 400, message: unknown or unsupported selector: unable to resolve selector name "text". Supported selectors are: [... status.updateStage ...]
```

In this example, the field `text` is not valid. The supported-selector list is
shortened here; the actual error lists all supported fields, including
`status.updateStage` for device list queries.

You can then use one of the supported fields, as shown below:

```bash
flightctl get devices --field-selector 'metadata.alias contains cluster'
```

In this command, the `metadata.alias` field is checked with the containment operator `contains` to see if it contains the value `cluster`.

## Supported operators

| Operator             | Symbol         | Description                                           |
|----------------------|----------------|-------------------------------------------------------|
| Exists               | `<field>` | Checks if a field exists. For example, the `--field-selector 'metadata.owner'` field selector returns resources that have the `metadata.owner` field.                        |
| DoesNotExist         | `!`            | Checks if a field does not exist                      |
| Equals               | `=`            | Checks if a field is equal to a value                 |
| DoubleEquals         | `==`           | Another form of equality check                        |
| NotEquals            | `!=`           | Checks if a field is not equal to a value             |
| GreaterThan          | `>`            | Checks if a field is greater than a value             |
| GreaterThanOrEquals  | `>=`           | Checks if a field is greater than or equal to a value |
| LessThan             | `<`            | Checks if a field is less than a value                |
| LessThanOrEquals     | `<=`           | Checks if a field is less than or equal to a value    |
| In                   | `in`           | Checks if a field is within a list of values          |
| NotIn                | `notin`        | Checks if a field is not in a list of values          |
| Contains             | `contains`     | Checks if a field contains a value                    |
| NotContains          | `notcontains`  | Checks if a field does not contain a value            |

### Operators Usage by Field Type

Each field type supports a specific subset of operators, listed below:

| Field Type | Supported Operators                                                                                      | Value                                 |
|------------|----------------------------------------------------------------------------------------------------------|--------------------------------------|
| **String** | `Equals`: Matches if the field value is an exact match to the specified string.<br/> `DoubleEquals`: Matches if the field value is an exact match to the specified string (alternative to `Equals`).<br/> `NotEquals`: Matches if the field value is not an exact match to the specified string.<br/> `In`: Matches if the field value matches at least one string in the list.<br/> `NotIn`: Matches if the field value does not match any of the strings in the list.<br/> `Contains`: Matches if the field value contains the specified substring.<br/> `NotContains`: Matches if the field value does not contain the specified substring.<br/> `Exists`: Matches if the field is present.<br/> `DoesNotExist`: Matches if the field is not present. | Text string                       |
| **Timestamp**    | `Equals`: Matches if the field value is an exact match to the specified timestamp.<br/> `DoubleEquals`: Matches if the field value is an exact match to the specified timestamp (alternative to `Equals`).<br/> `NotEquals`: Matches if the field value is not an exact match to the specified timestamp.<br/> `GreaterThan`: Matches if the field value is after the specified timestamp.<br/> `GreaterThanOrEquals`: Matches if the field value is after or equal to the specified timestamp.<br/> `LessThan`: Matches if the field value is before the specified timestamp.<br/> `LessThanOrEquals`: Matches if the field value is before or equal to the specified timestamp.<br/> `In`: Matches if the field value matches at least one timestamp in the list.<br/> `NotIn`: Matches if the field value does not match any of the timestamps in the list.<br/> `Exists`: Matches if the field is present.<br/> `DoesNotExist`: Matches if the field is not present. | RFC 3339 format           |
| **Number**    | `Equals`: Matches if the field value equals the specified number.<br/> `DoubleEquals`: Matches if the field value equals the specified number (alternative to `Equals`).<br/> `NotEquals`: Matches if the field value does not equal to the specified number.<br/> `GreaterThan`: Matches if the field value is greater than the specified number.<br/> `GreaterThanOrEquals`: Matches if the field value is greater than or equal to the specified number.<br/> `LessThan`: Matches if the field value is less than the specified number.<br/> `LessThanOrEquals`: Matches if the field value is less than or equal to the specified number.<br/> `In`: Matches if the field value equals at least one number in the list.<br/> `NotIn`: Matches if the field value does not equal any numbers in the list.<br/> `Exists`: Matches if the field is present.<br/> `DoesNotExist`: Matches if the field is not present. | Number format |
| **Boolean**      | `Equals`: Matches if the value is `true` or `false`.<br/> `DoubleEquals`: Matches if the value is `true` or `false` (alternative to `Equals`).<br/> `NotEquals`: Matches if the value is the opposite of the specified value.<br/> `In`: Matches if the value (`true` or `false`) is in the list.<br/><i>**Note:** The list can only contain `true` or `false`, so this operator is limited in use.</i><br/> `NotIn`: Matches if the value is not in the list.<br/> `Exists`: Matches if the field is present.<br/> `DoesNotExist`: Matches if the field is not present. | Boolean format (`true`, `false`)                 |
| **UUID**         | `Equals`: Matches if the field value equals the specified UUID.<br/> `DoubleEquals`: Matches if the field value equals the specified UUID (alternative to `Equals`).<br/> `NotEquals`: Matches if the field value does not equal the specified UUID.<br/> `In`: Matches if the field value equals at least one UUID in the list.<br/> `NotIn`: Matches if the field value does not equal any UUID in the list.<br/> `Exists`: Matches if the field is present.<br/> `DoesNotExist`: Matches if the field is not present. | UUID format, for example `0b3f7a52-7c1e-4a0f-9d5e-3f6c2b8a1d47` |
| **Array**        | `Contains`: Matches if the array contains the specified value.<br/> `NotContains`: Matches if the array does not contain the specified value.<br/> `In`: Matches if the array overlaps with the specified values.<br/> `NotIn`: Matches if the array does not overlap with the specified values.<br/> `Exists`: Matches if the field is present.<br/> `DoesNotExist`: Matches if the field is not present. | Array element |
