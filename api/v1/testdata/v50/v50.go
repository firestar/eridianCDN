// Package v50 is the control stream decoder of release 1.5.0 (contract v50, commit f5a8ebd) plus its readers of services, record lists and zone DNS status: every declaration they, their methods and Decode need, copied from api/v1 by tools/apicopy (comments dropped). Tests read documents of newer builds with it, the way a node, controller, console or MCP client that was not upgraded does. Never edit it.
package v50

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

var notPublic = accessRanges([]string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16", "224.0.0.0/3"})

var allIPv4 = []addrRange{{netip.MustParseAddr("0.0.0.0"), netip.MustParseAddr("255.255.255.255")}}

var allIPv6 = accessRanges([]string{"2000::/3"})

func (a *AccessRules) AllowsEveryone() bool {
	if a == nil || len(a.AllowIPs) == 0 {
		return false
	}
	l := accessRanges(a.AllowIPs)
	return len(without(without(allIPv4, notPublic), l)) == 0 || len(without(allIPv6, l)) == 0
}

func (a *AccessRules) unknownAllowed() bool {
	return a.UnknownCountry == UnknownCountryAllow || a.UnknownCountry == "" && len(a.DenyCountries) > 0
}

type addrRange struct{ lo, hi netip.Addr }

func accessRanges(list []string) []addrRange {
	var all []addrRange
	for _, s := range list {
		if p, err := ParseAccessIP(s); err == nil {
			all = append(all, addrRange{p.Masked().Addr(), lastAddr(p)})
		}
	}
	slices.SortFunc(all, func(a, b addrRange) int { return a.lo.Compare(b.lo) })
	var out []addrRange
	for _, r := range all {
		if n := len(out); n > 0 && out[n-1].hi.BitLen() == r.lo.BitLen() && (r.lo.Compare(out[n-1].hi) <= 0 || out[n-1].hi.Next() == r.lo) {
			if r.hi.Compare(out[n-1].hi) > 0 {
				out[n-1].hi = r.hi
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

func lastAddr(p netip.Prefix) netip.Addr {
	b := p.Masked().Addr().AsSlice()
	for i := p.Bits(); i < len(b)*8; i++ {
		b[i/8] |= 0x80 >> (i % 8)
	}
	a, _ := netip.AddrFromSlice(b)
	return a
}

func without(a, b []addrRange) []addrRange {
	var out []addrRange
	for _, r := range a {
		rest := true
		for _, x := range b {
			if x.hi.Compare(r.lo) < 0 || x.lo.BitLen() != r.lo.BitLen() {
				continue
			}
			if x.lo.Compare(r.hi) > 0 {
				break
			}
			if x.lo.Compare(r.lo) > 0 {
				out = append(out, addrRange{r.lo, x.lo.Prev()})
			}
			if x.hi.Compare(r.hi) >= 0 {
				rest = false
				break
			}
			r.lo = x.hi.Next()
		}
		if rest {
			out = append(out, r)
		}
	}
	return out
}

const PrefixDNSProvider = "dnsp"

func init() { idPrefixes[PrefixDNSProvider] = true }

const MinDNSTTL = 30

const MaxDNSTTL = 86400

type DNSProviderKind string

const DNSCloudflare DNSProviderKind = "cloudflare"

const DNSRoute53 DNSProviderKind = "route53"

const DNSAzure DNSProviderKind = "azure_dns"

const DNSGoogle DNSProviderKind = "google_dns"

const DNSRFC2136 DNSProviderKind = "rfc2136"

const DNSEridian DNSProviderKind = "eridian"

var DNSEridianBuilt = true

func DNSProviderKinds() []DNSProviderKind {
	return []DNSProviderKind{DNSCloudflare, DNSRoute53, DNSAzure, DNSGoogle, DNSRFC2136}
}

func (k DNSProviderKind) Valid() bool { return slices.Contains(DNSProviderKinds(), k) }

func (k DNSProviderKind) Known() bool { return k.Valid() || (k == DNSEridian && DNSEridianBuilt) }

func (k DNSProviderKind) NeedsCredential() bool { return k != DNSEridian }

func (k DNSProviderKind) CredentialKind() string { return "dns." + string(k) }

const SchemaAgentSettings = "eridian.agent_settings/v1"

const MinTransferCapMiB, MaxTransferCapMiB = 1, 10000

const MinReportInterval, MaxReportInterval = 2, MaxControlWait

const MinScanInterval, MaxScanInterval = 1, 1440

type AgentSettings struct {
	Schema   string `json:"schema"`
	Revision uint64 `json:"revision"`

	TransferCapMiB *int `json:"transfer_cap_mib_per_second,omitempty"`

	ReportIntervalSeconds *int `json:"report_interval_seconds,omitempty"`

	ScanIntervalMinutes *int `json:"scan_interval_minutes,omitempty"`

	Values map[string]json.RawMessage `json:"values,omitempty"`

	Imported []string `json:"imported,omitempty"`

	DefaultsGroupID string `json:"defaults_group_id,omitempty"`

	Note      string     `json:"note,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
	UpdatedBy string     `json:"updated_by,omitempty"`
}

type AgentField string

const AgentFieldTransferCap AgentField = "transfer_cap_mib_per_second"

const AgentFieldReport AgentField = "report_interval_seconds"

const AgentFieldScan AgentField = "scan_interval_minutes"

type agentField struct {
	name     AgentField
	min, max int
	get      func(*AgentSettings) **int
	eff      func(*AgentEffective) *int
}

var agentFields = []agentField{
	{AgentFieldTransferCap, MinTransferCapMiB, MaxTransferCapMiB,
		func(s *AgentSettings) **int { return &s.TransferCapMiB }, func(e *AgentEffective) *int { return &e.TransferCapMiB }},
	{AgentFieldReport, MinReportInterval, MaxReportInterval,
		func(s *AgentSettings) **int { return &s.ReportIntervalSeconds }, func(e *AgentEffective) *int { return &e.ReportIntervalSeconds }},
	{AgentFieldScan, MinScanInterval, MaxScanInterval,
		func(s *AgentSettings) **int { return &s.ScanIntervalMinutes }, func(e *AgentEffective) *int { return &e.ScanIntervalMinutes }},
}

func (s *AgentSettings) Problems() []TransportProblem {
	var errs []TransportProblem
	for _, f := range agentFields {
		if v := *f.get(s); v != nil && (*v < f.min || *v > f.max) {
			errs = append(errs, TransportProblem{string(f.name), fmt.Sprintf("must be %d-%d (or empty to inherit)", f.min, f.max)})
		}
	}
	errs = append(errs, NodeValuesProblems(s.Values)...)
	if s.DefaultsGroupID != "" && ValidateID(s.DefaultsGroupID, PrefixGroup) != nil {
		errs = append(errs, TransportProblem{"defaults_group_id", "must be a group ID"})
	}
	if len(s.Imported) > 64 {
		errs = append(errs, TransportProblem{"imported", "at most 64 keys"})
	}
	if checkNote(s.Note) != nil {
		errs = append(errs, TransportProblem{"note", "must be at most 256 printable characters"})
	}
	return errs
}

func (s *AgentSettings) Validate() error {
	if err := CheckSchema(s.Schema, SchemaAgentSettings); err != nil {
		return err
	}
	if errs := s.Problems(); len(errs) > 0 {
		return NewError(CodeInvalidArgument, errs[0].Field+" "+errs[0].Message).WithField(errs[0].Field)
	}
	return nil
}

func (s *AgentSettings) Empty() bool {
	for _, f := range agentFields {
		if *f.get(s) != nil {
			return false
		}
	}
	return s.DefaultsGroupID == "" && len(s.Values) == 0
}

func (s *AgentSettings) SameValues(o *AgentSettings) bool {
	for _, f := range agentFields {
		a, b := *f.get(s), *f.get(o)
		if (a == nil) != (b == nil) || (a != nil && *a != *b) {
			return false
		}
	}
	if len(s.Values) != len(o.Values) {
		return false
	}
	for k, v := range s.Values {
		if w, ok := o.Values[k]; !ok || !bytes.Equal(v, w) {
			return false
		}
	}
	return s.DefaultsGroupID == o.DefaultsGroupID
}

type AgentEffective struct {
	TransferCapMiB        int `json:"transfer_cap_mib_per_second,omitempty"`
	ReportIntervalSeconds int `json:"report_interval_seconds,omitempty"`
	ScanIntervalMinutes   int `json:"scan_interval_minutes,omitempty"`
}

func (e AgentEffective) IsZero() bool { return e == AgentEffective{} }

func (e *AgentEffective) Validate() error {
	for _, f := range agentFields {
		if v := *f.eff(e); v != 0 && (v < f.min || v > f.max) {
			return Errorf(CodeInvalidArgument, "must be %d-%d", f.min, f.max).WithField(string(f.name))
		}
	}
	return nil
}

func (e AgentEffective) TransferCapBytes() uint64 { return uint64(e.TransferCapMiB) << 20 }

const MaxCacheShareTotalBytes = 1 << 40

type CacheShare struct {
	ShareID string `json:"share_id"`

	MaxObjectBytes int64 `json:"max_object_bytes"`

	MaxTotalBytes int64 `json:"max_total_bytes"`
}

func (c *CachePolicy) ShareOn() bool { return c != nil && c.Share != nil && c.Share.ShareID != "" }

func (s *CacheShare) validate(maxObject int64) error {
	if err := ValidateID(s.ShareID, PrefixShare); err != nil {
		return err.(*Error).WithField("cache.share.share_id")
	}
	switch {
	case s.MaxObjectBytes < 1 || s.MaxObjectBytes > maxObject:
		return Errorf(CodeInvalidArgument, "share.max_object_bytes must be 1-%d (the policy's max_object_bytes)", maxObject).WithField("cache.share.max_object_bytes")
	case s.MaxTotalBytes < s.MaxObjectBytes || s.MaxTotalBytes > MaxCacheShareTotalBytes:
		return Errorf(CodeInvalidArgument, "share.max_total_bytes must be share.max_object_bytes-%d", int64(MaxCacheShareTotalBytes)).WithField("cache.share.max_total_bytes")
	}
	return nil
}

type NodeCacheShare struct {
	ShareID string `json:"share_id"`

	Path string `json:"path"`

	Write bool `json:"write,omitempty"`
}

func validateNodeCacheShare(s *NodeService) error {
	cs := s.CacheShare
	if cs == nil {
		return nil
	}
	switch {
	case !s.Cache.ShareOn() || s.Cache.Share.ShareID != cs.ShareID:
		return NewError(CodeInvalidArgument, "cache_share needs cache.share with the same share_id").WithField("cache_share.share_id")
	case cs.Path == "" || len(cs.Path) > MaxLocalPathLen:
		return Errorf(CodeInvalidArgument, "cache_share.path must be 1-%d bytes", MaxLocalPathLen).WithField("cache_share.path")
	}
	return nil
}

const CacheSyncOff CacheSyncMode = "off"

const CacheSyncPush CacheSyncMode = "push"

const MaxCacheSyncPeers = 64

type CacheSyncMode string

func (m CacheSyncMode) Valid() bool { return m == CacheSyncOff || m == CacheSyncPush }

type CacheSync struct {
	Mode CacheSyncMode `json:"mode"`

	MaxObjectBytes int64 `json:"max_object_bytes"`

	MinTTLSeconds int `json:"min_ttl_seconds"`
}

func (c *CachePolicy) SyncOn() bool { return c != nil && c.Sync != nil && c.Sync.Mode == CacheSyncPush }

func (s *CacheSync) validate(maxObject int64) error {
	switch {
	case !s.Mode.Valid():
		return Errorf(CodeInvalidArgument, "sync.mode must be off or push, got %q", s.Mode).WithField("cache.sync.mode")
	case s.MaxObjectBytes < 1 || s.MaxObjectBytes > maxObject:
		return Errorf(CodeInvalidArgument, "sync.max_object_bytes must be 1-%d (the policy's max_object_bytes)", maxObject).WithField("cache.sync.max_object_bytes")
	case s.MinTTLSeconds < 1 || s.MinTTLSeconds > MaxCacheTTL:
		return Errorf(CodeInvalidArgument, "sync.min_ttl_seconds must be 1-%d", MaxCacheTTL).WithField("cache.sync.min_ttl_seconds")
	}
	return nil
}

type CacheSyncPeer struct {
	NodeID string `json:"node_id"`
	Name   string `json:"name"`
	SiteID string `json:"site_id,omitempty"`

	Address string `json:"address,omitempty"`
}

func validateCacheSyncPeers(s *NodeService) error {
	if len(s.CacheSyncPeers) == 0 {
		return nil
	}
	if !s.Cache.SyncOn() {
		return NewError(CodeInvalidArgument, "cache sync peers need cache.sync.mode push").WithField("cache_sync_peers")
	}
	if len(s.CacheSyncPeers) > MaxCacheSyncPeers {
		return Errorf(CodeInvalidArgument, "at most %d cache sync peers", MaxCacheSyncPeers).WithField("cache_sync_peers")
	}
	seen := map[string]bool{}
	for i, p := range s.CacheSyncPeers {
		f := fmt.Sprintf("cache_sync_peers[%d]", i)
		if err := ValidateID(p.NodeID, PrefixNode); err != nil {
			return err.(*Error).WithField(f + ".node_id")
		}
		if seen[p.NodeID] {
			return Errorf(CodeInvalidArgument, "duplicate peer %s", p.NodeID).WithField(f + ".node_id")
		}
		seen[p.NodeID] = true
		if p.SiteID != "" {
			if err := ValidateID(p.SiteID, PrefixSite); err != nil {
				return err.(*Error).WithField(f + ".site_id")
			}
		}
	}
	return nil
}

const MaxReportedCatchupFiles = 16

const MaxReportedCatchupTransfers = 16

const MaxReportedCatchupSources = 32

type ShareCatchup struct {
	Files  int64 `json:"files"`
	Bytes  int64 `json:"bytes"`
	Chunks int64 `json:"chunks"`

	StagedFiles  int64 `json:"staged_files,omitempty"`
	StagedBytes  int64 `json:"staged_bytes,omitempty"`
	StagedChunks int64 `json:"staged_chunks,omitempty"`

	Partial bool  `json:"partial,omitempty"`
	Scanned int64 `json:"scanned,omitempty"`

	ReceivedChunks int64 `json:"received_chunks"`
	ResumedChunks  int64 `json:"resumed_chunks,omitempty"`

	SkippedVersions int64 `json:"skipped_versions,omitempty"`

	Sources []CatchupSource `json:"sources,omitempty"`

	Active []CatchupTransfer `json:"active,omitempty"`

	Top []CatchupFile `json:"top,omitempty"`
}

type CatchupSource struct {
	NodeID string `json:"node_id"`

	Seq      uint64     `json:"seq"`
	SyncedAt *time.Time `json:"synced_at,omitempty"`
}

type CatchupTransfer struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Chunks int    `json:"chunks"`

	ChunksDone    int       `json:"chunks_done"`
	ResumedChunks int       `json:"resumed_chunks,omitempty"`
	BytesDone     int64     `json:"bytes_done"`
	From          string    `json:"from,omitempty"`
	StartedAt     time.Time `json:"started_at"`
}

type CatchupFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`

	Bytes        int64 `json:"bytes"`
	Chunks       int64 `json:"chunks"`
	StagedChunks int64 `json:"staged_chunks,omitempty"`
}

func (c *ShareCatchup) Validate(field string) error {
	if c.Files < 0 || c.Bytes < 0 || c.Chunks < 0 || c.StagedFiles < 0 || c.StagedBytes < 0 || c.StagedChunks < 0 ||
		c.Scanned < 0 || c.ReceivedChunks < 0 || c.ResumedChunks < 0 || c.SkippedVersions < 0 {
		return NewError(CodeInvalidArgument, "catch-up figures must be >= 0").WithField(field)
	}
	if len(c.Sources) > MaxReportedCatchupSources {
		return Errorf(CodeInvalidArgument, "at most %d sources", MaxReportedCatchupSources).WithField(field + ".sources")
	}
	for i, s := range c.Sources {
		if err := ValidateID(s.NodeID, PrefixNode); err != nil {
			return err.(*Error).WithField(fmt.Sprintf("%s.sources[%d].node_id", field, i))
		}
	}
	if len(c.Active) > MaxReportedCatchupTransfers {
		return Errorf(CodeInvalidArgument, "at most %d active transfers", MaxReportedCatchupTransfers).WithField(field + ".active")
	}
	for i, t := range c.Active {
		f := fmt.Sprintf("%s.active[%d]", field, i)
		if err := ValidatePath(t.Path); err != nil {
			return err.(*Error).WithField(f + ".path")
		}
		if t.Size < 0 || t.Chunks < 0 || t.ChunksDone < 0 || t.ChunksDone > t.Chunks || t.ResumedChunks < 0 ||
			t.ResumedChunks > t.ChunksDone || t.BytesDone < 0 || t.BytesDone > t.Size {
			return NewError(CodeInvalidArgument, "inconsistent transfer progress").WithField(f)
		}
		if t.From != "" {
			if err := ValidateID(t.From, PrefixNode); err != nil {
				return err.(*Error).WithField(f + ".from")
			}
		}
	}
	if len(c.Top) > MaxReportedCatchupFiles {
		return Errorf(CodeInvalidArgument, "at most %d files", MaxReportedCatchupFiles).WithField(field + ".top")
	}
	for i, t := range c.Top {
		f := fmt.Sprintf("%s.top[%d]", field, i)
		if err := ValidatePath(t.Path); err != nil {
			return err.(*Error).WithField(f + ".path")
		}
		if t.Size < 0 || t.Bytes < 0 || t.Bytes > t.Size || t.Chunks < 0 || t.StagedChunks < 0 {
			return NewError(CodeInvalidArgument, "inconsistent file figures").WithField(f)
		}
	}
	return nil
}

const PrefixCertificate = "crt"

const MaxCertificatePEM = 64 << 10

const MaxNodeChallenges = 1000

type ServiceTLS struct {
	CertificateID string `json:"certificate_id,omitempty"`

	RedirectHTTP bool `json:"redirect_http,omitempty"`

	HTTP2 bool `json:"http2,omitempty"`

	HTTP3 bool `json:"http3,omitempty"`
}

func (t *ServiceTLS) validate(listeners []ListenerKind) error {
	if t == nil {
		return nil
	}
	has := func(k ListenerKind) bool {
		for _, l := range listeners {
			if l == k {
				return true
			}
		}
		return false
	}
	if !has(ListenerHTTPS) {
		return NewError(CodeInvalidArgument, "tls options need the https listener").WithField("tls")
	}
	if t.RedirectHTTP && !has(ListenerHTTP) {
		return NewError(CodeInvalidArgument, "redirect_http needs both the http and https listeners").WithField("tls.redirect_http")
	}
	if t.CertificateID != "" {
		if err := ValidateID(t.CertificateID, PrefixCertificate); err != nil {
			return err.(*Error).WithField("tls.certificate_id")
		}
	}
	return nil
}

type NodeCertificate struct {
	CertificateID  string `json:"certificate_id"`
	Version        int    `json:"version"`
	Fingerprint    string `json:"fingerprint"`
	CertificatePEM string `json:"certificate_pem"`
	PrivateKeyPEM  string `json:"private_key_pem"`
}

type NodeChallenge struct {
	Domain           string `json:"domain"`
	Token            string `json:"token"`
	KeyAuthorization string `json:"key_authorization"`
}

var acmeTokenRe = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

var certFingerprintRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

func ValidACMEToken(t string) bool { return acmeTokenRe.MatchString(t) }

func validateNodeTLS(certs []NodeCertificate, chals []NodeChallenge) error {
	seen := map[string]bool{}
	for i, c := range certs {
		f := fmt.Sprintf("certificates[%d]", i)
		if err := ValidateID(c.CertificateID, PrefixCertificate); err != nil {
			return err.(*Error).WithField(f + ".certificate_id")
		}
		if seen[c.CertificateID] {
			return NewError(CodeInvalidArgument, "duplicate certificate").WithField(f + ".certificate_id")
		}
		seen[c.CertificateID] = true
		if c.Version < 1 || !certFingerprintRe.MatchString(c.Fingerprint) {
			return NewError(CodeInvalidArgument, "version and fingerprint required").WithField(f + ".fingerprint")
		}
		if c.CertificatePEM == "" || c.PrivateKeyPEM == "" || len(c.CertificatePEM) > MaxCertificatePEM || len(c.PrivateKeyPEM) > MaxCertificatePEM {
			return NewError(CodeInvalidArgument, "certificate and key PEM required").WithField(f + ".certificate_pem")
		}
	}
	if len(chals) > MaxNodeChallenges {
		return Errorf(CodeInvalidArgument, "at most %d challenges", MaxNodeChallenges).WithField("challenges")
	}
	for i, c := range chals {
		f := fmt.Sprintf("challenges[%d]", i)
		if err := ValidateDomain(c.Domain); err != nil {
			return err.(*Error).WithField(f + ".domain")
		}
		if !ValidACMEToken(c.Token) || !strings.HasPrefix(c.KeyAuthorization, c.Token+".") || len(c.KeyAuthorization) > 512 {
			return NewError(CodeInvalidArgument, "malformed challenge").WithField(f + ".token")
		}
	}
	return nil
}

const PrefixCloudAccount = "cacct"

const PrefixCloudProvision = "cprv"

const SchemaSettingsDocument = "eridian.settings_document/v1"

const SettingsScopeCluster = "cluster"

const SettingsScopeNode = "node"

type SettingType string

const SettingInt SettingType = "int"

const SettingBool SettingType = "bool"

const SettingString SettingType = "string"

const SettingEnum SettingType = "enum"

const SettingURL SettingType = "url"

const SettingCIDRList SettingType = "cidr_list"

const SettingSecretRef SettingType = "secret_ref"

const SettingDuration SettingType = "duration"

const SettingText SettingType = "text"

const SettingStringList SettingType = "string_list"

const SettingObjectList SettingType = "object_list"

type SettingField struct {
	Name     string      `json:"name"`
	Title    string      `json:"title"`
	Help     string      `json:"help,omitempty"`
	Type     SettingType `json:"type"`
	Required bool        `json:"required,omitempty"`
	Options  []string    `json:"options,omitempty"`
	Min      *int64      `json:"min,omitempty"`
	Max      *int64      `json:"max,omitempty"`
	MaxLen   int         `json:"max_len,omitempty"`
	MaxItems int         `json:"max_items,omitempty"`

	SecretKinds []string `json:"secret_kinds,omitempty"`
}

const SettingsAppliesNodes = "nodes"

type SettingKey struct {
	Key     string      `json:"key"`
	Section string      `json:"section"`
	Scope   string      `json:"scope"`
	Title   string      `json:"title"`
	Help    string      `json:"help,omitempty"`
	Type    SettingType `json:"type"`

	Default json.RawMessage `json:"default"`
	Min     *int64          `json:"min,omitempty"`
	Max     *int64          `json:"max,omitempty"`

	Options []string `json:"options,omitempty"`

	MaxItems int `json:"max_items,omitempty"`
	MaxLen   int `json:"max_len,omitempty"`

	SecretKind string `json:"secret_kind,omitempty"`

	FileKey string `json:"file_key,omitempty"`

	AppliesTo string `json:"applies_to"`

	Fields []SettingField `json:"fields,omitempty"`

	Format string `json:"format,omitempty"`

	Reauth bool `json:"reauth,omitempty"`

	Ref string `json:"ref,omitempty"`
}

const SettingRefDNSDomain = "dns_domain"

var settingRefPrefixes = map[string]string{SettingRefDNSDomain: PrefixDNSDomain}

func i64(v int64) *int64 { return &v }

type SettingsDocument struct {
	Schema   string                     `json:"schema"`
	Scope    string                     `json:"scope"`
	Revision uint64                     `json:"revision"`
	Values   map[string]json.RawMessage `json:"values"`

	Note      string     `json:"note,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
	UpdatedBy string     `json:"updated_by,omitempty"`

	Reauth *CredentialReauth `json:"reauth,omitempty"`
}

type SettingsProblem struct {
	Field   string `json:"field,omitempty"`
	Message string `json:"message"`
}

func KeyIndex(keys []SettingKey) map[string]SettingKey {
	m := make(map[string]SettingKey, len(keys))
	for _, k := range keys {
		m[k.Key] = k
	}
	return m
}

func (k SettingKey) CheckValue(raw json.RawMessage) (json.RawMessage, error) {
	bad := func(format string, a ...any) error {
		return Errorf(CodeInvalidArgument, format, a...).WithField("values." + k.Key)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, bad("malformed JSON value")
	}
	if v == nil {
		return nil, bad("null is not a value; remove the key to use the default")
	}
	switch k.Type {
	case SettingInt:
		n, ok := v.(json.Number)
		if !ok {
			return nil, bad("must be an integer")
		}
		x, err := n.Int64()
		if err != nil {
			return nil, bad("must be an integer")
		}
		if (k.Min != nil && x < *k.Min) || (k.Max != nil && x > *k.Max) {
			return nil, bad("must be %s", bounds(k))
		}
		return json.Marshal(x)
	case SettingBool:
		b, ok := v.(bool)
		if !ok {
			return nil, bad("must be true or false")
		}
		return json.Marshal(b)
	case SettingString, SettingEnum, SettingURL, SettingSecretRef:
		s, ok := v.(string)
		if !ok {
			return nil, bad("must be a string")
		}
		s = strings.TrimSpace(s)
		switch k.Type {
		case SettingEnum:
			if !slices.Contains(k.Options, s) {
				return nil, bad("must be one of %s", strings.Join(k.Options, ", "))
			}
		case SettingURL:
			u, err := url.Parse(s)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return nil, bad("must be an absolute http(s) URL")
			}
		case SettingSecretRef:
			if err := ValidateID(s, PrefixStoredCredential); err != nil {
				return nil, bad("must be a stored credential ID (scred_...), never the secret itself")
			}
		default:
			max := k.MaxLen
			if max == 0 {
				max = 256
			}
			if !validText(s, max) {
				return nil, bad("must be at most %d printable characters", max)
			}
			if k.Ref != "" && s != "" {
				if p := settingRefPrefixes[k.Ref]; ValidateID(s, p) != nil {
					return nil, bad("must be the ID of a %s (%s_...), or empty", strings.ReplaceAll(k.Ref, "_", " "), p)
				}
			}
		}
		return json.Marshal(s)
	case SettingCIDRList:
		arr, ok := v.([]any)
		if !ok {
			return nil, bad("must be a list of CIDR networks")
		}
		if k.MaxItems > 0 && len(arr) > k.MaxItems {
			return nil, bad("at most %d networks", k.MaxItems)
		}
		out := make([]string, 0, len(arr))
		for _, x := range arr {
			s, ok := x.(string)
			if !ok {
				return nil, bad("must be a list of CIDR networks")
			}
			ps, err := ParseOriginNetworks([]string{s})
			if err != nil {
				return nil, bad("network %q: want CIDR such as 10.0.0.0/8", s)
			}
			if p := ps[0].String(); !slices.Contains(out, p) {
				out = append(out, p)
			}
		}
		return json.Marshal(out)
	case SettingDuration, SettingText, SettingStringList, SettingObjectList:
		return k.checkST2(v)
	}
	return nil, bad("unsupported type %s", k.Type)
}

func bounds(k SettingKey) string {
	switch {
	case k.Min != nil && k.Max != nil:
		return fmt.Sprintf("%d-%d", *k.Min, *k.Max)
	case k.Min != nil:
		return fmt.Sprintf("at least %d", *k.Min)
	case k.Max != nil:
		return fmt.Sprintf("at most %d", *k.Max)
	}
	return "an integer"
}

func (d *SettingsDocument) Problems(keys []SettingKey) (errs, warns []SettingsProblem) {
	idx := KeyIndex(keys)
	if d.Scope != SettingsScopeCluster {
		errs = append(errs, SettingsProblem{"scope", "only the cluster scope has a document"})
	}
	names := make([]string, 0, len(d.Values))
	for n := range d.Values {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {

		if RetiredSettingKeys[n] {
			delete(d.Values, n)
			warns = append(warns, SettingsProblem{"values." + n, "retired setting, ignored: the controller never needs a callback URL"})
			continue
		}
		k, ok := idx[n]
		if !ok || k.Scope != d.Scope {
			errs = append(errs, SettingsProblem{"values." + n, "unknown setting"})
			continue
		}
		c, err := k.CheckValue(d.Values[n])
		if err != nil {
			f := "values." + n
			if e, ok := err.(*Error); ok && e.Field != "" {
				f = e.Field
			}
			errs = append(errs, SettingsProblem{f, err.(*Error).Message})
			continue
		}
		d.Values[n] = c
		if k.Type == SettingCIDRList && string(c) != "[]" {
			var nets []string
			_ = json.Unmarshal(c, &nets)
			for _, s := range nets {
				if s == "0.0.0.0/0" || s == "::/0" {
					warns = append(warns, SettingsProblem{"values." + n, s + " allows every address, including loopback and link-local"})
				}
			}
		}
	}
	if !validText(d.Note, 256) {
		errs = append(errs, SettingsProblem{"note", "must be at most 256 printable characters"})
	}
	return errs, warns
}

func (d *SettingsDocument) Validate(keys []SettingKey) error {
	if err := CheckSchema(d.Schema, SchemaSettingsDocument); err != nil {
		return err
	}
	if errs, _ := d.Problems(keys); len(errs) > 0 {
		return NewError(CodeInvalidArgument, errs[0].Field+": "+errs[0].Message).WithField(errs[0].Field)
	}
	return nil
}

type SettingValue struct {
	Key    string          `json:"key"`
	Value  json.RawMessage `json:"value"`
	Source string          `json:"source"`

	FileValue    json.RawMessage `json:"file_value,omitempty"`
	FileShadowed bool            `json:"file_shadowed,omitempty"`
}

type SettingsNode = TransportNode

type SettingsCounts = TransportCounts

type Settings struct {
	Schema    string             `json:"schema"`
	Scope     string             `json:"scope"`
	Current   SettingsDocument   `json:"current"`
	Effective []SettingValue     `json:"effective"`
	History   []SettingsDocument `json:"history"`

	Imported []string       `json:"imported"`
	Counts   SettingsCounts `json:"counts"`
	Nodes    []SettingsNode `json:"nodes"`

	Suggested map[string]json.RawMessage `json:"suggested,omitempty"`
}

type NodeClusterSettings struct {
	Revision uint64                     `json:"revision"`
	Values   map[string]json.RawMessage `json:"values,omitempty"`
}

const SettingFormatPEM = "pem"

const MaxSettingText = 64 << 10

const maxSettingListItem = 2048

var RetiredSettingKeys = map[string]bool{"remote.callback_url": true, "cloud.callback_url": true}

func FormatDuration(d time.Duration) string {
	switch {
	case d != 0 && d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d != 0 && d%time.Minute == 0:
		return fmt.Sprintf("%dm", d/time.Minute)
	case d%time.Second == 0:
		return fmt.Sprintf("%ds", d/time.Second)
	}
	return d.String()
}

func validMultiline(s string, max int) bool {
	if len(s) > max {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return false
		}
	}
	return true
}

func CheckPEMCertificates(s string) error {
	rest := []byte(s)
	n := 0
	for {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		if b.Type != "CERTIFICATE" {
			return fmt.Errorf("only CERTIFICATE blocks are allowed, found %s", b.Type)
		}
		if _, err := x509.ParseCertificate(b.Bytes); err != nil {
			return fmt.Errorf("certificate %d does not parse", n+1)
		}
		n++
	}
	if n == 0 || len(bytes.TrimSpace(rest)) > 0 {
		return fmt.Errorf("must be PEM CERTIFICATE blocks")
	}
	return nil
}

func (k SettingKey) checkST2(v any) (json.RawMessage, error) {
	field := "values." + k.Key
	bad := func(f, format string, a ...any) error {
		return Errorf(CodeInvalidArgument, format, a...).WithField(f)
	}
	switch k.Type {
	case SettingDuration:
		s, ok := v.(string)
		if !ok {
			return nil, bad(field, "must be a duration such as 30m or 1h")
		}
		d, err := time.ParseDuration(strings.TrimSpace(s))
		if err != nil {
			return nil, bad(field, "must be a duration such as 30m or 1h")
		}
		if (k.Min != nil && d < time.Duration(*k.Min)*time.Second) || (k.Max != nil && d > time.Duration(*k.Max)*time.Second) {
			return nil, bad(field, "must be between %s and %s", FormatDuration(time.Duration(*k.Min)*time.Second), FormatDuration(time.Duration(*k.Max)*time.Second))
		}
		return json.Marshal(FormatDuration(d))
	case SettingText:
		s, ok := v.(string)
		if !ok {
			return nil, bad(field, "must be text")
		}
		s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
		max := k.MaxLen
		if max == 0 {
			max = MaxSettingText
		}
		if !validMultiline(s, max) {
			return nil, bad(field, "must be at most %d characters of text", max)
		}
		if k.Format == SettingFormatPEM && s != "" {
			if err := CheckPEMCertificates(s); err != nil {
				return nil, bad(field, "%v", err)
			}
		}
		if s != "" {
			s += "\n"
		}
		return json.Marshal(s)
	case SettingStringList:
		out, err := checkStringList(field, v, k.MaxItems, k.MaxLen)
		if err != nil {
			return nil, err
		}
		return json.Marshal(out)
	case SettingObjectList:
		arr, ok := v.([]any)
		if !ok {
			return nil, bad(field, "must be a list")
		}
		if k.MaxItems > 0 && len(arr) > k.MaxItems {
			return nil, bad(field, "at most %d entries", k.MaxItems)
		}
		out := make([]map[string]any, 0, len(arr))
		for i, x := range arr {
			obj, ok := x.(map[string]any)
			f := fmt.Sprintf("%s[%d]", field, i)
			if !ok {
				return nil, bad(f, "must be an object")
			}
			for name := range obj {
				if !slices.ContainsFunc(k.Fields, func(sf SettingField) bool { return sf.Name == name }) {
					return nil, bad(f+"."+name, "unknown field")
				}
			}
			item := map[string]any{}
			for _, sf := range k.Fields {
				cv, set, err := sf.check(f+"."+sf.Name, obj[sf.Name])
				if err != nil {
					return nil, err
				}
				if set {
					item[sf.Name] = cv
				} else if sf.Required {
					return nil, bad(f+"."+sf.Name, "required")
				}
			}
			out = append(out, item)
		}
		return json.Marshal(out)
	}
	return nil, bad(field, "unsupported type %s", k.Type)
}

func checkStringList(field string, v any, maxItems, maxLen int) ([]string, error) {
	bad := func(f, format string, a ...any) error {
		return Errorf(CodeInvalidArgument, format, a...).WithField(f)
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, bad(field, "must be a list of text values")
	}
	if maxItems > 0 && len(arr) > maxItems {
		return nil, bad(field, "at most %d entries", maxItems)
	}
	if maxLen == 0 {
		maxLen = maxSettingListItem
	}
	out := make([]string, 0, len(arr))
	for i, x := range arr {
		s, ok := x.(string)
		f := fmt.Sprintf("%s[%d]", field, i)
		if !ok {
			return nil, bad(f, "must be text")
		}
		s = strings.TrimSpace(s)
		if s == "" || !validText(s, maxLen) {
			return nil, bad(f, "must be 1-%d printable characters", maxLen)
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out, nil
}

func (sf SettingField) check(field string, v any) (any, bool, error) {
	bad := func(format string, a ...any) error {
		return Errorf(CodeInvalidArgument, format, a...).WithField(field)
	}
	if v == nil {
		return nil, false, nil
	}
	switch sf.Type {
	case SettingString, SettingEnum, SettingSecretRef:
		s, ok := v.(string)
		if !ok {
			return nil, false, bad("must be text")
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return nil, false, nil
		}
		max := sf.MaxLen
		if max == 0 {
			max = 256
		}
		switch {
		case sf.Type == SettingEnum && !slices.Contains(sf.Options, s):
			return nil, false, bad("must be one of %s", strings.Join(sf.Options, ", "))
		case sf.Type == SettingSecretRef && ValidateID(s, PrefixStoredCredential) != nil:
			return nil, false, bad("must be a stored credential ID (scred_...)")
		case !validText(s, max):
			return nil, false, bad("must be at most %d printable characters", max)
		}
		return s, true, nil
	case SettingInt:
		n, ok := v.(json.Number)
		x, err := n.Int64()
		if !ok || err != nil {
			return nil, false, bad("must be an integer")
		}
		if (sf.Min != nil && x < *sf.Min) || (sf.Max != nil && x > *sf.Max) {
			return nil, false, bad("out of range")
		}
		return x, true, nil
	case SettingBool:
		b, ok := v.(bool)
		if !ok {
			return nil, false, bad("must be true or false")
		}
		return b, true, nil
	case SettingStringList:
		out, err := checkStringList(field, v, sf.MaxItems, sf.MaxLen)
		if err != nil {
			return nil, false, err
		}
		if len(out) == 0 {
			return nil, false, nil
		}
		return out, true, nil
	}
	return nil, false, bad("unsupported field type %s", sf.Type)
}

type OriginCredentialNames struct {
	Schema     string   `json:"schema"`
	CustomerID string   `json:"customer_id,omitempty"`
	Names      []string `json:"names"`
}

const PrefixShareAction = "sact"

func init() { idPrefixes[PrefixShareAction] = true }

const MaxVersionVectorNodes = 1024

const MaxReportedActionResults = 64

type VersionVector map[string]uint64

type Ordering int

const (
	VersionEqual Ordering = iota
	VersionBefore
	VersionAfter
	VersionConcurrent
)

func (o Ordering) String() string {
	return [...]string{"equal", "before", "after", "concurrent"}[o]
}

func (a VersionVector) Compare(b VersionVector) Ordering {
	less, more := false, false
	for k, av := range a {
		bv := b[k]
		if av > bv {
			more = true
		} else if av < bv {
			less = true
		}
	}
	for k, bv := range b {
		if _, ok := a[k]; !ok && bv > 0 {
			less = true
		}
	}
	switch {
	case less && more:
		return VersionConcurrent
	case less:
		return VersionBefore
	case more:
		return VersionAfter
	}
	return VersionEqual
}

func (a VersionVector) Merge(b VersionVector) VersionVector {
	out := make(VersionVector, max(len(a), len(b)))
	for k, v := range a {
		if v > 0 {
			out[k] = v
		}
	}
	for k, v := range b {
		if v > out[k] {
			out[k] = v
		}
	}
	return out
}

func (v VersionVector) String() string {
	keys := make([]string, 0, len(v))
	for k, n := range v {
		if n > 0 {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteByte(':')
		b.WriteString(strconv.FormatUint(v[k], 10))
	}
	return b.String()
}

func (v VersionVector) Validate() error {
	if len(v) > MaxVersionVectorNodes {
		return NewError(CodeInvalidArgument, "version vector names too many nodes").WithField("version")
	}
	for k, n := range v {
		if ValidateID(k, PrefixNode) != nil || n == 0 {
			return Errorf(CodeInvalidArgument, "version vector entry %q:%d must be a node ID with a positive counter", k, n).WithField("version")
		}
	}
	return nil
}

type ShareConflict struct {
	ID         string    `json:"id"`
	Path       string    `json:"path"`
	CopyPath   string    `json:"copy_path"`
	CopyHash   string    `json:"copy_hash"`
	CopySize   int64     `json:"copy_size"`
	WinnerHash string    `json:"winner_hash,omitempty"`
	DetectedAt time.Time `json:"detected_at"`

	Decision *VersionDecision `json:"decision,omitempty"`
}

type RetainedReason string

type RetainedVersion struct {
	ID         string         `json:"id"`
	Path       string         `json:"path"`
	Hash       string         `json:"hash"`
	Size       int64          `json:"size"`
	ModTime    time.Time      `json:"mtime"`
	Reason     RetainedReason `json:"reason"`
	RetainedAt time.Time      `json:"retained_at"`

	Decision *VersionDecision `json:"decision,omitempty"`
}

type VersionRule string

const RuleFollows VersionRule = "follows"

const RuleConflict VersionRule = "conflict"

const RuleEditBeatsDelete VersionRule = "edit_beats_delete"

const RuleMerged VersionRule = "merged"

const RuleMirror VersionRule = "mirror"

const RuleRestored VersionRule = "restored"

func (r VersionRule) Valid() bool {
	switch r {
	case RuleFollows, RuleConflict, RuleEditBeatsDelete, RuleMerged, RuleMirror, RuleRestored:
		return true
	}
	return false
}

type WinnerBy string

const WinnerHash WinnerBy = "larger_hash"

type VersionDecision struct {
	Rule VersionRule `json:"rule"`

	WinnerBy WinnerBy `json:"winner_by,omitempty"`

	Local        VersionVector `json:"local,omitempty"`
	LocalModTime *time.Time    `json:"local_mtime,omitempty"`
	LocalDeleted bool          `json:"local_deleted,omitempty"`

	Peer        VersionVector `json:"peer,omitempty"`
	PeerNodeID  string        `json:"peer_node_id,omitempty"`
	PeerModTime *time.Time    `json:"peer_mtime,omitempty"`
	PeerDeleted bool          `json:"peer_deleted,omitempty"`

	Result VersionVector `json:"result,omitempty"`
	At     time.Time     `json:"at"`
}

type FileVersion struct {
	Path    string        `json:"path"`
	Kind    EntryKind     `json:"kind"`
	Hash    string        `json:"hash,omitempty"`
	Size    int64         `json:"size,omitempty"`
	ModTime *time.Time    `json:"mtime,omitempty"`
	Deleted bool          `json:"deleted,omitempty"`
	Version VersionVector `json:"version"`

	Decision *VersionDecision `json:"decision,omitempty"`
}

type ShareActionKind string

const ActionRestore ShareActionKind = "restore"

const ActionResolve ShareActionKind = "resolve"

type ConflictResolution string

const ResolveKeepBoth ConflictResolution = "keep_both"

const ResolveKeepCurrent ConflictResolution = "keep_current"

const ResolveKeepCopy ConflictResolution = "keep_copy"

func (r ConflictResolution) Valid() bool {
	return r == ResolveKeepBoth || r == ResolveKeepCurrent || r == ResolveKeepCopy
}

type ShareActionState string

const ActionDone ShareActionState = "done"

const ActionFailed ShareActionState = "failed"

type ShareAction struct {
	ID         string             `json:"id"`
	Kind       ShareActionKind    `json:"kind"`
	Path       string             `json:"path"`
	VersionID  string             `json:"version_id,omitempty"`
	ConflictID string             `json:"conflict_id,omitempty"`
	Resolution ConflictResolution `json:"resolution,omitempty"`
}

func (a *ShareAction) Validate() error {
	if err := ValidateID(a.ID, PrefixShareAction); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := ValidatePath(a.Path); err != nil {
		return err.(*Error).WithField("path")
	}
	switch a.Kind {
	case ActionRestore:
		if a.VersionID == "" || len(a.VersionID) > 64 {
			return NewError(CodeInvalidArgument, "restore needs version_id").WithField("version_id")
		}
	case ActionResolve:
		if a.ConflictID == "" || len(a.ConflictID) > 64 {
			return NewError(CodeInvalidArgument, "resolve needs conflict_id").WithField("conflict_id")
		}
		if !a.Resolution.Valid() {
			return Errorf(CodeInvalidArgument, "unknown resolution %q", a.Resolution).WithField("resolution")
		}
	default:
		return Errorf(CodeInvalidArgument, "unknown action kind %q", a.Kind).WithField("kind")
	}
	return nil
}

type ShareActionResult struct {
	ID      string           `json:"id"`
	State   ShareActionState `json:"state"`
	Message string           `json:"message,omitempty"`
	At      time.Time        `json:"at"`
}

type EnrollmentDirection string

const EnrollIncoming EnrollmentDirection = "incoming"

const EnrollOutgoing EnrollmentDirection = "outgoing"

const EnrollCloud EnrollmentDirection = "cloud"

func (d EnrollmentDirection) Valid() bool {
	return d == EnrollIncoming || d == EnrollOutgoing || d == EnrollCloud
}

type SiteLocation struct {
	City      string
	Latitude  float64
	Longitude float64
}

var siteLocations = map[string]SiteLocation{

	"LON": {"London", 51.51, -0.13}, "NYC": {"New York", 40.71, -74.01}, "TYO": {"Tokyo", 35.68, 139.69},
	"PAR": {"Paris", 48.86, 2.35}, "SAO": {"São Paulo", -23.55, -46.63}, "RIO": {"Rio de Janeiro", -22.91, -43.17},
	"MIL": {"Milan", 45.46, 9.19}, "ROM": {"Rome", 41.90, 12.50}, "BER": {"Berlin", 52.52, 13.40},
	"MOW": {"Moscow", 55.76, 37.62}, "STO": {"Stockholm", 59.33, 18.07}, "CHI": {"Chicago", 41.88, -87.63},
	"WAS": {"Washington", 38.91, -77.04}, "YTO": {"Toronto", 43.65, -79.38}, "YMQ": {"Montreal", 45.50, -73.57},
	"BUE": {"Buenos Aires", -34.60, -58.38}, "SEL": {"Seoul", 37.57, 126.98}, "OSA": {"Osaka", 34.69, 135.50},
	"BJS": {"Beijing", 39.90, 116.41}, "SHA": {"Shanghai", 31.23, 121.47}, "JKT": {"Jakarta", -6.21, 106.85},
	"BUH": {"Bucharest", 44.43, 26.10}, "REK": {"Reykjavik", 64.15, -21.94}, "DTT": {"Detroit", 42.33, -83.05},

	"HND": {"Tokyo", 35.55, 139.78}, "KIX": {"Osaka", 34.43, 135.24}, "MUC": {"Munich", 48.35, 11.79},
	"KUL": {"Kuala Lumpur", 2.75, 101.71}, "MNL": {"Manila", 14.51, 121.02}, "NBO": {"Nairobi", -1.32, 36.93},
	"CAI": {"Cairo", 30.12, 31.41}, "LAS": {"Las Vegas", 36.08, -115.15}, "SAN": {"San Diego", 32.73, -117.19},
	"MSP": {"Minneapolis", 44.88, -93.22}, "CPT": {"Cape Town", -33.97, 18.60}, "BLR": {"Bengaluru", 13.20, 77.71},
	"MAA": {"Chennai", 12.99, 80.17}, "ATH": {"Athens", 37.94, 23.94}, "YYC": {"Calgary", 51.13, -114.01},
	"LGW": {"London", 51.15, -0.18}, "ORY": {"Paris", 48.73, 2.36}, "GIG": {"Rio de Janeiro", -22.81, -43.25},
	"AMS": {"Amsterdam", 52.31, 4.76}, "ARN": {"Stockholm", 59.65, 17.92}, "ATL": {"Atlanta", 33.64, -84.43},
	"AKL": {"Auckland", -37.01, 174.79}, "BCN": {"Barcelona", 41.30, 2.08}, "BKK": {"Bangkok", 13.69, 100.75},
	"BOM": {"Mumbai", 19.09, 72.87}, "BOS": {"Boston", 42.36, -71.01}, "BRU": {"Brussels", 50.90, 4.48},
	"CDG": {"Paris", 49.01, 2.55}, "CPH": {"Copenhagen", 55.62, 12.65}, "DEN": {"Denver", 39.86, -104.67},
	"DFW": {"Dallas", 32.90, -97.04}, "DEL": {"Delhi", 28.56, 77.10}, "DUB": {"Dublin", 53.42, -6.27},
	"DXB": {"Dubai", 25.25, 55.36}, "EWR": {"Newark", 40.69, -74.17}, "FRA": {"Frankfurt", 50.03, 8.57},
	"GRU": {"São Paulo", -23.43, -46.47}, "HEL": {"Helsinki", 60.32, 24.96}, "HKG": {"Hong Kong", 22.31, 113.92},
	"IAD": {"Washington", 38.95, -77.46}, "ICN": {"Seoul", 37.46, 126.44}, "IST": {"Istanbul", 41.26, 28.74},
	"JFK": {"New York", 40.64, -73.78}, "JNB": {"Johannesburg", -26.14, 28.25}, "LAX": {"Los Angeles", 33.94, -118.41},
	"LHR": {"London", 51.47, -0.45}, "LIS": {"Lisbon", 38.77, -9.13}, "MAD": {"Madrid", 40.49, -3.57},
	"MEL": {"Melbourne", -37.67, 144.84}, "MEX": {"Mexico City", 19.44, -99.07}, "MIA": {"Miami", 25.79, -80.29},
	"MXP": {"Milan", 45.63, 8.72}, "NRT": {"Tokyo", 35.77, 140.39}, "ORD": {"Chicago", 41.97, -87.91},
	"OSL": {"Oslo", 60.19, 11.10}, "PDX": {"Portland", 45.59, -122.60}, "PHX": {"Phoenix", 33.44, -112.01},
	"PRG": {"Prague", 50.10, 14.26}, "SCL": {"Santiago", -33.39, -70.79}, "SEA": {"Seattle", 47.45, -122.31},
	"SFO": {"San Francisco", 37.62, -122.38}, "SIN": {"Singapore", 1.36, 103.99}, "SJC": {"San Jose", 37.36, -121.93},
	"SYD": {"Sydney", -33.95, 151.18}, "TLV": {"Tel Aviv", 32.01, 34.89}, "TPE": {"Taipei", 25.08, 121.23},
	"VIE": {"Vienna", 48.11, 16.57}, "WAW": {"Warsaw", 52.17, 20.97}, "YUL": {"Montreal", 45.47, -73.74},
	"YVR": {"Vancouver", 49.19, -123.18}, "YYZ": {"Toronto", 43.68, -79.63}, "ZRH": {"Zurich", 47.46, 8.55},
}

func LookupSiteLocation(name string) (SiteLocation, bool) {
	n := strings.TrimSpace(name)
	if len(n) < 3 {
		return SiteLocation{}, false
	}
	if len(n) > 3 {
		if c := n[3]; (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return SiteLocation{}, false
		}
	}
	loc, ok := siteLocations[strings.ToUpper(n[:3])]
	return loc, ok
}

const MaxControlWait = 60

const maxChecks = 32

const maxReasonLen = 256

const maxMessageLen = 512

type NodeStatus string

const StatusOK NodeStatus = "ok"

const StatusDegraded NodeStatus = "degraded"

const StatusFailing NodeStatus = "failing"

func (s NodeStatus) Valid() bool {
	return s == StatusOK || s == StatusDegraded || s == StatusFailing
}

type Connectivity string

type HealthCheck struct {
	Name    string     `json:"name"`
	Status  NodeStatus `json:"status"`
	Message string     `json:"message,omitempty"`
}

var checkNameRe = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)

var bootIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

func validText(s string, max int) bool {
	if len(s) > max {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func validateChecks(checks []HealthCheck, field string) error {
	if len(checks) > maxChecks {
		return Errorf(CodeInvalidArgument, "at most %d checks", maxChecks).WithField(field)
	}
	seen := map[string]bool{}
	for i, c := range checks {
		f := fmt.Sprintf("%s[%d]", field, i)
		if !checkNameRe.MatchString(c.Name) || seen[c.Name] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate check name %q", c.Name).WithField(f + ".name")
		}
		seen[c.Name] = true
		if !c.Status.Valid() {
			return Errorf(CodeInvalidArgument, "unknown status %q", c.Status).WithField(f + ".status")
		}
		if !validText(c.Message, maxMessageLen) {
			return Errorf(CodeInvalidArgument, "message must be at most %d printable bytes", maxMessageLen).WithField(f + ".message")
		}
	}
	return nil
}

type Heartbeat struct {
	Schema string `json:"schema"`
	NodeID string `json:"node_id"`

	BootID    string    `json:"boot_id"`
	Seq       uint64    `json:"seq"`
	StartedAt time.Time `json:"started_at"`
	SentAt    time.Time `json:"sent_at"`
	Version   string    `json:"version"`
	Roles     []Role    `json:"roles"`

	AppliedRevision uint64 `json:"applied_revision"`

	ApplyError string `json:"apply_error,omitempty"`

	ControllerBoot string        `json:"controller_boot,omitempty"`
	Status         NodeStatus    `json:"status"`
	Checks         []HealthCheck `json:"checks,omitempty"`

	InFlight int64 `json:"in_flight"`

	WaitSeconds int `json:"wait_seconds,omitempty"`

	Shares []ShareReport `json:"shares,omitempty"`

	PeerAddress string `json:"peer_address,omitempty"`

	Usage []ServiceUsage `json:"usage,omitempty"`

	Listeners []NodeListener `json:"listeners,omitempty"`

	Telemetry *TelemetryReport `json:"telemetry,omitempty"`

	Capabilities []string `json:"capabilities,omitempty"`

	PeerSets []PeerSetAck `json:"peer_sets,omitempty"`

	ActionResults []NodeActionResult `json:"action_results,omitempty"`

	Config *NodeConfigReport `json:"config,omitempty"`

	ListenTrials []NodeListenTrialReport `json:"listen_trials,omitempty"`

	ControlListen string `json:"control_listen,omitempty"`

	ListenProbeResults []ListenProbeResult `json:"listen_probe_results,omitempty"`

	Edge *EdgeReport `json:"edge,omitempty"`

	Lookup *LookupReport `json:"lookup,omitempty"`

	Nameserver *NameserverReport `json:"nameserver,omitempty"`
}

func (h *Heartbeat) Validate() error {
	if err := CheckSchema(h.Schema, SchemaHeartbeat); err != nil {
		return err
	}
	if err := ValidateID(h.NodeID, PrefixNode); err != nil {
		return err.(*Error).WithField("node_id")
	}
	if !bootIDRe.MatchString(h.BootID) {
		return NewError(CodeInvalidArgument, "boot_id must be 8-64 characters [A-Za-z0-9_-]").WithField("boot_id")
	}
	if h.Seq == 0 {
		return NewError(CodeInvalidArgument, "seq starts at 1").WithField("seq")
	}
	if h.StartedAt.IsZero() || h.SentAt.IsZero() {
		return NewError(CodeInvalidArgument, "started_at and sent_at required").WithField("sent_at")
	}
	if h.Version == "" || !validText(h.Version, 64) {
		return NewError(CodeInvalidArgument, "version must be 1-64 printable bytes").WithField("version")
	}
	if len(h.Roles) == 0 {
		return NewError(CodeInvalidArgument, "at least one role required").WithField("roles")
	}
	seen := map[Role]bool{}
	for i, r := range h.Roles {
		if !r.Valid() || r == RoleController || seen[r] {
			return Errorf(CodeInvalidArgument, "invalid, duplicate or non-node role %q", r).WithField(fmt.Sprintf("roles[%d]", i))
		}
		seen[r] = true
	}
	if !validText(h.ApplyError, maxMessageLen) {
		return Errorf(CodeInvalidArgument, "apply_error must be at most %d printable bytes", maxMessageLen).WithField("apply_error")
	}
	if h.ControllerBoot != "" && !bootIDRe.MatchString(h.ControllerBoot) {
		return NewError(CodeInvalidArgument, "malformed controller_boot").WithField("controller_boot")
	}
	if !h.Status.Valid() {
		return Errorf(CodeInvalidArgument, "unknown status %q", h.Status).WithField("status")
	}
	if err := validateChecks(h.Checks, "checks"); err != nil {
		return err
	}
	if h.InFlight < 0 {
		return NewError(CodeInvalidArgument, "in_flight must not be negative").WithField("in_flight")
	}
	if h.WaitSeconds < 0 || h.WaitSeconds > MaxControlWait {
		return Errorf(CodeInvalidArgument, "wait_seconds must be 0-%d", MaxControlWait).WithField("wait_seconds")
	}
	if err := validateShareReports(h.Shares); err != nil {
		return err
	}
	if err := validateUsageReports(h.Usage); err != nil {
		return err
	}
	if h.PeerAddress != "" {
		if err := ValidatePeerAddress(h.PeerAddress, true); err != nil {
			return err.(*Error).WithField("peer_address")
		}
	}
	if err := validateListeners(h.Listeners, "listeners", true); err != nil {
		return err
	}
	if h.Telemetry != nil {
		if err := h.Telemetry.Validate(); err != nil {
			return err
		}
	}
	if err := validateCapabilities(h.Capabilities); err != nil {
		return err
	}
	if err := validateNodeActionResults(h.ActionResults); err != nil {
		return err
	}
	if err := validatePeerSetAcks(h.PeerSets); err != nil {
		return err
	}
	if h.Config != nil {
		if err := h.Config.Validate(); err != nil {
			return err
		}
	}
	if err := validateListenProbeResults(h.ListenProbeResults); err != nil {
		return err
	}
	if h.Edge != nil {
		if err := h.Edge.validate(); err != nil {
			return err
		}
	}
	if h.Nameserver != nil {
		if err := h.Nameserver.validate(); err != nil {
			return err
		}
	}
	if h.Lookup != nil {
		if err := validateFeatureNames(h.Lookup.Features, "lookup.features"); err != nil {
			return err
		}
	}
	if h.ControlListen != "" {
		if err := ValidatePeerAddress(h.ControlListen, true); err != nil {
			return err.(*Error).WithField("control_listen")
		}
	}
	return validateListenTrials(h.ListenTrials)
}

type ControlResponse struct {
	Schema         string    `json:"schema"`
	NodeID         string    `json:"node_id"`
	ControllerBoot string    `json:"controller_boot"`
	Time           time.Time `json:"time"`

	Revision uint64 `json:"revision"`

	Snapshot *ClusterSnapshot `json:"snapshot,omitempty"`

	HeartbeatSeconds int `json:"heartbeat_seconds"`

	StaleAfterSeconds int `json:"stale_after_seconds"`

	PeerSets []PeerSetUpdate `json:"peer_sets,omitempty"`

	ListenProbes []ListenProbeRequest `json:"listen_probes,omitempty"`

	ShareFileOps []ShareFileOp `json:"share_file_ops,omitempty"`

	EdgeLogOps []EdgeLogOp `json:"edge_log_ops,omitempty"`
}

func (c *ControlResponse) Validate() error {
	if err := CheckSchema(c.Schema, SchemaControl); err != nil {
		return err
	}
	if err := ValidateID(c.NodeID, PrefixNode); err != nil {
		return err.(*Error).WithField("node_id")
	}
	if !bootIDRe.MatchString(c.ControllerBoot) {
		return NewError(CodeInvalidArgument, "malformed controller_boot").WithField("controller_boot")
	}
	if c.Revision == 0 {
		return NewError(CodeInvalidArgument, "revision starts at 1").WithField("revision")
	}
	if c.HeartbeatSeconds < 1 || c.HeartbeatSeconds > MaxControlWait || c.StaleAfterSeconds <= c.HeartbeatSeconds {
		return NewError(CodeInvalidArgument, "heartbeat_seconds must be 1-60 and below stale_after_seconds").WithField("heartbeat_seconds")
	}
	if s := c.Snapshot; s != nil {
		if s.Revision != c.Revision || s.NodeID != c.NodeID {
			return NewError(CodeInvalidArgument, "snapshot does not match the response revision or node").WithField("snapshot")
		}
		if err := s.Validate(); err != nil {
			e := err.(*Error)
			return e.WithField("snapshot." + e.Field)
		}
		if err := validatePeerSetUpdates(c.PeerSets); err != nil {
			return err
		}
		if err := validateListenProbes(c.ListenProbes); err != nil {
			return err
		}
	}
	if err := validateShareFileOps(c.ShareFileOps); err != nil {
		return err
	}
	if err := validateEdgeLogOps(c.EdgeLogOps); err != nil {
		return err
	}
	return nil
}

type ClusterSnapshot struct {
	Schema      string       `json:"schema"`
	NodeID      string       `json:"node_id"`
	Revision    uint64       `json:"revision"`
	GeneratedAt time.Time    `json:"generated_at"`
	Node        NodeIdentity `json:"node"`
	Site        *Site        `json:"site,omitempty"`
	Groups      []Group      `json:"groups"`

	Shares []NodeShare `json:"shares,omitempty"`

	Services []NodeService `json:"services,omitempty"`

	GuardedServices []NodeService `json:"guarded_services,omitempty"`

	Routes []NodeRoute `json:"routes,omitempty"`

	Certificates []NodeCertificate `json:"certificates,omitempty"`

	Challenges []NodeChallenge `json:"challenges,omitempty"`

	Transport *TransportSettings `json:"transport,omitempty"`

	Actions []NodeAction `json:"actions,omitempty"`

	Agent *AgentEffective `json:"agent,omitempty"`

	LinkPolicies []NodeLinkPolicy `json:"link_policies,omitempty"`

	Settings *NodeClusterSettings `json:"settings,omitempty"`

	NodeSettings *NodeSettingsDelivery `json:"node_settings,omitempty"`

	OriginCredentials []NodeOriginCredential `json:"origin_credentials,omitempty"`
	CredentialUploads []string               `json:"credential_uploads,omitempty"`

	Controller *ControllerEndpoint `json:"controller,omitempty"`

	Reach *NodeReachDelivery `json:"reach,omitempty"`

	PeerLinks []PeerLink `json:"peer_links,omitempty"`

	GeoIP *NodeGeoIP `json:"geoip,omitempty"`

	URLKeys []NodeURLKey `json:"url_keys,omitempty"`

	Nameserver *NodeNameserver `json:"nameserver,omitempty"`
}

func (s *ClusterSnapshot) Validate() error {
	if err := CheckSchema(s.Schema, SchemaClusterSnapshot); err != nil {
		return err
	}
	if s.Revision == 0 {
		return NewError(CodeInvalidArgument, "revision starts at 1").WithField("revision")
	}
	if s.Node.ID != s.NodeID {
		return NewError(CodeInvalidArgument, "node does not match node_id").WithField("node.id")
	}
	if err := s.Node.Validate(); err != nil {
		e := err.(*Error)
		return e.WithField("node." + e.Field)
	}
	if s.Site != nil {
		if s.Site.ID != s.Node.SiteID {
			return NewError(CodeInvalidArgument, "site does not match node.site_id").WithField("site.id")
		}
		if err := s.Site.Validate(); err != nil {
			e := err.(*Error)
			return e.WithField("site." + e.Field)
		}
	}
	for i := range s.Groups {
		if err := s.Groups[i].Validate(); err != nil {
			e := err.(*Error)
			return e.WithField(fmt.Sprintf("groups[%d].%s", i, e.Field))
		}
	}
	if err := validateNodeShares(s.Shares, s.Node.Platform.OS, s.NodeID); err != nil {
		return err
	}
	if len(s.GuardedServices) > 0 {
		return NewError(CodeInvalidArgument, "guarded_services is a wire form; services is the complete list").WithField("guarded_services")
	}
	if err := validateNodeServices(s.Services, s.Shares); err != nil {
		return err
	}
	if err := validateNodeURLKeys(s.URLKeys); err != nil {
		return err
	}
	if err := validateNodeTLS(s.Certificates, s.Challenges); err != nil {
		return err
	}
	if s.Transport != nil {
		if err := s.Transport.Validate(); err != nil {
			e := err.(*Error)
			return e.WithField("transport." + e.Field)
		}
	}
	if s.Agent != nil {
		if err := s.Agent.Validate(); err != nil {
			e := err.(*Error)
			return e.WithField("agent." + e.Field)
		}
	}
	if s.NodeSettings != nil {
		if err := s.NodeSettings.Validate(); err != nil {
			e := err.(*Error)
			return e.WithField("node_settings." + e.Field)
		}
	}
	if s.Controller != nil {
		if err := s.Controller.Validate(); err != nil {
			return err
		}
	}
	if s.Reach != nil {
		if err := s.Reach.Validate(); err != nil {
			return err
		}
	}
	if err := validateNodeOriginCredentials(s.OriginCredentials, s.CredentialUploads); err != nil {
		return err
	}
	if err := validateNodeLinkPolicies(s.LinkPolicies, s.NodeID); err != nil {
		return err
	}
	if err := validateNodeActions(s.Actions); err != nil {
		return err
	}
	if err := validatePeerLinks(s.PeerLinks, s.NodeID); err != nil {
		return err
	}
	if s.GeoIP != nil {
		if err := s.GeoIP.Validate(); err != nil {
			return err
		}
	}
	if s.Nameserver != nil {
		if err := s.Nameserver.Validate(); err != nil {
			return err
		}
	}
	return validateNodeRoutes(s.Routes)
}

type Site struct {
	Schema      string `json:"schema"`
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`

	City           string   `json:"city,omitempty"`
	Latitude       *float64 `json:"latitude,omitempty"`
	Longitude      *float64 `json:"longitude,omitempty"`
	LocationSource string   `json:"location_source,omitempty"`

	Exposure Exposure `json:"exposure,omitempty"`

	SharesAffected int    `json:"shares_affected,omitempty"`
	Revision       uint64 `json:"revision"`
}

func (s Site) WithLocation() Site {
	switch {
	case s.Latitude != nil && s.Longitude != nil, s.City != "":
		s.LocationSource = "override"
		if s.Latitude == nil || s.Longitude == nil {
			if loc, ok := LookupSiteLocation(s.Name); ok {
				s.Latitude, s.Longitude = &loc.Latitude, &loc.Longitude
			}
		}
	default:
		if loc, ok := LookupSiteLocation(s.Name); ok {
			s.City, s.Latitude, s.Longitude, s.LocationSource = loc.City, &loc.Latitude, &loc.Longitude, "builtin"
		}
	}
	return s
}

func validateLocation(city string, lat, lon *float64) error {
	if !validText(city, 128) {
		return NewError(CodeInvalidArgument, "city must be at most 128 printable characters").WithField("city")
	}
	if (lat == nil) != (lon == nil) {
		return NewError(CodeInvalidArgument, "set both latitude and longitude, or neither").WithField("latitude")
	}
	if lat != nil && !(*lat >= -90 && *lat <= 90) {
		return NewError(CodeInvalidArgument, "latitude must be between -90 and 90").WithField("latitude")
	}
	if lon != nil && !(*lon >= -180 && *lon <= 180) {
		return NewError(CodeInvalidArgument, "longitude must be between -180 and 180").WithField("longitude")
	}
	return nil
}

type Group struct {
	Schema      string `json:"schema"`
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Revision    uint64 `json:"revision"`
}

func validateNamed(name, desc string) error {
	if strings.TrimSpace(name) == "" || !validText(name, 128) {
		return NewError(CodeInvalidArgument, "name must be 1-128 printable characters").WithField("name")
	}
	if !validText(desc, 1024) {
		return NewError(CodeInvalidArgument, "description must be at most 1024 printable characters").WithField("description")
	}
	return nil
}

func (s *Site) Validate() error {
	if err := CheckSchema(s.Schema, SchemaSite); err != nil {
		return err
	}
	if err := ValidateID(s.ID, PrefixSite); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := validateLocation(s.City, s.Latitude, s.Longitude); err != nil {
		return err
	}
	if err := validateExposure(s.Exposure, "exposure"); err != nil {
		return err
	}
	return validateNamed(s.Name, s.Description)
}

func (g *Group) Validate() error {
	if err := CheckSchema(g.Schema, SchemaGroup); err != nil {
		return err
	}
	if err := ValidateID(g.ID, PrefixGroup); err != nil {
		return err.(*Error).WithField("id")
	}
	return validateNamed(g.Name, g.Description)
}

const PrefixAPICredential = "apic"

const MaxUsageReports = 4096

type SuspensionReason string

const SuspendedByOperator SuspensionReason = "customer_suspended"

const SuspendedOverQuota SuspensionReason = "quota_exceeded"

func (r SuspensionReason) Valid() bool { return r == SuspendedByOperator || r == SuspendedOverQuota }

type ServiceUsage struct {
	ServiceID string `json:"service_id"`
	Requests  uint64 `json:"requests"`
	Bytes     uint64 `json:"bytes"`
}

func validateUsageReports(us []ServiceUsage) error {
	if len(us) > MaxUsageReports {
		return Errorf(CodeInvalidArgument, "at most %d usage reports", MaxUsageReports).WithField("usage")
	}
	seen := map[string]bool{}
	for i, u := range us {
		f := fmt.Sprintf("usage[%d].service_id", i)
		if err := ValidateID(u.ServiceID, PrefixService); err != nil {
			return err.(*Error).WithField(f)
		}
		if seen[u.ServiceID] {
			return NewError(CodeInvalidArgument, "duplicate service").WithField(f)
		}
		seen[u.ServiceID] = true
	}
	return nil
}

const PrefixDNSDomain = "dnsd"

func init() { idPrefixes[PrefixDNSDomain] = true }

const MaxDNSDomains = 1000

const MaxNameserverZoneSize = 16 << 20

type DNSBackend string

const DNSBackendEridian DNSBackend = "eridian"

const DNSBackendProvider DNSBackend = "provider"

func (b DNSBackend) Valid() bool { return b == DNSBackendEridian || b == DNSBackendProvider }

type RecordOwner string

const OwnerUser RecordOwner = "user"

const OwnerZone RecordOwner = "zone"

const OwnerACME RecordOwner = "acme"

const OwnerSystem RecordOwner = "system"

const OwnerNameserver RecordOwner = "nameserver"

func (o RecordOwner) Valid() bool {
	return o == "" || o == OwnerUser || o == OwnerZone || o == OwnerACME || o == OwnerSystem || o == OwnerNameserver
}

func (o RecordOwner) Editable() bool { return o == "" || o == OwnerUser }

type DNSRecordSet struct {
	Name string     `json:"name"`
	Type RecordType `json:"type"`

	TTL int `json:"ttl,omitempty"`

	Values []string `json:"values"`

	Owner    RecordOwner `json:"owner,omitempty"`
	OwnerRef string      `json:"owner_ref,omitempty"`

	Proxied *bool `json:"proxied,omitempty"`

	Version string `json:"version,omitempty"`

	ReadOnly       bool       `json:"read_only,omitempty"`
	ReadOnlyReason string     `json:"read_only_reason,omitempty"`
	UpdatedAt      *time.Time `json:"updated_at,omitempty"`
}

func (r *DNSRecordSet) Key() string { return RecordKey(r.Name, r.Type) }

func RecordKey(name string, t RecordType) string { return name + "/" + string(t) }

type DNSRecordList struct {
	Schema   string         `json:"schema"`
	DomainID string         `json:"domain_id"`
	Domain   string         `json:"domain"`
	Backend  DNSBackend     `json:"backend"`
	Revision uint64         `json:"revision"`
	Serial   uint32         `json:"serial,omitempty"`
	Items    []DNSRecordSet `json:"items"`
	ReadAt   *time.Time     `json:"read_at,omitempty"`
	Warnings []DNSWarning   `json:"warnings,omitempty"`
}

type DNSWarning struct {
	Code    string     `json:"code"`
	Name    string     `json:"name,omitempty"`
	Type    RecordType `json:"type,omitempty"`
	Message string     `json:"message"`
}

type NameserverDomainState string

const NodeKeyNameserverEnabled = "nameserver.enabled"

const NodeKeyNameserverPublicName = "nameserver.public_name"

const NodeKeyNameserverListen = "nameserver.listen"

const SettingsSectionNameserver = "nameserver"

func NameserverSettingKeys() []SettingKey {
	node := func(k SettingKey) SettingKey {
		k.Scope, k.AppliesTo, k.Section = SettingsScopeNode, SettingsAppliesNodes, SettingsSectionNameserver
		return k
	}
	return []SettingKey{
		node(SettingKey{Key: NodeKeyNameserverEnabled, Title: "Nameserver",
			Help: "Answer DNS queries for the hosted domains this server is assigned to (UDP and TCP).",
			Type: SettingBool, Default: json.RawMessage(`false`)}),
		node(SettingKey{Key: NodeKeyNameserverPublicName, Title: "Nameserver name",
			Help: "The name registrars and NS records use for this server, such as ns1.example.com. Set it per server; it must resolve to the server's public address. Not set: the automatic name (ns1, ns2, ... in the cluster setting dns.nameserver_domain), if that is on.",
			Type: SettingString, Default: json.RawMessage(`""`), MaxLen: MaxDNSNameLen}),
		node(SettingKey{Key: NodeKeyNameserverListen, Title: "Nameserver listener",
			Help: "host:port the nameserver listens on, UDP and TCP. Public nameservers must be reached on port 53.",
			Type: SettingString, Default: json.RawMessage(`":53"`), MaxLen: 255}),
	}
}

func IsNameserverKey(key string) bool { return strings.HasPrefix(key, "nameserver.") }

func CheckNameserverValue(key string, raw json.RawMessage) (json.RawMessage, error) {
	var k *SettingKey
	for _, c := range NameserverSettingKeys() {
		if c.Key == key {
			k = &c
			break
		}
	}
	if k == nil {
		return nil, Errorf(CodeInvalidArgument, "unknown nameserver setting %q", key).WithField("values." + key)
	}
	c, err := k.CheckValue(raw)
	if err != nil {
		return nil, err
	}
	var s string
	switch key {
	case NodeKeyNameserverPublicName:
		_ = json.Unmarshal(c, &s)
		if s == "" {
			return c, nil
		}
		n, err := NormalizeDNSName(s, NameHost)
		if err != nil || !strings.Contains(n, ".") {
			return nil, NewError(CodeInvalidArgument, "must be a host name such as ns1.example.com").WithField("values." + key)
		}
		b, _ := json.Marshal(n)
		return b, nil
	case NodeKeyNameserverListen:
		_ = json.Unmarshal(c, &s)
		if err := ValidateListenAddress(s, false); err != nil {
			return nil, NewError(CodeInvalidArgument, "must be host:port").WithField("values." + key)
		}
	}
	return c, nil
}

type NodeNameserver struct {
	Listen     string `json:"listen"`
	PublicName string `json:"public_name,omitempty"`

	Domains []NodeDNSDomain `json:"domains,omitempty"`
}

type NodeDNSDomain struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Serial uint32 `json:"serial"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

func (n *NodeNameserver) Validate() error {
	if err := ValidateListenAddress(n.Listen, false); err != nil {
		return err.(*Error).WithField("nameserver.listen")
	}
	if n.PublicName != "" {
		if err := ValidateDNSName(n.PublicName, NameHost); err != nil {
			return err.(*Error).WithField("nameserver.public_name")
		}
	}
	if len(n.Domains) > MaxDNSDomains {
		return Errorf(CodeInvalidArgument, "at most %d domains", MaxDNSDomains).WithField("nameserver.domains")
	}
	for i, d := range n.Domains {
		f := indexed("nameserver.domains", i)
		if err := ValidateID(d.ID, PrefixDNSDomain); err != nil || (i > 0 && n.Domains[i-1].ID >= d.ID) {
			return NewError(CodeInvalidArgument, "invalid, duplicate or unsorted domain id").WithField(f + ".id")
		}
		if err := ValidateDNSName(d.Name, NameHost); err != nil {
			return err.(*Error).WithField(f + ".name")
		}
		if !ValidSHA256Hex(d.SHA256) {
			return NewError(CodeInvalidArgument, "sha256 must be 64 lowercase hex digits").WithField(f + ".sha256")
		}
		if d.Size <= 0 || d.Size > MaxNameserverZoneSize {
			return Errorf(CodeInvalidArgument, "size must be 1..%d bytes", MaxNameserverZoneSize).WithField(f + ".size")
		}
	}
	return nil
}

type NameserverCounters struct {
	Queries   uint64 `json:"queries"`
	NoError   uint64 `json:"noerror"`
	NXDomain  uint64 `json:"nxdomain"`
	Refused   uint64 `json:"refused"`
	ServFail  uint64 `json:"servfail"`
	Truncated uint64 `json:"truncated"`
	TCP       uint64 `json:"tcp"`
	Dropped   uint64 `json:"dropped,omitempty"`
}

type NameserverDomainReport struct {
	ID       string                `json:"id"`
	Serial   uint32                `json:"serial,omitempty"`
	SHA256   string                `json:"sha256,omitempty"`
	State    NameserverDomainState `json:"state"`
	Error    string                `json:"error,omitempty"`
	LoadedAt *time.Time            `json:"loaded_at,omitempty"`
}

type NameserverReport struct {
	Features []string `json:"features"`

	Listening bool                     `json:"listening"`
	Listen    string                   `json:"listen,omitempty"`
	Domains   []NameserverDomainReport `json:"domains,omitempty"`
	Counters  NameserverCounters       `json:"counters"`

	LastError   string     `json:"last_error,omitempty"`
	LastErrorAt *time.Time `json:"last_error_at,omitempty"`
}

func (r *NameserverReport) Has(f string) bool { return r != nil && slices.Contains(r.Features, f) }

func (r *NameserverReport) validate() error {
	if len(r.Features) > maxFeatureNames {
		return Errorf(CodeInvalidArgument, "at most %d features", maxFeatureNames).WithField("nameserver.features")
	}
	for i, f := range r.Features {
		if !featureNameRe.MatchString(f) || slices.Contains(r.Features[:i], f) {
			return Errorf(CodeInvalidArgument, "invalid or duplicate feature %q", f).WithField(indexed("nameserver.features", i))
		}
	}
	if r.Listen != "" {
		if err := ValidateListenAddress(r.Listen, false); err != nil {
			return err.(*Error).WithField("nameserver.listen")
		}
	}
	if len(r.Domains) > MaxDNSDomains {
		return Errorf(CodeInvalidArgument, "at most %d domains", MaxDNSDomains).WithField("nameserver.domains")
	}
	for i, d := range r.Domains {
		f := indexed("nameserver.domains", i)
		if ValidateID(d.ID, PrefixDNSDomain) != nil || slices.ContainsFunc(r.Domains[:i], func(o NameserverDomainReport) bool { return o.ID == d.ID }) {
			return NewError(CodeInvalidArgument, "invalid or duplicate domain id").WithField(f + ".id")
		}
		if d.SHA256 != "" && !ValidSHA256Hex(d.SHA256) {
			return NewError(CodeInvalidArgument, "sha256 must be 64 lowercase hex digits").WithField(f + ".sha256")
		}
		if !featureNameRe.MatchString(string(d.State)) {
			return NewError(CodeInvalidArgument, "malformed state").WithField(f + ".state")
		}
		if !validText(d.Error, maxMessageLen) {
			return Errorf(CodeInvalidArgument, "error must be at most %d printable bytes", maxMessageLen).WithField(f + ".error")
		}
	}
	if !validText(r.LastError, maxMessageLen) {
		return Errorf(CodeInvalidArgument, "last_error must be at most %d printable bytes", maxMessageLen).WithField("nameserver.last_error")
	}
	return nil
}

const MaxDNSNameLen = 253

const MaxDNSLabelLen = 63

type RecordType string

const RecordA RecordType = "A"

const RecordAAAA RecordType = "AAAA"

const RecordCNAME RecordType = "CNAME"

const RecordMX RecordType = "MX"

const RecordTXT RecordType = "TXT"

const RecordNS RecordType = "NS"

const RecordSRV RecordType = "SRV"

const RecordCAA RecordType = "CAA"

const RecordALIAS RecordType = "ALIAS"

func RecordTypes() []RecordType {
	return []RecordType{RecordA, RecordAAAA, RecordCNAME, RecordALIAS, RecordMX, RecordTXT, RecordNS, RecordSRV, RecordCAA}
}

func (t RecordType) Valid() bool { return slices.Contains(RecordTypes(), t) }

type NameRule int

const (
	NameHost NameRule = iota

	NameTarget

	NameOwner
)

func ToASCIIName(s string) (string, error) {
	s = strings.TrimSuffix(strings.TrimSpace(s), ".")
	if s == "" {
		return "", nil
	}
	labels := strings.Split(s, ".")
	for i, l := range labels {
		ascii := true
		for j := 0; j < len(l); j++ {
			if l[j] >= utf8.RuneSelf {
				ascii = false
				break
			}
		}
		if ascii {
			labels[i] = strings.ToLower(l)
			continue
		}
		if !utf8.ValidString(l) {
			return "", Errorf(CodeInvalidArgument, "label %q is not valid UTF-8", l)
		}
		var b strings.Builder
		for _, r := range l {
			r = unicode.ToLower(r)
			if !uLabelRune(r) {
				return "", Errorf(CodeInvalidArgument, "label %q has the character %q, which domain names cannot have", l, r)
			}
			b.WriteRune(r)
		}
		enc, err := punyEncode(b.String())
		if err != nil {
			return "", Errorf(CodeInvalidArgument, "label %q cannot be encoded: %v", l, err)
		}
		labels[i] = "xn--" + enc
	}
	return strings.Join(labels, "."), nil
}

func uLabelRune(r rune) bool {
	return r == '-' || unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Mc, r)
}

func validALabel(s string) bool {
	u, err := punyDecode(s)
	if err != nil {
		return false
	}
	for _, r := range u {
		if !uLabelRune(r) || unicode.ToLower(r) != r {
			return false
		}
	}
	return true
}

func ValidateDNSName(n string, rule NameRule) error {
	if n == "" {
		return NewError(CodeInvalidArgument, "name required")
	}
	if len(n) > MaxDNSNameLen {
		return Errorf(CodeInvalidArgument, "name %q is longer than %d characters", n, MaxDNSNameLen)
	}
	labels := strings.Split(n, ".")
	for i, l := range labels {
		if l == "" {
			return Errorf(CodeInvalidArgument, "name %q has an empty label", n)
		}
		if len(l) > MaxDNSLabelLen {
			return Errorf(CodeInvalidArgument, "label %q of %q is longer than %d characters", l, n, MaxDNSLabelLen)
		}
		if l == "*" {
			if rule != NameOwner || i != 0 {
				return Errorf(CodeInvalidArgument, "%q: a wildcard must be the whole first label of a record name", n)
			}
			continue
		}
		for j := 0; j < len(l); j++ {
			c := l[j]
			switch {
			case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-':
			case c == '_' && rule != NameHost:
			case c >= 'A' && c <= 'Z':
				return Errorf(CodeInvalidArgument, "name %q must be lowercase", n)
			default:
				return Errorf(CodeInvalidArgument, "name %q has the character %q (letters, digits and hyphens only)", n, string(c))
			}
		}
		if l[0] == '-' || l[len(l)-1] == '-' {
			return Errorf(CodeInvalidArgument, "label %q of %q must not start or end with a hyphen", l, n)
		}
		if strings.HasPrefix(l, "xn--") && !validALabel(l[4:]) {
			return Errorf(CodeInvalidArgument, "label %q of %q is not a valid internationalized label", l, n)
		}
	}
	if strings.Trim(labels[len(labels)-1], "0123456789") == "" {
		return Errorf(CodeInvalidArgument, "name %q has a numeric last label", n)
	}
	return nil
}

func NormalizeDNSName(s string, rule NameRule) (string, error) {
	n, err := ToASCIIName(s)
	if err != nil {
		return "", err
	}
	return n, ValidateDNSName(n, rule)
}

const punyBase = 36

const punyTMin = 1

const punyTMax = 26

const punySkew = 38

const punyDamp = 700

const punyInitialBias = 72

const punyInitialN = 128

func punyAdapt(delta, numPoints int, first bool) int {
	if first {
		delta /= punyDamp
	} else {
		delta /= 2
	}
	delta += delta / numPoints
	k := 0
	for delta > ((punyBase-punyTMin)*punyTMax)/2 {
		delta /= punyBase - punyTMin
		k += punyBase
	}
	return k + (punyBase-punyTMin+1)*delta/(delta+punySkew)
}

func punyDigit(d int) byte {
	if d < 26 {
		return byte('a' + d)
	}
	return byte('0' + d - 26)
}

func punyEncode(s string) (string, error) {
	rs := []rune(s)
	var out []byte
	for _, r := range rs {
		if r < 0x80 {
			out = append(out, byte(r))
		}
	}
	b := len(out)
	h := b
	if b > 0 {
		out = append(out, '-')
	}
	n, delta, bias := punyInitialN, 0, punyInitialBias
	for h < len(rs) {
		m := math.MaxInt32
		for _, r := range rs {
			if int(r) >= n && int(r) < m {
				m = int(r)
			}
		}
		if (m - n) > (math.MaxInt32-delta)/(h+1) {
			return "", fmt.Errorf("overflow")
		}
		delta += (m - n) * (h + 1)
		n = m
		for _, r := range rs {
			if int(r) < n {
				delta++
			}
			if int(r) == n {
				q := delta
				for k := punyBase; ; k += punyBase {
					t := k - bias
					if t < punyTMin {
						t = punyTMin
					} else if t > punyTMax {
						t = punyTMax
					}
					if q < t {
						break
					}
					out = append(out, punyDigit(t+(q-t)%(punyBase-t)))
					q = (q - t) / (punyBase - t)
				}
				out = append(out, punyDigit(q))
				bias = punyAdapt(delta, h+1, h == b)
				delta = 0
				h++
			}
		}
		delta++
		n++
	}
	return string(out), nil
}

func punyDecode(s string) (string, error) {
	if s == "" {
		return "", fmt.Errorf("empty")
	}
	var out []rune
	pos := 0
	if i := strings.LastIndexByte(s, '-'); i >= 0 {
		for _, c := range s[:i] {
			if c >= 0x80 {
				return "", fmt.Errorf("non-ASCII basic code point")
			}
			out = append(out, c)
		}
		pos = i + 1
	}
	n, i, bias := punyInitialN, 0, punyInitialBias
	for pos < len(s) {
		oldi, w := i, 1
		for k := punyBase; ; k += punyBase {
			if pos >= len(s) {
				return "", fmt.Errorf("truncated")
			}
			c := s[pos]
			pos++
			var digit int
			switch {
			case c >= 'a' && c <= 'z':
				digit = int(c - 'a')
			case c >= '0' && c <= '9':
				digit = int(c-'0') + 26
			default:
				return "", fmt.Errorf("bad digit %q", c)
			}
			if digit > (math.MaxInt32-i)/w {
				return "", fmt.Errorf("overflow")
			}
			i += digit * w
			t := k - bias
			if t < punyTMin {
				t = punyTMin
			} else if t > punyTMax {
				t = punyTMax
			}
			if digit < t {
				break
			}
			if w > math.MaxInt32/(punyBase-t) {
				return "", fmt.Errorf("overflow")
			}
			w *= punyBase - t
		}
		bias = punyAdapt(i-oldi, len(out)+1, oldi == 0)
		if i/(len(out)+1) > math.MaxInt32-n {
			return "", fmt.Errorf("overflow")
		}
		n += i / (len(out) + 1)
		i %= len(out) + 1
		if n > utf8.MaxRune || (n >= 0xd800 && n <= 0xdfff) {
			return "", fmt.Errorf("invalid code point")
		}
		out = slices.Insert(out, i, rune(n))
		i++
	}

	u := string(out)
	if enc, err := punyEncode(u); err != nil || enc != s {
		return "", fmt.Errorf("not canonical")
	}
	ascii := true
	for _, r := range out {
		if r >= 0x80 {
			ascii = false
		}
	}
	if ascii {
		return "", fmt.Errorf("no non-ASCII character")
	}
	return u, nil
}

const maxFeatureNames = 64

const MaxNodeURLKeys = 2000

const FeatureUnreadable EdgeFeature = "unreadable_settings"

var featureNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

func validateFeatureNames(l []EdgeFeature, field string) error {
	if len(l) > maxFeatureNames {
		return Errorf(CodeInvalidArgument, "at most %d features", maxFeatureNames).WithField(field)
	}
	seen := map[EdgeFeature]bool{}
	for i, f := range l {
		if !featureNameRe.MatchString(string(f)) || seen[f] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate feature %q", f).WithField(indexed(field, i))
		}
		seen[f] = true
	}
	return nil
}

func indexed(field string, i int) string { return fmt.Sprintf("%s[%d]", field, i) }

type EdgeReport struct {
	Features []EdgeFeature `json:"features"`

	GeoIPSHA256 string `json:"geoip_sha256,omitempty"`

	LogDropped uint64 `json:"log_dropped,omitempty"`
}

func (r *EdgeReport) Has(f EdgeFeature) bool { return slices.Contains(r.Features, f) }

func (r *EdgeReport) validate() error {
	if err := validateFeatureNames(r.Features, "edge.features"); err != nil {
		return err
	}
	if r.GeoIPSHA256 != "" && !ValidSHA256Hex(r.GeoIPSHA256) {
		return NewError(CodeInvalidArgument, "geoip_sha256 must be 64 lowercase hex digits").WithField("edge.geoip_sha256")
	}
	return nil
}

type LookupReport struct {
	Features []EdgeFeature `json:"features"`
}

func (r *LookupReport) Has(f EdgeFeature) bool { return slices.Contains(r.Features, f) }

type NodeURLKey struct {
	ID       string `json:"id"`
	Revision uint64 `json:"revision"`
}

func validateNodeURLKeys(keys []NodeURLKey) error {
	if len(keys) > MaxNodeURLKeys {
		return Errorf(CodeInvalidArgument, "at most %d signing keys", MaxNodeURLKeys).WithField("url_keys")
	}
	seen := map[string]bool{}
	for i, k := range keys {
		if ValidateID(k.ID, PrefixStoredCredential) != nil || seen[k.ID] {
			return NewError(CodeInvalidArgument, "invalid or duplicate signing key").WithField(indexed("url_keys", i) + ".id")
		}
		if k.Revision == 0 {
			return NewError(CodeInvalidArgument, "revision starts at 1").WithField(indexed("url_keys", i) + ".revision")
		}
		seen[k.ID] = true
	}
	return nil
}

func (s *NodeService) Needs() []EdgeFeature {
	if len(s.Requires) == 0 && s.SignedURLs == nil && s.Access == nil && len(s.GuardedPrefixes) == 0 {
		return nil
	}
	out := slices.Clone(s.Requires)
	own := s.Protections()
	if len(s.GuardedPrefixes) > 0 {
		own = append(own, FeatureGuardedPrefixes)
	}
	for _, f := range own {
		if !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

func validateEdgeDelivery(s *NodeService) error {

	if err := validateFeatureNames(s.Requires, "requires"); err != nil {
		return err
	}
	for i, p := range s.GuardedPrefixes {
		if err := ValidatePathPrefix(p); err != nil {
			return err.(*Error).WithField(indexed("guarded_prefixes", i))
		}
	}
	return nil
}

type nodeServiceJSON NodeService

func (s *NodeService) UnmarshalJSON(b []byte) error {
	v := nodeServiceJSON(*s)
	err := json.Unmarshal(b, &v)
	if te := (*json.UnmarshalTypeError)(nil); errors.As(err, &te) {
		var base nodeServiceJSON
		if rest, cut := withoutEdgeSettings(b); cut && json.Unmarshal(rest, &base) == nil {
			base.Requires = []EdgeFeature{FeatureUnreadable}
			v, err = base, nil
		}
	}
	if err != nil {
		return err
	}
	*s = NodeService(v)
	return nil
}

func withoutEdgeSettings(b []byte) ([]byte, bool) {
	settings := jsonFields(reflect.TypeFor[EdgeFeatures]())
	keep := func(ms []jsonMember, drop func(key string) bool) ([]byte, bool) {
		out, cut := []byte{'{'}, false
		for _, m := range ms {
			if drop(strings.ToLower(m.key)) {
				cut = true
				continue
			}
			if len(out) > 1 {
				out = append(out, ',')
			}
			k, _ := json.Marshal(m.key)
			out = append(append(append(out, k...), ':'), m.value...)
		}
		return append(out, '}'), cut
	}
	ms, cutCache := jsonMembers(b), false
	for i, m := range ms {
		if strings.EqualFold(m.key, "cache") && bytes.HasPrefix(m.value, []byte("{")) {
			v, cut := keep(jsonMembers(m.value), func(k string) bool { return k == "negative" })
			ms[i].value, cutCache = v, cutCache || cut
		}
	}
	out, cut := keep(ms, func(k string) bool {
		_, setting := settings[k]
		return setting || k == "requires" || k == "guarded_prefixes"
	})
	return out, cut || cutCache
}

type snapshotJSON ClusterSnapshot

func (s ClusterSnapshot) MarshalJSON() ([]byte, error) {
	guarded := func(sv NodeService) bool { return len(sv.Needs()) > 0 }
	if slices.ContainsFunc(s.Services, guarded) {
		all := s.Services
		s.Services, s.GuardedServices = nil, nil
		for _, sv := range all {
			if guarded(sv) {
				s.GuardedServices = append(s.GuardedServices, sv)
			} else {
				s.Services = append(s.Services, sv)
			}
		}
	}
	return json.Marshal(snapshotJSON(s))
}

func (s *ClusterSnapshot) UnmarshalJSON(b []byte) error {
	var w snapshotJSON
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	if len(w.GuardedServices) > 0 {
		w.Services = append(w.Services, w.GuardedServices...)
		slices.SortStableFunc(w.Services, func(a, b NodeService) int { return strings.Compare(a.ServiceID, b.ServiceID) })
	}
	w.GuardedServices = nil
	*s = ClusterSnapshot(w)
	return nil
}

type EdgeFeature string

const FeatureCompression EdgeFeature = "compression"

const FeatureHeaders EdgeFeature = "headers"

const FeatureCORS EdgeFeature = "cors"

const FeatureNegativeCache EdgeFeature = "negative_cache"

const FeaturePathRules EdgeFeature = "path_rules"

const FeatureRateLimit EdgeFeature = "rate_limit"

const FeatureAccessLog EdgeFeature = "access_log"

const FeatureSignedURLs EdgeFeature = "signed_urls"

const FeatureAccessRules EdgeFeature = "access_rules"

const FeatureCountryRules EdgeFeature = "country_rules"

const FeatureGuardedPrefixes EdgeFeature = "guarded_prefixes"

func (f EdgeFeature) Protecting() bool {
	switch f {
	case FeatureSignedURLs, FeatureAccessRules, FeatureCountryRules, FeatureGuardedPrefixes:
		return true
	}
	return false
}

func (f EdgeFeature) Text() string {
	switch f {
	case FeatureSignedURLs:
		return "signed URLs"
	case FeatureAccessRules:
		return "IP rules"
	case FeatureCountryRules:
		return "country rules"
	case FeatureGuardedPrefixes:
		return "protected paths of other services"
	case FeatureCompression:
		return "compression"
	case FeatureHeaders:
		return "response header settings"
	case FeatureCORS:
		return "CORS settings"
	case FeatureNegativeCache:
		return "keeping \"not found\" answers"
	case FeaturePathRules:
		return "path rules"
	case FeatureRateLimit:
		return "rate limits"
	case FeatureAccessLog:
		return "access logs"
	}
	return string(f)
}

const MaxEdgeFeaturesBytes = 64 << 10

const MaxHeaderEdits = 32

const MaxHeaderValueLen = 2048

const MaxHSTSMaxAge = 63072000

const MaxCORSOrigins = 32

const MaxCORSHeaders = 32

const DefaultCORSMaxAge = 600

const MaxCORSMaxAge = 86400

const MaxURLKeys = 2

const MinSignedLifetime = 60

const MaxSignedLifetime = 31536000

const DefaultSignedLifetime = 604800

const MaxAccessEntries = 256

const MaxRateLimitRequests = 1000000

const MaxPathRules = 50

const MaxPathRuleNameLen = 64

const MaxPathRulePathLen = 1024

const maxRedirectToLen = 2048

const DefaultRedirectStatus = http.StatusPermanentRedirect

const MaxLogRetentionDays = 90

const DefaultLogRetentionDays = 7

const DefaultLogTotalBytes = 256 << 20

const MinLogTotalBytes = 16 << 20

const MaxLogTotalBytes = 4 << 30

const MaxNegativeTTL = 3600

const MaxNegativeRedirectTTL = 86400

type EdgeFeatures struct {
	Compression *Compression `json:"compression,omitempty"`
	Headers     *HeaderRules `json:"headers,omitempty"`
	CORS        *CORS        `json:"cors,omitempty"`
	SignedURLs  *SignedURLs  `json:"signed_urls,omitempty"`
	Access      *AccessRules `json:"access,omitempty"`
	RateLimit   *RateLimit   `json:"rate_limit,omitempty"`

	Rules     []PathRule `json:"rules,omitempty"`
	AccessLog *AccessLog `json:"access_log,omitempty"`
}

type CompressionMode string

const CompressionOff CompressionMode = "off"

const CompressionGzip CompressionMode = "gzip"

const CompressionGzipBr CompressionMode = "gzip_br"

type Compression struct {
	Mode CompressionMode `json:"mode"`
}

type OriginSecurityMode string

const OriginSecurityDrop OriginSecurityMode = "drop"

const OriginSecurityPass OriginSecurityMode = "pass"

type HeaderRules struct {
	OriginSecurity OriginSecurityMode `json:"origin_security,omitempty"`
	HSTS           *HSTS              `json:"hsts,omitempty"`
	HeaderEdits
}

type HeaderEdits struct {
	Set    []HeaderValue `json:"set,omitempty"`
	Remove []string      `json:"remove,omitempty"`
}

type HeaderValue struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type HSTS struct {
	MaxAgeSeconds     *int `json:"max_age_seconds"`
	IncludeSubdomains bool `json:"include_subdomains,omitempty"`
}

type CORS struct {
	Origins       []string `json:"origins"`
	AllowHeaders  []string `json:"allow_headers,omitempty"`
	ExposeHeaders []string `json:"expose_headers,omitempty"`

	MaxAgeSeconds *int `json:"max_age_seconds,omitempty"`
}

type SignedURLs struct {
	KeyIDs             []string `json:"key_ids"`
	MaxLifetimeSeconds int      `json:"max_lifetime_seconds,omitempty"`
}

type UnknownCountryMode string

const UnknownCountryDeny UnknownCountryMode = "deny"

const UnknownCountryAllow UnknownCountryMode = "allow"

type AccessRules struct {
	DenyIPs        []string `json:"deny_ips,omitempty"`
	AllowIPs       []string `json:"allow_ips,omitempty"`
	AllowCountries []string `json:"allow_countries,omitempty"`
	DenyCountries  []string `json:"deny_countries,omitempty"`

	UnknownCountry UnknownCountryMode `json:"unknown_country,omitempty"`
}

func (a *AccessRules) Countries() bool {
	return a != nil && len(a.AllowCountries)+len(a.DenyCountries) > 0
}

func (a *AccessRules) IPs() bool { return a != nil && len(a.AllowIPs)+len(a.DenyIPs) > 0 }

type RateLimit struct {
	Requests      int `json:"requests"`
	WindowSeconds int `json:"window_seconds"`
}

type PathMatchKind string

const PathMatchPrefix PathMatchKind = "prefix"

const PathMatchSuffix PathMatchKind = "suffix"

const PathMatchExact PathMatchKind = "exact"

type PathRule struct {
	Name     string        `json:"name"`
	Match    PathMatch     `json:"match"`
	Redirect *PathRedirect `json:"redirect,omitempty"`
	Cache    *PathCache    `json:"cache,omitempty"`
	Headers  *HeaderEdits  `json:"headers,omitempty"`
}

type PathMatch struct {
	Kind PathMatchKind `json:"kind"`
	Path string        `json:"path"`
}

type PathRedirect struct {
	To     string `json:"to"`
	Status int    `json:"status,omitempty"`

	KeepRest  bool `json:"keep_rest,omitempty"`
	KeepQuery bool `json:"keep_query,omitempty"`
}

type PathCacheMode string

const PathCacheBypass PathCacheMode = "bypass"

const PathCacheTTL PathCacheMode = "ttl"

type PathCache struct {
	Mode       PathCacheMode `json:"mode"`
	TTLSeconds int           `json:"ttl_seconds,omitempty"`
}

type LogClientIP string

const LogClientIPFull LogClientIP = "full"

const LogClientIPTruncated LogClientIP = "truncated"

const LogClientIPNone LogClientIP = "none"

type AccessLog struct {
	Enabled       bool        `json:"enabled"`
	ClientIP      LogClientIP `json:"client_ip,omitempty"`
	RetentionDays int         `json:"retention_days,omitempty"`
	MaxTotalBytes int64       `json:"max_total_bytes,omitempty"`
}

type NegativeCache struct {
	NotFoundTTLSeconds int `json:"not_found_ttl_seconds,omitempty"`
	RedirectTTLSeconds int `json:"redirect_ttl_seconds,omitempty"`
}

func UsedEdgeFeatures(f *EdgeFeatures, c *CachePolicy) []EdgeFeature {
	var out []EdgeFeature
	add := func(on bool, x EdgeFeature) {
		if on {
			out = append(out, x)
		}
	}
	add(f.SignedURLs != nil, FeatureSignedURLs)
	add(f.Access.IPs(), FeatureAccessRules)
	add(f.Access.Countries(), FeatureCountryRules)
	add(f.Compression != nil && f.Compression.Mode != CompressionOff, FeatureCompression)
	add(f.Headers != nil, FeatureHeaders)
	add(f.CORS != nil, FeatureCORS)
	add(c != nil && c.Negative != nil, FeatureNegativeCache)
	add(len(f.Rules) > 0, FeaturePathRules)
	add(f.RateLimit != nil, FeatureRateLimit)
	add(f.AccessLog != nil && f.AccessLog.Enabled, FeatureAccessLog)
	return out
}

func (f *EdgeFeatures) Protections() []EdgeFeature {
	if f.SignedURLs == nil && f.Access == nil {
		return nil
	}
	return slices.DeleteFunc(UsedEdgeFeatures(f, nil), func(x EdgeFeature) bool { return !x.Protecting() })
}

func (f *EdgeFeatures) EdgeFeatureField(x EdgeFeature) string {
	switch x {
	case FeatureNegativeCache:
		return "cache.negative"
	case FeaturePathRules:
		return "rules"
	case FeatureGuardedPrefixes:
		return "path_prefix"
	case FeatureAccessRules:
		if f.Access != nil && len(f.Access.DenyIPs) == 0 {
			return "access.allow_ips"
		}
		return "access.deny_ips"
	case FeatureCountryRules:
		if f.Access != nil && len(f.Access.AllowCountries) == 0 {
			return "access.deny_countries"
		}
		return "access.allow_countries"
	}
	return string(x)
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func (h HeaderEdits) clone() HeaderEdits {
	return HeaderEdits{Set: slices.Clone(h.Set), Remove: slices.Clone(h.Remove)}
}

func (f EdgeFeatures) CloneFeatures() EdgeFeatures {
	out := EdgeFeatures{Compression: clonePtr(f.Compression), Headers: clonePtr(f.Headers), CORS: f.CORS.Clone(),
		SignedURLs: clonePtr(f.SignedURLs), Access: clonePtr(f.Access), RateLimit: clonePtr(f.RateLimit),
		Rules: slices.Clone(f.Rules), AccessLog: clonePtr(f.AccessLog)}
	if h := out.Headers; h != nil {
		h.HeaderEdits = h.HeaderEdits.clone()
		if h.HSTS = clonePtr(h.HSTS); h.HSTS != nil {
			h.HSTS.MaxAgeSeconds = clonePtr(h.HSTS.MaxAgeSeconds)
		}
	}
	if s := out.SignedURLs; s != nil {
		s.KeyIDs = slices.Clone(s.KeyIDs)
	}
	if a := out.Access; a != nil {
		a.DenyIPs, a.AllowIPs = slices.Clone(a.DenyIPs), slices.Clone(a.AllowIPs)
		a.AllowCountries, a.DenyCountries = slices.Clone(a.AllowCountries), slices.Clone(a.DenyCountries)
	}
	for i := range out.Rules {
		r := &out.Rules[i]
		r.Redirect, r.Cache = clonePtr(r.Redirect), clonePtr(r.Cache)
		if r.Headers != nil {
			h := r.Headers.clone()
			r.Headers = &h
		}
	}
	return out
}

func (c *CORS) Clone() *CORS {
	out := clonePtr(c)
	if out != nil {
		out.Origins, out.AllowHeaders, out.ExposeHeaders = slices.Clone(c.Origins), slices.Clone(c.AllowHeaders), slices.Clone(c.ExposeHeaders)
		out.MaxAgeSeconds = clonePtr(c.MaxAgeSeconds)
	}
	return out
}

func emptyToNil[T any](l []T) []T {
	if len(l) == 0 {
		return nil
	}
	return l
}

func (h HeaderEdits) empty() bool { return len(h.Set)+len(h.Remove) == 0 }

func (h *HeaderEdits) normalize() {
	h.Set, h.Remove = emptyToNil(h.Set), emptyToNil(h.Remove)
	for i := range h.Set {
		h.Set[i].Name = http.CanonicalHeaderKey(strings.TrimSpace(h.Set[i].Name))
	}
	canonicalHeaders(h.Remove)
}

func canonicalHeaders(l []string) {
	for i := range l {
		l[i] = http.CanonicalHeaderKey(strings.TrimSpace(l[i]))
	}
}

func (f EdgeFeatures) normalized() EdgeFeatures {
	n := f.CloneFeatures()
	if c := n.Compression; c != nil && c.Mode == "" {
		n.Compression = nil
	}
	if h := n.Headers; h != nil {
		h.normalize()
		if h.OriginSecurity == "" && h.HSTS == nil && h.empty() {
			n.Headers = nil
		} else if h.OriginSecurity == "" {
			h.OriginSecurity = OriginSecurityDrop
		}
	}
	if c := n.CORS; c != nil {
		c.AllowHeaders, c.ExposeHeaders = emptyToNil(c.AllowHeaders), emptyToNil(c.ExposeHeaders)
		canonicalHeaders(c.AllowHeaders)
		canonicalHeaders(c.ExposeHeaders)
		if c.MaxAgeSeconds == nil {
			d := DefaultCORSMaxAge
			c.MaxAgeSeconds = &d
		}
	}
	if s := n.SignedURLs; s != nil && s.MaxLifetimeSeconds == 0 {
		s.MaxLifetimeSeconds = DefaultSignedLifetime
	}
	if a := n.Access; a != nil {

		a.DenyIPs, a.DenyCountries = emptyToNil(a.DenyIPs), emptyToNil(a.DenyCountries)
		for _, l := range [][]string{a.DenyIPs, a.AllowIPs} {
			for i := range l {
				if p, err := ParseAccessIP(l[i]); err == nil {
					l[i] = accessIPText(p)
				}
			}
		}
		for _, l := range [][]string{a.AllowCountries, a.DenyCountries} {
			for i := range l {
				l[i] = strings.ToUpper(strings.TrimSpace(l[i]))
			}
		}
		switch {
		case !a.IPs() && !a.Countries() && a.UnknownCountry == "" && a.emptyAllow() == nil:
			n.Access = nil
		case a.UnknownCountry == "" && len(a.AllowCountries) > 0:
			a.UnknownCountry = UnknownCountryDeny
		case a.UnknownCountry == "" && len(a.DenyCountries) > 0:
			a.UnknownCountry = UnknownCountryAllow
		}
	}
	n.Rules = emptyToNil(n.Rules)
	for i := range n.Rules {
		r := &n.Rules[i]
		if r.Redirect != nil && r.Redirect.Status == 0 {
			r.Redirect.Status = DefaultRedirectStatus
		}
		if r.Headers != nil {
			if r.Headers.normalize(); r.Headers.empty() {
				r.Headers = nil
			}
		}
	}
	if l := n.AccessLog; l != nil {
		if *l == (AccessLog{}) {
			n.AccessLog = nil
		} else {
			if l.ClientIP == "" {
				l.ClientIP = LogClientIPTruncated
			}
			if l.RetentionDays == 0 {
				l.RetentionDays = DefaultLogRetentionDays
			}
			if l.MaxTotalBytes == 0 {
				l.MaxTotalBytes = DefaultLogTotalBytes
			}
		}
	}
	return n
}

func ParseAccessIP(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	bad := func() (netip.Prefix, error) {
		return netip.Prefix{}, Errorf(CodeInvalidArgument, "%q is not an IP address or CIDR block such as 203.0.113.0/24", s)
	}
	if !strings.Contains(s, "/") {
		a, err := netip.ParseAddr(s)
		if err != nil || a.Zone() != "" {
			return bad()
		}
		a = a.Unmap()
		return netip.PrefixFrom(a, a.BitLen()), nil
	}
	p, err := netip.ParsePrefix(s)
	if err != nil {
		return bad()
	}
	if p.Addr().Is4In6() {
		if p.Bits() < 96 {
			return bad()
		}
		p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
	}
	if p.Bits() == 0 {
		return netip.Prefix{}, Errorf(CodeInvalidArgument, "%q covers every address", s)
	}
	return p.Masked(), nil
}

func accessIPText(p netip.Prefix) string {
	if p.IsSingleIP() {
		return p.Addr().String()
	}
	return p.String()
}

func featureErr(field, format string, a ...any) error {
	return Errorf(CodeInvalidArgument, format, a...).WithField(field)
}

func (f *EdgeFeatures) ValidateFeatures(prefix string, listeners []ListenerKind, proxy bool, cache *CachePolicy) error {
	if f.empty() {
		return nil
	}
	if b, err := json.Marshal(f); err != nil || len(b) > MaxEdgeFeaturesBytes {
		return featureErr("rules", "the edge settings of one service may have at most %d bytes as JSON", MaxEdgeFeaturesBytes)
	}
	for _, check := range []func() error{
		f.Compression.Validate,
		func() error { return f.Headers.Validate(listeners, proxy) },
		f.CORS.Validate, f.SignedURLs.Validate, f.Access.Validate, f.RateLimit.Validate,
		func() error { return ValidatePathRules(f.Rules, prefix, cache) },
		f.AccessLog.Validate,
	} {
		if err := check(); err != nil {
			return err
		}
	}
	return nil
}

func (f *EdgeFeatures) empty() bool {
	return f.Compression == nil && f.Headers == nil && f.CORS == nil && f.SignedURLs == nil && f.Access == nil &&
		f.RateLimit == nil && len(f.Rules) == 0 && f.AccessLog == nil
}

func (c *Compression) Validate() error {
	if c == nil || c.Mode == CompressionOff || c.Mode == CompressionGzip || c.Mode == CompressionGzipBr {
		return nil
	}
	return featureErr("compression.mode", "mode must be off, gzip or gzip_br, got %q", c.Mode)
}

var forbiddenHeaders = map[string]string{
	"Connection": "", "Keep-Alive": "", "Proxy-Authenticate": "", "Proxy-Authorization": "", "Proxy-Connection": "", "Te": "",
	"Trailer": "", "Transfer-Encoding": "", "Upgrade": "",
	"Content-Length": "", "Content-Type": "", "Content-Encoding": "", "Content-Range": "", "Accept-Ranges": "", "Etag": "",
	"Last-Modified": "", "Vary": "", "Date": "", "Age": "", "Location": "", "Set-Cookie": "", "Alt-Svc": "", "Www-Authenticate": "",
	"Retry-After": "", "Strict-Transport-Security": "; use headers.hsts",
}

func validateEditName(name, field string) error {
	if !headerTokenRe.MatchString(name) || name != http.CanonicalHeaderKey(name) {
		return featureErr(field, "invalid header name %q", name)
	}
	hint, bad := forbiddenHeaders[name]
	switch {
	case strings.HasPrefix(name, "Access-Control-"):
		hint, bad = "; use cors", true
	case strings.HasPrefix(name, "X-Cache"), strings.HasPrefix(name, "X-Eridian-"):
		bad = true
	}
	if bad {
		return featureErr(field, "header %q cannot be changed here%s", name, hint)
	}
	return nil
}

func (h *HeaderEdits) validate(field string) error {
	if len(h.Set) > MaxHeaderEdits {
		return featureErr(field+".set", "at most %d headers", MaxHeaderEdits)
	}
	if len(h.Remove) > MaxHeaderEdits {
		return featureErr(field+".remove", "at most %d headers", MaxHeaderEdits)
	}
	seen := map[string]bool{}
	for i, x := range h.Set {
		f := indexed(field+".set", i)
		if err := validateEditName(x.Name, f+".name"); err != nil {
			return err
		}
		if seen[x.Name] {
			return featureErr(f+".name", "duplicate header %q", x.Name)
		}
		seen[x.Name] = true
		if x.Value == "" || len(x.Value) > MaxHeaderValueLen || !printableASCII(x.Value) || strings.TrimSpace(x.Value) != x.Value {
			return featureErr(f+".value", "the value must be 1-%d printable ASCII characters without spaces around it", MaxHeaderValueLen)
		}
	}
	clear(seen)
	for i, name := range h.Remove {
		f := indexed(field+".remove", i)
		if err := validateEditName(name, f); err != nil {
			return err
		}
		if name == "X-Content-Type-Options" {
			return featureErr(f, "header %q cannot be removed", name)
		}
		if seen[name] {
			return featureErr(f, "duplicate header %q", name)
		}
		seen[name] = true
	}
	return nil
}

func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func (h *HeaderRules) Validate(listeners []ListenerKind, proxy bool) error {
	if h == nil {
		return nil
	}
	switch h.OriginSecurity {
	case "", OriginSecurityDrop:
	case OriginSecurityPass:
		if !proxy {
			return featureErr("headers.origin_security", "origin_security pass needs a proxy origin")
		}
	default:
		return featureErr("headers.origin_security", "origin_security must be drop or pass, got %q", h.OriginSecurity)
	}
	if s := h.HSTS; s != nil {
		switch {
		case s.MaxAgeSeconds == nil:
			return featureErr("headers.hsts.max_age_seconds", "max_age_seconds is required")
		case *s.MaxAgeSeconds < 0 || *s.MaxAgeSeconds > MaxHSTSMaxAge:
			return featureErr("headers.hsts.max_age_seconds", "max_age_seconds must be 0-%d", MaxHSTSMaxAge)
		case !slices.Contains(listeners, ListenerHTTPS):
			return featureErr("headers.hsts", "hsts needs the https listener")
		}
	}
	return h.HeaderEdits.validate("headers")
}

var originSchemeRe = regexp.MustCompile(`^[a-z][a-z0-9+.-]*$`)

func validateCORSOrigin(o string) error {
	if o == "null" {
		return Errorf(CodeInvalidArgument, "origin null cannot be listed: any page can send it")
	}
	bad := Errorf(CodeInvalidArgument, "origin %q must look like https://app.example.com, in lowercase and without a path", o)
	scheme, host, ok := strings.Cut(o, "://")
	if !ok || !originSchemeRe.MatchString(scheme) || host == "" || len(o) > 512 || !printableASCII(o) || o != strings.ToLower(o) ||
		strings.ContainsAny(host, "/?#@*\\ ") {
		return bad
	}
	u, err := url.Parse(o)
	if err != nil || u.Host != host || u.Hostname() == "" || strings.HasSuffix(host, ":") {
		return bad
	}
	if scheme == "https" && u.Port() == "443" || scheme == "http" && u.Port() == "80" {
		return Errorf(CodeInvalidArgument, "origin %q: leave out the default port, browsers do not send it", o)
	}
	return nil
}

func validateHeaderNames(l []string, field string, max int) error {
	if len(l) > max {
		return featureErr(field, "at most %d headers", max)
	}
	seen := map[string]bool{}
	for i, h := range l {
		if h == "*" || !headerTokenRe.MatchString(h) || seen[h] {
			return featureErr(indexed(field, i), "invalid or duplicate header name %q", h)
		}
		seen[h] = true
	}
	return nil
}

func (c *CORS) Validate() error {
	if c == nil {
		return nil
	}
	if len(c.Origins) == 0 || len(c.Origins) > MaxCORSOrigins {
		return featureErr("cors.origins", "1-%d origins required", MaxCORSOrigins)
	}
	seen := map[string]bool{}
	for i, o := range c.Origins {
		f := indexed("cors.origins", i)
		if o == "*" {
			if len(c.Origins) > 1 {
				return featureErr(f, "* must be the only origin")
			}
			continue
		}
		if err := validateCORSOrigin(o); err != nil {
			return err.(*Error).WithField(f)
		}
		if seen[o] {
			return featureErr(f, "duplicate origin %q", o)
		}
		seen[o] = true
	}
	if err := validateHeaderNames(c.AllowHeaders, "cors.allow_headers", MaxCORSHeaders); err != nil {
		return err
	}
	if err := validateHeaderNames(c.ExposeHeaders, "cors.expose_headers", MaxCORSHeaders); err != nil {
		return err
	}
	if m := c.MaxAgeSeconds; m != nil && (*m < 0 || *m > MaxCORSMaxAge) {
		return featureErr("cors.max_age_seconds", "max_age_seconds must be 0-%d", MaxCORSMaxAge)
	}
	return nil
}

func (s *SignedURLs) Validate() error {
	if s == nil {
		return nil
	}
	if len(s.KeyIDs) == 0 || len(s.KeyIDs) > MaxURLKeys {
		return featureErr("signed_urls.key_ids", "1-%d signing keys required", MaxURLKeys)
	}
	if err := validateIDList(s.KeyIDs, PrefixStoredCredential, "signed_urls.key_ids", MaxURLKeys); err != nil {
		return err
	}
	if s.MaxLifetimeSeconds < MinSignedLifetime || s.MaxLifetimeSeconds > MaxSignedLifetime {
		return featureErr("signed_urls.max_lifetime_seconds", "max_lifetime_seconds must be %d-%d", MinSignedLifetime, MaxSignedLifetime)
	}
	return nil
}

func (a *AccessRules) emptyAllow() error {
	const msg = "an empty allow list is not stored, so it would not protect anything; list who may use the service, or leave the field out"
	switch {
	case a == nil:
	case a.AllowIPs != nil && len(a.AllowIPs) == 0:
		return featureErr("access.allow_ips", msg)
	case a.AllowCountries != nil && len(a.AllowCountries) == 0:
		return featureErr("access.allow_countries", msg)
	}
	return nil
}

func (a *AccessRules) Validate() error {
	if a == nil {
		return nil
	}
	if err := a.emptyAllow(); err != nil {
		return err
	}
	for _, l := range []struct {
		field string
		ips   []string
	}{{"access.deny_ips", a.DenyIPs}, {"access.allow_ips", a.AllowIPs}} {
		if len(l.ips) > MaxAccessEntries {
			return featureErr(l.field, "at most %d entries", MaxAccessEntries)
		}
		seen := map[netip.Prefix]bool{}
		for i, s := range l.ips {
			p, err := ParseAccessIP(s)
			if err != nil {
				return err.(*Error).WithField(indexed(l.field, i))
			}
			if seen[p] {
				return featureErr(indexed(l.field, i), "duplicate entry %q", s)
			}
			seen[p] = true
		}
	}
	for _, l := range []struct {
		field string
		codes []string
	}{{"access.allow_countries", a.AllowCountries}, {"access.deny_countries", a.DenyCountries}} {
		if len(l.codes) > MaxAccessEntries {
			return featureErr(l.field, "at most %d entries", MaxAccessEntries)
		}
		seen := map[string]bool{}
		for i, c := range l.codes {
			if !ValidCountry(c) {
				return featureErr(indexed(l.field, i), "%q is not an ISO 3166-1 alpha-2 country code such as DE", c)
			}
			if seen[c] {
				return featureErr(indexed(l.field, i), "duplicate country %q", c)
			}
			seen[c] = true
		}
	}
	if len(a.AllowCountries) > 0 && len(a.DenyCountries) > 0 {
		return featureErr("access.deny_countries", "use allow_countries or deny_countries, not both")
	}
	switch a.UnknownCountry {
	case "":
		if a.Countries() {
			return featureErr("access.unknown_country", "unknown_country must be deny or allow")
		}
	case UnknownCountryDeny, UnknownCountryAllow:
		if !a.Countries() {
			return featureErr("access.unknown_country", "unknown_country needs allow_countries or deny_countries")
		}
	default:
		return featureErr("access.unknown_country", "unknown_country must be deny or allow, got %q", a.UnknownCountry)
	}
	return nil
}

func (l *RateLimit) Validate() error {
	switch {
	case l == nil:
	case l.Requests < 1 || l.Requests > MaxRateLimitRequests:
		return featureErr("rate_limit.requests", "requests must be 1-%d", MaxRateLimitRequests)
	case l.WindowSeconds != 1 && l.WindowSeconds != 10 && l.WindowSeconds != 60:
		return featureErr("rate_limit.window_seconds", "window_seconds must be 1, 10 or 60")
	}
	return nil
}

func ValidatePathRules(rules []PathRule, prefix string, cache *CachePolicy) error {
	if len(rules) > MaxPathRules {
		return featureErr("rules", "at most %d rules", MaxPathRules)
	}
	names := map[string]bool{}
	for i := range rules {
		r, f := &rules[i], indexed("rules", i)
		if strings.TrimSpace(r.Name) == "" || !validText(r.Name, MaxPathRuleNameLen) {
			return featureErr(f+".name", "name must be 1-%d printable characters", MaxPathRuleNameLen)
		}
		if names[r.Name] {
			return featureErr(f+".name", "duplicate rule name %q", r.Name)
		}
		names[r.Name] = true
		m := r.Match
		switch m.Kind {
		case PathMatchPrefix, PathMatchExact:
			if !strings.HasPrefix(m.Path, prefix) {
				return featureErr(f+".match.path", "path %q must start with the service's path_prefix %q", m.Path, prefix)
			}
		case PathMatchSuffix:
		default:
			return featureErr(f+".match.kind", "kind must be prefix, suffix or exact, got %q", m.Kind)
		}
		if m.Path == "" || !validText(m.Path, MaxPathRulePathLen) {
			return featureErr(f+".match.path", "path must be 1-%d bytes without control characters", MaxPathRulePathLen)
		}
		if r.Redirect == nil && r.Cache == nil && r.Headers == nil {
			return featureErr(f, "a rule needs redirect, cache or headers")
		}
		if d := r.Redirect; d != nil {
			if r.Cache != nil || r.Headers != nil {
				return featureErr(f+".redirect", "a redirect cannot be combined with cache or headers")
			}
			if err := d.validate(m, f+".redirect"); err != nil {
				return err
			}
		}
		if c := r.Cache; c != nil {
			switch {
			case cache == nil:
				return featureErr(f+".cache", "a cache rule needs a proxy origin with a cache policy")
			case c.Mode != PathCacheBypass && c.Mode != PathCacheTTL:
				return featureErr(f+".cache.mode", "mode must be bypass or ttl, got %q", c.Mode)
			case c.Mode == PathCacheBypass && c.TTLSeconds != 0:
				return featureErr(f+".cache.ttl_seconds", "ttl_seconds needs mode ttl")
			case c.Mode == PathCacheTTL && (c.TTLSeconds < 1 || c.TTLSeconds > cache.MaxTTLSeconds):
				return featureErr(f+".cache.ttl_seconds", "ttl_seconds must be 1-%d (cache.max_ttl_seconds)", cache.MaxTTLSeconds)
			}
		}
		if r.Headers != nil {
			if err := r.Headers.validate(f + ".headers"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *PathRedirect) validate(m PathMatch, f string) error {
	switch d.Status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
	default:
		return featureErr(f+".status", "status must be 301, 302, 307 or 308")
	}
	if d.KeepRest && m.Kind != PathMatchPrefix {
		return featureErr(f+".keep_rest", "keep_rest needs a prefix match")
	}
	to, bad := d.To, featureErr(f+".to", "to must be an absolute path or an http(s) URL, percent-encoded, without user name or fragment")
	if to == "" || len(to) > maxRedirectToLen || !printableASCII(to) || strings.ContainsAny(to, " \\#\"<>") {
		return bad
	}
	u, err := url.Parse(to)
	if err != nil || u.User != nil {
		return bad
	}
	if strings.HasPrefix(to, "/") {
		if strings.HasPrefix(to, "//") {
			return bad
		}
	} else if (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.Opaque != "" {
		return bad
	}
	if d.KeepRest {
		if strings.Contains(to, "?") {
			return featureErr(f+".to", "to cannot have a query with keep_rest")
		}
		if u.Host == "" && strings.HasPrefix(u.Path, m.Path) {
			return featureErr(f+".to", "the target %q is below the matched prefix, so the redirect would never end", to)
		}
	}
	return nil
}

func (l *AccessLog) Validate() error {
	switch {
	case l == nil:
	case l.ClientIP != LogClientIPFull && l.ClientIP != LogClientIPTruncated && l.ClientIP != LogClientIPNone:
		return featureErr("access_log.client_ip", "client_ip must be full, truncated or none, got %q", l.ClientIP)
	case l.RetentionDays < 1 || l.RetentionDays > MaxLogRetentionDays:
		return featureErr("access_log.retention_days", "retention_days must be 1-%d", MaxLogRetentionDays)
	case l.MaxTotalBytes < MinLogTotalBytes || l.MaxTotalBytes > MaxLogTotalBytes:
		return featureErr("access_log.max_total_bytes", "max_total_bytes must be %d-%d", MinLogTotalBytes, int64(MaxLogTotalBytes))
	}
	return nil
}

func (n *NegativeCache) validate() error {
	switch {
	case n == nil:
	case n.NotFoundTTLSeconds < 0 || n.NotFoundTTLSeconds > MaxNegativeTTL:
		return featureErr("cache.negative.not_found_ttl_seconds", "not_found_ttl_seconds must be 0-%d", MaxNegativeTTL)
	case n.RedirectTTLSeconds < 0 || n.RedirectTTLSeconds > MaxNegativeRedirectTTL:
		return featureErr("cache.negative.redirect_ttl_seconds", "redirect_ttl_seconds must be 0-%d", MaxNegativeRedirectTTL)
	}
	return nil
}

const countryCodes = " AD AE AF AG AI AL AM AO AQ AR AS AT AU AW AX AZ BA BB BD BE BF BG BH BI BJ BL BM BN BO BQ BR BS BT BV BW BY BZ" +
	" CA CC CD CF CG CH CI CK CL CM CN CO CR CU CV CW CX CY CZ DE DJ DK DM DO DZ EC EE EG EH ER ES ET FI FJ FK FM FO FR" +
	" GA GB GD GE GF GG GH GI GL GM GN GP GQ GR GS GT GU GW GY HK HM HN HR HT HU ID IE IL IM IN IO IQ IR IS IT JE JM JO JP" +
	" KE KG KH KI KM KN KP KR KW KY KZ LA LB LC LI LK LR LS LT LU LV LY MA MC MD ME MF MG MH MK ML MM MN MO MP MQ MR MS MT MU MV MW MX MY MZ" +
	" NA NC NE NF NG NI NL NO NP NR NU NZ OM PA PE PF PG PH PK PL PM PN PR PS PT PW PY QA RE RO RS RU RW" +
	" SA SB SC SD SE SG SH SI SJ SK SL SM SN SO SR SS ST SV SX SY SZ TC TD TF TG TH TJ TK TL TM TN TO TR TT TV TW TZ" +
	" UA UG UM US UY UZ VA VC VE VG VI VN VU WF WS XK YE YT ZA ZM ZW "

func ValidCountry(c string) bool {
	return len(c) == 2 && !strings.Contains(c, " ") && strings.Contains(countryCodes, " "+c+" ")
}

const MaxEdgeLogOps = 8

const MaxAccessLogTail = 1000

const MaxAccessLogFiles = 2000

const AccessLogCurrent = "current.jsonl"

const PrefixEdgeLogOp = "elop"

func init() { idPrefixes[PrefixEdgeLogOp] = true }

type EdgeLogOpKind string

const EdgeLogList EdgeLogOpKind = "list"

const EdgeLogRead EdgeLogOpKind = "read"

const EdgeLogTail EdgeLogOpKind = "tail"

type EdgeLogOp struct {
	ID        string        `json:"id"`
	Kind      EdgeLogOpKind `json:"kind"`
	ServiceID string        `json:"service_id"`

	CustomerID string `json:"customer_id,omitempty"`
	File       string `json:"file,omitempty"`
	Lines      int    `json:"lines,omitempty"`
	Limit      int    `json:"limit,omitempty"`
}

var accessLogFileRe = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z(-[0-9]{1,6})?(_cust_[0-9a-z]{26})?\.jsonl(\.gz)?$`)

func ValidateAccessLogFile(name string) error {
	if name != AccessLogCurrent && !accessLogFileRe.MatchString(name) {
		return NewError(CodeInvalidArgument, "file must be a name from the access log list").WithField("file")
	}
	return nil
}

func (o *EdgeLogOp) Validate() error {
	if err := ValidateID(o.ID, PrefixEdgeLogOp); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := ValidateID(o.ServiceID, PrefixService); err != nil {
		return err.(*Error).WithField("service_id")
	}
	if o.CustomerID != "" {
		if err := ValidateID(o.CustomerID, PrefixCustomer); err != nil {
			return err.(*Error).WithField("customer_id")
		}
	}
	if (o.File != "" && o.Kind != EdgeLogRead) || (o.Lines != 0 && o.Kind != EdgeLogTail) || (o.Limit != 0 && o.Kind != EdgeLogList) {
		return NewError(CodeInvalidArgument, "file belongs to read, lines to tail and limit to list").WithField("kind")
	}
	switch o.Kind {
	case EdgeLogList:
		if o.Limit < 1 || o.Limit > MaxAccessLogFiles {
			return Errorf(CodeInvalidArgument, "limit must be 1-%d", MaxAccessLogFiles).WithField("limit")
		}
	case EdgeLogRead:
		return ValidateAccessLogFile(o.File)
	case EdgeLogTail:
		if o.Lines < 1 || o.Lines > MaxAccessLogTail {
			return Errorf(CodeInvalidArgument, "tail must be 1-%d", MaxAccessLogTail).WithField("tail")
		}
	default:
		return Errorf(CodeInvalidArgument, "unknown kind %q", o.Kind).WithField("kind")
	}
	return nil
}

func validateEdgeLogOps(ops []EdgeLogOp) error {
	if len(ops) > MaxEdgeLogOps {
		return Errorf(CodeInvalidArgument, "at most %d log operations", MaxEdgeLogOps).WithField("edge_log_ops")
	}
	for i := range ops {
		if err := ops[i].Validate(); err != nil {
			e := err.(*Error)
			return e.WithField(fmt.Sprintf("edge_log_ops[%d].%s", i, e.Field))
		}
	}
	return nil
}

type jsonMember struct {
	key   string
	value json.RawMessage
}

func jsonMembers(data []byte) []jsonMember {
	dec := json.NewDecoder(bytes.NewReader(data))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil
	}
	var out []jsonMember
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return out
		}
		m := jsonMember{key: k.(string)}
		if dec.Decode(&m.value) != nil {
			return out
		}
		out = append(out, m)
	}
	return out
}

func jsonFields(t reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if f.Anonymous && name == "" && f.Type.Kind() == reflect.Struct {
			for k, ft := range jsonFields(f.Type) {
				if _, ok := out[k]; !ok {
					out[k] = ft
				}
			}
			continue
		}
		if !f.IsExported() || f.Tag.Get("json") == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		out[strings.ToLower(name)] = f.Type
	}
	return out
}

