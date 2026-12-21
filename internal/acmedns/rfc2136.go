package acmedns

import (
	"context"
	"encoding/base64"
	"fmt"
	"math/rand/v2"
	"strings"

	apiv1 "eridian/api/v1"
)

// rfc2136 sends dynamic updates (RFC 2136) signed with TSIG to the
// zone's primary over TCP. Adding a value adds one TXT record; removing
// deletes exactly that record (class NONE), other values stay.
type rfc2136 struct {
	env     *env
	server  string
	keyName string
	alg     string
	secret  []byte
}

// decodeTSIGSecret decodes a base64 TSIG secret.
func decodeTSIGSecret(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		b, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "="))
	}
	if err != nil || len(b) < 16 {
		return nil, apiv1.NewError(apiv1.CodeInvalidArgument, "data.tsig_secret must be the base64 TSIG secret (at least 16 bytes)").WithField("data.tsig_secret")
	}
	return b, nil
}

// ZoneID checks the key by sending an update with no changes (zone
// section only): servers verify the TSIG and the zone.
func (r *rfc2136) ZoneID(ctx context.Context, zone string) (string, error) {
	if err := sendUpdate(ctx, r.env.dial, r.server, zone, r.keyName, r.alg, r.secret, nil, r.env.now()); err != nil {
		return "", fmt.Errorf("rfc2136: %w", err)
	}
	return zone, nil
}

func (r *rfc2136) ops(name string, values []string, ttl int, del bool) []UpdateOp {
	out := make([]UpdateOp, 0, len(values))
	for _, v := range values {
		out = append(out, UpdateOp{Delete: del, Name: name, Value: v, TTL: uint32(ttl)})
	}
	return out
}

func (r *rfc2136) Add(ctx context.Context, z zoneRef, name string, values []string, ttl int) error {
	if err := sendUpdate(ctx, r.env.dial, r.server, z.Name, r.keyName, r.alg, r.secret, r.ops(name, values, ttl, false), r.env.now()); err != nil {
		return fmt.Errorf("rfc2136: %w", err)
	}
	return nil
}

func (r *rfc2136) Remove(ctx context.Context, z zoneRef, name string, values []string) error {
	if err := sendUpdate(ctx, r.env.dial, r.server, z.Name, r.keyName, r.alg, r.secret, r.ops(name, values, 0, true), r.env.now()); err != nil {
		return fmt.Errorf("rfc2136: %w", err)
	}
	return nil
}

// Records asks the primary (over TCP) for name's typ records.
func (r *rfc2136) Records(ctx context.Context, z zoneRef, name, typ string) ([]string, error) {
	out, err := queryAddr(ctx, r.env.dial, r.server, name, typ)
	if err != nil {
		return nil, fmt.Errorf("rfc2136: %w", err)
	}
	return out, nil
}

// SetRecords sends one signed update that deletes name's typ RRset and
// adds values (none: the RRset is only deleted).
func (r *rfc2136) SetRecords(ctx context.Context, z zoneRef, name, typ string, values []string, ttl int) error {
	id := uint16(rand.Uint32())
	msg, err := buildAddrUpdate(id, z.Name, name, typ, values, ttl)
	if err != nil {
		return fmt.Errorf("rfc2136: %w", err)
	}
	if err := sendSigned(ctx, r.env.dial, r.server, r.keyName, r.alg, r.secret, id, msg, r.env.now()); err != nil {
		return fmt.Errorf("rfc2136: %w", err)
	}
	return nil
}
