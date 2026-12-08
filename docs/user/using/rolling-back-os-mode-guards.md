# Rolling back OS-mode guards

This runbook describes how to remove or rewrite the OS-mode guards that the
fleet template migration adds to `spec.template.spec.os.image`. Follow it when
you must return a service to the behavior it had before the guards were
applied, for example because you are downgrading the service.

The migration wraps each eligible fleet template OS image in a conditional so
that package-mode devices render an empty OS image instead of rejecting the
whole specification. See
[Mixed image-mode and package-mode fleets](managing-fleets.md#mixed-image-mode-and-package-mode-fleets)
for what the guard changes at render time.

## Choosing a rollback form

Two rollback forms are available. Choose the one that matches why you are
rolling back.

| Form | Flag | Result |
| --- | --- | --- |
| Inline condition | `--undo` | Each call to the OS-mode helper function becomes an equivalent inline condition. The template stays conditional. |
| Unguarded image | `--to-literal` | A recognized OS-mode guard is removed. Every device receives the image again. |

Use `--undo` when the template must keep selecting devices by OS mode, but the
renderer that evaluates it does not provide the helper function. The inline
condition reads the device OS-mode label directly and selects exactly the same
devices as the helper.

Use `--to-literal` when you are returning to a service version that does not
accept a conditional OS image at all. This form restores the earlier behavior
in full, including the behavior that made package-mode devices reject the
desired specification.

## What this rollback does not do

Read these limits before you plan a downgrade.

* The rollback changes fleet templates only. It does not change any OS image
  already installed on a device, and it does not roll back a device.
* The rollback does not rewrite template versions that were already rendered.
  A device that is mid-rollout against a guarded template version continues
  against that version until a new one is rendered.
* The rollback removes guards; it does not coordinate renderers. It does not
  need to. The service refuses to add a guard while any running service is
  too old to evaluate it, and lifts that refusal on its own once none is left
  (see [Renderer compatibility](#renderer-compatibility)). Before a downgrade,
  set `rendererCapability.plannedDowngrade`, described below, so that no new
  guard is added while you are on the way down.
* `--to-literal` unwraps only a guard that this tool recognizes exactly. A
  template whose condition was edited by hand, combined with another condition,
  or given an alternate branch is reported and left unchanged.

## Renderer compatibility

A guard calls a template function that older services do not have. A service
that lacks it cannot parse a guarded template at all, so it cannot render the
devices of a guarded fleet.

You do not have to arrange this yourself. Each service publishes, while it
runs, the set of template functions it can evaluate. Before the service
accepts a template that introduces a call to a gated function, it compares
those reports against the services the deployment actually has: on Kubernetes
the labelled pods of the release namespace and of the internal namespace, if
one is configured; on a single host the one container per role.
A service that is running but publishes nothing is counted as unable to
evaluate the function, which is how a service older than this mechanism
appears, so the deployment is never assumed to be ready. While any such
service is present, a submission that introduces a call is refused with HTTP
400 and a message naming the fields and what is missing, and the guarding
pass does not add guards.

Nothing has to be turned on afterwards. When the last service that could not
evaluate the function stops running, the next check finds every remaining
service reporting support, and guarded templates become acceptable within
seconds.

What stays available while this is refused:

* Fleets that already carry a guard can still be edited, as long as the
  guarded fields themselves are unchanged.
* A guard can always be removed or rewritten into a form that needs no gated
  function, which is exactly what the rollback in this document does.
* Every template that does not call a gated function is unaffected.

### Withholding the capability before a downgrade

Set `rendererCapability.plannedDowngrade` to `true` to refuse new guards even
while every running service supports them. Use it before downgrading to a
service version that cannot evaluate a guard, so no new guard is added during
the window in which you are rolling back and then downgrading.

This setting only ever withholds. There is no value of it that permits a
capability, so it is never something you set in order to upgrade.

## Before you start

1. Schedule a maintenance window. The rollback writes fleet templates, and each
   write produces a new template version and a rollout.
2. Quiesce every writer of fleet templates. At minimum:
   * Turn off the guarding pass, so it cannot reapply guards while you remove
     them. Set `periodic.tasks.packageModeTemplateMigration.enabled` to `false`
     in the service configuration and restart the periodic service. A disabled
     pass discovers nothing, rewrites nothing, and records no progress; the
     progress it had already recorded is kept, so re-enabling it later resumes
     where it stopped.
   * Stop or pause repository synchronization, so a repository does not restore
     a guarded template from Git.
   * Pause any external automation that applies fleets through the API.
3. Let in-flight writes drain. Confirm that no fleet is still being updated
   before you continue.
4. Record which fleets are owned by a repository. The rollback does not edit
   them, because the repository is their source of truth. You must change those
   templates in Git.

## Running the rollback

Run the command on a host where the service configuration is readable. The
command acts on the service datastores directly, and it acts on one
organization at a time.

Preview first:

```console
flightctl migrate os-guards --to-literal \
  --org-id <ORGANIZATION-ID> \
  --operation-id rollback-2026-03 \
  --dry-run
```

The preview reports what would change and writes nothing. Review the fleets it
lists as unchanged, and the fleets it leaves to their repository.

Then run the rollback:

```console
flightctl migrate os-guards --to-literal \
  --org-id <ORGANIZATION-ID> \
  --operation-id rollback-2026-03
```

The `--operation-id` value names the rollback. Running the command again with
the same value resumes where it stopped. Running it with a new value starts a
fresh rollback, which is what you want after you resolve blockers and need the
whole organization scanned again.

The rollback is bounded in the same way as the periodic migration. It writes at
most `--batch-size` fleets per poll and spends at most `--time-budget` on each,
so the rollouts it produces are spread out rather than issued at once.

### Resolving blockers

The command exits non-zero when any fleet still needs attention, and it names
each one:

* A fleet reported as unchanged has an OS image shape the rollback does not
  recognize. Inspect the template and edit it by hand.
* A fleet reported as left to its repository must be changed in Git. After the
  repository is updated and synchronized, the fleet no longer appears.

After you resolve the blockers, run the command again with a new
`--operation-id` so that every fleet is scanned.

## Verifying the result

Verification is a fresh read-only scan of every fleet. It reads the fleets
themselves rather than the record of the rollback, so it reports the state of
the organization rather than the state of a run:

```console
flightctl migrate os-guards --to-literal \
  --org-id <ORGANIZATION-ID> \
  --verify
```

The command prints how many fleets are in each form and exits zero only when
every fleet satisfies the requested form and the whole listing was read. An
interrupted scan, a fleet that still carries a guard, and a fleet left to its
repository each cause a non-zero exit. A scan that finished but reported such a
fleet is not a successful verification.

## Before you downgrade

Complete all of the following before you downgrade the service:

1. Verification exits zero for every organization.
2. Every fleet has an active template version that the version you are
   downgrading to can render. Check fleets whose rollout started before the
   rollback.
3. Rollouts triggered by the rollback have settled, or you have accepted that
   they continue after the downgrade.

## After the rollback

Leave the guarding pass turned off. A successful rollback to the unguarded form
clears the forward state for that organization, so the pass will apply guards
again the next time it runs. Re-enable it only when you intend to roll forward,
and verify the active template version of every fleet first.

The periodic service can also perform the rollback itself, through
`periodic.tasks.packageModeTemplateMigration.reverse`. If you use it, stop it
with `periodic.tasks.packageModeTemplateMigration.enabled: false`, not by
setting `reverse.enabled: false`. Clearing only `reverse.enabled` leaves the
task running as a forward migration, and because a completed rollback has
already cleared the forward state, the next poll reapplies a guard to every
eligible fleet.

## Scanning an organization again

The guarding pass is one-shot. Once it has finished an organization it does not
look again, so a fleet that acquires its first package-mode device afterwards
is never guarded.

To make the next run scan an organization from the start:

```console
flightctl migrate reset-os-guard-scan --org-id <ORGANIZATION-ID>
```

The reset is idempotent, and it affects only the live forward state of the
organization you name. A preview, a rollback, and every other organization are
untouched. Fleets that are already guarded are left alone by the new scan, so
it produces no needless rollout.

Turn the pass off before you reset, as described above, and turn it back on
afterwards. A run that is already in progress writes its own progress over the
reset, which leaves the scan where it was.