type Code string

const CodeInvalidArgument Code = "invalid_argument"

const CodeUnauthenticated Code = "unauthenticated"

const CodePermissionDenied Code = "permission_denied"

const CodeNotFound Code = "not_found"

const CodeAlreadyExists Code = "already_exists"

const CodeConflict Code = "conflict"

const CodeRevisionMismatch Code = "revision_mismatch"

const CodeFailedPrecondition Code = "failed_precondition"

const CodeUnsupportedSchema Code = "unsupported_schema"

const CodeResourceExhausted Code = "resource_exhausted"

const CodeUnavailable Code = "unavailable"

const CodeDeadlineExceeded Code = "deadline_exceeded"

const CodeCanceled Code = "canceled"

const CodeNotImplemented Code = "not_implemented"

const CodeInternal Code = "internal"

var codeStatus = map[Code]int{
	CodeInvalidArgument:    http.StatusBadRequest,
	CodeUnauthenticated:    http.StatusUnauthorized,
	CodePermissionDenied:   http.StatusForbidden,
	CodeNotFound:           http.StatusNotFound,
	CodeAlreadyExists:      http.StatusConflict,
	CodeConflict:           http.StatusConflict,
	CodeRevisionMismatch:   http.StatusPreconditionFailed,
	CodeFailedPrecondition: http.StatusUnprocessableEntity,
	CodeUnsupportedSchema:  http.StatusUnsupportedMediaType,
	CodeResourceExhausted:  http.StatusTooManyRequests,
	CodeUnavailable:        http.StatusServiceUnavailable,
	CodeDeadlineExceeded:   http.StatusGatewayTimeout,
	CodeCanceled:           499,
	CodeNotImplemented:     http.StatusNotImplemented,
	CodeInternal:           http.StatusInternalServerError,
}

