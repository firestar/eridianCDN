package v1

import (
	"crypto/rand"
	"encoding/base32"
	"strings"
)

// ID prefixes. An ID is "<prefix>_<26 chars>" where the suffix is 128 random
// bits in lowercase Crockford base32. IDs are opaque: never parse meaning from
// the suffix, never reuse an ID after deletion.
const (
	PrefixNode     = "node"
	PrefixSite     = "site"
	PrefixGroup    = "grp"
	PrefixShare    = "share"
	PrefixService  = "svc"
	PrefixZone     = "zone"
	PrefixEvent    = "evt"
	PrefixJob      = "job"
	PrefixCustomer = "cust"
	PrefixUser     = "usr"
	PrefixInvite   = "inv"
	PrefixSession  = "ses"
	// PrefixRemoteEnroll identifies Eridian-initiated enrollments (card 22).
	PrefixRemoteEnroll = "renr"
	// PrefixTeamInvite identifies team member invitations (card 20); node
	// enrollment invitations use PrefixInvite.
	PrefixTeamInvite = "tinv"
)

var idPrefixes = map[string]bool{
	PrefixNode: true, PrefixSite: true, PrefixGroup: true, PrefixShare: true,
	PrefixService: true, PrefixZone: true, PrefixEvent: true, PrefixJob: true,
	PrefixCustomer: true, PrefixUser: true, PrefixInvite: true, PrefixSession: true,
	PrefixRemoteEnroll: true, PrefixTeamInvite: true, PrefixCertificate: true,
	PrefixCloudAccount: true, PrefixCloudProvision: true, PrefixDraft: true, PrefixRollout: true,
	PrefixLinkPolicy: true, PrefixAPICredential: true, PrefixMCPGrant: true, PrefixMCPClient: true,
	PrefixStoredCredential: true,
	PrefixAutomationRule:   true, PrefixAlert: true, PrefixApproval: true, PrefixNotification: true,
}

const idAlphabet = "0123456789abcdefghjkmnpqrstvwxyz" // Crockford, lowercase

var idEncoding = base32.NewEncoding(idAlphabet).WithPadding(base32.NoPadding)

const idSuffixLen = 26 // 16 bytes -> 26 base32 chars

// NewID returns a fresh random ID with the given registered prefix. It panics
// on an unregistered prefix (a programming error) or if the system random
// source fails.
func NewID(prefix string) string {
	if !idPrefixes[prefix] {
		panic("v1.NewID: unregistered prefix " + prefix)
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("v1.NewID: " + err.Error())
	}
	return prefix + "_" + idEncoding.EncodeToString(b[:])
}

// ValidateID checks that id is well formed and carries the wanted prefix.
func ValidateID(id, prefix string) error {
	p, suffix, ok := strings.Cut(id, "_")
	if !ok || p != prefix {
		return Errorf(CodeInvalidArgument, "id %q must start with %q", id, prefix+"_")
	}
	if len(suffix) != idSuffixLen {
		return Errorf(CodeInvalidArgument, "id %q has malformed suffix", id)
	}
	for i := 0; i < len(suffix); i++ {
		if strings.IndexByte(idAlphabet, suffix[i]) < 0 {
			return Errorf(CodeInvalidArgument, "id %q has malformed suffix", id)
		}
	}
	// 26 chars carry 130 bits; the last two are padding and must be zero so
	// each 128-bit value has exactly one spelling.
	if strings.IndexByte(idAlphabet, suffix[idSuffixLen-1])&3 != 0 {
		return Errorf(CodeInvalidArgument, "id %q has malformed suffix", id)
	}
	return nil
}
