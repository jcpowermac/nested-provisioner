// Package ensure holds the idempotent Ensure* functions: each one converges one
// desired vSphere object by name, which is what replaces a state file.
//
// Objects vcsim cannot simulate (VMFS datastores, vAPI tags) are written against
// a narrow interface implemented by a thin real adapter, so the naming,
// validation and idempotency logic is unit-tested with a fake rather than
// assumed. Whether the real call works is the leased run's job (design §9).
package ensure
