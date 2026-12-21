// Package geoip is the IP geolocation database of global zones (contract
// v44): a minimal reader of MaxMind DB (MMDB) files such as DB-IP's "IP to
// City Lite" (IP geolocation by DB-IP, https://db-ip.com, CC BY 4.0), the
// controller's download and refresh service (Controller) and the lookup's
// copy (Node).
//
// The reader is written here rather than taken from a module: the build
// stays pure Go with no new dependency, and only what global zones need is
// decoded (country code, English city name, latitude and longitude). The
// file is memory-mapped read-only on unix, so a 130 MB database costs
// page cache the kernel can drop, not heap: lookups run on 0.5 GiB
// machines.
package geoip

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"os"
	"time"
)

// metadataMarker starts the metadata section at the end of the file.
var metadataMarker = []byte("\xAB\xCD\xEFMaxMind.com")

// maxMetadataSearch bounds how far from the end the marker is looked for.
const maxMetadataSearch = 128 << 10

// Metadata is what a database says about itself.
type Metadata struct {
	NodeCount    uint32
	RecordSize   uint16
	IPVersion    uint16
	DatabaseType string
	BuildEpoch   uint64
	Description  string
}

// BuiltAt is the database's build time (zero when unknown).
func (m Metadata) BuiltAt() time.Time {
	if m.BuildEpoch == 0 {
		return time.Time{}
	}
	return time.Unix(int64(m.BuildEpoch), 0).UTC()
}

// Location is one address's location. HasCoords is false when the
// record has no latitude/longitude.
type Location struct {
	Country   string
	City      string
	Latitude  float64
	Longitude float64
	HasCoords bool
}

// DB is an open database. Lookups are safe for concurrent use; Close must
// not run concurrently with them (Node swaps databases under a lock).
type DB struct {
	buf      []byte // the whole file (mapped on unix)
	unmap    func() error
	meta     Metadata
	tree     []byte // search tree
	data     []byte // data section
	ipv4Root uint32 // node after 96 zero bits (IPv6 trees)
}

// Open maps the database at path and checks its structure.
func Open(path string) (*DB, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Size() <= 0 || st.Size() > 2<<30 {
		return nil, fmt.Errorf("geoip: %s: unexpected size %d", path, st.Size())
	}
	buf, unmap, err := mapFile(f, int(st.Size()))
	if err != nil {
		return nil, fmt.Errorf("geoip: map %s: %w", path, err)
	}
	db, err := FromBytes(buf)
	if err != nil {
		_ = unmap()
		return nil, err
	}
	db.unmap = unmap
	return db, nil
}

// FromBytes reads a database held in memory (tests).
func FromBytes(buf []byte) (*DB, error) {
	start := len(buf) - maxMetadataSearch
	if start < 0 {
		start = 0
	}
	i := bytes.LastIndex(buf[start:], metadataMarker)
	if i < 0 {
		return nil, errors.New("geoip: not a MaxMind DB file (no metadata)")
	}
	metaStart := start + i + len(metadataMarker)
	d := decoder{buf: buf[metaStart:]}
	v, _, err := d.decode(0, 0)
	if err != nil {
		return nil, fmt.Errorf("geoip: metadata: %w", err)
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("geoip: metadata is not a map")
	}
	db := &DB{buf: buf}
	db.meta.NodeCount = uint32(asUint(m["node_count"]))
	db.meta.RecordSize = uint16(asUint(m["record_size"]))
	db.meta.IPVersion = uint16(asUint(m["ip_version"]))
	db.meta.BuildEpoch = asUint(m["build_epoch"])
	db.meta.DatabaseType, _ = m["database_type"].(string)
	if desc, ok := m["description"].(map[string]any); ok {
		db.meta.Description, _ = desc["en"].(string)
	}
	switch db.meta.RecordSize {
	case 24, 28, 32:
	default:
		return nil, fmt.Errorf("geoip: unsupported record size %d", db.meta.RecordSize)
	}
	if db.meta.IPVersion != 4 && db.meta.IPVersion != 6 {
		return nil, fmt.Errorf("geoip: unsupported ip_version %d", db.meta.IPVersion)
	}
	treeSize := uint64(db.meta.NodeCount) * uint64(db.meta.RecordSize) / 4
	if db.meta.NodeCount == 0 || treeSize+16 > uint64(start+i) {
		return nil, errors.New("geoip: search tree does not fit the file")
	}
	db.tree = buf[:treeSize]
	db.data = buf[treeSize+16 : start+i]
	if db.meta.IPVersion == 6 {
		node := uint32(0)
		for range 96 {
			if node >= db.meta.NodeCount {
				break
			}
			node = db.record(node, 0)
		}
		db.ipv4Root = node
	}
	return db, nil
}

