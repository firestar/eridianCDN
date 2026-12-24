// Package nameserver is the authoritative DNS server inside node processes
// (contract v48, docs/dns-contract.md section 7, card D1).
//
// The controller delivers ClusterSnapshot.nameserver: the listen address,
// the server's public name and, per hosted domain, its ID, serial and the
// SHA-256 of its content. Node fetches each domain's NameserverZone over
// the control connection (control.Agent.FetchDNSZone), checks the digest,
// decodes it with full validation, stores the exact bytes as
// <data_dir>/node/dns/<domain id>.json and only then answers from it. After
// a restart the stored files of the last applied snapshot are answered at
// once, before the controller is reachable. A bad new copy never replaces
// a good one. Without a successful control exchange for a domain's SOA
// expire the domain answers SERVFAIL, as a secondary would.
//
// Answering is authoritative only: no recursion, REFUSED outside delivered
// domains, no zone transfers, minimal ANY (RFC 8482), EDNS(0) with a
// 1232-byte UDP limit, truncation with TCP retry, per-prefix response rate
// limiting, bounded goroutines and TCP connections. Malformed packets are
// dropped or answered FORMERR; a panic in the packet path is recovered and
// counted, never taken down the process.
package nameserver

import apiv1 "eridian/api/v1"

// nameserverBuilt says this build has the nameserver (contract 15): with it
// every node process reports Heartbeat.nameserver. Off, Report returns nil
// and the controller never assigns the server.
const nameserverBuilt = true

// Built reports whether the build has the nameserver.
func Built() bool { return nameserverBuilt }

// Features are the nameserver features this build reports.
func Features() []string {
	return []string{apiv1.FeatureNameserver, apiv1.FeatureDNSAlias}
}
