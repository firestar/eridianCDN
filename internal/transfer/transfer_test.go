package transfer

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	apiv1 "meridian/api/v1"
)

const chunk = int(apiv1.MinChunkSize)

// big is 2.25 chunks: three chunks, the last one short.
func bigData() []byte { return randomData(2*chunk+chunk/4, 7) }

func TestFetchVerifiesAndPromotes(t *testing.T) {
	share, a, b := pair(t)
	data := bigData()
	a.write("dir/big.bin", data)
	a.write("empty.txt", nil)
	a.scan()
	b.scan()
	r := newReceiver(b)
	for _, rel := range []string{"dir/big.bin", "empty.txt"} {
		if err := r.fetch(context.Background(), jobFor(t, share, a, b, rel)); err != nil {
			t.Fatalf("fetch %s: %v", rel, err)
		}
	}
	if got, _ := b.read("dir/big.bin"); !bytes.Equal(got, data) {
		t.Fatal("big.bin content differs")
	}
	if got, err := b.read("empty.txt"); err != nil || len(got) != 0 {
		t.Fatalf("empty.txt: %v %d", err, len(got))
	}
	// Mode and mtime follow the source; staging is empty afterwards.
	sa, _ := os.Stat(filepath.Join(a.root, "dir", "big.bin"))
	sb, _ := os.Stat(filepath.Join(b.root, "dir", "big.bin"))
	if !sa.ModTime().Equal(sb.ModTime()) || sa.Mode() != sb.Mode() {
		t.Errorf("metadata: %v %v vs %v %v", sa.ModTime(), sa.Mode(), sb.ModTime(), sb.Mode())
	}
	if ents, _ := os.ReadDir(filepath.Join(b.root, StagingDir)); len(ents) != 0 {
		t.Errorf("staging not empty: %v", ents)
	}
	// Only the verified version enters the receiver's inventory, with the
	// source's hash; staging never does.
	b.scan()
	ra, _, _ := a.ix.Get(context.Background(), share, "dir/big.bin")
	rb, ok, _ := b.ix.Get(context.Background(), share, "dir/big.bin")
	if !ok || rb.Hash != ra.Hash {
		t.Fatalf("receiver index: %+v", rb)
	}
	inv, err := b.ix.Inventory(context.Background(), b.id, share, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range inv.Entries {
		if bytes.Contains([]byte(e.Path), []byte(StagingDir)) {
			t.Fatalf("staging entry indexed: %s", e.Path)
		}
	}
	if s := r.stats; s.chunks.Load() != 3 || s.corruptChunks.Load() != 0 {
		t.Errorf("stats chunks=%d corrupt=%d", s.chunks.Load(), s.corruptChunks.Load())
	}
}

func TestInterruptedCopyResumes(t *testing.T) {
	share, a, b := pair(t)
	data := bigData()
	a.write("big.bin", data)
	a.scan()
	b.scan()
	r := newReceiver(b)
	stop := errors.New("connection lost")
	r.afterChunk = func(_ string, i int) error {
		if i == 0 {
			return stop
		}
		return nil
	}
	j := jobFor(t, share, a, b, "big.bin")
	if err := r.fetch(context.Background(), j); !errors.Is(err, stop) {
		t.Fatalf("want interruption, got %v", err)
	}
	if _, err := b.read("big.bin"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("partial file promoted")
	}
	part, _ := stagingNames(j.want.hash)
	if fi, err := os.Stat(filepath.Join(b.root, part)); err != nil || fi.Size() != int64(chunk) {
		t.Fatalf("partial: %v %v", fi, err)
	}
	// A restart (fresh receiver) keeps the verified chunk and fetches the
	// remaining two only.
	before := a.chunkReqs.Load()
	r2 := newReceiver(b)
	if err := r2.fetch(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if n := a.chunkReqs.Load() - before; n != 2 {
		t.Errorf("resumed transfer requested %d chunks, want 2", n)
	}
	if r2.stats.resumedBytes.Load() != int64(chunk) {
		t.Errorf("resumed bytes %d", r2.stats.resumedBytes.Load())
	}
	if got, _ := b.read("big.bin"); !bytes.Equal(got, data) {
		t.Fatal("content differs after resume")
	}
}

func TestTornPartialIsReverified(t *testing.T) {
	share, a, b := pair(t)
	data := bigData()
	a.write("big.bin", data)
	a.scan()
	b.scan()
	j := jobFor(t, share, a, b, "big.bin")
	// A crash left one good chunk followed by garbage.
	part, _ := stagingNames(j.want.hash)
	os.MkdirAll(filepath.Join(b.root, StagingDir), 0o700)
	torn := append(append([]byte(nil), data[:chunk]...), bytes.Repeat([]byte{0xee}, chunk/2)...)
	os.WriteFile(filepath.Join(b.root, part), torn, 0o600)
	r := newReceiver(b)
	if err := r.fetch(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if got, _ := b.read("big.bin"); !bytes.Equal(got, data) {
		t.Fatal("garbage survived resume")
	}
	if r.stats.resumedBytes.Load() != int64(chunk) {
		t.Errorf("resumed %d", r.stats.resumedBytes.Load())
	}
}

func TestCorruptChunks(t *testing.T) {
	share, a, b := pair(t)
	data := bigData()
	a.write("big.bin", data)
	a.scan()
	b.scan()

	// One corrupted response is detected and refetched.
	once := true
	a.srv.mutateChunk = func(_ string, i int) bool {
		if i == 1 && once {
			once = false
			return true
		}
		return false
	}
	r := newReceiver(b)
	if err := r.fetch(context.Background(), jobFor(t, share, a, b, "big.bin")); err != nil {
		t.Fatal(err)
	}
	if r.stats.corruptChunks.Load() != 1 {
		t.Errorf("corrupt chunks %d, want 1", r.stats.corruptChunks.Load())
	}
	if got, _ := b.read("big.bin"); !bytes.Equal(got, data) {
		t.Fatal("content differs")
	}

	// Persistent corruption fails without promoting; the verified prefix
	// stays for a later attempt.
	a.write("other.bin", randomData(2*chunk, 9))
	a.scan()
	b.scan()
	a.srv.mutateChunk = func(p string, i int) bool { return p == "other.bin" && i == 1 }
	r = newReceiver(b)
	j := jobFor(t, share, a, b, "other.bin")
	err := r.fetch(context.Background(), j)
	if _, reason := reasonCode(err); reason != ReasonCorruptChunk {
		t.Fatalf("want corrupt_chunk, got %v", err)
	}
	if r.stats.corruptChunks.Load() != maxChunkAttempts {
		t.Errorf("corrupt %d", r.stats.corruptChunks.Load())
	}
	if _, err := b.read("other.bin"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("corrupt file promoted")
	}
	part, _ := stagingNames(j.want.hash)
	if fi, err := os.Stat(filepath.Join(b.root, part)); err != nil || fi.Size() != int64(chunk) {
		t.Fatalf("verified prefix not kept: %v %v", fi, err)
	}
}

func TestBadManifestDiscarded(t *testing.T) {
	share, a, b := pair(t)
	a.write("big.bin", bigData())
	a.scan()
	b.scan()
	j := jobFor(t, share, a, b, "big.bin")
	// A staged manifest that disagrees with the content (forged by a lying
	// peer or damaged on disk) fails chunk checks and is dropped.
	r := newReceiver(b)
	m, err := r.client.manifest(context.Background(), j.sources[0], share, j.path, j.want.hash)
	if err != nil {
		t.Fatal(err)
	}
	m.Chunks[0] = m.Chunks[1] // chunk 0 can no longer verify
	_, man := stagingNames(j.want.hash)
	os.MkdirAll(filepath.Join(b.root, StagingDir), 0o700)
	bm, _ := jsonMarshal(m)
	os.WriteFile(filepath.Join(b.root, man), bm, 0o600)
	err = r.fetch(context.Background(), j)
	if _, reason := reasonCode(err); reason != ReasonCorruptChunk {
		t.Fatalf("want corrupt chunk with forged manifest, got %v", err)
	}
	if _, err := b.read("big.bin"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unverified file promoted")
	}
	if _, err := os.Stat(filepath.Join(b.root, man)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("bad manifest kept")
	}
	// The next attempt fetches a fresh manifest and succeeds.
	if err := newReceiver(b).fetch(context.Background(), j); err != nil {
		t.Fatal(err)
	}
}

func TestDiskExhaustion(t *testing.T) {
	share, a, b := pair(t)
	data := bigData()
	a.write("big.bin", data)
	a.scan()
	b.scan()
	j := jobFor(t, share, a, b, "big.bin")

	// Not enough free space: refused before downloading.
	r := newReceiver(b)
	r.minFree = 1 << 20
	r.freeSpace = func(string) (uint64, error) { return uint64(len(data)), nil }
	err := r.fetch(context.Background(), j)
	if code, _ := reasonCode(err); code != apiv1.CodeResourceExhausted {
		t.Fatalf("want resource_exhausted, got %v", err)
	}
	if a.chunkReqs.Load() != 0 || r.stats.diskFull.Load() != 1 {
		t.Fatalf("chunks fetched %d, disk full %d", a.chunkReqs.Load(), r.stats.diskFull.Load())
	}

	// The disk fills up mid-transfer: the error is resource_exhausted, the
	// staging file keeps only verified chunks, nothing is promoted.
	r = newReceiver(b)
	r.openPart = func(rt *os.Root, name string) (partFile, error) {
		f, err := rt.OpenFile(name, os.O_RDWR|os.O_CREATE, 0o600)
		return &fullDisk{File: f, limit: int64(chunk) + 1000}, err
	}
	err = r.fetch(context.Background(), j)
	if code, _ := reasonCode(err); code != apiv1.CodeResourceExhausted {
		t.Fatalf("want resource_exhausted mid-write, got %v", err)
	}
	if _, err := b.read("big.bin"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("partial file promoted")
	}
	part, _ := stagingNames(j.want.hash)
	if fi, err := os.Stat(filepath.Join(b.root, part)); err != nil || fi.Size() != int64(chunk) {
		t.Fatalf("staging after ENOSPC: %v %v", fi, err)
	}
	// Space freed: resume completes.
	r = newReceiver(b)
	if err := r.fetch(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if got, _ := b.read("big.bin"); !bytes.Equal(got, data) {
		t.Fatal("content differs")
	}
}

type fullDisk struct {
	*os.File
	limit int64
}

func (f *fullDisk) WriteAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) > f.limit {
		n := max(0, int(f.limit-off))
		f.File.WriteAt(p[:n], off)
		return n, &os.PathError{Op: "write", Path: f.Name(), Err: syscall.ENOSPC}
	}
	return f.File.WriteAt(p, off)
}

func TestSourceChanges(t *testing.T) {
	share, a, b := pair(t)
	a.write("big.bin", bigData())
	a.scan()
	b.scan()
	j := jobFor(t, share, a, b, "big.bin")

	// The source file is rewritten after the first chunk: the next chunk
	// is refused, the version is abandoned and nothing is promoted.
	r := newReceiver(b)
	r.afterChunk = func(_ string, i int) error {
		if i == 0 {
			a.write("big.bin", randomData(len(bigData()), 99))
			os.Chtimes(filepath.Join(a.root, "big.bin"), time.Now().Add(time.Minute), time.Now().Add(time.Minute))
		}
		return nil
	}
	err := r.fetch(context.Background(), j)
	if _, reason := reasonCode(err); reason != ReasonSourceChanged {
		t.Fatalf("want source_changed, got %v", err)
	}
	if _, err := b.read("big.bin"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("stale version promoted")
	}
	part, man := stagingNames(j.want.hash)
	for _, p := range []string{part, man} {
		if _, err := os.Stat(filepath.Join(b.root, p)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("abandoned staging file %s kept", p)
		}
	}
	// Asking for a version the source no longer indexes fails the same way.
	a.scan()
	r = newReceiver(b)
	if _, reason := reasonCode(r.fetch(context.Background(), j)); reason != ReasonSourceChanged {
		t.Fatal("old version still served")
	}
	// The new version replicates.
	j2 := jobFor(t, share, a, b, "big.bin")
	if err := newReceiver(b).fetch(context.Background(), j2); err != nil {
		t.Fatal(err)
	}
	want, _ := a.read("big.bin")
	if got, _ := b.read("big.bin"); !bytes.Equal(got, want) {
		t.Fatal("new version differs")
	}
}

func TestLocalChangesNeverOverwritten(t *testing.T) {
	share, a, b := pair(t)
	a.write("f.txt", []byte("remote"))
	a.scan()
	b.scan()
	j := jobFor(t, share, a, b, "f.txt")
	// A local file appeared after planning and is not indexed yet.
	b.write("f.txt", []byte("local edit"))
	err := newReceiver(b).fetch(context.Background(), j)
	if _, reason := reasonCode(err); reason != ReasonLocalChanged {
		t.Fatalf("want local_changed, got %v", err)
	}
	if got, _ := b.read("f.txt"); string(got) != "local edit" {
		t.Fatalf("local file overwritten: %q", got)
	}
	// A folder in the way is a conflict.
	os.Remove(filepath.Join(b.root, "f.txt"))
	os.Mkdir(filepath.Join(b.root, "f.txt"), 0o755)
	if _, reason := reasonCode(newReceiver(b).fetch(context.Background(), j)); reason != ReasonConflict {
		t.Fatal("folder replaced")
	}
}

func TestPeerAuthorization(t *testing.T) {
	share, a, b := pair(t)
	a.write("f.txt", []byte("x"))
	a.scan()
	row, _, _ := a.ix.Get(context.Background(), share, "f.txt")
	get := func(c Credentials) error {
		pc := newPeerClient(c, time.Now)
		_, err := pc.manifest(context.Background(), a.peer(apiv1.ShareReadWrite), share, "f.txt", row.Hash)
		return err
	}
	if err := get(b.creds); err != nil {
		t.Fatalf("member refused: %v", err)
	}
	ca := newCA(t)
	// A cluster node that is not a member of the share.
	sid := apiv1.NewID(apiv1.PrefixNode)
	stranger := creds{cert: b.ca.issue(t, sid), ca: b.creds.ca, id: sid}
	if code, _ := reasonCode(get(stranger)); code != apiv1.CodePermissionDenied {
		t.Errorf("non-member: %v", get(stranger))
	}
	// A certificate from another CA (trusting ours) is not a peer.
	foreign := creds{cert: ca.issue(t, b.id), ca: b.creds.ca, id: b.id}
	if code, _ := reasonCode(get(foreign)); code != apiv1.CodeUnauthenticated {
		t.Errorf("foreign CA: %v", get(foreign))
	}
	// No client certificate at all.
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	u := url.URL{Scheme: "https", Host: a.addr, Path: "/peer/v1/shares/" + share + "/manifest", RawQuery: url.Values{"path": {"f.txt"}, "hash": {row.Hash}}.Encode()}
	res, err := (&http.Client{Transport: tr}).Get(u.String())
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Errorf("anonymous: HTTP %d", res.StatusCode)
	}
	// The receiver refuses a server presenting another node's certificate.
	impostor := a.peer(apiv1.ShareReadWrite)
	impostor.NodeID = apiv1.NewID(apiv1.PrefixNode)
	if _, err := newPeerClient(b.creds, time.Now).manifest(context.Background(), impostor, share, "f.txt", row.Hash); err == nil {
		t.Error("impostor peer accepted")
	}
	// Paused share: retry later.
	a.shares.setPaused(true)
	if code, _ := reasonCode(get(b.creds)); code != apiv1.CodeUnavailable {
		t.Errorf("paused: %v", get(b.creds))
	}
	a.shares.setPaused(false)
	// A member whose role does not send serves nothing.
	a.shares.set(nodeShare(share, apiv1.ShareReceiveOnly, a.root, b.peer(apiv1.ShareReceiveOnly)))
	if code, _ := reasonCode(get(b.creds)); code != apiv1.CodePermissionDenied {
		t.Errorf("receive-only sender: %v", get(b.creds))
	}
	// A peer listed as send_only may not pull.
	a.shares.set(nodeShare(share, apiv1.ShareReadWrite, a.root, b.peer(apiv1.ShareSendOnly)))
	if code, _ := reasonCode(get(b.creds)); code != apiv1.CodePermissionDenied {
		t.Errorf("send-only receiver: %v", get(b.creds))
	}
	// Path escapes are rejected before touching the disk.
	pc := newPeerClient(b.creds, time.Now)
	a.shares.set(nodeShare(share, apiv1.ShareReadWrite, a.root, b.peer(apiv1.ShareReceiveOnly)))
	if _, err := pc.manifest(context.Background(), a.peer(apiv1.ShareReadWrite), share, "../etc/passwd", row.Hash); apiv1.CodeOf(err) != apiv1.CodeInvalidArgument {
		t.Errorf("escape: %v", err)
	}
}

func TestLimiter(t *testing.T) {
	l := NewLimiter(1 << 20) // 1 MiB/s, burst 104857 bytes
	start := time.Now()
	n, err := io.Copy(io.Discard, LimitReader(context.Background(), bytes.NewReader(make([]byte, 600<<10)), l))
	if err != nil || n != 600<<10 {
		t.Fatal(n, err)
	}
	if el := time.Since(start); el < 400*time.Millisecond || el > 3*time.Second {
		t.Errorf("600 KiB at 1 MiB/s took %v", el)
	}
	unlimited := NewLimiter(0)
	start = time.Now()
	io.Copy(io.Discard, LimitReader(context.Background(), bytes.NewReader(make([]byte, 8<<20)), unlimited))
	if time.Since(start) > time.Second {
		t.Error("unlimited limiter throttled")
	}
	// Cancellation interrupts a wait.
	slow := NewLimiter(64 << 10)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := io.Copy(io.Discard, LimitReader(ctx, bytes.NewReader(make([]byte, 1<<20)), slow)); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("want deadline, got %v", err)
	}
}

func TestBandwidthPolicyApplied(t *testing.T) {
	share, a, b := pair(t)
	data := randomData(600<<10, 3)
	a.write("f.bin", data)
	a.scan()
	b.scan()
	// Sender per-node limit (1 MiB/s) slows the transfer.
	sh := nodeShare(share, apiv1.ShareReadWrite, a.root, b.peer(apiv1.ShareReceiveOnly))
	sh.Policy.Bandwidth.PerNode = 1 << 20
	a.shares.set(sh)
	start := time.Now()
	if err := newReceiver(b).fetch(context.Background(), jobFor(t, share, a, b, "f.bin")); err != nil {
		t.Fatal(err)
	}
	if el := time.Since(start); el < 400*time.Millisecond {
		t.Errorf("per-node limit not applied: %v", el)
	}
}