// Metadata returns the database's metadata.
func (db *DB) Metadata() Metadata { return db.meta }

// Close unmaps the file.
func (db *DB) Close() error {
	if db == nil || db.unmap == nil {
		return nil
	}
	u := db.unmap
	db.unmap, db.buf, db.tree, db.data = nil, nil, nil, nil
	return u()
}

// record returns child bit of node.
func (db *DB) record(node uint32, bit int) uint32 {
	switch db.meta.RecordSize {
	case 24:
		b := db.tree[node*6:]
		if bit == 0 {
			return uint32(b[0])<<16 | uint32(b[1])<<8 | uint32(b[2])
		}
		return uint32(b[3])<<16 | uint32(b[4])<<8 | uint32(b[5])
	case 28:
		b := db.tree[node*7:]
		if bit == 0 {
			return uint32(b[3]&0xF0)<<20 | uint32(b[0])<<16 | uint32(b[1])<<8 | uint32(b[2])
		}
		return uint32(b[3]&0x0F)<<24 | uint32(b[4])<<16 | uint32(b[5])<<8 | uint32(b[6])
	default:
		b := db.tree[node*8:]
		if bit == 0 {
			return binary.BigEndian.Uint32(b[0:4])
		}
		return binary.BigEndian.Uint32(b[4:8])
	}
}

// Lookup locates addr. ok is false when the database has no record for
// it (or the record has neither a country nor coordinates).
func (db *DB) Lookup(addr netip.Addr) (loc Location, ok bool) {
	if db == nil || db.tree == nil || !addr.IsValid() {
		return loc, false
	}
	defer func() {
		// A corrupt file must never take the lookup down.
		if recover() != nil {
			loc, ok = Location{}, false
		}
	}()
	addr = addr.Unmap()
	var bits []byte
	node := uint32(0)
	switch {
	case addr.Is4():
		a := addr.As4()
		bits = a[:]
		if db.meta.IPVersion == 6 {
			node = db.ipv4Root
		}
	case db.meta.IPVersion == 4:
		return loc, false
	default:
		a := addr.As16()
		bits = a[:]
	}
	n := db.meta.NodeCount
	for i := 0; i < len(bits)*8 && node < n; i++ {
		bit := int(bits[i/8]>>(7-uint(i%8))) & 1
		node = db.record(node, bit)
	}
	if node <= n {
		return loc, false // not found (== n) or ran out of bits
	}
	off := uint64(node-n) - 16
	if off >= uint64(len(db.data)) {
		return loc, false
	}
	d := decoder{buf: db.data}
	v, _, err := d.decode(uint(off), 0)
	if err != nil {
		return loc, false
	}
	rec, _ := v.(map[string]any)
	if rec == nil {
		return loc, false
	}
	if c, ok := rec["country"].(map[string]any); ok {
		loc.Country, _ = c["iso_code"].(string)
	}
	if c, ok := rec["city"].(map[string]any); ok {
		if names, ok := c["names"].(map[string]any); ok {
			loc.City, _ = names["en"].(string)
		}
	}
	if l, ok := rec["location"].(map[string]any); ok {
		lat, ok1 := asFloat(l["latitude"])
		lon, ok2 := asFloat(l["longitude"])
		if ok1 && ok2 && lat >= -90 && lat <= 90 && lon >= -180 && lon <= 180 && !math.IsNaN(lat) && !math.IsNaN(lon) {
			loc.Latitude, loc.Longitude, loc.HasCoords = lat, lon, true
		}
	}
	return loc, loc.HasCoords || loc.Country != ""
}

func asUint(v any) uint64 {
	switch x := v.(type) {
	case uint64:
		return x
	case int64:
		if x >= 0 {
			return uint64(x)
		}
	}
	return 0
}

func asFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	}
	return 0, false
}

// ---- data section decoder ----

// Data types (MaxMind DB format 2.0).
const (
	typeExtended = 0
	typePointer  = 1
	typeString   = 2
	typeDouble   = 3
	typeBytes    = 4
	typeUint16   = 5
	typeUint32   = 6
	typeMap      = 7
	typeInt32    = 8
	typeUint64   = 9
	typeUint128  = 10
	typeArray    = 11
	typeBool     = 14
	typeFloat    = 15
)

const maxDepth = 16

