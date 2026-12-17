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

## Acquisition-only manual qualification

The acquisition profile targets an enrolled NVIDIA AGX Orin device on an exact
RHEL 10.2 bootc image. Before enabling acquisition, manually validate network
and storage confinement on that exact profile. Record the image digest, kernel
release, systemd binary digest, board compatible value, carrier, SKU, and
firmware build for each run. Use SELinux enforcing and a dedicated XFS mount
with `prjquota`, `nodev`, `nosuid`, and `noexec`. The agent owns the workspace
root. The system manager and agent must share the host namespace baseline.
Enable routing for the address families used by the approved Repositories.

After qualification, an administrator can provision the root-owned
`/run/flightctl/firmware-acquisition.json` record before starting the installed
agent. Use `flightctl.io/firmware-acquisition/v1` for `apiVersion`. Record the
approved `profile` and `revision`, and populate these fields from the qualified
boot and test evidence.

| Fields | Values |
| --- | --- |
| `bootID`, `boardCompatible`, `carrier`, `sku`, `firmwareBuild`, `kernelRelease` | Current boot and exact platform observations |
| `imageDigest`, `agentDigest`, `launcherDigest`, `systemdDigest` | Exact booted image and SHA-256 digests of the installed agent, phase launcher, and PID 1 executable |
| `workspaceRoot`, `networkQualified`, `quotaQualified` | Qualified XFS workspace location and results of the live enforcement checks |
| `updater` | Approved updater `name`, `version`, and `descriptorDigest` |
| `evidence` | Current-boot NVIDIA platform evidence for the approved updater's selection profile |

Authorize the exact enrolled device, profile revision, and updater release
in the service's `firmwareAcquisition` allowlist. A qualified agent reports
`support.apiVersion: 1` and `acquisitionReady: true`, with `supported: false`.
The service checks the accepted readiness report when rendering. The agent
checks its current boot and report before dispatching acquisition. Older agents
remain held. A missing or stale local qualification record also holds acquisition.

Use authenticated HTTPS fixtures containing a payload and a detached sidecar
to exercise the installed agent. Interrupt a sidecar transfer and verify that
the next dispatch reuses the accepted selection and rehashes the retained
payload. For a withdrawal test, revoke the sidecar Repository after the first
failure and render that change before the retry. The agent holds the retry
when the current render omits the withdrawn binding, leaving the checkpoint
and remaining dispatch budget intact.
A crash or timeout that leaves a pending dispatch holds the attempt for
recovery. The dispatch is resolved only in the process that started it, when
the phase launcher completes and the result is committed, or by an explicit
recovery path. An agent restart does not clear the hold because the new
process cannot observe the previous launcher's result. Changing
`retryGeneration`, withdrawing the binding, or waiting for the attempt budget
to expire also does not clear it. Until the recovery path is available, the
whole Device spec remains held and the attempt requires operator recovery.
Successful acquisition preserves the applied Device version and stops at the
acquisition checkpoint with the firmware lifecycle held.

Acquisition dispatch is download work. Admission is evaluated once for each
rendered version and is sticky: once the download policy has admitted a
version, acquisition retries continue from the persisted desired spec even
after the queue backs off and the window closes. A new rendered version is
evaluated again.

## Repository credentials for acquisition

The rendered Device carries the firmware target and authorized HTTP Repository
entries in `spec.configResources`. The service stores them in the encrypted
rendered resources and sends them only to the authenticated device. The agent
passes only the selected Repositories to each download invocation. A Repository
withdrawal removes the bindings on the next render and blocks retries using that
render.

A Repository URL, path, CA, or auth-mode change after the first acquisition
dispatch requires bumping `retryGeneration`. Rotating only credential values
does not change the source identity digest.
