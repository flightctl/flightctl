# Upgrade Compatibility Matrix

This document describes the supported upgrade paths for Flight Control.

## Overview

Flight Control follows semantic versioning. When upgrading Flight Control, you must follow supported upgrade paths to ensure data integrity and service continuity.

> [!IMPORTANT]
> There are no current upgrade paths. This document will be updated with supported upgrade paths as they become available.

## Supported Upgrade Paths

| From Version | To Version | Notes |
|--------------|------------|-------|
| v1.0.0 | — | No current upgrade paths |

## Before You Upgrade

Before attempting an upgrade:

1. **Back up your database** - Follow the [backup procedure](../installing/backup-restore.md) before any upgrade
2. **Review release notes** - Check the release notes for any breaking changes or migration steps
3. **Test in a non-production environment** - Validate the upgrade in a staging environment first

## Upgrade Procedure

Detailed upgrade procedures will be documented here once upgrade paths are available.

## Upgrade Notes

### Release 1.5

#### Update schedule Go model fields

The generated `v1beta1.UpdateSchedule` Go model keeps the optional recurring
fields as value types for source compatibility. A missing `at` or
`startGraceDuration` is represented by an empty value; Go clients must not
assume that an empty value is a valid recurring schedule. Use both recurring
fields together, or configure one or more `oneTimeWindows` entries.

### Upgrading from 1.0 to 1.1

#### UI TLS secret rename (multicluster engine plugin only)

When the UI is deployed as a plugin to multicluster engine, the TLS secret was
renamed from `flightctl-ui-serving-cert` to `flightctl-ui-server-tls` to align
with the certificate generation mechanism used by other Flight Control services.

After upgrading, the old `flightctl-ui-serving-cert` secret is orphaned. Once
the UI pod is running successfully, you can safely delete it:

```bash
kubectl delete secret flightctl-ui-serving-cert -n <namespace>
```

## API Version Compatibility

Flight Control maintains API version compatibility according to these principles.

### Stability Levels

| Level | Description | Support Guarantee |
|-------|-------------|-------------------|
| **v1alphaX** | Alpha versions | TBD |
| **v1betaX** | Beta versions | Supported throughout the 1.x.x major version |
| **v1** | Stable version | TBD |

### Client Recommendations

1. **Always specify a version**: Use the `Flightctl-API-Version` header to ensure consistent behavior across server upgrades

2. **Monitor deprecation headers**: Check responses for the `Deprecation` header and plan migrations accordingly

3. **Handle version negotiation failures**: If you receive HTTP 406 Not Acceptable, check the `Flightctl-API-Versions-Supported` header for available versions

### Server Upgrade Impact

When upgrading the Flight Control server:

- Existing API versions continue to work unless explicitly removed
- New versions may be added without affecting existing clients
- For versioned resources, the server returns the `Flightctl-API-Version` header indicating which version was used

### Fleet Template Functions During an Upgrade

Some fleet template functions are newer than some of the services that read a
fleet template. A service without a given function cannot parse a template
that calls it, so it cannot render the devices of that fleet. Flight Control
handles this itself; no step below is something you perform.

While a service that cannot evaluate such a function is still running, the
server refuses a fleet template that introduces a call to it, with HTTP 400
and a message naming the fields and what is missing. The refusal lifts on its
own, within seconds, once no such service is left running.

How the running services are established:

| Deployment | Source |
|------------|--------|
| Kubernetes | The pods carrying the `flightctl.service` label, which the chart already puts on every one of these workloads. Both the release namespace and the internal namespace are read, so a service stays visible whether or not `global.internalNamespace` moves it. The chart grants read access to pods in those namespaces, and nothing else. |
| Single host (RPM and Podman quadlets) | The one container per role that the units create, whose container names the container runtime keeps unique. |

A service that is running but publishes nothing about itself is counted as
unable to evaluate the function. That is how a service older than this
mechanism appears, so an incomplete picture never reads as a ready one. By
the same rule, the server does not accept such a template if it cannot
establish which services are running at all.

Unaffected by the refusal: fleets that already use the function stay editable
as long as those fields are unchanged, the function can always be removed
from a fleet, and templates that do not call a gated function behave as
usual.

Before downgrading to a version that lacks a function your fleets could start
using, set `rendererCapability.plannedDowngrade` to `true`. It withholds the
capability even while every running service supports it. It only withholds —
there is no setting that grants a capability, so none is needed to upgrade.