var errCorrupt = errors.New("geoip: corrupt data section")

type decoder struct{ buf []byte }

func (d *decoder) byteAt(off uint) (byte, error) {
	if off >= uint(len(d.buf)) {
		return 0, errCorrupt
	}
	return d.buf[off], nil
}

func (d *decoder) slice(off, n uint) ([]byte, error) {
	if n > uint(len(d.buf)) || off > uint(len(d.buf))-n {
		return nil, errCorrupt
	}
	return d.buf[off : off+n], nil
}

// decode reads the value at off and returns it with the offset after it
// (after the pointer itself, for pointers).
func (d *decoder) decode(off uint, depth int) (any, uint, error) {
	if depth > maxDepth {
		return nil, 0, errCorrupt
	}
	ctrl, err := d.byteAt(off)
	if err != nil {
		return nil, 0, err
	}
	off++
	typ := int(ctrl >> 5)
	if typ == typePointer {
		ss := (ctrl >> 3) & 0x3
		vvv := uint(ctrl & 0x7)
		b, err := d.slice(off, uint(ss)+1)
		if err != nil {
			return nil, 0, err
		}
		var ptr uint
		switch ss {
		case 0:
			ptr = vvv<<8 | uint(b[0])
		case 1:
			ptr = (vvv<<16 | uint(b[0])<<8 | uint(b[1])) + 2048
		case 2:
			ptr = (vvv<<24 | uint(b[0])<<16 | uint(b[1])<<8 | uint(b[2])) + 526336
		default:
			ptr = uint(binary.BigEndian.Uint32(b))
		}
		next := off + uint(ss) + 1
		v, _, err := d.decode(ptr, depth+1)
		return v, next, err
	}
	if typ == typeExtended {
		b, err := d.byteAt(off)
		if err != nil {
			return nil, 0, err
		}
		off++
		typ = 7 + int(b)
	}
	size := uint(ctrl & 0x1f)
	if size >= 29 {
		n := size - 28 // 1, 2 or 3 bytes
		b, err := d.slice(off, n)
		if err != nil {
			return nil, 0, err
		}
		off += n
		switch n {
		case 1:
			size = 29 + uint(b[0])
		case 2:
			size = 285 + (uint(b[0])<<8 | uint(b[1]))
		default:
			size = 65821 + (uint(b[0])<<16 | uint(b[1])<<8 | uint(b[2]))
		}
	}
	switch typ {
	case typeMap:
		if size > uint(len(d.buf)) {
			return nil, 0, errCorrupt
		}
		m := make(map[string]any, min(size, 64))
		for range size {
			k, next, err := d.decode(off, depth+1)
			if err != nil {
				return nil, 0, err
			}
			ks, ok := k.(string)
			if !ok {
				return nil, 0, errCorrupt
			}
			v, next2, err := d.decode(next, depth+1)
			if err != nil {
				return nil, 0, err
			}
			m[ks], off = v, next2
		}
		return m, off, nil
	case typeArray:
		if size > uint(len(d.buf)) {
			return nil, 0, errCorrupt
		}
		a := make([]any, 0, min(size, 64))
		for range size {
			v, next, err := d.decode(off, depth+1)
			if err != nil {
				return nil, 0, err
			}
			a, off = append(a, v), next
		}
		return a, off, nil
	case typeBool:
		return size != 0, off, nil
	}
	b, err := d.slice(off, size)
	if err != nil {
		return nil, 0, err
	}
	off += size
	switch typ {
	case typeString:
		return string(b), off, nil
	case typeBytes:
		return append([]byte(nil), b...), off, nil
	case typeDouble:
		if size != 8 {
			return nil, 0, errCorrupt
		}
		return math.Float64frombits(binary.BigEndian.Uint64(b)), off, nil
	case typeFloat:
		if size != 4 {
			return nil, 0, errCorrupt
		}
		return math.Float32frombits(binary.BigEndian.Uint32(b)), off, nil
	case typeUint16, typeUint32, typeUint64, typeUint128:
		if size > 16 {
			return nil, 0, errCorrupt
		}
		var v uint64
		for _, c := range b {
			v = v<<8 | uint64(c) // uint128 keeps the low 64 bits
		}
		return v, off, nil
	case typeInt32:
		if size > 4 {
			return nil, 0, errCorrupt
		}
		var v uint32
		for _, c := range b {
			v = v<<8 | uint32(c)
		}
		return int64(int32(v)), off, nil
	}
	return nil, off, nil // container, end marker, unknown: skipped
}