func (c Code) Known() bool { _, ok := codeStatus[c]; return ok }

func (c Code) HTTPStatus() int {
	if s, ok := codeStatus[c]; ok {
		return s
	}
	return http.StatusInternalServerError
}

func (c Code) Retryable() bool {
	switch c {
	case CodeUnavailable, CodeDeadlineExceeded, CodeResourceExhausted:
		return true
	}
	return false
}

type Error struct {
	Code    Code              `json:"code"`
	Message string            `json:"message"`
	Field   string            `json:"field,omitempty"`
	Details map[string]string `json:"details,omitempty"`
	cause   error
}

func NewError(code Code, msg string) *Error { return &Error{Code: code, Message: msg} }

func Errorf(code Code, format string, a ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, a...)}
}

func (e *Error) WithField(field string) *Error {
	c := *e
	c.Field = field
	return &c
}

func (e *Error) WithDetail(k, v string) *Error {
	c := *e
	c.Details = make(map[string]string, len(e.Details)+1)
	for dk, dv := range e.Details {
		c.Details[dk] = dv
	}
	c.Details[k] = v
	return &c
}

func (e *Error) Error() string {
	s := string(e.Code) + ": " + e.Message
	if e.Field != "" {
		s += " (field " + e.Field + ")"
	}
	if e.cause != nil {
		s += ": " + e.cause.Error()
	}
	return s
}

