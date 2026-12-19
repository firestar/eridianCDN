// Package remote implements Meridian-initiated enrollment (card 22): the
// controller connects out to an explicitly configured target
// (controller.remote_enroll.targets) and has it enroll through the normal
// invitation callback (internal/enroll), so the node arrives pending with
// delivery held and still needs operator approval with its fingerprint.
//
// Transports:
//   - agent: a preinstalled, not yet enrolled node with accept_enrollment
//     configured. Mutual TLS; the controller pins the node key
//     (host_key = `meridian identity` fingerprint), the node pins the
//     cluster CA (accept_enrollment.controller_ca). See Acceptor.
//   - ssh: installs a signed .deb/.rpm. The host key must match the pinned
//     OpenSSH SHA256 fingerprint before authentication.
//   - winrm: installs the signed MSI over WinRM HTTPS with Basic auth; the
//     listener certificate's SHA-256 is pinned.
//
// Packages are verified against controller.remote_enroll.trusted_keys
// (Ed25519, <package>.sig, see SignPackage) before connecting, and the hash
// the host computes after upload must match before installing. Credentials
// are file references read per attempt (owner-only permissions required);
// the invitation token is created per attempt, travels only on stdin into a
// private temp directory and is deleted after use. Nothing secret is
// stored in the resource, job payload or events.
//
// Each enrollment is a versioned resource "remote_enrollment" (renr_...)
// driven by durable jobs of type JobType with bounded attempts; one
// enrollment per target runs at a time. Cancel stops the running attempt,
// removes uploaded files, revokes the unused invitation or the pending
// node; Retry starts a new run.
package remote
