package v1

import (
	"net/netip"
	"strings"
	"time"
)

// Signed URLs (contract v47, docs/edge-features-contract.md section 9):
// creating links, and the delivery of signing keys to edges. The settings
// are SignedURLs, the snapshot references NodeURLKey.

// Signed URL schemas.
const (
	SchemaSignedLinkRequest = "eridian.signed_link_request/v1"
	SchemaSignedLink        = "eridian.signed_link/v1"
	SchemaURLKeyFetch       = "eridian.url_key_fetch/v1"
	SchemaURLKeyBundle      = "eridian.url_key_bundle/v1"
)

// SignedLinkScope says what a link opens.
type SignedLinkScope string

const (
	SignedLinkPath   SignedLinkScope = "path"   // one path with its query
	SignedLinkPrefix SignedLinkScope = "prefix" // everything below a folder
)

// SignedLinkRequest asks for a link (POST /api/v1/services/{id}/signed-links).
// Unlike elsewhere, unknown fields are refused: a misspelled client_ip must
// not give a link anyone can use.
type SignedLinkRequest struct {
	Schema string `json:"schema"`
	// Path is not percent-encoded and includes the service's path prefix.
	// For scope prefix it is a folder and ends with "/".
	Path string `json:"path"`
	// Query is the raw query without "?". It is signed for scope path.
	Query            string          `json:"query,omitempty"`
	Scope            SignedLinkScope `json:"scope,omitempty"` // default path
	ExpiresInSeconds int             `json:"expires_in_seconds"`
	// ClientIP binds the link to an IPv4 address or the /64 of an IPv6 one.
	ClientIP string `json:"client_ip,omitempty"`
	// Host is a domain of the service or the host name of one of its zones
	// (default: the first domain).
	Host string `json:"host,omitempty"`
}

// Validate checks SignedLinkRequest and fills defaults. Limits of the
// service (its prefix and longest lifetime) are checked by the controller.
func (r *SignedLinkRequest) Validate() error {
	if err := CheckSchema(r.Schema, SchemaSignedLinkRequest); err != nil {
		return err
	}
	if !strings.HasPrefix(r.Path, "/") {
		return NewError(CodeInvalidArgument, "path must start with /").WithField("path")
	}
	switch r.Scope {
	case "":
		r.Scope = SignedLinkPath
	case SignedLinkPath, SignedLinkPrefix:
	default:
		return NewError(CodeInvalidArgument, "scope must be path or prefix").WithField("scope")
	}
	if r.ExpiresInSeconds < 1 || r.ExpiresInSeconds > MaxSignedLifetime {
		return Errorf(CodeInvalidArgument, "expires_in_seconds must be 1-%d", MaxSignedLifetime).WithField("expires_in_seconds")
	}
	if r.ClientIP != "" {
		if a, err := netip.ParseAddr(r.ClientIP); err != nil || a.Zone() != "" {
			return NewError(CodeInvalidArgument, "client_ip must be one IPv4 or IPv6 address").WithField("client_ip")
		}
	}
	if r.Host = NormalizeDomain(r.Host); r.Host != "" {
		if err := ValidateDomain(r.Host); err != nil {
			return NewError(CodeInvalidArgument, "host must be a host name without scheme and port").WithField("host")
		}
	}
	return nil
}

// SignedLink is a created link. The URL gives access to anyone who has it.
type SignedLink struct {
	Schema    string    `json:"schema"`
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expires_at"`
}

// URLKeyFetch asks for the signing keys an edge's snapshot references
// (POST /node/v1/url-keys, edge -> controller, mutual TLS).
type URLKeyFetch struct {
	Schema string   `json:"schema"`
	IDs    []string `json:"ids"`
}

// Validate checks URLKeyFetch invariants.
func (f *URLKeyFetch) Validate() error {
	if err := CheckSchema(f.Schema, SchemaURLKeyFetch); err != nil {
		return err
	}
	if len(f.IDs) == 0 || len(f.IDs) > MaxNodeURLKeys {
		return Errorf(CodeInvalidArgument, "ids: 1-%d", MaxNodeURLKeys).WithField("ids")
	}
	for i, id := range f.IDs {
		if ValidateID(id, PrefixStoredCredential) != nil {
			return NewError(CodeInvalidArgument, "invalid stored credential ID").WithField(indexed("ids", i))
		}
	}
	return nil
}

// URLKeyMaterial is one signing key (secret).
type URLKeyMaterial struct {
	ID       string `json:"id"`
	Revision uint64 `json:"revision"`
	Key      string `json:"key"` // base64url
}

// URLKeyBundle answers a fetch (secret; never logged or persisted). Missing
// lists requested IDs the edge may not have.
type URLKeyBundle struct {
	Schema  string           `json:"schema"`
	Keys    []URLKeyMaterial `json:"keys"`
	Missing []string         `json:"missing,omitempty"`
}