func (e *Error) Unwrap() error { return e.cause }

func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Code == e.Code
}

type ActorKind string

const ActorUser ActorKind = "user"

const ActorNode ActorKind = "node"

const ActorSystem ActorKind = "system"

type Actor struct {
	Kind ActorKind `json:"kind"`
	ID   string    `json:"id"`
}

func (a Actor) Validate() error {
	switch a.Kind {
	case ActorUser:
		if err := ValidateID(a.ID, PrefixUser); err != nil {
			return err.(*Error).WithField("id")
		}
	case ActorNode:
		if err := ValidateID(a.ID, PrefixNode); err != nil {
			return err.(*Error).WithField("id")
		}
	case ActorSystem:
		if !subsystemRe.MatchString(a.ID) {
			return Errorf(CodeInvalidArgument, "system actor id %q must be lowercase words", a.ID).WithField("id")
		}
	default:
		return Errorf(CodeInvalidArgument, "unknown actor kind %q", a.Kind).WithField("kind")
	}
	return nil
}

type Source struct {
	Role   Role   `json:"role"`
	NodeID string `json:"node_id,omitempty"`
}

var subsystemRe = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)*$`)

type ZoneScope string

const ZoneScopeSite ZoneScope = "site"

const ZoneScopeGlobal ZoneScope = "global"

func (s ZoneScope) Valid() bool { return s == "" || s == ZoneScopeSite || s == ZoneScopeGlobal }

const MaxZoneSites = 256

const MaxGeoIPBytes = 1 << 30

type RouteSite struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Latitude  *float64 `json:"latitude,omitempty"`
	Longitude *float64 `json:"longitude,omitempty"`
}

func (s RouteSite) Located() bool { return s.Latitude != nil && s.Longitude != nil }

func validCoord(lat, lon float64) bool {
	return !math.IsNaN(lat) && !math.IsNaN(lon) && lat >= -90 && lat <= 90 && lon >= -180 && lon <= 180
}

type NodeGeoIP struct {
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
	Version string `json:"version,omitempty"`
}

func (g *NodeGeoIP) Validate() error {
	if !ValidSHA256Hex(g.SHA256) {
		return NewError(CodeInvalidArgument, "sha256 must be 64 lowercase hex digits").WithField("geoip.sha256")
	}
	if g.Size <= 0 || g.Size > MaxGeoIPBytes {
		return Errorf(CodeInvalidArgument, "size must be 1..%d bytes", MaxGeoIPBytes).WithField("geoip.size")
	}
	if !validText(g.Version, 64) {
		return NewError(CodeInvalidArgument, "version too long or not printable").WithField("geoip.version")
	}
	return nil
}

func ValidSHA256Hex(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

const PrefixNode = "node"

const PrefixSite = "site"

const PrefixGroup = "grp"

const PrefixShare = "share"

const PrefixService = "svc"

const PrefixZone = "zone"

const PrefixEvent = "evt"

const PrefixJob = "job"

const PrefixCustomer = "cust"

const PrefixUser = "usr"

const PrefixInvite = "inv"

const PrefixSession = "ses"

const PrefixRemoteEnroll = "renr"

const PrefixTeamInvite = "tinv"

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

const idAlphabet = "0123456789abcdefghjkmnpqrstvwxyz"

const idSuffixLen = 26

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

	if strings.IndexByte(idAlphabet, suffix[idSuffixLen-1])&3 != 0 {
		return Errorf(CodeInvalidArgument, "id %q has malformed suffix", id)
	}
	return nil
}

type EntryKind string

var hashRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

var windowsReserved = map[string]bool{
	"con": true, "prn": true, "aux": true, "nul": true,
	"com1": true, "com2": true, "com3": true, "com4": true, "com5": true, "com6": true, "com7": true, "com8": true, "com9": true,
	"lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true, "lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true,
}

func ValidatePath(p string) error {
	if p == "" {
		return NewError(CodeInvalidArgument, "empty path")
	}
	if len(p) > 4096 || !utf8.ValidString(p) {
		return Errorf(CodeInvalidArgument, "path %q too long or not UTF-8", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return Errorf(CodeInvalidArgument, "path %q is not clean and relative", p)
		}
		if len(seg) > 255 {
			return Errorf(CodeInvalidArgument, "path %q has a segment over 255 bytes", p)
		}
		for _, r := range seg {
			if r < 0x20 || r == 0x7f || strings.ContainsRune(`\:*?"<>|`, r) {
				return Errorf(CodeInvalidArgument, "path %q contains forbidden character %q", p, r)
			}
		}
		if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return Errorf(CodeInvalidArgument, "path %q has a segment ending in dot or space", p)
		}
		base, _, _ := strings.Cut(strings.ToLower(seg), ".")
		if windowsReserved[base] {
			return Errorf(CodeInvalidArgument, "path %q uses reserved name %q", p, seg)
		}
	}
	return nil
}

