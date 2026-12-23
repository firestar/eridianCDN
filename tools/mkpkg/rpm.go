package main

import (
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"path"
	"sort"
)

// RPM header tag types.
const (
	tInt16   = 3
	tInt32   = 4
	tString  = 6
	tBin     = 7
	tStrArr  = 8
	tI18nStr = 9
)

// RPM tags used here.
const (
	tagHeaderSignatures = 62
	tagHeaderImmutable  = 63
	tagI18NTable        = 100
	sigSHA1             = 269
	sigSHA256           = 273
	sigSize             = 1000
	sigMD5              = 1004
	sigPayloadSize      = 1007
)

type tagEntry struct {
	tag, typ, count uint32
	data            []byte
}

func str(tag uint32, v string) tagEntry { return tagEntry{tag, tString, 1, append([]byte(v), 0)} }
func i18n(tag uint32, v string) tagEntry {
	return tagEntry{tag, tI18nStr, 1, append([]byte(v), 0)}
}
func strs(tag uint32, v []string) tagEntry {
	var b []byte
	for _, s := range v {
		b = append(append(b, s...), 0)
	}
	return tagEntry{tag, tStrArr, uint32(len(v)), b}
}
func i32s(tag uint32, v ...uint32) tagEntry {
	b := make([]byte, 0, 4*len(v))
	for _, x := range v {
		b = binary.BigEndian.AppendUint32(b, x)
	}
	return tagEntry{tag, tInt32, uint32(len(v)), b}
}
func i16s(tag uint32, v ...uint16) tagEntry {
	b := make([]byte, 0, 2*len(v))
	for _, x := range v {
		b = binary.BigEndian.AppendUint16(b, x)
	}
	return tagEntry{tag, tInt16, uint32(len(v)), b}
}
func bin(tag uint32, v []byte) tagEntry { return tagEntry{tag, tBin, uint32(len(v)), v} }

// buildHeader serialises entries as an RPM header structure with an
// immutable-region tag so rpm treats it as a signed/verifiable region.
func buildHeader(entries []tagEntry, region uint32) []byte {
	sort.Slice(entries, func(i, j int) bool { return entries[i].tag < entries[j].tag })
	var store []byte
	offs := make([]uint32, len(entries))
	for i, e := range entries {
		switch e.typ {
		case tInt16:
			for len(store)%2 != 0 {
				store = append(store, 0)
			}
		case tInt32:
			for len(store)%4 != 0 {
				store = append(store, 0)
			}
		}
		offs[i] = uint32(len(store))
		store = append(store, e.data...)
	}
	n := uint32(len(entries) + 1)
	regionOff := uint32(len(store))
	trailer := make([]byte, 0, 16)
	trailer = binary.BigEndian.AppendUint32(trailer, region)
	trailer = binary.BigEndian.AppendUint32(trailer, tBin)
	trailer = binary.BigEndian.AppendUint32(trailer, uint32(-int32(n*16)))
	trailer = binary.BigEndian.AppendUint32(trailer, 16)
	store = append(store, trailer...)

	var b bytes.Buffer
	b.Write([]byte{0x8e, 0xad, 0xe8, 0x01, 0, 0, 0, 0})
	binary.Write(&b, binary.BigEndian, n)
	binary.Write(&b, binary.BigEndian, uint32(len(store)))
	idx := func(tag, typ, off, cnt uint32) {
		binary.Write(&b, binary.BigEndian, [4]uint32{tag, typ, off, cnt})
	}
	idx(region, tBin, regionOff, 16)
	for i, e := range entries {
		idx(e.tag, e.typ, offs[i], e.count)
	}
	b.Write(store)
	return b.Bytes()
}

