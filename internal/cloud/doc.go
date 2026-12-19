// Package cloud is the provider-neutral provisioning engine (card 30):
// account references to credential files, access checks, dependency
// tracking, cost review, durable idempotent provisioning and cleanup jobs,
// and the operator API. New servers boot with a single-use invitation and
// enroll like any agent, so they arrive pending with delivery held.
//
// Provider adapters implement Provider in subpackages aws (card 31), azure
// (card 32) and gcp (card 33) and are passed in Options.Providers. Package
// fake is an in-memory provider with failure injection for tests and
// fixtures; nothing here contacts a real provider.
package cloud