const PrefixLinkPolicy = "lnk"

const MaxLinkPolicies = 4096

const MaxLinkBytesPerSecond = 100 << 30

const MaxLinkSlowMs = 60_000

const MaxLinkAttempts = 20

const DefaultLinkAttempts = 3

type NodeLinkPolicy struct {
	PolicyID              string `json:"policy_id"`
	Revision              uint64 `json:"revision"`
	PeerID                string `json:"peer_id"`
	Enabled               bool   `json:"enabled"`
	ReceiveBytesPerSecond uint64 `json:"receive_bytes_per_second"`
	SendBytesPerSecond    uint64 `json:"send_bytes_per_second"`
	SlowMs                int    `json:"slow_ms"`
	MaxAttempts           int    `json:"max_attempts"`
}

func (p *NodeLinkPolicy) Attempts() int {
	if p.MaxAttempts <= 0 {
		return DefaultLinkAttempts
	}
	return p.MaxAttempts
}

func validateNodeLinkPolicies(ps []NodeLinkPolicy, self string) error {
	if len(ps) > MaxLinkPolicies {
		return Errorf(CodeInvalidArgument, "at most %d link policies", MaxLinkPolicies).WithField("link_policies")
	}
	seen := make(map[string]bool, len(ps))
	for i, p := range ps {
		f := fmt.Sprintf("link_policies[%d]", i)
		if err := ValidateID(p.PolicyID, PrefixLinkPolicy); err != nil {
			return err.(*Error).WithField(f + ".policy_id")
		}
		if err := ValidateID(p.PeerID, PrefixNode); err != nil {
			return err.(*Error).WithField(f + ".peer_id")
		}
		if p.PeerID == self || seen[p.PeerID] {
			return NewError(CodeInvalidArgument, "peer is this node or repeated").WithField(f + ".peer_id")
		}
		seen[p.PeerID] = true
		if p.ReceiveBytesPerSecond > MaxLinkBytesPerSecond || p.SendBytesPerSecond > MaxLinkBytesPerSecond {
			return NewError(CodeInvalidArgument, "cap out of range").WithField(f + ".receive_bytes_per_second")
		}
		if p.SlowMs < 0 || p.SlowMs > MaxLinkSlowMs {
			return NewError(CodeInvalidArgument, "slow_ms out of range").WithField(f + ".slow_ms")
		}
		if p.MaxAttempts < 0 || p.MaxAttempts > MaxLinkAttempts {
			return NewError(CodeInvalidArgument, "max_attempts out of range").WithField(f + ".max_attempts")
		}
	}
	return nil
}

const MinListenTrialSeconds = 15

const MaxListenTrialSeconds = 900

func ValidateListenAddress(addr string, allowZero bool) error {
	if addr == "" {
		return NewError(CodeInvalidArgument, "listen address required (host:port)")
	}
	if len(addr) > 255 {
		return NewError(CodeInvalidArgument, "listen address too long")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return Errorf(CodeInvalidArgument, "listen address %q must be host:port", addr)
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 0 || p > 65535 || (p == 0 && !allowZero) {
		return Errorf(CodeInvalidArgument, "listen address %q has an invalid port", addr)
	}
	if host != "" && net.ParseIP(host) == nil && (len(host) > 253 || !hostnameRe.MatchString(host)) {
		return Errorf(CodeInvalidArgument, "listen address %q has an invalid host", addr)
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsMulticast() {
		return Errorf(CodeInvalidArgument, "listen address %q must not be multicast", addr)
	}
	return nil
}

const MaxListenProbes = 8

const PrefixListenProbe = "lp"

type ListenProbeRequest struct {
	ID   string `json:"id"`
	Addr string `json:"addr"`
}

type ListenProbeResult struct {
	ID      string    `json:"id"`
	OK      bool      `json:"ok"`
	Message string    `json:"message,omitempty"`
	At      time.Time `json:"at"`
}

func validListenProbeID(id string) bool {
	return strings.HasPrefix(id, PrefixListenProbe+"_") && len(id) <= 64 && validText(id, 64)
}

func validateListenProbes(rs []ListenProbeRequest) error {
	if len(rs) > MaxListenProbes {
		return Errorf(CodeInvalidArgument, "at most %d listen_probes", MaxListenProbes).WithField("listen_probes")
	}
	for i, r := range rs {
		if !validListenProbeID(r.ID) {
			return NewError(CodeInvalidArgument, "malformed probe id").WithField(fmt.Sprintf("listen_probes[%d].id", i))
		}
		if err := ValidatePeerAddress(r.Addr, false); err != nil {
			return err.(*Error).WithField(fmt.Sprintf("listen_probes[%d].addr", i))
		}
	}
	return nil
}

func validateListenProbeResults(rs []ListenProbeResult) error {
	if len(rs) > MaxListenProbes {
		return Errorf(CodeInvalidArgument, "at most %d listen_probe_results", MaxListenProbes).WithField("listen_probe_results")
	}
	for i, r := range rs {
		if !validListenProbeID(r.ID) {
			return NewError(CodeInvalidArgument, "malformed probe id").WithField(fmt.Sprintf("listen_probe_results[%d].id", i))
		}
		if !validText(r.Message, maxMessageLen) {
			return NewError(CodeInvalidArgument, "probe message too long").WithField(fmt.Sprintf("listen_probe_results[%d].message", i))
		}
	}
	return nil
}

type ControllerEndpoint struct {
	URLs  []string `json:"urls,omitempty"`
	Ports []int    `json:"ports,omitempty"`
}

func (e *ControllerEndpoint) Validate() error {
	if len(e.URLs) > 4 || len(e.Ports) > 4 {
		return NewError(CodeInvalidArgument, "at most 4 urls and 4 ports").WithField("controller")
	}
	for i, s := range e.URLs {
		u, err := url.Parse(s)
		if err != nil || u.Scheme != "https" || u.Host == "" || len(s) > 512 {
			return Errorf(CodeInvalidArgument, "controller url %q must be https", s).WithField(fmt.Sprintf("controller.urls[%d]", i))
		}
	}
	for i, p := range e.Ports {
		if p < 1 || p > 65535 {
			return NewError(CodeInvalidArgument, "invalid port").WithField(fmt.Sprintf("controller.ports[%d]", i))
		}
	}
	return nil
}

const NodeListenTrial = "trial"

const NodeListenCommitted = "committed"

const NodeListenReverted = "reverted"

const NodeListenFailed = "failed"

const NodeListenOverride = "override"

type NodeListenTrialReport struct {
	Key      string     `json:"key"`
	From     string     `json:"from,omitempty"`
	To       string     `json:"to"`
	State    string     `json:"state"`
	Message  string     `json:"message,omitempty"`
	Deadline *time.Time `json:"deadline,omitempty"`
	At       time.Time  `json:"at"`
}

const MaxListenTrialReports = 8

func validateListenTrials(ts []NodeListenTrialReport) error {
	if len(ts) > MaxListenTrialReports {
		return Errorf(CodeInvalidArgument, "at most %d listen_trials", MaxListenTrialReports).WithField("listen_trials")
	}
	for i, t := range ts {
		f := fmt.Sprintf("listen_trials[%d]", i)
		if !IsNodeListenKey(t.Key) {
			return Errorf(CodeInvalidArgument, "unknown listener key %q", t.Key).WithField(f + ".key")
		}
		if len(t.From) > 255 || len(t.To) > 255 || !validText(t.Message, maxMessageLen) {
			return NewError(CodeInvalidArgument, "listener trial fields too long").WithField(f)
		}
		switch t.State {
		case NodeListenTrial, NodeListenCommitted, NodeListenReverted, NodeListenFailed, NodeListenOverride:
		default:
			return Errorf(CodeInvalidArgument, "unknown state %q", t.State).WithField(f + ".state")
		}
	}
	return nil
}

const NodeKeyListenAgent = "listen.agent"

const NodeKeyListenLookup = "listen.lookup"

const NodeKeyListenLookupTLS = "listen.lookup_tls"

const NodeKeyListenEdge = "listen.edge"

const NodeKeyListenEdgeTLS = "listen.edge_tls"

const NodeKeyListenEdgeQUIC = "listen.edge_quic"

const NodeKeyListenTrial = "listen.trial_seconds"

var NodeListenKeys = map[string]string{
	NodeKeyListenAgent:     "agent.listen",
	NodeKeyListenLookup:    "lookup.listen",
	NodeKeyListenLookupTLS: "lookup.tls_listen",
	NodeKeyListenEdge:      "edge.listen",
	NodeKeyListenEdgeTLS:   "edge.tls_listen",
	NodeKeyListenEdgeQUIC:  "edge.quic_listen",
}

func IsNodeListenKey(k string) bool {
	_, ok := NodeListenKeys[k]
	return ok
}

const PrefixMCPGrant = "mcpg"

const PrefixMCPClient = "mcpc"

type Role string

const RoleController Role = "controller"

const RoleAgent Role = "agent"

const RoleLookup Role = "lookup"

const RoleEdge Role = "edge"

var AllRoles = []Role{RoleController, RoleAgent, RoleLookup, RoleEdge}

func (r Role) Valid() bool {
	for _, k := range AllRoles {
		if r == k {
			return true
		}
	}
	return false
}

type MembershipState string

const MembershipPending MembershipState = "pending"

const MembershipApproved MembershipState = "approved"

const MembershipRevoked MembershipState = "revoked"

const MembershipDecommissioned MembershipState = "decommissioned"

type DeliveryState string

const DeliveryHeld DeliveryState = "held"

const DeliveryActive DeliveryState = "active"

const DeliveryDraining DeliveryState = "draining"

type Platform struct {
	OS   string `json:"os"`
	Arch string `json:"arch"`
}

var supportedPlatforms = map[Platform]bool{
	{"linux", "amd64"}:   true,
	{"linux", "arm64"}:   true,
	{"windows", "amd64"}: true,
}

func (p Platform) Supported() bool { return supportedPlatforms[p] }

type NodeIdentity struct {
	Schema      string          `json:"schema"`
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Hostname    string          `json:"hostname"`
	Fingerprint string          `json:"fingerprint"`
	Platform    Platform        `json:"platform"`
	Roles       []Role          `json:"roles"`
	SiteID      string          `json:"site_id,omitempty"`
	GroupIDs    []string        `json:"group_ids,omitempty"`
	Membership  MembershipState `json:"membership"`
	Delivery    DeliveryState   `json:"delivery"`
	Maintenance bool            `json:"maintenance"`
	Version     string          `json:"version"`
	EnrolledAt  time.Time       `json:"enrolled_at"`
	Revision    uint64          `json:"revision"`

	PeerAddress string `json:"peer_address,omitempty"`

	Listeners []NodeListener `json:"listeners,omitempty"`

	EnrollmentDirection EnrollmentDirection `json:"enrollment_direction,omitempty"`
}

var fingerprintRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

var hostnameRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)

func (n *NodeIdentity) Validate() error {
	if err := CheckSchema(n.Schema, SchemaNode); err != nil {
		return err
	}
	if err := ValidateID(n.ID, PrefixNode); err != nil {
		return err.(*Error).WithField("id")
	}
	if strings.TrimSpace(n.Name) == "" || len(n.Name) > 128 {
		return NewError(CodeInvalidArgument, "name must be 1-128 characters").WithField("name")
	}
	if len(n.Hostname) > 253 || !hostnameRe.MatchString(n.Hostname) {
		return Errorf(CodeInvalidArgument, "invalid hostname %q", n.Hostname).WithField("hostname")
	}
	if !fingerprintRe.MatchString(n.Fingerprint) {
		return NewError(CodeInvalidArgument, "fingerprint must be sha256:<64 lowercase hex>").WithField("fingerprint")
	}
	if !n.Platform.Supported() {
		return Errorf(CodeInvalidArgument, "unsupported platform %s/%s", n.Platform.OS, n.Platform.Arch).WithField("platform")
	}
	if len(n.Roles) == 0 {
		return NewError(CodeInvalidArgument, "at least one role required").WithField("roles")
	}
	seen := map[Role]bool{}
	for i, r := range n.Roles {
		if !r.Valid() || seen[r] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate role %q", r).WithField(fmt.Sprintf("roles[%d]", i))
		}
		if r == RoleController {
			return NewError(CodeInvalidArgument, "controller is not a node role").WithField(fmt.Sprintf("roles[%d]", i))
		}
		seen[r] = true
	}
	if n.SiteID != "" {
		if err := ValidateID(n.SiteID, PrefixSite); err != nil {
			return err.(*Error).WithField("site_id")
		}
	}
	for i, g := range n.GroupIDs {
		if err := ValidateID(g, PrefixGroup); err != nil {
			return err.(*Error).WithField(fmt.Sprintf("group_ids[%d]", i))
		}
	}
	switch n.Membership {
	case MembershipPending, MembershipApproved, MembershipRevoked, MembershipDecommissioned:
	default:
		return Errorf(CodeInvalidArgument, "unknown membership %q", n.Membership).WithField("membership")
	}
	switch n.Delivery {
	case DeliveryHeld, DeliveryActive, DeliveryDraining:
	default:
		return Errorf(CodeInvalidArgument, "unknown delivery %q", n.Delivery).WithField("delivery")
	}
	if n.Delivery != DeliveryHeld && n.Membership != MembershipApproved {
		return NewError(CodeInvalidArgument, "only approved nodes may leave delivery hold").WithField("delivery")
	}
	if n.PeerAddress != "" {
		if err := ValidatePeerAddress(n.PeerAddress, false); err != nil {
			return err.(*Error).WithField("peer_address")
		}
	}
	if err := validateListeners(n.Listeners, "listeners", false); err != nil {
		return err
	}
	if n.EnrolledAt.IsZero() {
		return NewError(CodeInvalidArgument, "enrolled_at required").WithField("enrolled_at")
	}
	return nil
}

func (n *NodeIdentity) Serving() bool {
	return n.Membership == MembershipApproved && n.Delivery == DeliveryActive && !n.Maintenance
}

const PrefixNodeAction = "nact"

func init() { idPrefixes[PrefixNodeAction] = true }

type NodeActionKind string

const NodeRedial NodeActionKind = "redial"

const NodeAlternatePath NodeActionKind = "alternate_path"

const NodeThrottle NodeActionKind = "throttle"

const NodeRescan NodeActionKind = "rescan"

func (k NodeActionKind) Valid() bool {
	return k == NodeRedial || k == NodeAlternatePath || k == NodeThrottle || k == NodeRescan
}

func (k NodeActionKind) PeerScoped() bool {
	return k == NodeRedial || k == NodeAlternatePath || k == NodeThrottle
}

func (k NodeActionKind) Timed() bool { return k == NodeAlternatePath || k == NodeThrottle }

const MaxNodeActions = 16

const MinThrottleRate uint64 = 64 << 10

const MaxThrottleRate uint64 = 10_000_000_000

const MinActionDuration = 60

const MaxActionDuration = 86400

type NodeAction struct {
	ID   string         `json:"id"`
	Kind NodeActionKind `json:"kind"`

	PeerNodeID string `json:"peer_node_id,omitempty"`

	RateBytesPerSecond uint64 `json:"rate_bytes_per_second,omitempty"`

	DurationSeconds int       `json:"duration_seconds,omitempty"`
	Reason          string    `json:"reason,omitempty"`
	IssuedAt        time.Time `json:"issued_at"`

	ExpiresAt time.Time `json:"expires_at"`
}

func (a *NodeAction) Validate() error {
	if err := ValidateID(a.ID, PrefixNodeAction); err != nil {
		return err.(*Error).WithField("id")
	}
	if !a.Kind.Valid() {
		return Errorf(CodeInvalidArgument, "unknown node action kind %q", a.Kind).WithField("kind")
	}
	if a.Kind.PeerScoped() {
		if err := ValidateID(a.PeerNodeID, PrefixNode); err != nil {
			return err.(*Error).WithField("peer_node_id")
		}
	} else if a.PeerNodeID != "" {
		return NewError(CodeInvalidArgument, "peer_node_id applies to redial, alternate_path and throttle only").WithField("peer_node_id")
	}
	if a.Kind == NodeThrottle {
		if a.RateBytesPerSecond < MinThrottleRate || a.RateBytesPerSecond > MaxThrottleRate {
			return Errorf(CodeInvalidArgument, "rate_bytes_per_second must be between %d and %d", MinThrottleRate, MaxThrottleRate).WithField("rate_bytes_per_second")
		}
	} else if a.RateBytesPerSecond != 0 {
		return NewError(CodeInvalidArgument, "rate_bytes_per_second applies to throttle only").WithField("rate_bytes_per_second")
	}
	if a.Kind.Timed() {
		if err := inRange("duration_seconds", a.DurationSeconds, MinActionDuration, MaxActionDuration); err != nil {
			return err
		}
	} else if a.DurationSeconds != 0 {
		return NewError(CodeInvalidArgument, "duration_seconds applies to alternate_path and throttle only").WithField("duration_seconds")
	}
	if !validText(a.Reason, maxReasonLen) {
		return Errorf(CodeInvalidArgument, "reason must be at most %d printable bytes", maxReasonLen).WithField("reason")
	}
	if a.IssuedAt.IsZero() || !a.ExpiresAt.After(a.IssuedAt) {
		return NewError(CodeInvalidArgument, "issued_at required and expires_at after it").WithField("expires_at")
	}
	return nil
}

type NodeActionResult struct {
	ID      string           `json:"id"`
	State   ShareActionState `json:"state"`
	Message string           `json:"message,omitempty"`
	At      time.Time        `json:"at"`
}

func validateNodeActions(as []NodeAction) error {
	if len(as) > MaxNodeActions {
		return Errorf(CodeInvalidArgument, "at most %d node actions", MaxNodeActions).WithField("actions")
	}
	seen := map[string]bool{}
	for i := range as {
		if err := as[i].Validate(); err != nil {
			e := err.(*Error)
			return e.WithField(fmt.Sprintf("actions[%d].%s", i, e.Field))
		}
		if seen[as[i].ID] {
			return NewError(CodeInvalidArgument, "duplicate node action").WithField(fmt.Sprintf("actions[%d].id", i))
		}
		seen[as[i].ID] = true
	}
	return nil
}

func validateNodeActionResults(rs []NodeActionResult) error {
	if len(rs) > MaxReportedActionResults {
		return Errorf(CodeInvalidArgument, "at most %d action results", MaxReportedActionResults).WithField("action_results")
	}
	for i, r := range rs {
		f := fmt.Sprintf("action_results[%d]", i)
		if err := ValidateID(r.ID, PrefixNodeAction); err != nil {
			return err.(*Error).WithField(f + ".id")
		}
		if r.State != ActionDone && r.State != ActionFailed {
			return NewError(CodeInvalidArgument, "state must be done or failed").WithField(f + ".state")
		}
		if !validText(r.Message, maxMessageLen) {
			return Errorf(CodeInvalidArgument, "message must be at most %d printable bytes", maxMessageLen).WithField(f + ".message")
		}
	}
	return nil
}

const SettingsSectionEdge = "edge"

const SettingsSectionNode = "node"

const SettingsSectionListeners = "listeners"

const MinEdgeCacheBytes = 16 << 20

const MaxNodeBytesValue = 1 << 50

const MaxShutdownTimeout = 600

const NodeKeyAdvertise = "agent.advertise"

const NodeKeyConcurrency = "agent.transfer.concurrency"

const NodeKeyMinFree = "agent.transfer.min_free_bytes"

const NodeKeyCapacity = "edge.capacity_bytes_per_second"

const NodeKeyCacheMax = "edge.cache_max_bytes"

const NodeKeyHTTPSPort = "edge.public_https_port"

const NodeKeyOriginNetworks = "edge.allow_origin_networks"

const NodeKeyLogLevel = "log.level"

const NodeKeyLogFormat = "log.format"

const NodeKeyShutdownTimeout = "shutdown_timeout_seconds"

const NodeKeyTransferCap = "agent.transfer_cap_mib_per_second"

const NodeKeyReportInterval = "agent.report_interval_seconds"

const NodeKeyScanIntervalMins = "agent.scan_interval_minutes"

var typedNodeKeys = map[string]AgentField{
	NodeKeyTransferCap:      AgentFieldTransferCap,
	NodeKeyReportInterval:   AgentFieldReport,
	NodeKeyScanIntervalMins: AgentFieldScan,
}

func NodeSettingKeys() []SettingKey {
	node := func(k SettingKey) SettingKey {
		k.Scope, k.AppliesTo = SettingsScopeNode, SettingsAppliesNodes
		if k.Default == nil {
			k.Default = json.RawMessage(`null`)
		}
		return k
	}
	return append([]SettingKey{
		node(SettingKey{Key: NodeKeyTransferCap, Section: "agents", Title: "Transfer cap (MiB/s)",
			Help: "Replication download cap per server; set per group or server.", Type: SettingInt, Min: i64(1), Max: i64(10000)}),
		node(SettingKey{Key: NodeKeyReportInterval, Section: "agents", Title: "Report interval (s)",
			Type: SettingInt, Min: i64(2), Max: i64(60)}),
		node(SettingKey{Key: NodeKeyScanIntervalMins, Section: "agents", Title: "Scan interval (min)",
			Help: "Full inventory reconcile period. The configuration file value (agent.scan_interval) is a seed only.",
			Type: SettingInt, Min: i64(1), Max: i64(1440), FileKey: "agent.scan_interval"}),
		node(SettingKey{Key: NodeKeyConcurrency, Section: "agents", Title: "Transfer concurrency",
			Help: "Files downloaded at once. The configuration file value is a seed only.",
			Type: SettingInt, Default: json.RawMessage(`4`), Min: i64(1), Max: i64(64), FileKey: "agent.transfer.concurrency"}),
		node(SettingKey{Key: NodeKeyMinFree, Section: "agents", Title: "Minimum free disk (bytes)",
			Help: "Space a download must leave free on the share's volume.",
			Type: SettingInt, Default: json.RawMessage(`268435456`), Min: i64(0), Max: i64(MaxNodeBytesValue), FileKey: "agent.transfer.min_free_bytes"}),
		node(SettingKey{Key: NodeKeyAdvertise, Section: "agents", Title: "Peer advertise address",
			Help: "host:port share peers reach this server's peer listener at. Empty: the listen address or the address the server connects from.",
			Type: SettingString, MaxLen: 255, FileKey: "agent.advertise"}),
		node(SettingKey{Key: NodeKeyCapacity, Section: SettingsSectionEdge, Title: "Edge capacity (bytes/s)",
			Help: "Outbound capacity reported to lookups; utilization and round robin weights follow it.",
			Type: SettingInt, Default: json.RawMessage(`125000000`), Min: i64(1), Max: i64(MaxNodeBytesValue), FileKey: "edge.capacity_bytes_per_second"}),
		node(SettingKey{Key: NodeKeyCacheMax, Section: SettingsSectionEdge, Title: "Proxy cache size (bytes)",
			Help: "Bound of the proxy cache; lowering it evicts at once.",
			Type: SettingInt, Default: json.RawMessage(`10737418240`), Min: i64(MinEdgeCacheBytes), Max: i64(MaxNodeBytesValue), FileKey: "edge.cache_max_bytes"}),
		node(SettingKey{Key: NodeKeyHTTPSPort, Section: SettingsSectionEdge, Title: "Public HTTPS port",
			Help: "Port clients reach the HTTPS listener on, for redirects and Alt-Svc. Default: the listener's own port.",
			Type: SettingInt, Min: i64(1), Max: i64(65535), FileKey: "edge.public_https_port"}),
		node(SettingKey{Key: NodeKeyOriginNetworks, Section: SettingsSectionEdge, Title: "Allowed private origin networks",
			Help: "Non-public networks (CIDR) this edge may connect to for proxy origins. Public addresses are always allowed.",
			Type: SettingCIDRList, Default: json.RawMessage(`[]`), MaxItems: 64, FileKey: "edge.allow_origin_networks"}),
		node(SettingKey{Key: NodeKeyLogLevel, Section: SettingsSectionNode, Title: "Log level",
			Type: SettingEnum, Default: json.RawMessage(`"info"`), Options: []string{"debug", "info", "warn", "error"}, FileKey: "log.level"}),
		node(SettingKey{Key: NodeKeyLogFormat, Section: SettingsSectionNode, Title: "Log format",
			Type: SettingEnum, Default: json.RawMessage(`"text"`), Options: []string{"text", "json"}, FileKey: "log.format"}),
		node(SettingKey{Key: NodeKeyShutdownTimeout, Section: SettingsSectionNode, Title: "Shutdown timeout (s)",
			Help: "How long a stopping server waits for requests and transfers to finish.",
			Type: SettingInt, Default: json.RawMessage(`30`), Min: i64(1), Max: i64(MaxShutdownTimeout), FileKey: "shutdown_timeout"}),

		node(SettingKey{Key: NodeKeyListenAgent, Section: SettingsSectionListeners, Title: "Peer listener",
			Help: "host:port of the agent peer listener. Applied as a trial: the old address closes once a client reached the new one.",
			Type: SettingString, MaxLen: 255, FileKey: NodeListenKeys[NodeKeyListenAgent]}),
		node(SettingKey{Key: NodeKeyListenLookup, Section: SettingsSectionListeners, Title: "Lookup HTTP listener",
			Help: "host:port of the lookup zone listener (plain HTTP).", Type: SettingString, MaxLen: 255, FileKey: NodeListenKeys[NodeKeyListenLookup]}),
		node(SettingKey{Key: NodeKeyListenLookupTLS, Section: SettingsSectionListeners, Title: "Lookup HTTPS listener",
			Help: "host:port of the lookup HTTPS listener.", Type: SettingString, MaxLen: 255, FileKey: NodeListenKeys[NodeKeyListenLookupTLS]}),
		node(SettingKey{Key: NodeKeyListenEdge, Section: SettingsSectionListeners, Title: "Edge HTTP listener",
			Help: "host:port of the edge's plain HTTP content listener.", Type: SettingString, MaxLen: 255, FileKey: NodeListenKeys[NodeKeyListenEdge]}),
		node(SettingKey{Key: NodeKeyListenEdgeTLS, Section: SettingsSectionListeners, Title: "Edge HTTPS listener",
			Help: "host:port of the edge's HTTPS content listener.", Type: SettingString, MaxLen: 255, FileKey: NodeListenKeys[NodeKeyListenEdgeTLS]}),
		node(SettingKey{Key: NodeKeyListenEdgeQUIC, Section: SettingsSectionListeners, Title: "Edge HTTP/3 listener",
			Help: "UDP host:port of the edge's HTTP/3 listener.", Type: SettingString, MaxLen: 255, FileKey: NodeListenKeys[NodeKeyListenEdgeQUIC]}),
		node(SettingKey{Key: NodeKeyListenTrial, Section: SettingsSectionListeners, Title: "Listener trial (s)",
			Help: "How long a server keeps a new listener without a client before it reverts to the old address.",
			Type: SettingInt, Default: json.RawMessage(`120`), Min: i64(MinListenTrialSeconds), Max: i64(MaxListenTrialSeconds)}),
	}, NameserverSettingKeys()...)
}

func NodeValueKeys() map[string]SettingKey {
	out := map[string]SettingKey{}
	for _, k := range NodeSettingKeys() {
		if _, typed := typedNodeKeys[k.Key]; !typed {
			out[k.Key] = k
		}
	}
	return out
}

func CheckNodeValue(key string, raw json.RawMessage) (json.RawMessage, error) {
	if IsNameserverKey(key) {
		return CheckNameserverValue(key, raw)
	}
	k, ok := NodeValueKeys()[key]
	if !ok {
		return nil, Errorf(CodeInvalidArgument, "unknown node setting %q", key).WithField("values." + key)
	}
	c, err := k.CheckValue(raw)
	if err != nil {
		return nil, err
	}
	if key == NodeKeyAdvertise {
		var s string
		_ = json.Unmarshal(c, &s)
		if err := ValidatePeerAddress(s, false); err != nil {
			return nil, Errorf(CodeInvalidArgument, "must be host:port").WithField("values." + key)
		}
	}
	if IsNodeListenKey(key) {
		var s string
		_ = json.Unmarshal(c, &s)
		if err := ValidateListenAddress(s, false); err != nil {
			return nil, Errorf(CodeInvalidArgument, "must be host:port").WithField("values." + key)
		}
	}
	return c, nil
}

