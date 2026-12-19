// Package certs manages TLS certificates on the controller (card 27):
// managed certificates issued and renewed over ACME with HTTP-01
// challenges answered by the edges, imported PEM certificates, versioned
// activation with rollback, and the TLS material delivered to edges in
// their cluster snapshots. Private keys are encrypted at rest with a key
// derived from the cluster CA and never leave the controller except in a
// target edge's snapshot over the mutual-TLS control stream.
package certs
