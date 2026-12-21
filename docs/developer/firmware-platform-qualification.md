# Firmware platform qualification

Production firmware mutation is disabled. The production qualification set is empty. Platform engineering, security, and QE record approved evidence for each exact profile before enabling it.

## Reported platform evidence

| Host | Reported RHEL baseline | Reported firmware transition | Disposition |
| ---- | ---- | ---- | ---- |
| AGX Orin | 9.4 | 36.3.0 to 36.5.2 | Disabled pending qualification |
| AGX Orin | 9.8 bootc, followed by a later 10.2 bootc switch | 36.5.2 to 39.2.1 | Disabled pending qualification |
| Orin Nano | 9.8 | 36.5.1 engineering to 36.5.2 | Disabled pending qualification |

These observations come from the published declarative Orin firmware and DTBO update design. The reports leave the exact carrier and the production trust and recovery paths unresolved.

## Launch profile record

| Required input | Evidence owner | Value and evidence ID |
| ---- | ---- | ---- |
| Board compatible, carrier, SKU, and approved DMI fallback | Platform engineering | Pending |
| RHEL image digest, kernel, bootloader, shim, GRUB, and boot path | Platform engineering | Pending |
| UEFI build, FMP resource binding, and signed artifact digests | Platform engineering and security | Pending |
| Secure Boot, FIPS, SELinux, EFI/ESP access, and verified tooling and providers | Platform engineering and security | Pending |
| Installed trust policy, FMP public anchor binding, and authenticated overlay boot path | Security and platform engineering | Pending |
| Minimum approved journal-aware agent, native runner, and rollback-agent identities | Agent maintainers | Pending |
| Approved updater name, release, package digest, protocol, and schema | Updater maintainers | Pending |

## Numeric limits

Record positive measured values and fixture evidence for each enabled profile. Values are pending for the reported configurations.

| Budget | Fields | Owner |
| ---- | ---- | ---- |
| Firmware artifact and FMP | `maxArtifactBytes`, `maxFmpItems`, `maxItemBytes`, `maxSignatureBytes` | Updater maintainers |
| Certificate and ASN.1 parsing | `maxCertificates`, `maxAsn1Depth`, `maxAsn1Nodes` | Security and updater maintainers |
| Verifier workspace and duration | `maxScratchBytes`, `opensslTimeoutSeconds` | Platform engineering and QE |
| Signed runner descriptor | `maxRequestBytes`, `maxResultBytes`, `maxStderrBytes`, `maxCheckpointBytes`, `maxScratchBytes`, `maxMemoryBytes`, `maxProcesses`, `maxInvocationSeconds`, `maxCycles`, `maxReboots`, `maxAttempts` | Agent and updater maintainers |
| Recovery | Boot retry limit and reconnect deadline | Platform engineering and QE |

## Recovery evidence

| Required evidence | Value and evidence ID |
| ---- | ---- |
| Retained working firmware, OS, agent, and DTB/DTBO combination | Pending |
| Automatic recovery after newly applied firmware fails to boot | Pending |
| Recovery after a Linux hang or device-side management failure | Pending |
| Greenboot or GRUB fallback with new firmware active | Pending |
| Armed request observation and bounded completion after a lost response | Pending |

Record the exact launch profile, traces, and observed recovery times with each test result. Platform engineering and QE own recovery validation. The feature owner reviews enablement evidence.

## Agent status and admission

Firmware readiness is introduced in 1.5. Released 1.4 agents omit firmware status, which the 1.5 service accepts. When mixing 1.5 development builds, use a service build that accepts optional support.

The agent reports readiness for the current boot independently of desired firmware and cached updater code. It sends one complete firmware report, with empty components and no attempt until the lifecycle reporter is available. An absent support field in a fresh report means unknown and clears stored eligibility. Omitting the whole firmware envelope leaves the previous report in place.

Firmware readiness rides the versioned full status write. The agent reserves a range of `status.agentStatusVersion` values before publishing, and the server compares the incoming version with the stored one before it applies the firmware merge. A lower version is rejected with `409 StaleStatusVersion` and writes nothing. A status write without the version keeps the previous behavior for 1.4 agents and does not lower the stored value. The service still validates full reports and protects outstanding attempts, and explicit attempt-only patches update the stored attempt independently.

`status.firmware.reportSequence` is removed. A full report that names the field is rejected by the request schema because the firmware status schema does not allow unknown properties, and a status patch that writes the path is rejected the same way. An identical firmware report may be retried with a new status version.

If firmware collection fails, the agent omits firmware so other telemetry can advance. The agent also omits firmware and retries once when the server reports `FirmwareAttemptMissing`. When the server still holds an attempt the agent cannot report, the agent carries the stored attempt and component observations into the next regular status sync. The fresh report keeps its current support observation; if support is absent, eligibility is cleared. The agent acknowledges a firmware report only when the status write response contains the stored firmware. If a server accepts the write but omits firmware, the agent retries the status write without firmware and leaves the report unacknowledged. When the server rejects a versioned status write with a bad request, the agent checks the status read endpoint before retrying without firmware. A server that returns 404 or 405 on the status read still receives the versioned general-status write, without firmware or a typed enrollment hook outcome. Only the typed enrollment outcome uses the 1.4 condition PATCH adapter.

Use `status.firmware.support.supported` to select explicit eligibility and `status.firmware.attempt.phase` to select an explicit attempt phase. The admission hold prevents firmware-bearing reconciliation from progressing while qualification or the firmware lifecycle is unavailable. A held target stays pending without entering rollback.

The service rejects a firmware envelope that erases or replaces an outstanding attempt, whether the envelope arrives through PUT or PATCH. After the attempt reaches a terminal phase, a status patch may remove the firmware envelope.

## Repository credentials for acquisition

The rendered Device carries the firmware target and authorized HTTP Repository
entries in `spec.configResources`. The service stores them in the encrypted
rendered resources and sends them only to the authenticated device. The agent
passes only the selected Repositories to each download invocation. A Repository
withdrawal removes the bindings on the next render and blocks retries using that
render.