func NodeValuesProblems(values map[string]json.RawMessage) []TransportProblem {
	var errs []TransportProblem
	names := make([]string, 0, len(values))
	for n := range values {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		c, err := CheckNodeValue(n, values[n])
		if err != nil {
			errs = append(errs, TransportProblem{"values." + n, err.(*Error).Message})
			continue
		}
		values[n] = c
	}
	return errs
}

type NodeSettingsDelivery struct {
	Values map[string]json.RawMessage `json:"values"`
}

func (d *NodeSettingsDelivery) Validate() error {
	for _, p := range NodeValuesProblems(cloneRaw(d.Values)) {
		return NewError(CodeInvalidArgument, p.Message).WithField(p.Field)
	}
	return nil
}

func (d *NodeSettingsDelivery) Hash() string {
	if d == nil || len(d.Values) == 0 {
		return ""
	}
	b, _ := json.Marshal(d.Values)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

func (d *NodeSettingsDelivery) Int(key string) (int64, bool) {
	if d == nil {
		return 0, false
	}
	raw, ok := d.Values[key]
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(string(bytes.TrimSpace(raw)), 10, 64)
	return n, err == nil
}

func (d *NodeSettingsDelivery) String(key string) (string, bool) {
	if d == nil {
		return "", false
	}
	raw, ok := d.Values[key]
	if !ok {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

func (d *NodeSettingsDelivery) Strings(key string) ([]string, bool) {
	if d == nil {
		return nil, false
	}
	raw, ok := d.Values[key]
	if !ok {
		return nil, false
	}
	var s []string
	if json.Unmarshal(raw, &s) != nil {
		return nil, false
	}
	return s, true
}

func cloneRaw(m map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

type NodeConfigReport struct {
	FileSettings map[string]json.RawMessage `json:"file_settings,omitempty"`

	Roots []LegacyRoot `json:"roots,omitempty"`

	CertificateFiles int      `json:"certificate_files,omitempty"`
	CertificateNames []string `json:"certificate_names,omitempty"`

	OriginCredentialNames []string `json:"origin_credential_names,omitempty"`
}

type LegacyRoot struct {
	ShareID string `json:"share_id"`
	Path    string `json:"path"`
}

const maxReportedRoots = 64

const maxReportedCertNames = 32

const maxReportedCredNames = 64

func (c *NodeConfigReport) Validate() error {
	vk := NodeValueKeys()
	for k, v := range c.FileSettings {
		if _, typed := typedNodeKeys[k]; typed {
			var n int
			if json.Unmarshal(v, &n) != nil {
				return Errorf(CodeInvalidArgument, "file_settings.%s must be an integer", k).WithField("config.file_settings." + k)
			}
			continue
		}
		if _, ok := vk[k]; !ok {
			return Errorf(CodeInvalidArgument, "unknown node setting %q", k).WithField("config.file_settings")
		}
		if len(v) > 4096 {
			return Errorf(CodeInvalidArgument, "file_settings.%s too large", k).WithField("config.file_settings." + k)
		}
	}
	if len(c.Roots) > maxReportedRoots {
		return Errorf(CodeInvalidArgument, "at most %d roots", maxReportedRoots).WithField("config.roots")
	}
	for i, r := range c.Roots {
		if ValidateID(r.ShareID, PrefixShare) != nil || !validText(r.Path, 4096) || r.Path == "" {
			return Errorf(CodeInvalidArgument, "invalid root").WithField(fmt.Sprintf("config.roots[%d]", i))
		}
	}
	if c.CertificateFiles < 0 || len(c.CertificateNames) > maxReportedCertNames {
		return NewError(CodeInvalidArgument, "invalid certificate report").WithField("config.certificate_files")
	}
	for _, n := range c.CertificateNames {
		if !validText(n, 253) {
			return NewError(CodeInvalidArgument, "invalid certificate name").WithField("config.certificate_names")
		}
	}
	if len(c.OriginCredentialNames) > maxReportedCredNames {
		return NewError(CodeInvalidArgument, "too many origin credential names").WithField("config.origin_credential_names")
	}
	for _, n := range c.OriginCredentialNames {
		if len(n) > maxCredentialRef || !credentialRefRe.MatchString(n) {
			return NewError(CodeInvalidArgument, "invalid origin credential name").WithField("config.origin_credential_names")
		}
	}
	return nil
}

const PrefixAutomationRule = "arule"

const PrefixAlert = "alrt"

const PrefixApproval = "appr"

const PrefixNotification = "ntf"

type Delivery string

const DeliveryInApp Delivery = "in_app"

const DeliveryEmail Delivery = "email"

const DeliveryDisabled Delivery = "disabled"

func (d Delivery) Valid() bool {
	return d == DeliveryInApp || d == DeliveryEmail || d == DeliveryDisabled
}

func inRange(field string, v, lo, hi int) error {
	if v < lo || v > hi {
		return Errorf(CodeInvalidArgument, "%s must be between %d and %d", field, lo, hi).WithField(field)
	}
	return nil
}

type OriginKind string

const OriginShare OriginKind = "share"

const OriginProxy OriginKind = "proxy"

type EndpointKind string

const EndpointUpstream EndpointKind = "upstream"

const EndpointObject EndpointKind = "object"

func (k EndpointKind) Valid() bool { return k == EndpointUpstream || k == EndpointObject }

const MaxOriginEndpoints = 8

const MaxEndpointTimeout = 300

const MinHealthInterval = 2

const MaxHealthInterval = 3600

const MaxHealthTimeout = 60

const MaxHealthThreshold = 10

const MaxCacheTTL = 30 * 24 * 3600

const MaxStaleSeconds = 7 * 24 * 3600

const MaxCacheQueryParams = 32

const MaxCacheKeyHeaders = 8

const MaxObjectBytesLimit = 64 << 30

const MaxPurgePathLen = 2048

const MaxRetainedPurges = 64

const maxOriginURLLen = 2048

const maxObjectKeyPrefix = 1024

const maxHealthPath = 1024

const maxCredentialRef = 64

const maxEndpointName = 32

const maxHostHeader = 253 + 6

const maxBucketLen, minBucketLen = 63, 3

type OriginEndpoint struct {
	Name string       `json:"name"`
	Kind EndpointKind `json:"kind"`

	URL string `json:"url"`

	HostHeader string `json:"host_header,omitempty"`

	Bucket    string `json:"bucket,omitempty"`
	Region    string `json:"region,omitempty"`
	KeyPrefix string `json:"key_prefix,omitempty"`

	CredentialRef string `json:"credential_ref,omitempty"`

	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
}

type OriginHealthCheck struct {
	Path               string `json:"path,omitempty"`
	IntervalSeconds    int    `json:"interval_seconds,omitempty"`
	TimeoutSeconds     int    `json:"timeout_seconds,omitempty"`
	UnhealthyThreshold int    `json:"unhealthy_threshold,omitempty"`
	HealthyThreshold   int    `json:"healthy_threshold,omitempty"`
}

type CacheQuery string

const CacheQueryAll CacheQuery = "all"

const CacheQueryIgnore CacheQuery = "ignore"

const CacheQueryAllowlist CacheQuery = "allowlist"

func (q CacheQuery) Valid() bool {
	return q == CacheQueryAll || q == CacheQueryIgnore || q == CacheQueryAllowlist
}

type CachePolicy struct {
	DefaultTTLSeconds int `json:"default_ttl_seconds"`

	MaxTTLSeconds int `json:"max_ttl_seconds"`

	OverrideOrigin bool `json:"override_origin,omitempty"`

	StaleWhileRevalidateSeconds int `json:"stale_while_revalidate_seconds,omitempty"`

	StaleIfErrorSeconds int `json:"stale_if_error_seconds,omitempty"`

	Query       CacheQuery `json:"query"`
	QueryParams []string   `json:"query_params,omitempty"`

	KeyHeaders []string `json:"key_headers,omitempty"`

	MaxObjectBytes int64 `json:"max_object_bytes"`

	Sync *CacheSync `json:"sync,omitempty"`

	Share *CacheShare `json:"share,omitempty"`

	Negative *NegativeCache `json:"negative,omitempty"`
}

func (o *ServiceOrigin) IsProxy() bool { return o.Kind == OriginProxy }

var endpointNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

var credentialRefRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9_.-]{0,62}[a-z0-9])?$`)

var bucketRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

var regionRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

var queryParamRe = regexp.MustCompile(`^[A-Za-z0-9_.~\-\[\]]{1,64}$`)

var headerTokenRe = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]{1,64}$")

var forbiddenKeyHeaders = map[string]bool{
	"Authorization": true, "Proxy-Authorization": true, "Cookie": true, "Set-Cookie": true,
	"Host": true, "Connection": true, "Keep-Alive": true, "Te": true, "Trailer": true,
	"Transfer-Encoding": true, "Upgrade": true, "Proxy-Connection": true, "Content-Length": true,
	"Range": true, "If-Range": true, "If-None-Match": true, "If-Match": true,
	"If-Modified-Since": true, "If-Unmodified-Since": true, "Accept-Encoding": true,
	"X-Forwarded-For": true, "X-Forwarded-Host": true, "X-Forwarded-Proto": true, "Forwarded": true,
}

func ParseOriginNetworks(nets []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for i, s := range nets {
		p, err := netip.ParsePrefix(strings.TrimSpace(s))
		if err != nil {
			return nil, Errorf(CodeInvalidArgument, "network %q: want CIDR such as 10.0.0.0/8", s).WithField(fmt.Sprintf("[%d]", i))
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

func validateEndpoint(e OriginEndpoint, f string) error {
	if !endpointNameRe.MatchString(e.Name) || len(e.Name) > maxEndpointName {
		return Errorf(CodeInvalidArgument, "endpoint name %q: lowercase letters, digits and '-'", e.Name).WithField(f + ".name")
	}
	if !e.Kind.Valid() {
		return Errorf(CodeInvalidArgument, "endpoint kind must be upstream or object, got %q", e.Kind).WithField(f + ".kind")
	}
	if len(e.URL) > maxOriginURLLen {
		return NewError(CodeInvalidArgument, "url too long").WithField(f + ".url")
	}
	u, err := url.Parse(e.URL)
	switch {
	case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Hostname() == "":
		return Errorf(CodeInvalidArgument, "url %q must be an absolute http or https URL", e.URL).WithField(f + ".url")
	case u.User != nil:
		return NewError(CodeInvalidArgument, "url must not carry credentials; use credential_ref").WithField(f + ".url")
	case u.RawQuery != "" || u.Fragment != "" || strings.Contains(e.URL, "?") || strings.Contains(e.URL, "#"):
		return NewError(CodeInvalidArgument, "url must not have a query or fragment").WithField(f + ".url")
	case u.Opaque != "":
		return NewError(CodeInvalidArgument, "url must be hierarchical").WithField(f + ".url")
	}
	if p := u.Port(); p != "" {
		var n int
		if _, err := fmt.Sscanf(p, "%d", &n); err != nil || n < 1 || n > 65535 {
			return Errorf(CodeInvalidArgument, "url port %q invalid", p).WithField(f + ".url")
		}
	}
	host := u.Hostname()
	if _, err := netip.ParseAddr(host); err != nil && (len(host) > 253 || !hostnameRe.MatchString(host)) {
		return Errorf(CodeInvalidArgument, "url host %q is not a host name or IP address", host).WithField(f + ".url")
	}
	if pth := strings.Trim(u.Path, "/"); pth != "" {
		if e.Kind == EndpointObject {
			return NewError(CodeInvalidArgument, "object storage url must not have a path; use bucket and key_prefix").WithField(f + ".url")
		}
		if err := validateURLPath(pth); err != nil {
			return err.(*Error).WithField(f + ".url")
		}
	}
	if e.TimeoutSeconds < 1 || e.TimeoutSeconds > MaxEndpointTimeout {
		return Errorf(CodeInvalidArgument, "timeout_seconds must be 1-%d", MaxEndpointTimeout).WithField(f + ".timeout_seconds")
	}
	switch e.Kind {
	case EndpointUpstream:
		if e.Bucket != "" || e.KeyPrefix != "" || e.CredentialRef != "" || e.Region != "" {
			return NewError(CodeInvalidArgument, "bucket, region, key_prefix and credential_ref apply to object endpoints only").WithField(f)
		}
		if e.HostHeader != "" {
			h := e.HostHeader
			if hh, port, ok := strings.Cut(h, ":"); ok {
				var n int
				if _, err := fmt.Sscanf(port, "%d", &n); err != nil || n < 1 || n > 65535 {
					return Errorf(CodeInvalidArgument, "host_header %q invalid", e.HostHeader).WithField(f + ".host_header")
				}
				h = hh
			}
			if len(e.HostHeader) > maxHostHeader || !hostnameRe.MatchString(h) {
				return Errorf(CodeInvalidArgument, "host_header %q is not a host name", e.HostHeader).WithField(f + ".host_header")
			}
		}
	case EndpointObject:
		if e.HostHeader != "" {
			return NewError(CodeInvalidArgument, "host_header applies to upstream endpoints only").WithField(f + ".host_header")
		}
		if len(e.Bucket) < minBucketLen || len(e.Bucket) > maxBucketLen || !bucketRe.MatchString(e.Bucket) || strings.Contains(e.Bucket, "..") {
			return Errorf(CodeInvalidArgument, "bucket %q: 3-63 lowercase letters, digits, '.' and '-'", e.Bucket).WithField(f + ".bucket")
		}
		if !regionRe.MatchString(e.Region) {
			return Errorf(CodeInvalidArgument, "region %q invalid", e.Region).WithField(f + ".region")
		}
		if e.KeyPrefix != "" {
			if len(e.KeyPrefix) > maxObjectKeyPrefix {
				return NewError(CodeInvalidArgument, "key_prefix too long").WithField(f + ".key_prefix")
			}
			if err := validateURLPath(e.KeyPrefix); err != nil {
				return err.(*Error).WithField(f + ".key_prefix")
			}
		}
		if e.CredentialRef != "" && (len(e.CredentialRef) > maxCredentialRef || !credentialRefRe.MatchString(e.CredentialRef)) {
			return Errorf(CodeInvalidArgument, "credential_ref %q: lowercase letters, digits, '.', '_' and '-'", e.CredentialRef).WithField(f + ".credential_ref")
		}
	}
	return nil
}

func validateURLPath(p string) error {
	if p == "" || len(p) > MaxPurgePathLen || !utf8.ValidString(p) {
		return Errorf(CodeInvalidArgument, "path %q empty, too long or not UTF-8", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return Errorf(CodeInvalidArgument, "path %q is not clean and relative", p)
		}
		for _, r := range seg {
			if r < 0x20 || r == 0x7f || r == '\\' || r == '?' || r == '#' {
				return Errorf(CodeInvalidArgument, "path %q contains forbidden character %q", p, r)
			}
		}
	}
	return nil
}

func validateOrigin(o *ServiceOrigin) error {
	switch o.Kind {
	case "", OriginShare:
		if len(o.Endpoints) > 0 || o.HealthCheck != nil {
			return NewError(CodeInvalidArgument, "endpoints and health_check apply to proxy origins only").WithField("origin.endpoints")
		}
		return nil
	case OriginProxy:
	default:
		return Errorf(CodeInvalidArgument, "origin kind must be share or proxy, got %q", o.Kind).WithField("origin.kind")
	}
	if o.ShareID != "" || o.Path != "" {
		return NewError(CodeInvalidArgument, "proxy origins take no share_id or path").WithField("origin.share_id")
	}
	if len(o.Endpoints) == 0 || len(o.Endpoints) > MaxOriginEndpoints {
		return Errorf(CodeInvalidArgument, "1-%d endpoints required", MaxOriginEndpoints).WithField("origin.endpoints")
	}
	seen := map[string]bool{}
	for i, e := range o.Endpoints {
		f := fmt.Sprintf("origin.endpoints[%d]", i)
		if err := validateEndpoint(e, f); err != nil {
			return err
		}
		if seen[e.Name] {
			return Errorf(CodeInvalidArgument, "duplicate endpoint name %q", e.Name).WithField(f + ".name")
		}
		seen[e.Name] = true
	}
	if h := o.HealthCheck; h != nil {
		if h.Path != "" {
			if len(h.Path) > maxHealthPath {
				return NewError(CodeInvalidArgument, "health_check.path too long").WithField("origin.health_check.path")
			}
			if err := validateURLPath(h.Path); err != nil {
				return err.(*Error).WithField("origin.health_check.path")
			}
		}
		switch {
		case h.IntervalSeconds < MinHealthInterval || h.IntervalSeconds > MaxHealthInterval:
			return Errorf(CodeInvalidArgument, "interval_seconds must be %d-%d", MinHealthInterval, MaxHealthInterval).WithField("origin.health_check.interval_seconds")
		case h.TimeoutSeconds < 1 || h.TimeoutSeconds > MaxHealthTimeout || h.TimeoutSeconds > h.IntervalSeconds:
			return Errorf(CodeInvalidArgument, "timeout_seconds must be 1-%d and at most interval_seconds", MaxHealthTimeout).WithField("origin.health_check.timeout_seconds")
		case h.UnhealthyThreshold < 1 || h.UnhealthyThreshold > MaxHealthThreshold:
			return Errorf(CodeInvalidArgument, "unhealthy_threshold must be 1-%d", MaxHealthThreshold).WithField("origin.health_check.unhealthy_threshold")
		case h.HealthyThreshold < 1 || h.HealthyThreshold > MaxHealthThreshold:
			return Errorf(CodeInvalidArgument, "healthy_threshold must be 1-%d", MaxHealthThreshold).WithField("origin.health_check.healthy_threshold")
		}
	}
	return nil
}

func (c *CachePolicy) Validate() error {
	switch {
	case c.DefaultTTLSeconds < 0 || c.DefaultTTLSeconds > MaxCacheTTL:
		return Errorf(CodeInvalidArgument, "default_ttl_seconds must be 0-%d", MaxCacheTTL).WithField("cache.default_ttl_seconds")
	case c.MaxTTLSeconds < 1 || c.MaxTTLSeconds > MaxCacheTTL:
		return Errorf(CodeInvalidArgument, "max_ttl_seconds must be 1-%d", MaxCacheTTL).WithField("cache.max_ttl_seconds")
	case c.DefaultTTLSeconds > c.MaxTTLSeconds:
		return NewError(CodeInvalidArgument, "default_ttl_seconds exceeds max_ttl_seconds").WithField("cache.default_ttl_seconds")
	case c.OverrideOrigin && c.DefaultTTLSeconds == 0:
		return NewError(CodeInvalidArgument, "override_origin needs a default_ttl_seconds").WithField("cache.default_ttl_seconds")
	case c.StaleWhileRevalidateSeconds < 0 || c.StaleWhileRevalidateSeconds > MaxStaleSeconds:
		return Errorf(CodeInvalidArgument, "stale_while_revalidate_seconds must be 0-%d", MaxStaleSeconds).WithField("cache.stale_while_revalidate_seconds")
	case c.StaleIfErrorSeconds < 0 || c.StaleIfErrorSeconds > MaxStaleSeconds:
		return Errorf(CodeInvalidArgument, "stale_if_error_seconds must be 0-%d", MaxStaleSeconds).WithField("cache.stale_if_error_seconds")
	case !c.Query.Valid():
		return Errorf(CodeInvalidArgument, "query must be all, ignore or allowlist, got %q", c.Query).WithField("cache.query")
	case c.Query != CacheQueryAllowlist && len(c.QueryParams) > 0:
		return NewError(CodeInvalidArgument, "query_params need query allowlist").WithField("cache.query_params")
	case c.Query == CacheQueryAllowlist && (len(c.QueryParams) == 0 || len(c.QueryParams) > MaxCacheQueryParams):
		return Errorf(CodeInvalidArgument, "allowlist needs 1-%d query_params", MaxCacheQueryParams).WithField("cache.query_params")
	case len(c.KeyHeaders) > MaxCacheKeyHeaders:
		return Errorf(CodeInvalidArgument, "at most %d key_headers", MaxCacheKeyHeaders).WithField("cache.key_headers")
	case c.MaxObjectBytes < 1 || c.MaxObjectBytes > MaxObjectBytesLimit:
		return Errorf(CodeInvalidArgument, "max_object_bytes must be 1-%d", int64(MaxObjectBytesLimit)).WithField("cache.max_object_bytes")
	}
	seen := map[string]bool{}
	for i, q := range c.QueryParams {
		if !queryParamRe.MatchString(q) || seen[q] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate query parameter %q", q).WithField(fmt.Sprintf("cache.query_params[%d]", i))
		}
		seen[q] = true
	}
	for i, h := range c.KeyHeaders {
		f := fmt.Sprintf("cache.key_headers[%d]", i)
		if !headerTokenRe.MatchString(h) || h != http.CanonicalHeaderKey(h) || seen["h:"+h] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate header %q", h).WithField(f)
		}
		if forbiddenKeyHeaders[h] {
			return Errorf(CodeInvalidArgument, "header %q cannot be part of the cache key", h).WithField(f)
		}
		seen["h:"+h] = true
	}
	if err := c.Negative.validate(); err != nil {
		return err
	}
	if c.Sync != nil {
		if err := c.Sync.validate(c.MaxObjectBytes); err != nil {
			return err
		}
	}
	if c.Share != nil {
		return c.Share.validate(c.MaxObjectBytes)
	}
	return nil
}

func (p *NodePurge) Matches(path string) bool {
	if p.All {
		return true
	}
	for _, x := range p.Paths {
		if x == path {
			return true
		}
	}
	for _, x := range p.Prefixes {
		if strings.HasPrefix(path, x) {
			return true
		}
	}
	return false
}

type NodePurge struct {
	Seq      uint64   `json:"seq"`
	Paths    []string `json:"paths,omitempty"`
	Prefixes []string `json:"prefixes,omitempty"`
	All      bool     `json:"all,omitempty"`
}

func validateNodeProxy(s *NodeService) error {
	o := ServiceOrigin{Kind: s.OriginKind, ShareID: s.ShareID, Path: s.OriginPath, Endpoints: s.Endpoints, HealthCheck: s.HealthCheck}
	if err := validateOrigin(&o); err != nil {
		return err
	}
	if s.Cache != nil {
		if !o.IsProxy() {
			return NewError(CodeInvalidArgument, "cache applies to proxy origins only").WithField("cache")
		}
		if err := s.Cache.Validate(); err != nil {
			return err
		}
	}
	if len(s.Purges) > MaxRetainedPurges {
		return NewError(CodeInvalidArgument, "too many purges").WithField("purges")
	}
	for i, p := range s.Purges {
		if p.Seq <= s.PurgeFloor || p.Seq > s.PurgeSeq {
			return NewError(CodeInvalidArgument, "purge sequence outside (purge_floor, purge_seq]").WithField(fmt.Sprintf("purges[%d].seq", i))
		}
	}
	if s.PurgeFloor > s.PurgeSeq {
		return NewError(CodeInvalidArgument, "purge_floor exceeds purge_seq").WithField("purge_floor")
	}
	return nil
}

const MaxNodeOriginCredentials = 256

type NodeOriginCredential struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Revision uint64 `json:"revision"`
}

func validateNodeOriginCredentials(refs []NodeOriginCredential, uploads []string) error {
	if len(refs) > MaxNodeOriginCredentials {
		return Errorf(CodeInvalidArgument, "at most %d origin credentials", MaxNodeOriginCredentials).WithField("origin_credentials")
	}
	seen := map[string]bool{}
	for i, r := range refs {
		f := fmt.Sprintf("origin_credentials[%d]", i)
		if ValidateID(r.ID, PrefixStoredCredential) != nil || seen[r.ID] {
			return NewError(CodeInvalidArgument, "invalid or duplicate stored credential ID").WithField(f + ".id")
		}
		seen[r.ID] = true
		if !validText(r.Name, 128) || r.Revision == 0 {
			return NewError(CodeInvalidArgument, "invalid origin credential reference").WithField(f)
		}
	}
	if len(uploads) > maxReportedCredNames {
		return NewError(CodeInvalidArgument, "too many credential uploads").WithField("credential_uploads")
	}
	for i, n := range uploads {
		if len(n) > maxCredentialRef || !credentialRefRe.MatchString(n) {
			return NewError(CodeInvalidArgument, "invalid credential name").WithField(fmt.Sprintf("credential_uploads[%d]", i))
		}
	}
	return nil
}

const MaxPeerLinks = 4096

type Exposure string

const ExposurePublic Exposure = "public"

const ExposureInternal Exposure = "internal"

func (e Exposure) Valid() bool { return e == ExposurePublic || e == ExposureInternal }

func validateExposure(e Exposure, field string) error {
	if e != "" && !e.Valid() {
		return Errorf(CodeInvalidArgument, "exposure must be public or internal, got %q", e).WithField(field)
	}
	return nil
}

type LinkMode string

const LinkDirect LinkMode = "direct"

const LinkReverse LinkMode = "reverse"

const LinkNone LinkMode = "none"

func (m LinkMode) Valid() bool { return m == LinkDirect || m == LinkReverse || m == LinkNone }

type PeerLink struct {
	PeerID string `json:"peer_id"`

	Pull LinkMode `json:"pull,omitempty"`

	Serve LinkMode `json:"serve,omitempty"`

	Address string `json:"address,omitempty"`

	Reason string `json:"reason,omitempty"`
}

func (l PeerLink) PullMode() LinkMode {
	if l.Pull == "" {
		return LinkDirect
	}
	return l.Pull
}

func (l PeerLink) ServeMode() LinkMode {
	if l.Serve == "" {
		return LinkDirect
	}
	return l.Serve
}

func validatePeerLinks(ls []PeerLink, self string) error {
	if len(ls) > MaxPeerLinks {
		return Errorf(CodeInvalidArgument, "at most %d peer links", MaxPeerLinks).WithField("peer_links")
	}
	seen := map[string]bool{}
	for i, l := range ls {
		f := fmt.Sprintf("peer_links[%d]", i)
		if err := ValidateID(l.PeerID, PrefixNode); err != nil || l.PeerID == self || seen[l.PeerID] {
			return NewError(CodeInvalidArgument, "invalid or duplicate peer").WithField(f + ".peer_id")
		}
		seen[l.PeerID] = true
		if l.Pull != "" && !l.Pull.Valid() {
			return Errorf(CodeInvalidArgument, "unknown link mode %q", l.Pull).WithField(f + ".pull")
		}
		if l.Serve != "" && !l.Serve.Valid() {
			return Errorf(CodeInvalidArgument, "unknown link mode %q", l.Serve).WithField(f + ".serve")
		}
		if l.Address != "" {
			if err := ValidatePeerAddress(l.Address, false); err != nil {
				return err.(*Error).WithField(f + ".address")
			}
		}
		if l.ServeMode() == LinkReverse && l.Address == "" {
			return NewError(CodeInvalidArgument, "a reversed link needs the address to dial").WithField(f + ".address")
		}
		if !validText(l.Reason, 256) {
			return NewError(CodeInvalidArgument, "reason must be at most 256 printable characters").WithField(f + ".reason")
		}
	}
	return nil
}

const MaxCapabilities = 16

const MaxPeerSetMembers = MaxSharePeers + 1

var capabilityRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

type PeerSetAck struct {
	ShareID  string `json:"share_id"`
	Epoch    string `json:"epoch"`
	Revision uint64 `json:"revision"`
	Hash     string `json:"hash"`
}

type PeerSetUpdate struct {
	ShareID  string      `json:"share_id"`
	Epoch    string      `json:"epoch"`
	Revision uint64      `json:"revision"`
	Hash     string      `json:"hash"`
	Full     bool        `json:"full,omitempty"`
	Peers    []SharePeer `json:"peers,omitempty"`
	Removed  []string    `json:"removed,omitempty"`
}

func (h *Heartbeat) HasCapability(c string) bool { return slices.Contains(h.Capabilities, c) }

func validateCapabilities(cs []string) error {
	if len(cs) > MaxCapabilities {
		return Errorf(CodeInvalidArgument, "at most %d capabilities", MaxCapabilities).WithField("capabilities")
	}
	for i, c := range cs {

		if !capabilityRe.MatchString(c) || slices.Contains(cs[:i], c) {
			return Errorf(CodeInvalidArgument, "invalid or duplicate capability %q", c).WithField(fmt.Sprintf("capabilities[%d]", i))
		}
	}
	return nil
}

func validatePeerSetAcks(acks []PeerSetAck) error {
	if len(acks) > MaxNodeShares {
		return Errorf(CodeInvalidArgument, "at most %d peer sets", MaxNodeShares).WithField("peer_sets")
	}
	seen := map[string]bool{}
	for i, a := range acks {
		f := fmt.Sprintf("peer_sets[%d]", i)
		if err := ValidateID(a.ShareID, PrefixShare); err != nil || seen[a.ShareID] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate share id %q", a.ShareID).WithField(f + ".share_id")
		}
		seen[a.ShareID] = true
		if a.Epoch != "" && !bootIDRe.MatchString(a.Epoch) {
			return NewError(CodeInvalidArgument, "malformed epoch").WithField(f + ".epoch")
		}
		if a.Hash != "" && !hashRe.MatchString(a.Hash) {
			return NewError(CodeInvalidArgument, "hash must be sha256:<64 lowercase hex>").WithField(f + ".hash")
		}
	}
	return nil
}

func (u *PeerSetUpdate) Validate() error {
	if err := ValidateID(u.ShareID, PrefixShare); err != nil {
		return err.(*Error).WithField("share_id")
	}
	if !bootIDRe.MatchString(u.Epoch) {
		return NewError(CodeInvalidArgument, "malformed epoch").WithField("epoch")
	}
	if u.Revision == 0 {
		return NewError(CodeInvalidArgument, "revision starts at 1").WithField("revision")
	}
	if !hashRe.MatchString(u.Hash) {
		return NewError(CodeInvalidArgument, "hash must be sha256:<64 lowercase hex>").WithField("hash")
	}
	if len(u.Peers) > MaxPeerSetMembers || len(u.Removed) > MaxPeerSetMembers {
		return Errorf(CodeInvalidArgument, "at most %d peers per peer set", MaxPeerSetMembers).WithField("peers")
	}
	if u.Full && len(u.Removed) > 0 {
		return NewError(CodeInvalidArgument, "a full peer set removes nothing").WithField("removed")
	}
	seen := map[string]bool{}
	for i, p := range u.Peers {
		f := fmt.Sprintf("peers[%d]", i)
		if err := ValidateID(p.NodeID, PrefixNode); err != nil || seen[p.NodeID] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate node id %q", p.NodeID).WithField(f + ".node_id")
		}
		seen[p.NodeID] = true
		if !p.Role.Valid() {
			return Errorf(CodeInvalidArgument, "unknown role %q", p.Role).WithField(f + ".role")
		}
		if p.Address != "" {
			if err := ValidatePeerAddress(p.Address, false); err != nil {
				return err.(*Error).WithField(f + ".address")
			}
		}
	}
	for i, id := range u.Removed {
		if err := ValidateID(id, PrefixNode); err != nil || seen[id] {
			return Errorf(CodeInvalidArgument, "invalid, duplicate or re-added node id %q", id).WithField(fmt.Sprintf("removed[%d]", i))
		}
		seen[id] = true
	}
	return nil
}

func validatePeerSetUpdates(us []PeerSetUpdate) error {
	if len(us) > MaxNodeShares {
		return Errorf(CodeInvalidArgument, "at most %d peer sets", MaxNodeShares).WithField("peer_sets")
	}
	seen := map[string]bool{}
	for i := range us {
		if err := us[i].Validate(); err != nil {
			e := err.(*Error)
			return e.WithField(fmt.Sprintf("peer_sets[%d].%s", i, e.Field))
		}
		if seen[us[i].ShareID] {
			return Errorf(CodeInvalidArgument, "duplicate share id %q", us[i].ShareID).WithField(fmt.Sprintf("peer_sets[%d].share_id", i))
		}
		seen[us[i].ShareID] = true
	}
	return nil
}

const MaxPlacementCopies = 16

const MaxPlacementFilters = 64

type SharePlacement struct {
	Copies int `json:"copies"`

	SiteIDs []string `json:"site_ids,omitempty"`

	GroupIDs []string `json:"group_ids,omitempty"`
}

func (p *SharePlacement) Hashed() bool { return p != nil && p.Copies > 0 }

func (p *SharePlacement) Validate() error {
	if p.Copies < 0 || p.Copies > MaxPlacementCopies {
		return Errorf(CodeInvalidArgument, "copies must be 0 (full replication) to %d", MaxPlacementCopies).WithField("copies")
	}
	check := func(ids []string, prefix, field string) error {
		if len(ids) > MaxPlacementFilters {
			return Errorf(CodeInvalidArgument, "at most %d entries", MaxPlacementFilters).WithField(field)
		}
		seen := map[string]bool{}
		for i, id := range ids {
			if err := ValidateID(id, prefix); err != nil || seen[id] {
				return Errorf(CodeInvalidArgument, "invalid or duplicate id %q", id).WithField(fmt.Sprintf("%s[%d]", field, i))
			}
			seen[id] = true
		}
		return nil
	}
	if err := check(p.SiteIDs, PrefixSite, "site_ids"); err != nil {
		return err
	}
	return check(p.GroupIDs, PrefixGroup, "group_ids")
}

const PrefixReachEnrollment = "rch"

func init() { idPrefixes[PrefixReachEnrollment] = true }

type ReachMode string

const ReachNodeDials ReachMode = "node_dials"

const ReachControllerDials ReachMode = "controller_dials"

func (m ReachMode) Valid() bool { return m == ReachNodeDials || m == ReachControllerDials }

type NodeReachDelivery struct {
	Mode ReachMode `json:"mode"`
}

func (d *NodeReachDelivery) Validate() error {
	if !d.Mode.Valid() {
		return Errorf(CodeInvalidArgument, "unknown reach mode %q", d.Mode).WithField("reach.mode")
	}
	return nil
}

type ResourceKind string

type Revision struct {
	Schema     string       `json:"schema"`
	Kind       ResourceKind `json:"kind"`
	ResourceID string       `json:"resource_id"`
	Number     uint64       `json:"number"`
	Parent     uint64       `json:"parent"`
	CreatedAt  time.Time    `json:"created_at"`
	Actor      Actor        `json:"actor"`
	Summary    string       `json:"summary,omitempty"`
}

func (r *Revision) Validate() error {
	if err := CheckSchema(r.Schema, SchemaRevision); err != nil {
		return err
	}
	if r.Kind == "" {
		return NewError(CodeInvalidArgument, "kind required").WithField("kind")
	}
	if r.ResourceID == "" {
		return NewError(CodeInvalidArgument, "resource_id required").WithField("resource_id")
	}
	if r.Number == 0 || r.Parent != r.Number-1 {
		return NewError(CodeInvalidArgument, "number must be >= 1 and parent must equal number-1").WithField("number")
	}
	if r.CreatedAt.IsZero() {
		return NewError(CodeInvalidArgument, "created_at required").WithField("created_at")
	}
	if err := r.Actor.Validate(); err != nil {
		return err.(*Error).WithField("actor." + err.(*Error).Field)
	}
	return nil
}

const PrefixDraft = "sdr"

const PrefixRollout = "rol"

const MaxNodeListeners = 8

type NodeListenerKind string

const NodeListenerLookupHTTP NodeListenerKind = "lookup_http"

const NodeListenerEdgeHTTP NodeListenerKind = "edge_http"

const NodeListenerEdgeHTTPS NodeListenerKind = "edge_https"

func (k NodeListenerKind) Valid() bool {
	return k == NodeListenerLookupHTTP || k == NodeListenerEdgeHTTP || k == NodeListenerEdgeHTTPS
}

type NodeListener struct {
	Kind    NodeListenerKind `json:"kind"`
	Address string           `json:"address"`
}

func validateListeners(ls []NodeListener, field string, allowEmptyHost bool) error {
	if len(ls) > MaxNodeListeners {
		return Errorf(CodeInvalidArgument, "at most %d listeners", MaxNodeListeners).WithField(field)
	}
	seen := map[NodeListenerKind]bool{}
	for i, l := range ls {
		f := fmt.Sprintf("%s[%d]", field, i)
		if !l.Kind.Valid() || seen[l.Kind] {
			return Errorf(CodeInvalidArgument, "unknown or duplicate listener kind %q", l.Kind).WithField(f + ".kind")
		}
		seen[l.Kind] = true
		if err := ValidatePeerAddress(l.Address, allowEmptyHost); err != nil {
			return err.(*Error).WithField(f + ".address")
		}
	}
	return nil
}

const MaxZoneLookups = 16

const MaxRouteEdges = 1000

const MaxNodeRoutes = 1000

const MaxEdgeHosts = 64

type RoutingStrategy string

const StrategyLeastUtilization RoutingStrategy = "least_utilization"

const StrategyLeastConnections RoutingStrategy = "least_connections"

const StrategyWeightedRoundRobin RoutingStrategy = "weighted_round_robin"

const StrategyConsistentHash RoutingStrategy = "consistent_hash"

var RoutingStrategies = []RoutingStrategy{StrategyLeastUtilization, StrategyLeastConnections,
	StrategyWeightedRoundRobin, StrategyConsistentHash}

func (s RoutingStrategy) Valid() bool {
	for _, k := range RoutingStrategies {
		if s == k {
			return true
		}
	}
	return false
}

type RouteEdge struct {
	NodeID string `json:"node_id"`
	SiteID string `json:"site_id"`

	Host string `json:"host"`

	Address string `json:"address,omitempty"`

	State TargetState `json:"state"`

	Internal bool `json:"internal,omitempty"`
}

type NodeRoute struct {
	RouteID  string `json:"route_id"`
	Revision uint64 `json:"revision"`
	Hostname string `json:"hostname"`

	Scope           ZoneScope       `json:"scope,omitempty"`
	Sites           []RouteSite     `json:"sites,omitempty"`
	SiteID          string          `json:"site_id"`
	FallbackSiteID  string          `json:"fallback_site_id,omitempty"`
	Strategy        RoutingStrategy `json:"strategy"`
	ServiceID       string          `json:"service_id"`
	ServiceRevision uint64          `json:"service_revision"`
	PathPrefix      string          `json:"path_prefix"`
	Listeners       []ListenerKind  `json:"listeners"`
	ShareID         string          `json:"share_id"`

	Proxy         bool   `json:"proxy,omitempty"`
	OriginPath    string `json:"origin_path,omitempty"`
	IndexDocument string `json:"index_document,omitempty"`

	Exclusions       []string         `json:"exclusions,omitempty"`
	PolicyTTLSeconds int              `json:"policy_ttl_seconds"`
	Suspended        SuspensionReason `json:"suspended,omitempty"`
	Edges            []RouteEdge      `json:"edges"`

	CertificateID string `json:"certificate_id,omitempty"`

	EdgeDecides bool `json:"edge_decides,omitempty"`

	CORS *CORS `json:"cors,omitempty"`
}

func (r *NodeRoute) validate() error {
	if err := ValidateID(r.RouteID, PrefixZone); err != nil {
		return err.(*Error).WithField("route_id")
	}
	if r.Revision == 0 || r.ServiceRevision == 0 {
		return NewError(CodeInvalidArgument, "revision starts at 1").WithField("revision")
	}
	if err := ValidateDomain(r.Hostname); err != nil {
		return err.(*Error).WithField("hostname")
	}
	global := r.Scope == ZoneScopeGlobal
	sites := map[string]bool{}
	switch {
	case !r.Scope.Valid():
		return Errorf(CodeInvalidArgument, "unknown scope %q", r.Scope).WithField("scope")
	case global:
		if r.SiteID != "" || r.FallbackSiteID != "" {
			return NewError(CodeInvalidArgument, "a global route has no site or fallback site").WithField("site_id")
		}
		if len(r.Sites) > MaxZoneSites {
			return Errorf(CodeInvalidArgument, "at most %d sites", MaxZoneSites).WithField("sites")
		}
		for i, s := range r.Sites {
			f := fmt.Sprintf("sites[%d]", i)
			if err := ValidateID(s.ID, PrefixSite); err != nil || sites[s.ID] {
				return NewError(CodeInvalidArgument, "invalid or duplicate site").WithField(f + ".id")
			}
			sites[s.ID] = true
			if (s.Latitude == nil) != (s.Longitude == nil) || (s.Located() && !validCoord(*s.Latitude, *s.Longitude)) {
				return NewError(CodeInvalidArgument, "invalid site location").WithField(f + ".latitude")
			}
			if !validText(s.Name, 256) {
				return NewError(CodeInvalidArgument, "site name too long or not printable").WithField(f + ".name")
			}
		}
	default:
		if err := ValidateID(r.SiteID, PrefixSite); err != nil {
			return err.(*Error).WithField("site_id")
		}
		if len(r.Sites) > 0 {
			return NewError(CodeInvalidArgument, "sites are for global routes").WithField("sites")
		}
		if r.FallbackSiteID != "" {
			if err := ValidateID(r.FallbackSiteID, PrefixSite); err != nil || r.FallbackSiteID == r.SiteID {
				return NewError(CodeInvalidArgument, "invalid fallback site").WithField("fallback_site_id")
			}
		}
	}
	if !r.Strategy.Valid() {
		return Errorf(CodeInvalidArgument, "unknown strategy %q", r.Strategy).WithField("strategy")
	}
	if err := ValidateID(r.ServiceID, PrefixService); err != nil {
		return err.(*Error).WithField("service_id")
	}
	if r.Suspended != "" && !r.Suspended.Valid() {
		return Errorf(CodeInvalidArgument, "unknown suspension %q", r.Suspended).WithField("suspended")
	}

	if r.Proxy && (r.ShareID != "" || r.OriginPath != "" || len(r.Exclusions) > 0) {
		return NewError(CodeInvalidArgument, "a proxy route has no share, origin path or exclusions").WithField("share_id")
	}
	if err := validateBinding("route", []string{r.Hostname}, r.PathPrefix, r.Listeners, r.ShareID, r.OriginPath, r.IndexDocument, r.PolicyTTLSeconds, r.Proxy); err != nil {
		return err
	}
	if _, err := CompileExclusions(r.Exclusions); err != nil {
		return Errorf(CodeInvalidArgument, "invalid exclusions: %v", err).WithField("exclusions")
	}
	if r.CertificateID != "" {
		if err := ValidateID(r.CertificateID, PrefixCertificate); err != nil {
			return err.(*Error).WithField("certificate_id")
		}
	}
	if len(r.Edges) > MaxRouteEdges {
		return Errorf(CodeInvalidArgument, "at most %d edges", MaxRouteEdges).WithField("edges")
	}
	seen := map[string]bool{}
	for i, e := range r.Edges {
		f := fmt.Sprintf("edges[%d]", i)
		if err := ValidateID(e.NodeID, PrefixNode); err != nil || seen[e.NodeID] {
			return NewError(CodeInvalidArgument, "invalid or duplicate node").WithField(f + ".node_id")
		}
		seen[e.NodeID] = true
		if global && !sites[e.SiteID] {
			return NewError(CodeInvalidArgument, "edge is outside the route's sites").WithField(f + ".site_id")
		}
		if !global && e.SiteID != r.SiteID && (r.FallbackSiteID == "" || e.SiteID != r.FallbackSiteID) {
			return NewError(CodeInvalidArgument, "edge is outside the route's site and fallback site").WithField(f + ".site_id")
		}
		if err := ValidateDomain(e.Host); err != nil || e.Host == r.Hostname {
			return NewError(CodeInvalidArgument, "invalid edge host").WithField(f + ".host")
		}
		if e.Address != "" {
			if err := ValidatePeerAddress(e.Address, false); err != nil {
				return err.(*Error).WithField(f + ".address")
			}
		}
		switch e.State {
		case TargetServing, TargetHeld, TargetDraining, TargetMaintenance:
		default:
			return Errorf(CodeInvalidArgument, "unknown edge state %q", e.State).WithField(f + ".state")
		}
	}
	return nil
}

func validateNodeRoutes(routes []NodeRoute) error {
	if len(routes) > MaxNodeRoutes {
		return Errorf(CodeInvalidArgument, "at most %d routes", MaxNodeRoutes).WithField("routes")
	}
	seen := map[string]bool{}
	for i := range routes {
		f := fmt.Sprintf("routes[%d]", i)
		if err := routes[i].validate(); err != nil {
			e := err.(*Error)
			return e.WithField(f + "." + e.Field)
		}
		if seen[routes[i].RouteID] {
			return NewError(CodeInvalidArgument, "duplicate route").WithField(f + ".route_id")
		}
		seen[routes[i].RouteID] = true
	}
	return nil
}

func validateEdgeHosts(svc *NodeService) error {
	if len(svc.EdgeHosts) > MaxEdgeHosts {
		return Errorf(CodeInvalidArgument, "at most %d edge hosts", MaxEdgeHosts).WithField("edge_hosts")
	}
	for i, h := range svc.EdgeHosts {
		if err := ValidateDomain(h); err != nil {
			return err.(*Error).WithField(fmt.Sprintf("edge_hosts[%d]", i))
		}
	}
	return validateIDList(svc.LookupNodeIDs, PrefixNode, "lookup_node_ids", MaxZoneLookups*MaxEdgeHosts)
}

const SchemaNode = "eridian.node/v1"

const SchemaRevision = "eridian.revision/v1"

const SchemaHeartbeat = "eridian.heartbeat/v1"

const SchemaControl = "eridian.control/v1"

const SchemaClusterSnapshot = "eridian.cluster_snapshot/v1"

const SchemaSite = "eridian.site/v1"

const SchemaGroup = "eridian.group/v1"

const SchemaShare = "eridian.share/v1"

const SchemaService = "eridian.service/v1"

type Validator interface {
	Validate() error
}

func Decode(data []byte, want string, v any) error {
	var head struct {
		Schema string `json:"schema"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return Errorf(CodeInvalidArgument, "malformed JSON: %v", err)
	}
	if err := CheckSchema(head.Schema, want); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(v); err != nil {
		return Errorf(CodeInvalidArgument, "decode %s: %v", want, err)
	}
	if val, ok := v.(Validator); ok {
		if err := val.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func CheckSchema(got, want string) error {
	if got == want {
		return nil
	}
	if got == "" {
		return NewError(CodeInvalidArgument, "missing schema field").WithField("schema")
	}
	gk, gv, _ := strings.Cut(got, "/")
	wk, _, _ := strings.Cut(want, "/")
	if gk != wk {
		return Errorf(CodeInvalidArgument, "schema %q is not a %q document", got, want).WithField("schema")
	}
	return &Error{
		Code:    CodeUnsupportedSchema,
		Message: fmt.Sprintf("schema version %q is not supported; this build reads %q", gv, want),
		Field:   "schema",
	}
}

const MaxServiceDomains = 32

const MaxServiceSelectors = 64

const MaxServiceNodes = 1000

const MaxPathPrefixLen = 1024

const MinPolicyTTL = 60

const MaxPolicyTTL = 7 * 24 * 3600

type ListenerKind string

const ListenerHTTP ListenerKind = "http"

const ListenerHTTPS ListenerKind = "https"

func (k ListenerKind) Valid() bool { return k == ListenerHTTP || k == ListenerHTTPS }

type ServiceOrigin struct {
	Kind    OriginKind `json:"kind,omitempty"`
	ShareID string     `json:"share_id,omitempty"`

	Path string `json:"path,omitempty"`

	Endpoints []OriginEndpoint `json:"endpoints,omitempty"`

	HealthCheck *OriginHealthCheck `json:"health_check,omitempty"`
}

type ServiceTargets struct {
	SiteIDs        []string `json:"site_ids,omitempty"`
	GroupIDs       []string `json:"group_ids,omitempty"`
	NodeIDs        []string `json:"node_ids,omitempty"`
	ExcludeNodeIDs []string `json:"exclude_node_ids,omitempty"`
}

type Service struct {
	Schema      string `json:"schema"`
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`

	Domains []string `json:"domains"`

	PathPrefix string         `json:"path_prefix"`
	Listeners  []ListenerKind `json:"listeners"`
	Origin     ServiceOrigin  `json:"origin"`
	Targets    ServiceTargets `json:"targets"`

	IndexDocument    string `json:"index_document,omitempty"`
	PolicyTTLSeconds int    `json:"policy_ttl_seconds"`

	CustomerID string `json:"customer_id,omitempty"`

	Cache *CachePolicy `json:"cache,omitempty"`

	TLS      *ServiceTLS `json:"tls,omitempty"`
	Revision uint64      `json:"revision"`

	EdgeFeatures
}

type TargetState string

const TargetServing TargetState = "serving"

const TargetHeld TargetState = "held"

const TargetDraining TargetState = "draining"

const TargetMaintenance TargetState = "maintenance"

type NodeService struct {
	ServiceID        string         `json:"service_id"`
	Name             string         `json:"name"`
	Revision         uint64         `json:"revision"`
	Domains          []string       `json:"domains"`
	PathPrefix       string         `json:"path_prefix"`
	Listeners        []ListenerKind `json:"listeners"`
	ShareID          string         `json:"share_id"`
	OriginPath       string         `json:"origin_path,omitempty"`
	IndexDocument    string         `json:"index_document,omitempty"`
	PolicyTTLSeconds int            `json:"policy_ttl_seconds"`

	CustomerID string `json:"customer_id,omitempty"`

	Suspended SuspensionReason `json:"suspended,omitempty"`

	EdgeHosts []string `json:"edge_hosts,omitempty"`

	LookupNodeIDs []string `json:"lookup_node_ids,omitempty"`

	OriginKind  OriginKind         `json:"origin_kind,omitempty"`
	Endpoints   []OriginEndpoint   `json:"endpoints,omitempty"`
	HealthCheck *OriginHealthCheck `json:"health_check,omitempty"`
	Cache       *CachePolicy       `json:"cache,omitempty"`

	PurgeSeq   uint64      `json:"purge_seq,omitempty"`
	PurgeFloor uint64      `json:"purge_floor,omitempty"`
	Purges     []NodePurge `json:"purges,omitempty"`

	TLS *ServiceTLS `json:"tls,omitempty"`

	CacheSyncPeers []CacheSyncPeer `json:"cache_sync_peers,omitempty"`

	CacheShare *NodeCacheShare `json:"cache_share,omitempty"`

	Requires []EdgeFeature `json:"requires,omitempty"`

	GuardedPrefixes []string `json:"guarded_prefixes,omitempty"`
	EdgeFeatures
}

func NormalizeDomain(d string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), ".")
}

func ValidateDomain(d string) error {
	if d == "" || len(d) > 253 || d != NormalizeDomain(d) || !hostnameRe.MatchString(d) || net.ParseIP(d) != nil {
		return Errorf(CodeInvalidArgument, "invalid domain %q: want a lowercase host name such as cdn.example.com", d)
	}
	if strings.Trim(d, "0123456789.") == "" {
		return Errorf(CodeInvalidArgument, "invalid domain %q: numeric host names are not allowed", d)
	}
	return nil
}

func ValidatePathPrefix(p string) error {
	if p == "/" {
		return nil
	}
	if len(p) > MaxPathPrefixLen || len(p) < 3 || p[0] != '/' || p[len(p)-1] != '/' {
		return Errorf(CodeInvalidArgument, "path_prefix %q must be \"/\" or start and end with \"/\"", p)
	}
	if err := ValidatePath(p[1 : len(p)-1]); err != nil {
		return Errorf(CodeInvalidArgument, "path_prefix %q: %s", p, err.(*Error).Message)
	}
	return nil
}

func validateIDList(ids []string, prefix, field string, max int) error {
	if len(ids) > max {
		return Errorf(CodeInvalidArgument, "at most %d entries", max).WithField(field)
	}
	seen := map[string]bool{}
	for i, id := range ids {
		f := fmt.Sprintf("%s[%d]", field, i)
		if err := ValidateID(id, prefix); err != nil {
			return err.(*Error).WithField(f)
		}
		if seen[id] {
			return Errorf(CodeInvalidArgument, "duplicate %s", id).WithField(f)
		}
		seen[id] = true
	}
	return nil
}

func (t *ServiceTargets) Validate() error {
	if err := validateIDList(t.SiteIDs, PrefixSite, "targets.site_ids", MaxServiceSelectors); err != nil {
		return err
	}
	if err := validateIDList(t.GroupIDs, PrefixGroup, "targets.group_ids", MaxServiceSelectors); err != nil {
		return err
	}
	if err := validateIDList(t.NodeIDs, PrefixNode, "targets.node_ids", MaxServiceNodes); err != nil {
		return err
	}
	return validateIDList(t.ExcludeNodeIDs, PrefixNode, "targets.exclude_node_ids", MaxServiceNodes)
}

func validateBinding(name string, domains []string, prefix string, listeners []ListenerKind, shareID, origin, index string, ttl int, proxy bool) error {
	if err := validateShareName(name); err != nil {
		return err
	}
	if len(domains) == 0 || len(domains) > MaxServiceDomains {
		return Errorf(CodeInvalidArgument, "1-%d domains required", MaxServiceDomains).WithField("domains")
	}
	seen := map[string]bool{}
	for i, d := range domains {
		f := fmt.Sprintf("domains[%d]", i)
		if err := ValidateDomain(d); err != nil {
			return err.(*Error).WithField(f)
		}
		if seen[d] {
			return Errorf(CodeInvalidArgument, "duplicate domain %q", d).WithField(f)
		}
		seen[d] = true
	}
	if err := ValidatePathPrefix(prefix); err != nil {
		return err.(*Error).WithField("path_prefix")
	}
	if len(listeners) == 0 || len(listeners) > 2 {
		return NewError(CodeInvalidArgument, "listeners must list http and/or https").WithField("listeners")
	}
	seenL := map[ListenerKind]bool{}
	for i, l := range listeners {
		if !l.Valid() || seenL[l] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate listener %q", l).WithField(fmt.Sprintf("listeners[%d]", i))
		}
		seenL[l] = true
	}
	if !proxy {
		if err := ValidateID(shareID, PrefixShare); err != nil {
			return err.(*Error).WithField("origin.share_id")
		}
	}
	if origin != "" {
		if err := ValidatePath(origin); err != nil {
			return err.(*Error).WithField("origin.path")
		}
	}
	if index != "" {
		if err := ValidatePath(index); err != nil || strings.Contains(index, "/") {
			return Errorf(CodeInvalidArgument, "index_document %q must be a single file name", index).WithField("index_document")
		}
	}
	if ttl < MinPolicyTTL || ttl > MaxPolicyTTL {
		return Errorf(CodeInvalidArgument, "policy_ttl_seconds must be %d-%d", MinPolicyTTL, MaxPolicyTTL).WithField("policy_ttl_seconds")
	}
	return nil
}

func (s *Service) Validate() error {
	if err := CheckSchema(s.Schema, SchemaService); err != nil {
		return err
	}
	if err := ValidateID(s.ID, PrefixService); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := validateOrigin(&s.Origin); err != nil {
		return err
	}
	if err := validateBinding(s.Name, s.Domains, s.PathPrefix, s.Listeners, s.Origin.ShareID, s.Origin.Path, s.IndexDocument, s.PolicyTTLSeconds, s.Origin.IsProxy()); err != nil {
		return err
	}
	if s.Cache != nil {
		if !s.Origin.IsProxy() {
			return NewError(CodeInvalidArgument, "cache applies to proxy origins only").WithField("cache")
		}
		if err := s.Cache.Validate(); err != nil {
			return err
		}
	}
	if err := s.TLS.validate(s.Listeners); err != nil {
		return err
	}
	if err := s.ValidateFeatures(s.PathPrefix, s.Listeners, s.Origin.IsProxy(), s.Cache); err != nil {
		return err
	}
	if err := validateShareText(s.Description, ""); err != nil {
		return err
	}
	if err := s.Targets.Validate(); err != nil {
		return err
	}
	if s.CustomerID != "" {
		if err := ValidateID(s.CustomerID, PrefixCustomer); err != nil {
			return err.(*Error).WithField("customer_id")
		}
	}
	if s.Revision == 0 {
		return NewError(CodeInvalidArgument, "revision starts at 1").WithField("revision")
	}
	return nil
}

func (s *NodeService) Binds(l ListenerKind) bool {
	for _, x := range s.Listeners {
		if x == l {
			return true
		}
	}
	return false
}

func (s *NodeService) validate() error {
	if s.CustomerID != "" {
		if err := ValidateID(s.CustomerID, PrefixCustomer); err != nil {
			return err.(*Error).WithField("customer_id")
		}
	}
	if s.Suspended != "" && !s.Suspended.Valid() {
		return Errorf(CodeInvalidArgument, "unknown suspension %q", s.Suspended).WithField("suspended")
	}
	if s.Revision == 0 {
		return NewError(CodeInvalidArgument, "revision starts at 1").WithField("revision")
	}
	if err := ValidateID(s.ServiceID, PrefixService); err != nil {
		return err.(*Error).WithField("service_id")
	}
	if err := validateBinding(s.Name, s.Domains, s.PathPrefix, s.Listeners, s.ShareID, s.OriginPath, s.IndexDocument, s.PolicyTTLSeconds, s.OriginKind == OriginProxy); err != nil {
		return err
	}
	if err := validateNodeProxy(s); err != nil {
		return err
	}
	if err := validateCacheSyncPeers(s); err != nil {
		return err
	}
	if err := validateNodeCacheShare(s); err != nil {
		return err
	}
	if err := s.TLS.validate(s.Listeners); err != nil {
		return err
	}
	if err := validateEdgeDelivery(s); err != nil {
		return err
	}
	return validateEdgeHosts(s)
}

func validateNodeServices(svcs []NodeService, shares []NodeShare) error {
	have := map[string]bool{}
	for _, sh := range shares {
		have[sh.ShareID] = true
	}
	seen := map[string]bool{}
	for i := range svcs {
		f := fmt.Sprintf("services[%d]", i)
		if err := svcs[i].validate(); err != nil {
			e := err.(*Error)
			return e.WithField(f + "." + e.Field)
		}
		if seen[svcs[i].ServiceID] {
			return NewError(CodeInvalidArgument, "duplicate service").WithField(f + ".service_id")
		}
		seen[svcs[i].ServiceID] = true
		if svcs[i].OriginKind != OriginProxy && !have[svcs[i].ShareID] {
			return NewError(CodeInvalidArgument, "service origin share is not a membership of this node").WithField(f + ".share_id")
		}
	}
	return nil
}

func checkNote(note string) error {
	if !validText(note, 256) {
		return NewError(CodeInvalidArgument, "note must be at most 256 printable characters").WithField("note")
	}
	return nil
}

const MaxNodeShares = 256

const MaxExclusions = 256

const MaxScheduleWindows = 32

const MaxLocalPathLen = 4096

const MinBandwidth uint64 = 64 << 10

const MaxBandwidth uint64 = 100 << 30

const MaxRetentionDays = 3650

const MaxRetentionVersions = 1000

const maxPatternLen = 256

type ShareRole string

const ShareReadWrite ShareRole = "read_write"

const ShareReceiveOnly ShareRole = "receive_only"

const ShareSendOnly ShareRole = "send_only"

func (r ShareRole) Valid() bool {
	return r == ShareReadWrite || r == ShareReceiveOnly || r == ShareSendOnly
}

func (r ShareRole) Receives() bool { return r == ShareReadWrite || r == ShareReceiveOnly }

type ScheduleMode string

const ScheduleContinuous ScheduleMode = "continuous"

const ScheduleManual ScheduleMode = "manual"

const ScheduleWindows ScheduleMode = "windows"

type ScheduleWindow struct {
	Days  []string `json:"days,omitempty"`
	Start string   `json:"start"`
	End   string   `json:"end"`
}

type ShareSchedule struct {
	Mode    ScheduleMode     `json:"mode"`
	Windows []ScheduleWindow `json:"windows,omitempty"`
}

type ShareBandwidth struct {
	PerTransfer uint64 `json:"per_transfer_bytes_per_second,omitempty"`

	PerNode uint64 `json:"per_node_bytes_per_second,omitempty"`
}

type ShareRetention struct {
	Days     int `json:"days"`
	Versions int `json:"versions"`
}

type SharePolicy struct {
	Schedule  ShareSchedule  `json:"schedule"`
	Bandwidth ShareBandwidth `json:"bandwidth"`
	Retention ShareRetention `json:"retention"`

	Exclusions []string `json:"exclusions,omitempty"`

	Placement *SharePlacement `json:"placement,omitempty"`
}

type Share struct {
	Schema      string `json:"schema"`
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`

	Paused      bool        `json:"paused"`
	PauseReason string      `json:"pause_reason,omitempty"`
	Policy      SharePolicy `json:"policy"`
	Revision    uint64      `json:"revision"`
}

type MemberState string

const MemberActive MemberState = "active"

const MemberPaused MemberState = "paused"

const MemberRejected MemberState = "rejected"

const MemberUnavailable MemberState = "unavailable"

func (s MemberState) reportable() bool {
	return s == MemberActive || s == MemberPaused || s == MemberRejected || s == MemberUnavailable
}

type NodeShare struct {
	ShareID        string      `json:"share_id"`
	Name           string      `json:"name"`
	Role           ShareRole   `json:"role"`
	Path           string      `json:"path"`
	Paused         bool        `json:"paused"`
	Policy         SharePolicy `json:"policy"`
	ShareRevision  uint64      `json:"share_revision"`
	MemberRevision uint64      `json:"member_revision"`

	Peers []SharePeer `json:"peers,omitempty"`

	PeerSet bool `json:"peer_set,omitempty"`

	Actions []ShareAction `json:"actions,omitempty"`
}

type ShareReport struct {
	ShareID        string      `json:"share_id"`
	MemberRevision uint64      `json:"member_revision"`
	State          MemberState `json:"state"`
	Message        string      `json:"message,omitempty"`

	Files     int64  `json:"files,omitempty"`
	Bytes     int64  `json:"bytes,omitempty"`
	FreeBytes uint64 `json:"free_bytes,omitempty"`
	Pending   int64  `json:"pending,omitempty"`
	Surplus   int64  `json:"surplus,omitempty"`

	Conflicts     []ShareConflict     `json:"conflicts,omitempty"`
	ConflictCount int                 `json:"conflict_count,omitempty"`
	Versions      []RetainedVersion   `json:"versions,omitempty"`
	VersionCount  int                 `json:"version_count,omitempty"`
	RetainedBytes int64               `json:"retained_bytes,omitempty"`
	ActionResults []ShareActionResult `json:"action_results,omitempty"`

	FileVersions []FileVersion `json:"file_versions,omitempty"`

	ReceivedBytes *uint64 `json:"received_bytes,omitempty"`

	IndexSeq uint64 `json:"index_seq,omitempty"`

	Catchup *ShareCatchup `json:"catchup,omitempty"`

	Writable     *bool  `json:"writable,omitempty"`
	WritableRoot string `json:"writable_root,omitempty"`
}

var shareNameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)

var clockRe = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$|^24:00$`)

var weekdays = map[string]time.Weekday{"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday,
	"wed": time.Wednesday, "thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday}

func validateShareName(name string) error {
	if !shareNameRe.MatchString(name) {
		return NewError(CodeInvalidArgument, "name must start with a letter and use 1-64 letters, digits, '_' or '-'").WithField("name")
	}
	return nil
}

func clockMinutes(s string) int {
	var h, m int
	fmt.Sscanf(s, "%d:%d", &h, &m)
	return h*60 + m
}

func (s *ShareSchedule) Validate() error {
	switch s.Mode {
	case ScheduleContinuous, ScheduleManual:
		if len(s.Windows) > 0 {
			return Errorf(CodeInvalidArgument, "windows are only allowed with mode %q", ScheduleWindows).WithField("windows")
		}
		return nil
	case ScheduleWindows:
	default:
		return Errorf(CodeInvalidArgument, "unknown schedule mode %q", s.Mode).WithField("mode")
	}
	if len(s.Windows) == 0 || len(s.Windows) > MaxScheduleWindows {
		return Errorf(CodeInvalidArgument, "mode %q needs 1-%d windows", ScheduleWindows, MaxScheduleWindows).WithField("windows")
	}
	for i, w := range s.Windows {
		f := fmt.Sprintf("windows[%d]", i)
		if !clockRe.MatchString(w.Start) || w.Start == "24:00" {
			return NewError(CodeInvalidArgument, "start must be HH:MM (00:00-23:59, UTC)").WithField(f + ".start")
		}
		if !clockRe.MatchString(w.End) {
			return NewError(CodeInvalidArgument, "end must be HH:MM (00:00-24:00, UTC)").WithField(f + ".end")
		}
		if clockMinutes(w.Start) == clockMinutes(w.End)%(24*60) {
			return NewError(CodeInvalidArgument, "window must not be empty or a full day; use mode continuous").WithField(f + ".end")
		}
		seen := map[string]bool{}
		for j, d := range w.Days {
			if _, ok := weekdays[d]; !ok || seen[d] {
				return Errorf(CodeInvalidArgument, "invalid or duplicate day %q (mon..sun)", d).WithField(fmt.Sprintf("%s.days[%d]", f, j))
			}
			seen[d] = true
		}
	}
	return nil
}

func windowDay(w ScheduleWindow, d time.Weekday) bool {
	if len(w.Days) == 0 {
		return true
	}
	for _, x := range w.Days {
		if weekdays[x] == d {
			return true
		}
	}
	return false
}

func (s ShareSchedule) Allows(t time.Time) bool {
	switch s.Mode {
	case ScheduleContinuous:
		return true
	case ScheduleWindows:
	default:
		return false
	}
	t = t.UTC()
	m := t.Hour()*60 + t.Minute()
	for _, w := range s.Windows {
		start, end := clockMinutes(w.Start), clockMinutes(w.End)
		if start < end {
			if windowDay(w, t.Weekday()) && m >= start && m < end {
				return true
			}
			continue
		}

		if (windowDay(w, t.Weekday()) && m >= start) || (windowDay(w, (t.Weekday()+6)%7) && m < end) {
			return true
		}
	}
	return false
}

func validBandwidth(v uint64) bool { return v == 0 || (v >= MinBandwidth && v <= MaxBandwidth) }

func (p *SharePolicy) Validate() error {
	if err := p.Schedule.Validate(); err != nil {
		e := err.(*Error)
		return e.WithField("schedule." + e.Field)
	}
	if !validBandwidth(p.Bandwidth.PerTransfer) {
		return Errorf(CodeInvalidArgument, "limit must be 0 (unlimited) or %d-%d bytes/s", MinBandwidth, MaxBandwidth).
			WithField("bandwidth.per_transfer_bytes_per_second")
	}
	if !validBandwidth(p.Bandwidth.PerNode) {
		return Errorf(CodeInvalidArgument, "limit must be 0 (unlimited) or %d-%d bytes/s", MinBandwidth, MaxBandwidth).
			WithField("bandwidth.per_node_bytes_per_second")
	}
	if p.Bandwidth.PerNode != 0 && p.Bandwidth.PerTransfer > p.Bandwidth.PerNode {
		return NewError(CodeInvalidArgument, "per-transfer limit must not exceed the per-node limit").
			WithField("bandwidth.per_transfer_bytes_per_second")
	}
	if p.Retention.Days < 0 || p.Retention.Days > MaxRetentionDays {
		return Errorf(CodeInvalidArgument, "retention days must be 0-%d", MaxRetentionDays).WithField("retention.days")
	}
	if p.Retention.Versions < 0 || p.Retention.Versions > MaxRetentionVersions {
		return Errorf(CodeInvalidArgument, "retention versions must be 0-%d", MaxRetentionVersions).WithField("retention.versions")
	}
	if len(p.Exclusions) > MaxExclusions {
		return Errorf(CodeInvalidArgument, "at most %d exclusions", MaxExclusions).WithField("exclusions")
	}
	seen := map[string]bool{}
	for i, x := range p.Exclusions {
		if _, err := compilePattern(x); err != nil || seen[x] {
			msg := "duplicate exclusion"
			if err != nil {
				msg = err.Error()
			}
			return NewError(CodeInvalidArgument, msg).WithField(fmt.Sprintf("exclusions[%d]", i))
		}
		seen[x] = true
	}
	if p.Placement != nil {
		if err := p.Placement.Validate(); err != nil {
			e := err.(*Error)
			return e.WithField("placement." + e.Field)
		}
	}
	return nil
}

func validateShareText(desc, reason string) error {
	if !validText(desc, 1024) {
		return NewError(CodeInvalidArgument, "description must be at most 1024 printable characters").WithField("description")
	}
	if !validText(reason, maxReasonLen) {
		return Errorf(CodeInvalidArgument, "reason must be at most %d printable bytes", maxReasonLen).WithField("pause_reason")
	}
	return nil
}

func (s *Share) Validate() error {
	if err := CheckSchema(s.Schema, SchemaShare); err != nil {
		return err
	}
	if err := ValidateID(s.ID, PrefixShare); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := validateShareName(s.Name); err != nil {
		return err
	}
	if err := validateShareText(s.Description, s.PauseReason); err != nil {
		return err
	}
	if err := s.Policy.Validate(); err != nil {
		e := err.(*Error)
		return e.WithField("policy." + e.Field)
	}
	return nil
}

func validateRolePath(role ShareRole, goos, p string, exact bool) error {
	if !role.Valid() {
		return Errorf(CodeInvalidArgument, "unknown role %q (read_write, receive_only, send_only)", role).WithField("role")
	}
	clean, err := CleanLocalPath(goos, p)
	if err != nil {
		return err.(*Error).WithField("path")
	}
	if exact && clean != p {
		return Errorf(CodeInvalidArgument, "path is not canonical, want %q", clean).WithField("path")
	}
	return nil
}

func (s *NodeShare) validate(goos, self string) error {
	if err := ValidateID(s.ShareID, PrefixShare); err != nil {
		return err.(*Error).WithField("share_id")
	}
	if err := validateShareName(s.Name); err != nil {
		return err
	}
	if err := validateRolePath(s.Role, goos, s.Path, true); err != nil {
		return err
	}
	if s.ShareRevision == 0 || s.MemberRevision == 0 {
		return NewError(CodeInvalidArgument, "share_revision and member_revision start at 1").WithField("member_revision")
	}
	if err := s.Policy.Validate(); err != nil {
		e := err.(*Error)
		return e.WithField("policy." + e.Field)
	}
	if err := validateSharePeers(s.Peers, self); err != nil {
		return err
	}
	return nil
}

func validateNodeShares(shares []NodeShare, goos, self string) error {
	if len(shares) > MaxNodeShares {
		return Errorf(CodeInvalidArgument, "at most %d shares per node", MaxNodeShares).WithField("shares")
	}
	seen := map[string]bool{}
	for i := range shares {
		if err := shares[i].validate(goos, self); err != nil {
			e := err.(*Error)
			return e.WithField(fmt.Sprintf("shares[%d].%s", i, e.Field))
		}
		if seen[shares[i].ShareID] {
			return NewError(CodeInvalidArgument, "duplicate share").WithField(fmt.Sprintf("shares[%d].share_id", i))
		}
		seen[shares[i].ShareID] = true
	}
	return nil
}

func validateShareReports(reports []ShareReport) error {
	if len(reports) > MaxNodeShares {
		return Errorf(CodeInvalidArgument, "at most %d share reports", MaxNodeShares).WithField("shares")
	}
	seen := map[string]bool{}
	for i, r := range reports {
		f := fmt.Sprintf("shares[%d]", i)
		if err := ValidateID(r.ShareID, PrefixShare); err != nil || seen[r.ShareID] {
			return Errorf(CodeInvalidArgument, "invalid or duplicate share id %q", r.ShareID).WithField(f + ".share_id")
		}
		seen[r.ShareID] = true
		if !r.State.reportable() {
			return Errorf(CodeInvalidArgument, "unknown state %q", r.State).WithField(f + ".state")
		}
		if !validText(r.Message, maxMessageLen) {
			return Errorf(CodeInvalidArgument, "message must be at most %d printable bytes", maxMessageLen).WithField(f + ".message")
		}
		if r.Files < 0 || r.Bytes < 0 || r.Pending < 0 || r.Surplus < 0 {
			return NewError(CodeInvalidArgument, "files, bytes, pending and surplus must be >= 0").WithField(f + ".files")
		}
		if r.Catchup != nil {
			if err := r.Catchup.Validate(f + ".catchup"); err != nil {
				return err
			}
		}
	}
	return nil
}

var linuxSystemDirs = []string{"/proc", "/sys", "/dev", "/run", "/boot"}

var windowsSystemDirs = []string{`\WINDOWS`}

func CleanLocalPath(goos, p string) (string, error) {
	if p == "" || len(p) > MaxLocalPathLen || !utf8.ValidString(p) {
		return "", Errorf(CodeInvalidArgument, "path must be 1-%d bytes of UTF-8", MaxLocalPathLen)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return "", NewError(CodeInvalidArgument, "path contains control characters")
		}
	}
	switch goos {
	case "linux":
		return cleanLinux(p)
	case "windows":
		return cleanWindows(p)
	}
	return "", Errorf(CodeInvalidArgument, "unsupported node os %q", goos)
}

func cleanLinux(p string) (string, error) {
	if !strings.HasPrefix(p, "/") {
		return "", Errorf(CodeInvalidArgument, "path %q must be absolute", p)
	}
	if c := path.Clean(p); c != p {
		return "", Errorf(CodeInvalidArgument, "path %q must be clean (no trailing '/', '.', '..' or '//'), want %q", p, c)
	}
	if p == "/" {
		return "", NewError(CodeInvalidArgument, "path must not be the filesystem root")
	}
	for _, d := range linuxSystemDirs {
		if pathWithinSep(p, d, "/") || pathWithinSep(d, p, "/") {
			return "", Errorf(CodeInvalidArgument, "path %q overlaps system directory %s", p, d)
		}
	}
	return p, nil
}

func cleanWindows(p string) (string, error) {
	p = strings.ReplaceAll(p, "/", `\`)
	c := p[0] | 0x20
	if len(p) < 3 || c < 'a' || c > 'z' || p[1] != ':' || p[2] != '\\' || strings.HasPrefix(p, `\\`) {
		return "", Errorf(CodeInvalidArgument, `path %q must be an absolute drive path like D:\Sync\share (UNC and device paths are not supported)`, p)
	}
	rest := p[3:]
	if rest == "" {
		return "", NewError(CodeInvalidArgument, "path must not be a drive root")
	}
	segs := strings.Split(rest, `\`)
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return "", Errorf(CodeInvalidArgument, `path %q must be clean (no trailing '\', '.', '..' or empty segments)`, p)
		}
		if len(seg) > 255 {
			return "", Errorf(CodeInvalidArgument, "path %q has a segment over 255 bytes", p)
		}
		if strings.ContainsAny(seg, `<>:"|?*`) {
			return "", Errorf(CodeInvalidArgument, `path %q contains one of <>:"|?*`, p)
		}
		if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return "", Errorf(CodeInvalidArgument, "path %q has a segment ending in dot or space", p)
		}
		base, _, _ := strings.Cut(strings.ToLower(seg), ".")
		if windowsReserved[strings.TrimRight(base, " ")] {
			return "", Errorf(CodeInvalidArgument, "path %q uses reserved name %q", p, seg)
		}
	}
	out := strings.ToUpper(p[:1]) + `:\` + strings.Join(segs, `\`)
	up := strings.ToUpper(out[2:])
	for _, d := range windowsSystemDirs {
		if pathWithinSep(up, d, `\`) || pathWithinSep(d, up, `\`) {
			return "", Errorf(CodeInvalidArgument, "path %q overlaps system directory %s", out, out[:2]+d)
		}
	}
	return out, nil
}

func pathWithinSep(p, dir, sep string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, sep)+sep)
}

type ExclusionSet struct {
	pats []exclusion
}

type exclusion struct {
	segs     []string
	anchored bool
	dirOnly  bool
}

func compilePattern(p string) (exclusion, error) {
	var x exclusion
	if p == "" || len(p) > maxPatternLen || !utf8.ValidString(p) {
		return x, fmt.Errorf("exclusion must be 1-%d bytes of UTF-8", maxPatternLen)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return x, fmt.Errorf("exclusion %q must not contain control characters or '\\' (use '/')", p)
		}
	}
	if strings.HasSuffix(p, "/") {
		x.dirOnly, p = true, strings.TrimSuffix(p, "/")
	}
	if strings.HasPrefix(p, "/") {
		x.anchored, p = true, strings.TrimPrefix(p, "/")
	}
	if p == "" {
		return x, fmt.Errorf("exclusion must name something below the share root")
	}
	x.segs = strings.Split(p, "/")
	if len(x.segs) > 1 {
		x.anchored = true
	}
	for _, s := range x.segs {
		if s == "" || s == "." || s == ".." {
			return x, fmt.Errorf("exclusion %q has an empty, '.' or '..' segment", p)
		}
		if s != "**" && strings.Contains(s, "**") {
			return x, fmt.Errorf("exclusion %q: '**' must be a whole segment", p)
		}
		if _, err := path.Match(s, ""); err != nil {
			return x, fmt.Errorf("exclusion %q is not a valid pattern", p)
		}
	}
	return x, nil
}

func CompileExclusions(patterns []string) (*ExclusionSet, error) {
	set := &ExclusionSet{}
	for i, p := range patterns {
		x, err := compilePattern(p)
		if err != nil {
			return nil, NewError(CodeInvalidArgument, err.Error()).WithField(fmt.Sprintf("exclusions[%d]", i))
		}
		set.pats = append(set.pats, x)
	}
	return set, nil
}

func (e *ExclusionSet) Empty() bool { return e == nil || len(e.pats) == 0 }

func (e *ExclusionSet) Match(rel string, dir bool) bool {
	if e.Empty() || rel == "" {
		return false
	}
	return e.match(strings.Split(rel, "/"), dir)
}

func (e *ExclusionSet) Excluded(rel string, dir bool) bool {
	if e.Empty() || rel == "" {
		return false
	}
	segs := strings.Split(rel, "/")
	for k := 1; k <= len(segs); k++ {
		if e.match(segs[:k], k < len(segs) || dir) {
			return true
		}
	}
	return false
}

func (e *ExclusionSet) match(segs []string, dir bool) bool {
	for _, x := range e.pats {
		if x.dirOnly && !dir {
			continue
		}
		if !x.anchored {
			if ok, _ := path.Match(x.segs[0], segs[len(segs)-1]); ok {
				return true
			}
			continue
		}
		if matchSegs(x.segs, segs) {
			return true
		}
	}
	return false
}

func matchSegs(pat, segs []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			for i := 0; i <= len(segs); i++ {
				if matchSegs(pat[1:], segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 {
			return false
		}
		if ok, _ := path.Match(pat[0], segs[0]); !ok {
			return false
		}
		pat, segs = pat[1:], segs[1:]
	}
	return len(segs) == 0
}

const MaxShareUploadBytes int64 = 4 << 30

const MaxShareFileOps = 8

const MaxShareFileListPage = 1000

const PrefixShareFileOp = "sfop"

func init() { idPrefixes[PrefixShareFileOp] = true }

type ShareFileOpKind string

const ShareFileOpUpload ShareFileOpKind = "upload"

const ShareFileOpDelete ShareFileOpKind = "delete"

const ShareFileOpList ShareFileOpKind = "list"

const ShareFileOpStat ShareFileOpKind = "stat"

const ShareFileOpRead ShareFileOpKind = "read"

func (k ShareFileOpKind) Reads() bool {
	return k == ShareFileOpList || k == ShareFileOpStat || k == ShareFileOpRead
}

type ShareFileOp struct {
	ID      string          `json:"id"`
	Kind    ShareFileOpKind `json:"kind"`
	ShareID string          `json:"share_id"`
	Path    string          `json:"path"`

	Size int64 `json:"size,omitempty"`

	ModTime *time.Time `json:"mtime,omitempty"`

	NoReplace bool `json:"no_replace,omitempty"`

	SHA256 string `json:"sha256,omitempty"`

	Folder     string `json:"folder,omitempty"`
	After      string `json:"after,omitempty"`
	Limit      int    `json:"limit,omitempty"`
	Tombstones bool   `json:"tombstones,omitempty"`
}

func (o *ShareFileOp) Validate() error {
	if err := ValidateID(o.ID, PrefixShareFileOp); err != nil {
		return err.(*Error).WithField("id")
	}
	if err := ValidateID(o.ShareID, PrefixShare); err != nil {
		return err.(*Error).WithField("share_id")
	}
	if o.Kind != ShareFileOpList {
		if err := ValidateShareFilePath(o.Path); err != nil {
			return err.(*Error).WithField("path")
		}
		if o.Folder != "" || o.After != "" || o.Limit != 0 || o.Tombstones {
			return NewError(CodeInvalidArgument, "folder, after, limit and tombstones belong to list").WithField("kind")
		}
	}
	if o.SHA256 != "" && o.Kind != ShareFileOpRead {
		return NewError(CodeInvalidArgument, "sha256 belongs to read").WithField("sha256")
	}
	switch o.Kind {
	case ShareFileOpList:
		if o.Path != "" || o.Size != 0 || o.NoReplace || o.ModTime != nil {
			return NewError(CodeInvalidArgument, "list carries no path, size, mtime or no_replace").WithField("kind")
		}
		if err := ValidateShareFileList(o.Folder, o.After, o.Limit); err != nil {
			return err
		}
	case ShareFileOpStat:
		if o.Size != 0 || o.NoReplace || o.ModTime != nil {
			return NewError(CodeInvalidArgument, "stat carries no size, mtime or no_replace").WithField("kind")
		}
	case ShareFileOpRead:
		if o.Size < 0 || !ValidShareSHA256(o.SHA256) || o.NoReplace || o.ModTime != nil {
			return NewError(CodeInvalidArgument, "read needs the file's size and sha256").WithField("kind")
		}
	case ShareFileOpUpload:
		if o.Size < 0 || o.Size > MaxShareUploadBytes {
			return Errorf(CodeInvalidArgument, "size must be 0-%d", MaxShareUploadBytes).WithField("size")
		}
	case ShareFileOpDelete:
		if o.Size != 0 || o.NoReplace || o.ModTime != nil {
			return NewError(CodeInvalidArgument, "delete carries no size, mtime or no_replace").WithField("kind")
		}
	default:
		return Errorf(CodeInvalidArgument, "unknown kind %q", o.Kind).WithField("kind")
	}
	return nil
}

func ValidateShareFileList(folder, after string, limit int) error {
	if folder != "" {
		if err := ValidateShareFilePath(folder); err != nil {
			return err.(*Error).WithField("folder")
		}
	}
	if after != "" {
		if err := ValidatePath(after); err != nil {
			return NewError(CodeInvalidArgument, "after must be the next_cursor of a previous page").WithField("after")
		}
	}
	if limit < 1 || limit > MaxShareFileListPage {
		return Errorf(CodeInvalidArgument, "limit must be 1-%d", MaxShareFileListPage).WithField("limit")
	}
	return nil
}

func validateShareFileOps(ops []ShareFileOp) error {
	if len(ops) > MaxShareFileOps {
		return Errorf(CodeInvalidArgument, "at most %d share file operations", MaxShareFileOps).WithField("share_file_ops")
	}
	for i := range ops {
		if err := ops[i].Validate(); err != nil {
			e := err.(*Error)
			return e.WithField(fmt.Sprintf("share_file_ops[%d].%s", i, e.Field))
		}
	}
	return nil
}

var sha256HexRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

func ValidShareSHA256(s string) bool { return sha256HexRe.MatchString(s) }

const shareInternalPrefix = ".eridian"

func ValidateShareFilePath(p string) error {
	if err := ValidatePath(p); err != nil {
		return err
	}
	for _, seg := range strings.Split(p, "/") {
		if strings.HasPrefix(strings.ToLower(seg), shareInternalPrefix) {
			return Errorf(CodeInvalidArgument, "path %q uses the reserved name %q (.eridian*)", p, seg)
		}
	}
	return nil
}

const PrefixStoredCredential = "scred"

type CredentialReauth struct {
	Password string `json:"password"`
	Code     string `json:"code,omitempty"`
}

const MaxTelemetryLinks = 1024

type TelemetryReport struct {
	Edge        *EdgeCounters        `json:"edge,omitempty"`
	Cache       *CacheCounters       `json:"cache,omitempty"`
	Replication *ReplicationCounters `json:"replication,omitempty"`
	Disk        *DiskGauge           `json:"disk,omitempty"`

	Host *HostGauge `json:"host,omitempty"`

	Links []LinkCounters `json:"links,omitempty"`
}

type HostGauge struct {
	CPURatio *float64 `json:"cpu_ratio,omitempty"`
	MemRatio *float64 `json:"mem_ratio,omitempty"`
}

var LatencyBoundsMs = []float64{1, 2, 5, 10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000}

type EdgeCounters struct {
	Requests uint64 `json:"requests"`
	Bytes    uint64 `json:"bytes"`
	Errors   uint64 `json:"errors"`

	LatencyMicros uint64 `json:"latency_us"`

	LatencyBuckets []uint64 `json:"latency_buckets,omitempty"`
}

type CacheCounters struct {
	Hits        uint64 `json:"hits"`
	Misses      uint64 `json:"misses"`
	Stale       uint64 `json:"stale"`
	Revalidated uint64 `json:"revalidated"`
	Bypass      uint64 `json:"bypass"`
	Entries     int64  `json:"entries"`
	Bytes       int64  `json:"bytes"`

	SyncOut     uint64 `json:"cache_sync_out,omitempty"`
	SyncIn      uint64 `json:"cache_sync_in,omitempty"`
	SyncDropped uint64 `json:"cache_sync_dropped,omitempty"`
	PeerHits    uint64 `json:"peer_hits,omitempty"`

	ShareWritten uint64 `json:"cache_share_written,omitempty"`
	ShareHits    uint64 `json:"cache_share_hits,omitempty"`
	ShareDropped uint64 `json:"cache_share_dropped,omitempty"`
	ShareEvicted uint64 `json:"cache_share_evicted,omitempty"`
}

type ReplicationCounters struct {
	Files         uint64 `json:"files"`
	Bytes         uint64 `json:"bytes"`
	Failures      uint64 `json:"failures"`
	CorruptChunks uint64 `json:"corrupt_chunks"`
	Active        int    `json:"active"`
}

type DiskGauge struct {
	FreeBytes  uint64 `json:"free_bytes"`
	TotalBytes uint64 `json:"total_bytes"`
}

type LinkCounters struct {
	PeerID   string `json:"peer_id"`
	Requests uint64 `json:"requests"`

	Failures uint64 `json:"failures"`

	Answered      uint64 `json:"answered"`
	Bytes         uint64 `json:"bytes"`
	LatencyMicros uint64 `json:"latency_us"`
	LastError     string `json:"last_error,omitempty"`
}

func (t *TelemetryReport) Validate() error {
	if len(t.Links) > MaxTelemetryLinks {
		return Errorf(CodeInvalidArgument, "at most %d links", MaxTelemetryLinks).WithField("telemetry.links")
	}
	seen := map[string]bool{}
	for i, l := range t.Links {
		f := fmt.Sprintf("telemetry.links[%d]", i)
		if err := ValidateID(l.PeerID, PrefixNode); err != nil {
			return err.(*Error).WithField(f + ".peer_id")
		}
		if seen[l.PeerID] {
			return NewError(CodeInvalidArgument, "duplicate peer").WithField(f + ".peer_id")
		}
		seen[l.PeerID] = true
		if l.Failures > l.Requests || l.Answered > l.Requests {
			return NewError(CodeInvalidArgument, "failures or answered exceed requests").WithField(f + ".failures")
		}
		if !validText(l.LastError, maxMessageLen) {
			return Errorf(CodeInvalidArgument, "last_error must be at most %d printable bytes", maxMessageLen).WithField(f + ".last_error")
		}
	}
	if d := t.Disk; d != nil && d.FreeBytes > d.TotalBytes && d.TotalBytes != 0 {
		return NewError(CodeInvalidArgument, "free_bytes exceed total_bytes").WithField("telemetry.disk")
	}
	if e := t.Edge; e != nil && len(e.LatencyBuckets) > len(LatencyBoundsMs)+1 {
		return Errorf(CodeInvalidArgument, "at most %d latency buckets", len(LatencyBoundsMs)+1).WithField("telemetry.edge.latency_buckets")
	}
	if h := t.Host; h != nil {
		for f, v := range map[string]*float64{"cpu_ratio": h.CPURatio, "mem_ratio": h.MemRatio} {
			if v != nil && !(*v >= 0 && *v <= 1) {
				return NewError(CodeInvalidArgument, "ratio must be between 0 and 1").WithField("telemetry.host." + f)
			}
		}
	}
	return nil
}

const MaxSharePeers = 1000

const maxPeerAddressLen = 261

type SharePeer struct {
	NodeID   string    `json:"node_id"`
	Role     ShareRole `json:"role"`
	Address  string    `json:"address,omitempty"`
	SiteID   string    `json:"site_id,omitempty"`
	GroupIDs []string  `json:"group_ids,omitempty"`

	Lost bool `json:"lost,omitempty"`
}

func ValidatePeerAddress(addr string, allowEmptyHost bool) error {
	if len(addr) > maxPeerAddressLen {
		return NewError(CodeInvalidArgument, "peer address too long")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return Errorf(CodeInvalidArgument, "peer address %q must be host:port", addr)
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		return Errorf(CodeInvalidArgument, "peer address %q has an invalid port", addr)
	}
	switch {
	case host == "":
		if !allowEmptyHost {
			return Errorf(CodeInvalidArgument, "peer address %q needs a host", addr)
		}
	case net.ParseIP(host) != nil:
		if ip := net.ParseIP(host); ip.IsUnspecified() || ip.IsMulticast() {
			return Errorf(CodeInvalidArgument, "peer address %q must not be unspecified or multicast", addr)
		}
	case len(host) > 253 || !hostnameRe.MatchString(host) || strings.HasSuffix(host, "."):
		return Errorf(CodeInvalidArgument, "peer address %q has an invalid host", addr)
	}
	return nil
}

func validateSharePeers(peers []SharePeer, self string) error {
	if len(peers) > MaxSharePeers {
		return Errorf(CodeInvalidArgument, "at most %d peers per share", MaxSharePeers).WithField("peers")
	}
	seen := map[string]bool{}
	for i, p := range peers {
		f := fmt.Sprintf("peers[%d]", i)
		if err := ValidateID(p.NodeID, PrefixNode); err != nil || seen[p.NodeID] || p.NodeID == self {
			return Errorf(CodeInvalidArgument, "invalid, duplicate or own node id %q", p.NodeID).WithField(f + ".node_id")
		}
		seen[p.NodeID] = true
		if !p.Role.Valid() {
			return Errorf(CodeInvalidArgument, "unknown role %q", p.Role).WithField(f + ".role")
		}
		if p.Address != "" {
			if err := ValidatePeerAddress(p.Address, false); err != nil {
				return err.(*Error).WithField(f + ".address")
			}
		}
	}
	return nil
}

func (r ShareRole) Sends() bool { return r == ShareReadWrite || r == ShareSendOnly }

const SchemaTransportSettings = "eridian.transport_settings/v1"

type TransportSettings struct {
	Schema   string `json:"schema"`
	Revision uint64 `json:"revision"`

	Concurrency int `json:"concurrency"`

	PollIntervalSeconds int `json:"poll_interval_seconds"`

	HandshakeTimeoutSeconds int `json:"handshake_timeout_seconds"`

	ResponseTimeoutSeconds int `json:"response_timeout_seconds"`

	IdleTimeoutSeconds int `json:"idle_timeout_seconds"`

	MaxIdlePerPeer int `json:"max_idle_per_peer"`

	Note      string     `json:"note,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
	UpdatedBy string     `json:"updated_by,omitempty"`
}

