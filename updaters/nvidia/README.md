# NVIDIA Orin firmware updater

This directory contains the standalone NVIDIA updater, its selection logic,
release schemas, and test inputs. Flight Control owns the generic phase runner
in `internal/agent/device/firmware` and the release policy in
`internal/firmwarepolicy`. Tests in the agent and service exercise this updater
as an approved fixture.

The NVIDIA release schema defines `updater.config`. Its `intent` object
contains the profile, component version constraints, and desired overlays.
The other config fields supply resource mappings and artifact candidates.

Build the updater from the repository root:

```sh
CGO_ENABLED=0 go build ./updaters/nvidia/cmd/flightctl-nvidia-updater
```

Run the updater's unit tests:

```sh
go test ./updaters/nvidia/...
```
