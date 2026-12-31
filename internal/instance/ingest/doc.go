// Package ingest applies device projections reported by child instances to
// the parent's federated all_devices inventory. It is the parent-side
// counterpart of the child reporter: it validates the authenticated reporting
// child, its approval and organization grants, the original source of each
// projection, and the flattened allowlist, then performs idempotent upserts.
//
// The package never writes the local devices table. Local devices and child
// devices share only the physically separate all_devices inventory, and local
// rows are owned by the local projection worker.
package ingest
