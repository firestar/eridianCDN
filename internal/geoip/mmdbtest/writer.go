// Package mmdbtest writes tiny MaxMind DB files for tests (global zones,
// contract v44): an IPv6 search tree with IPv4 networks under ::/96, like
// DB-IP's and MaxMind's City databases, and GeoIP2-City shaped records.
package mmdbtest

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"net/netip"
	"os"
	"sort"
)

// City is one network's record.
type City struct {
	Prefix    string // e.g. "203.0.113.0/24" or "2001:db8::/32"
	Country   string // ISO code
	City      string
	Latitude  float64
	Longitude float64
}

// Build returns an MMDB file holding cities (record size 24 or 28).
func Build(recordSize int, buildEpoch uint64, cities ...City) ([]byte, error) {
	if recordSize != 24 && recordSize != 28 {
		return nil, fmt.Errorf("record size %d", recordSize)
	}
	t := &tree{nodes: [][2]child{{}}}
	var data bytes.Buffer
	for _, c := range cities {
		p, err := netip.ParsePrefix(c.Prefix)
		if err != nil {
			return nil, err
		}
		off := data.Len()
		encode(&data, map[string]any{
			"city":     map[string]any{"names": map[string]any{"en": c.City}},
			"country":  map[string]any{"iso_code": c.Country, "names": map[string]any{"en": c.Country}},
			"location": map[string]any{"latitude": c.Latitude, "longitude": c.Longitude},
		})
		bits, n := prefixBits(p)
		t.insert(bits, n, off)
	}
	nodeCount := uint32(len(t.nodes))
	var out bytes.Buffer
	val := func(c child) uint32 {
		switch c.kind {
		case kindNode:
			return uint32(c.v)
		case kindData:
			return nodeCount + 16 + uint32(c.v)
		}
		return nodeCount
	}
	for _, nd := range t.nodes {
		l, r := val(nd[0]), val(nd[1])
		if recordSize == 24 {
			out.Write([]byte{byte(l >> 16), byte(l >> 8), byte(l), byte(r >> 16), byte(r >> 8), byte(r)})
		} else {
			out.Write([]byte{byte(l >> 16), byte(l >> 8), byte(l), byte((l>>24)&0x0F)<<4 | byte((r>>24)&0x0F), byte(r >> 16), byte(r >> 8), byte(r)})
		}
	}
	out.Write(make([]byte, 16))
	out.Write(data.Bytes())
	out.WriteString("\xAB\xCD\xEFMaxMind.com")
	encode(&out, map[string]any{
		"binary_format_major_version": uint16(2), "binary_format_minor_version": uint16(0),
		"build_epoch": buildEpoch, "database_type": "DBIP-City-Lite",
		"description": map[string]any{"en": "test database"}, "ip_version": uint16(6),
		"languages": []any{"en"}, "node_count": nodeCount, "record_size": uint16(recordSize),
	})
	return out.Bytes(), nil
}

// Write builds a database (record size 24) into path.
func Write(path string, buildEpoch uint64, cities ...City) error {
	b, err := Build(24, buildEpoch, cities...)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

func prefixBits(p netip.Prefix) ([16]byte, int) {
	a := p.Addr()
	if a.Is4() {
		return netip.AddrFrom16(a.As16()).As16(), 96 + p.Bits() // ::a.b.c.d, not ::ffff:
	}
	return a.As16(), p.Bits()
}

const (
	kindEmpty = iota
	kindNode
	kindData
)

type child struct{ kind, v int }

type tree struct{ nodes [][2]child }

func (t *tree) insert(bits [16]byte, n, data int) {
	if bits[10] == 0xff && bits[11] == 0xff { // As16 of an IPv4 address: use ::/96
		bits[10], bits[11] = 0, 0
	}
	node := 0
	for i := 0; i < n; i++ {
		bit := int(bits[i/8]>>(7-uint(i%8))) & 1
		if i == n-1 {
			t.nodes[node][bit] = child{kindData, data}
			return
		}
		c := t.nodes[node][bit]
		if c.kind != kindNode {
			t.nodes = append(t.nodes, [2]child{})
			c = child{kindNode, len(t.nodes) - 1}
			t.nodes[node][bit] = c
		}
		node = c.v
	}
}

func ctrl(buf *bytes.Buffer, typ, size int) {
	var c byte
	ext := typ > 7
	if !ext {
		c = byte(typ) << 5
	}
	var sz []byte
	switch {
	case size < 29:
		c |= byte(size)
	case size < 285:
		c |= 29
		sz = []byte{byte(size - 29)}
	case size < 65821:
		c |= 30
		s := size - 285
		sz = []byte{byte(s >> 8), byte(s)}
	default:
		c |= 31
		s := size - 65821
		sz = []byte{byte(s >> 16), byte(s >> 8), byte(s)}
	}
	buf.WriteByte(c)
	if ext {
		buf.WriteByte(byte(typ - 7))
	}
	buf.Write(sz)
}

func uintBytes(v uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	i := 0
	for i < 8 && b[i] == 0 {
		i++
	}
	return b[i:]
}

func encode(buf *bytes.Buffer, v any) {
	switch x := v.(type) {
	case string:
		ctrl(buf, 2, len(x))
		buf.WriteString(x)
	case float64:
		ctrl(buf, 3, 8)
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], math.Float64bits(x))
		buf.Write(b[:])
	case uint16:
		b := uintBytes(uint64(x))
		ctrl(buf, 5, len(b))
		buf.Write(b)
	case uint32:
		b := uintBytes(uint64(x))
		ctrl(buf, 6, len(b))
		buf.Write(b)
	case uint64:
		b := uintBytes(x)
		ctrl(buf, 9, len(b))
		buf.Write(b)
	case []any:
		ctrl(buf, 11, len(x))
		for _, e := range x {
			encode(buf, e)
		}
	case map[string]any:
		ctrl(buf, 7, len(x))
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			encode(buf, k)
			encode(buf, x[k])
		}
	default:
		panic(fmt.Sprintf("mmdbtest: cannot encode %T", v))
	}
}
