// Package firmware holds the firmware admission, status, transport and write
// helpers shared by the device, fleet, updatercatalog and task services.
//
// It is deliberately not a resource service: it owns no store, exposes no
// Service interface and has no generated mock or tracing wrapper. It operates
// on primitives supplied by its callers, including repository.Service for
// tenant-scoped Repository lookups. Keep it here while it consumes
// repository.Service rather than replicating it inside device or fleet.
package firmware
