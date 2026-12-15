# Rollout device selection
The rollout device selection is implemented as periodic reconciler that is invoked by the periodic server.

The rollout device selection enables controlled, batch-based updates across device fleets. It works in conjunction with
the disruption budget to ensure safe and manageable rollouts.

Prerequisites:
- Fleet must have a defined rollout policy with device selection criteria
- Devices must be identified as out-of-date compared to the fleet's device specification

The reconciler processes fleets that meet these criteria and manages the progression of updates through defined batches.

The following chart describes a fleet reconcile flow:

```mermaid
flowchart TD
    start((Start))
    isRolloutNew{{Is Rollout New?}}
    resetRollout[Reset Rollout]
    isRolledOut{{Is Rolled Out?}}
    approved{{Is Batch Approved?}}
    approveAutomatically{{Approve Automatically?}}
    approveBatch[Approve Batch]
    notify[Initiate Batch Rollout]
    isBatchComplete{{Is Batch Complete?}}
    setSuccess[Set Success Percentage]
    hasMore{{Has More Batches?}}
    advanceBatch[Advance Batch]
    finish((Finish))

    start --> isRolloutNew
    isRolloutNew -->|Yes| resetRollout
    resetRollout --> isRolledOut
    isRolloutNew -->|No| isRolledOut
    isRolledOut -->|Yes| isBatchComplete
    isRolledOut -->|No| approved
    approved -->|Yes| notify
    approved -->|No| approveAutomatically
    approveAutomatically -->|Yes| approveBatch
    approveAutomatically -->|No| finish
    approveBatch --> notify
    notify --> isBatchComplete
    isBatchComplete -->|No| finish
    isBatchComplete -->|Yes| setSuccess
    setSuccess --> hasMore
    hasMore -->|Yes| advanceBatch
    advanceBatch --> isRolledOut
    hasMore -->|No| finish

```

## Persisting rollout progress

Fleet rollout commits each device's spec, template-version annotation, and resolved
fleet dependency references in one device mutation. The mutation checks the current
owner on every attempt. An ownership conflict leaves the new owner's references intact.
A reference-write failure rolls back the spec and template marker, so the device remains
eligible for a later rollout. Replacing references also removes entries left by a former fleet.

Device rendering checks the sampled generation and owner in the rendered-write mutation.
A mismatch returns a conflict and preserves the current rendered output and validity conditions.
Firmware-status-only events can reconcile a hold immediately; events that also change the spec
still honor render preparation delays.

Accepted renders replace the per-device OCI endpoint dependencies in the same transaction as
publication. Each row fingerprints the Repository revisions used for one normalized endpoint,
including endpoints that produce no registry configuration resource. An admitted render with
identical output can refresh the fingerprints without publishing a new version. Config reference
replacement and fleet deletion leave the surviving devices' OCI endpoint rows intact.
