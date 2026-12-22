package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// readNode is an approved node whose agent opens files with open and runs
// other operations with handle.
func readNode(t *testing.T, f *fixture, name string, open ShareFileOpener, handle ShareFileHandler) apiv1.NodeIdentity {
	t.Helper()
	c, n := f.node(name)
	a := f.agent(c, name)
	if handle == nil {
		handle = func(context.Context, apiv1.ShareFileOp, io.Reader, func() string) apiv1.ShareFileOpResult {
			return apiv1.ShareFileOpResult{Code: apiv1.CodeInternal, Message: "unexpected"}
		}
	}
	a.ShareFileOps, a.ShareFileRead = handle, open
	a.Logger = slog.New(slog.NewTextHandler(tlog{t}, nil))
	run(t, a)
	waitFor(t, name+" ready to send files", func() bool { return f.svc.ShareFileReadReady(n.ID) == nil })
	return n
}

func readOp(p string, size int64) apiv1.ShareFileOp {
	return apiv1.ShareFileOp{ShareID: apiv1.NewID(apiv1.PrefixShare), Path: p, Size: size, SHA256: genSHA(size)}
}

// TestShareFileReadStreams (contract v46): a 64 MiB file flows from the
// member through the controller at the caller's pace, never buffered.
func TestShareFileReadStreams(t *testing.T) {
	f := newFixture(t)
	const size = 64 << 20
	var produced atomic.Int64
	n := readNode(t, f, "edge-a", func(_ context.Context, op apiv1.ShareFileOp) (io.ReadCloser, error) {
		return io.NopCloser(&genReader{n: op.Size, produced: &produced}), nil
	}, nil)
	r, err := f.svc.ShareFileRead(f.ctx, n.ID, readOp("big/blob.bin", size))
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	buf := make([]byte, 256<<10)
	var got, ahead int64
	for {
		k, err := r.Read(buf)
		h.Write(buf[:k])
		got += int64(k)
		ahead = max(ahead, produced.Load()-got)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if got < 8<<20 {
			time.Sleep(time.Millisecond) // a slow caller
		}
	}
	if got != size || hex.EncodeToString(h.Sum(nil)) != genSHA(size) {
		t.Fatalf("received %d bytes", got)
	}
	if ahead > 16<<20 {
		t.Fatalf("the member ran %d bytes ahead of the caller: buffered", ahead)
	}
	r.Close()
	// An empty file.
	r, err = f.svc.ShareFileRead(f.ctx, n.ID, readOp("empty", 0))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(r); err != nil || len(b) != 0 {
		t.Fatalf("empty file: %q %v", b, err)
	}
	r.Close()
	if len(f.svc.fops.byID) != 0 {
		t.Fatal("operations left behind")
	}
}

// TestShareFileReadFailures: refusals keep their code, short files fail the
// reader, a caller that leaves stops the member, list results come back,
// and agents without the capability are refused at once and never sent an
// operation they do not know.
func TestShareFileReadFailures(t *testing.T) {
	f := newFixture(t)
	closed := make(chan struct{}, 8)
	n := readNode(t, f, "edge-b", func(_ context.Context, op apiv1.ShareFileOp) (io.ReadCloser, error) {
		switch op.Path {
		case "gone":
			return nil, apiv1.NewError(apiv1.CodeNotFound, "gone is not here")
		case "short":
			return notifyClose{&genReader{n: op.Size, failAt: 1000}, closed}, nil
		}
		return notifyClose{&genReader{n: op.Size}, closed}, nil
	}, func(_ context.Context, op apiv1.ShareFileOp, _ io.Reader, _ func() string) apiv1.ShareFileOpResult {
		return apiv1.ShareFileOpResult{Files: []apiv1.ShareFileEntry{{Path: op.Folder + "/a", SHA256: genSHA(1), Size: 1}}, More: true}
	})
	_, err := f.svc.ShareFileRead(f.ctx, n.ID, readOp("gone", 5))
	wantCode(t, err, apiv1.CodeNotFound)
	r, err := f.svc.ShareFileRead(f.ctx, n.ID, readOp("short", 1<<20))
	if err == nil {
		_, err = io.ReadAll(r)
		r.Close()
	}
	wantCode(t, err, apiv1.CodeUnavailable)
	<-closed

	ctx, cancel := context.WithCancel(f.ctx)
	if r, err = f.svc.ShareFileRead(ctx, n.ID, readOp("huge", 1<<30)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(r, make([]byte, 1024)); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := io.Copy(io.Discard, r); err == nil {
		t.Fatal("a canceled download ended cleanly")
	}
	r.Close()
	select {
	case <-closed:
	case <-time.After(20 * time.Second):
		t.Fatal("the member kept sending after the caller left")
	}

	res, err := f.svc.ShareFileOp(f.ctx, n.ID, apiv1.ShareFileOp{Kind: apiv1.ShareFileOpList, ShareID: apiv1.NewID(apiv1.PrefixShare), Folder: "docs", Limit: 5}, nil)
	if err != nil || len(res.Files) != 1 || res.Files[0].Path != "docs/a" || !res.More {
		t.Fatalf("list %+v %v", res, err)
	}

	// An older agent: uploads only.
	old := fileNode(t, f, "edge-old", func(context.Context, apiv1.ShareFileOp, io.Reader, func() string) apiv1.ShareFileOpResult {
		return apiv1.ShareFileOpResult{Size: 1}
	})
	start := time.Now()
	_, err = f.svc.ShareFileRead(f.ctx, old.ID, readOp("a", 1))
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	if !strings.Contains(err.Error(), "upgrade") || time.Since(start) > 5*time.Second {
		t.Fatalf("old agent: %v after %s", err, time.Since(start))
	}
	_, err = f.svc.ShareFileOp(f.ctx, old.ID, apiv1.ShareFileOp{Kind: apiv1.ShareFileOpStat, ShareID: apiv1.NewID(apiv1.PrefixShare), Path: "a"}, nil)
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	f.svc.fops.add(&fileOp{op: apiv1.ShareFileOp{ID: apiv1.NewID(apiv1.PrefixShareFileOp), Kind: apiv1.ShareFileOpStat}, node: old.ID, claimC: make(chan struct{})})
	if ops := f.svc.fops.pending(old.ID, func(k apiv1.ShareFileOpKind) bool { return !k.Reads() }); len(ops) != 0 {
		t.Fatalf("an older agent would get %+v", ops)
	}
	_, err = f.svc.ShareFileRead(f.ctx, apiv1.NewID(apiv1.PrefixNode), readOp("a", 1))
	wantCode(t, err, apiv1.CodeUnavailable)
}

type notifyClose struct {
	io.Reader
	c chan struct{}
}

func (n notifyClose) Close() error { n.c <- struct{}{}; return nil }
