package transfer

import (
	"testing"

	apiv1 "meridian/api/v1"
)

// TestAgentTransferCap (card 42b): the node's per-transfer cap tightens
// the share's per-transfer limit, never loosens it, and clears with the
// settings.
func TestAgentTransferCap(t *testing.T) {
	r := &Replicator{Snapshots: staticSnap{}}
	r.init()
	peer := apiv1.NewID(apiv1.PrefixNode)
	unlimited := job{share: apiv1.NodeShare{ShareID: apiv1.NewID(apiv1.PrefixShare)}, limit: NewLimiter(0)}
	limited := job{share: apiv1.NodeShare{ShareID: apiv1.NewID(apiv1.PrefixShare),
		Policy: apiv1.SharePolicy{Bandwidth: apiv1.ShareBandwidth{PerTransfer: 10 << 20}}}, limit: NewLimiter(0)}
	rate := func(j job) uint64 { return r.limiters(j, peer)[1].Rate() }
	if rate(unlimited) != 0 || rate(limited) != 10<<20 {
		t.Fatal("rates before settings")
	}
	r.applyAgent(&apiv1.AgentEffective{TransferCapMiB: 4})
	if r.TransferCap() != 4<<20 || rate(unlimited) != 4<<20 || rate(limited) != 4<<20 {
		t.Fatalf("cap 4 MiB/s: %d %d", rate(unlimited), rate(limited))
	}
	r.applyAgent(&apiv1.AgentEffective{TransferCapMiB: 40})
	if rate(unlimited) != 40<<20 || rate(limited) != 10<<20 {
		t.Fatalf("cap above share limit: %d %d", rate(unlimited), rate(limited))
	}
	r.applyAgent(&apiv1.AgentEffective{TransferCapMiB: 0, ScanIntervalMinutes: 5})
	if r.TransferCap() != 0 || rate(unlimited) != 0 {
		t.Fatal("cap not cleared")
	}
	r.applyAgent(&apiv1.AgentEffective{TransferCapMiB: 99999}) // invalid: ignored
	if r.TransferCap() != 0 {
		t.Fatal("invalid cap applied")
	}
	r.applyAgent(nil)
	if r.TransferCap() != 0 {
		t.Fatal("nil")
	}
}
