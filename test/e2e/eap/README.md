# Enrollment Approval Policy e2e tests

General API and simulator coverage for enrollment approval policies. The suite
uses the shared no-VM harness and does not require TPM, hooks, or a special
cluster configuration.

## Environment variables

| Variable | Description |
|----------|-------------|
| `E2E_EAP_SCALE_COUNT` | Number of simulated devices for the scale scenario. Defaults to `10`. Must be a positive integer; invalid values fail the test. |