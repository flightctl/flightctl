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

The agent reports readiness for the current boot independently of desired firmware and cached updater code. An absent support field in a fresh firmware report means unknown. A present support object carries a Boolean eligibility decision. A legacy update or patch that omits the entire firmware status keeps the previous record. A readiness-only report sets `readinessOnly` and preserves stored attempt and component observations. The agent reserves each new `reportSequence` in its persistent data directory before reporting. The service accepts only higher sequence numbers once it has stored a sequenced report. This preserves ordering across reboots and wall-clock corrections. Full firmware reports require a sequence. The service accepts the first sequenced report over an older unsequenced record and uses only sequences for freshness.

If the local counter is missing, the agent reserves a range through a conditional status patch, including when the server has no stored sequence. The patch clears readiness to unknown and keeps the stored attempt and components. Reports from the previous range cannot overwrite the reset, even if they arrive for the first time after recovery. The agent persists a pending reservation before sending the patch and retries recovery if it cannot confirm the reservation.

When sequence storage is unavailable, the agent omits firmware from outgoing status updates and keeps collecting the other fields. A patch limited to the stored firmware attempt can still update its phase without changing the report sequence. The service continues to validate the attempt and check the freshness of full firmware reports.

Use `status.firmware.support.supported` to select explicit eligibility and `status.firmware.attempt.phase` to select an explicit attempt phase. The admission hold prevents firmware-bearing reconciliation from progressing while qualification or the firmware lifecycle is unavailable. A held target stays pending without entering rollback.
