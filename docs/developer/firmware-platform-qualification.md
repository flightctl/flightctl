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

The agent persists each `reportSequence` before publishing. PUT and PATCH reject stale sequences and conflicting reuse with HTTP 409. An identical firmware report may be retried with the same sequence. The service still validates full reports and protects outstanding attempts. Explicit attempt-only patches update the stored attempt independently.

If the local counter is missing or rejected, the agent reserves a higher range with a conditional status patch. The patch advances the server watermark and clears support without changing existing attempt and component fields. The agent then reassesses eligibility and publishes a new complete report. If firmware collection fails, the agent omits firmware so other telemetry can advance. A firmware-specific PUT conflict also triggers one retry with firmware omitted.

Use `status.firmware.support.supported` to select explicit eligibility and `status.firmware.attempt.phase` to select an explicit attempt phase. The admission hold prevents firmware-bearing reconciliation from progressing while qualification or the firmware lifecycle is unavailable. A held target stays pending without entering rollback.

Sequenced firmware envelopes cannot be deleted. If the agent cannot report an outstanding attempt, it retries telemetry without firmware. A fresh unknown eligibility observation can clear stored support using a conditional PATCH that advances the sequence and leaves lifecycle observations intact.

## Repository credentials for acquisition

The rendered Device carries the firmware target. Once the updater selects the sources, the agent requests transport from its authenticated `/devices/{name}/firmwaretransport` endpoint with the rendered version, current readiness report, and selected Repository names. The service checks the current admission and Repository grants on every request. It returns the requested bindings with `Cache-Control: no-store`. The agent repeats the check before a download retry.