type transportField struct {
	name     string
	min, max int
	get      func(*TransportSettings) *int
}

var transportFields = []transportField{
	{"concurrency", 1, 64, func(t *TransportSettings) *int { return &t.Concurrency }},
	{"poll_interval_seconds", 2, 3600, func(t *TransportSettings) *int { return &t.PollIntervalSeconds }},
	{"handshake_timeout_seconds", 1, 120, func(t *TransportSettings) *int { return &t.HandshakeTimeoutSeconds }},
	{"response_timeout_seconds", 5, 600, func(t *TransportSettings) *int { return &t.ResponseTimeoutSeconds }},
	{"idle_timeout_seconds", 5, 3600, func(t *TransportSettings) *int { return &t.IdleTimeoutSeconds }},
	{"max_idle_per_peer", 1, 64, func(t *TransportSettings) *int { return &t.MaxIdlePerPeer }},
}

type TransportProblem struct {
	Field   string `json:"field,omitempty"`
	Message string `json:"message"`
}

func (t *TransportSettings) Problems() (errs, warns []TransportProblem) {
	for _, f := range transportFields {
		if v := *f.get(t); v < f.min || v > f.max {
			errs = append(errs, TransportProblem{f.name, fmt.Sprintf("must be %d-%d", f.min, f.max)})
		}
	}
	if !validText(t.Note, 256) {
		errs = append(errs, TransportProblem{"note", "must be at most 256 printable characters"})
	}
	if len(errs) > 0 {
		return errs, nil
	}
	if t.ResponseTimeoutSeconds <= t.HandshakeTimeoutSeconds {
		warns = append(warns, TransportProblem{"response_timeout_seconds",
			"not above the handshake timeout: a slow handshake leaves no time for the answer"})
	}
	if t.IdleTimeoutSeconds < t.PollIntervalSeconds {
		warns = append(warns, TransportProblem{"idle_timeout_seconds",
			"below the poll interval: connections close between polls and every poll repeats the TLS handshake"})
	}
	if t.MaxIdlePerPeer > t.Concurrency+1 {
		warns = append(warns, TransportProblem{"max_idle_per_peer",
			"above concurrency + 1: the extra idle connections are never reused"})
	}
	if t.Concurrency > 16 {
		warns = append(warns, TransportProblem{"concurrency",
			"more than 16 transfers per node can saturate small links and disks"})
	}
	if t.PollIntervalSeconds > 300 {
		warns = append(warns, TransportProblem{"poll_interval_seconds",
			fmt.Sprintf("receivers may learn of changes up to %d s late", t.PollIntervalSeconds)})
	}
	return nil, warns
}