// cpioNewc writes one SVR4 "newc" archive entry.
func cpioNewc(w *bytes.Buffer, ino uint32, name string, mode uint32, mtime uint32, data []byte) {
	nameLen := uint32(len(name) + 1)
	fmt.Fprintf(w, "070701%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X",
		ino, mode, 0, 0, 1, mtime, len(data), 0, 0, 0, 0, nameLen, 0)
	w.WriteString(name)
	w.WriteByte(0)
	for (110+int(nameLen))%4 != 0 {
		nameLen++
		w.WriteByte(0)
	}
	w.Write(data)
	for pad := (4 - len(data)%4) % 4; pad > 0; pad-- {
		w.WriteByte(0)
	}
}

// BuildRPM renders s as a version 3 RPM package with gzip cpio payload.
func BuildRPM(s *Spec) ([]byte, error) {
	a, err := s.arch()
	if err != nil {
		return nil, err
	}
	ver, rel := s.upstreamRelease()
	mtime := uint32(s.MTime.Unix())

	// File list: the package's own doc directory plus files, sorted by path.
	list := append([]Entry(nil), s.Files...)
	list = append(list, Entry{Path: "/usr/share/doc/" + s.Name, Mode: 0o755, Dir: true})
	sort.Slice(list, func(i, j int) bool { return list[i].Path < list[j].Path })

	var (
		sizes, flags, verify, devs, inodes          []uint32
		modes, rdevs                                []uint16
		times                                       []uint32
		digests, links, users, groups, langs, bases []string
		dirIdx                                      []uint32
		dirNames                                    []string
		cpio                                        bytes.Buffer
		total                                       uint32
	)
	dirPos := map[string]uint32{}
	for i, f := range list {
		dir, base := path.Split(f.Path)
		pos, ok := dirPos[dir]
		if !ok {
			pos = uint32(len(dirNames))
			dirPos[dir] = pos
			dirNames = append(dirNames, dir)
		}
		dirIdx = append(dirIdx, pos)
		bases = append(bases, base)
		mode := f.Mode
		var sz uint32
		dg := ""
		if f.Dir {
			mode |= 0o040000
			sz = 4096
		} else {
			mode |= 0o100000
			sz = uint32(len(f.Data))
			sum := sha256.Sum256(f.Data)
			dg = fmt.Sprintf("%x", sum)
			total += sz
		}
		fl := uint32(0)
		if f.Doc {
			fl |= 1 << 1 // RPMFILE_DOC
		}
		if f.License {
			fl |= 1 << 7 // RPMFILE_LICENSE
		}
		sizes = append(sizes, sz)
		modes = append(modes, uint16(mode))
		rdevs = append(rdevs, 0)
		times = append(times, mtime)
		digests = append(digests, dg)
		links = append(links, "")
		flags = append(flags, fl)
		users = append(users, "root")
		groups = append(groups, "root")
		verify = append(verify, 0xffffffff)
		devs = append(devs, 1)
		inodes = append(inodes, uint32(i+1))
		langs = append(langs, "")
		csz := f.Data
		if f.Dir {
			csz = nil
		}
		cpioNewc(&cpio, uint32(i+1), "."+f.Path, mode, mtime, csz)
	}
	cpioNewc(&cpio, 0, "TRAILER!!!", 0, 0, nil)
	payloadSize := uint32(cpio.Len())
	var payload bytes.Buffer
	{
		gz, _ := gzip.NewWriterLevel(&payload, gzip.BestCompression)
		gz.Write(cpio.Bytes())
		if err := gz.Close(); err != nil {
			return nil, err
		}
	}

	provide := ver + "-" + rel
	main := []tagEntry{
		strs(tagI18NTable, []string{"C"}),
		str(1000, s.Name), str(1001, ver), str(1002, rel),
		i18n(1004, s.Summary), i18n(1005, s.Description),
		i32s(1006, mtime), str(1007, "localhost"), i32s(1009, total),
		str(1014, s.License), i18n(1016, "System Environment/Daemons"), str(1020, s.URL),
		str(1021, "linux"), str(1022, a.rpm),
		str(1024, string(s.PostInst)), str(1025, string(s.PreRm)), str(1026, string(s.PostRm)),
		str(1086, "/bin/sh"), str(1087, "/bin/sh"), str(1088, "/bin/sh"),
		i32s(1028, sizes...), i16s(1030, modes...), i16s(1033, rdevs...), i32s(1034, times...),
		strs(1035, digests), strs(1036, links), i32s(1037, flags...),
		strs(1039, users), strs(1040, groups), i32s(1045, verify...),
		i32s(1095, devs...), i32s(1096, inodes...), strs(1097, langs),
		i32s(1116, dirIdx...), strs(1117, bases), strs(1118, dirNames),
		strs(1047, []string{s.Name}), i32s(1112, 8), strs(1113, []string{provide}),
		i32s(1048, 1<<24|0x0a, 1<<24|0x0a, 1<<24|0x0a, 0, 0),
		strs(1049, []string{"rpmlib(CompressedFileNames)", "rpmlib(PayloadFilesHavePrefix)", "rpmlib(FileDigests)", "shadow-utils", "/bin/sh"}),
		strs(1050, []string{"3.0.4-1", "4.0-1", "4.6.0-1", "", ""}),
		str(1124, "cpio"), str(1125, "gzip"), str(1126, "9"),
		i32s(5011, 8), // file digest algorithm: SHA-256
	}
	if len(s.Supersedes) > 0 {
		// Obsoletes: OBSOLETENAME 1090, OBSOLETEFLAGS 1114 (0 = any version), OBSOLETEVERSION 1115.
		main = append(main, strs(1090, s.Supersedes), i32s(1114, make([]uint32, len(s.Supersedes))...), strs(1115, make([]string, len(s.Supersedes))))
	}
	if len(s.PostInst) == 0 {
		main = withoutTags(main, 1024, 1086)
	}
	if len(s.PreRm) == 0 {
		main = withoutTags(main, 1025, 1087)
	}
	if len(s.PostRm) == 0 {
		main = withoutTags(main, 1026, 1088)
	}
	hdr := buildHeader(main, tagHeaderImmutable)

	md := md5.New()
	md.Write(hdr)
	md.Write(payload.Bytes())
	s1 := sha1.Sum(hdr)
	s2 := sha256.Sum256(hdr)
	sig := buildHeader([]tagEntry{
		str(sigSHA1, fmt.Sprintf("%x", s1)), str(sigSHA256, fmt.Sprintf("%x", s2)),
		i32s(sigSize, uint32(len(hdr)+payload.Len())),
		bin(sigMD5, md.Sum(nil)),
		i32s(sigPayloadSize, payloadSize),
	}, tagHeaderSignatures)

	var out bytes.Buffer
	lead := make([]byte, 96)
	binary.BigEndian.PutUint32(lead[0:], 0xedabeedb)
	lead[4], lead[5] = 3, 0
	binary.BigEndian.PutUint16(lead[6:], 0) // binary package
	archNum := uint16(1)
	if s.GoArch == "arm64" {
		archNum = 19
	}
	binary.BigEndian.PutUint16(lead[8:], archNum)
	copy(lead[10:76], fmt.Sprintf("%s-%s-%s", s.Name, ver, rel))
	binary.BigEndian.PutUint16(lead[76:], 1) // linux
	binary.BigEndian.PutUint16(lead[78:], 5) // header-style signature
	out.Write(lead)
	out.Write(sig)
	for out.Len()%8 != 0 {
		out.WriteByte(0)
	}
	out.Write(hdr)
	out.Write(payload.Bytes())
	return out.Bytes(), nil
}

func withoutTags(in []tagEntry, tags ...uint32) []tagEntry {
	var out []tagEntry
next:
	for _, e := range in {
		for _, t := range tags {
			if e.tag == t {
				continue next
			}
		}
		out = append(out, e)
	}
	return out
}