func (t *TransportSettings) Validate() error {
	if err := CheckSchema(t.Schema, SchemaTransportSettings); err != nil {
		return err
	}
	if errs, _ := t.Problems(); len(errs) > 0 {
		return NewError(CodeInvalidArgument, errs[0].Field+" "+errs[0].Message).WithField(errs[0].Field)
	}
	return nil
}

func (t *TransportSettings) SameValues(o *TransportSettings) bool {
	for _, f := range transportFields {
		if *f.get(t) != *f.get(o) {
			return false
		}
	}
	return true
}

type TransportChange struct {
	Field string `json:"field"`
	From  int    `json:"from"`
	To    int    `json:"to"`
}

func (t *TransportSettings) Diff(next *TransportSettings) []TransportChange {
	out := []TransportChange{}
	for _, f := range transportFields {
		if a, b := *f.get(t), *f.get(next); a != b {
			out = append(out, TransportChange{Field: f.name, From: a, To: b})
		}
	}
	return out
}

type TransportNodeState string

type TransportNode struct {
	NodeID   string             `json:"node_id"`
	Hostname string             `json:"hostname,omitempty"`
	SiteID   string             `json:"site_id,omitempty"`
	Conn     Connectivity       `json:"conn"`
	State    TransportNodeState `json:"state"`

	AppliedRevision uint64 `json:"applied_revision"`
	AppliedKnown    bool   `json:"applied_known"`
	Error           string `json:"error,omitempty"`
}

type TransportCounts struct {
	Applied int `json:"applied"`
	Pending int `json:"pending"`
	Offline int `json:"offline"`
	Failed  int `json:"failed"`
}

type Transport struct {
	Schema   string              `json:"schema"`
	Current  TransportSettings   `json:"current"`
	Defaults TransportSettings   `json:"defaults"`
	History  []TransportSettings `json:"history"`
	Counts   TransportCounts     `json:"counts"`
	Nodes    []TransportNode     `json:"nodes"`
}

const DefaultZoneDNSTTL = 300

const DNSFamiliesIPv4 = "ipv4"

const DNSFamiliesDual = "dual"

type ZoneDNS struct {
	ProviderID string `json:"provider_id"`

	TTL int `json:"ttl,omitempty"`

	Adopt bool `json:"adopt,omitempty"`

	Families string `json:"families,omitempty"`
}

func (d *ZoneDNS) EffectiveTTL() int {
	if d == nil || d.TTL == 0 {
		return DefaultZoneDNSTTL
	}
	return d.TTL
}

func (d *ZoneDNS) Validate() error {
	if d == nil {
		return nil
	}
	if err := ValidateID(d.ProviderID, PrefixDNSProvider); err != nil {
		return err.(*Error).WithField("dns.provider_id")
	}
	if d.TTL != 0 && (d.TTL < MinDNSTTL || d.TTL > MaxDNSTTL) {
		return Errorf(CodeInvalidArgument, "dns.ttl must be between %d and %d seconds", MinDNSTTL, MaxDNSTTL).WithField("dns.ttl")
	}
	if d.Families != "" && d.Families != DNSFamiliesIPv4 && d.Families != DNSFamiliesDual {
		return Errorf(CodeInvalidArgument, "dns.families must be %q or %q", DNSFamiliesDual, DNSFamiliesIPv4).WithField("dns.families")
	}
	return nil
}

type ZoneDNSRole string

type ZoneDNSState string

const ZoneDNSInSync ZoneDNSState = "in_sync"

const ZoneDNSConflict ZoneDNSState = "conflict"

const ZoneDNSError ZoneDNSState = "error"

type ZoneDNSRecord struct {
	Name string      `json:"name"`
	Type string      `json:"type"`
	Role ZoneDNSRole `json:"role"`

	NodeIDs   []string `json:"node_ids,omitempty"`
	NodeNames []string `json:"node_names,omitempty"`

	Wanted []string `json:"wanted"`

	Found []string     `json:"found"`
	State ZoneDNSState `json:"state"`

	Reason string `json:"reason,omitempty"`

	Managed   bool       `json:"managed"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	ChangedAt *time.Time `json:"changed_at,omitempty"`
}

type ZoneDNSStatus struct {
	Schema string `json:"schema"`
	ZoneID string `json:"zone_id"`

	DNS          *ZoneDNS        `json:"dns,omitempty"`
	ProviderName string          `json:"provider_name,omitempty"`
	ProviderKind DNSProviderKind `json:"provider_kind,omitempty"`
	Records      []ZoneDNSRecord `json:"records"`

	InSync    int `json:"in_sync"`
	Conflicts int `json:"conflicts"`
	Errors    int `json:"errors"`
	Pending   int `json:"pending"`

	LastSync  *time.Time `json:"last_sync,omitempty"`
	NextSync  *time.Time `json:"next_sync,omitempty"`
	LastError string     `json:"last_error,omitempty"`
}

func (s *ZoneDNSStatus) Count() {
	s.InSync, s.Conflicts, s.Errors, s.Pending = 0, 0, 0, 0
	for _, r := range s.Records {
		switch r.State {
		case ZoneDNSInSync:
			s.InSync++
		case ZoneDNSConflict:
			s.Conflicts++
		case ZoneDNSError:
			s.Errors++
		default:
			s.Pending++
		}
	}
}
