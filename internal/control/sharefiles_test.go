package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// tlog writes agent logs to the test log.
type tlog struct{ t *testing.T }

func (w tlog) Write(b []byte) (int, error) { w.t.Log(string(b)); return len(b), nil }

// genReader produces n deterministic bytes lazily and records how many it
// handed out.
type genReader struct {
	n, off   int64
	produced *atomic.Int64
	// failAt ends the stream early (EOF) after this many bytes (0: never).
	failAt int64
}

func (g *genReader) Read(p []byte) (int, error) {
	if g.off >= g.n || (g.failAt > 0 && g.off >= g.failAt) {
		return 0, io.EOF
	}
	k := min(int64(len(p)), g.n-g.off)
	if g.failAt > 0 {
		k = min(k, g.failAt-g.off)
	}
	for i := int64(0); i < k; i++ {
		p[i] = byte((g.off + i) % 251)
	}
	g.off += k
	if g.produced != nil {
		g.produced.Add(k)
	}
	return int(k), nil
}

func anyKind(apiv1.ShareFileOpKind) bool { return true }

func genSHA(n int64) string {
	h := sha256.New()
	io.Copy(h, &genReader{n: n})
	return hex.EncodeToString(h.Sum(nil))
}

// fileNode is an approved node whose agent runs share file operations
// with handle.
func fileNode(t *testing.T, f *fixture, name string, handle ShareFileHandler) apiv1.NodeIdentity {
	t.Helper()
	c, n := f.node(name)
	a := f.agent(c, name)
	a.ShareFileOps = handle
	a.Logger = slog.New(slog.NewTextHandler(tlog{t}, nil))
	run(t, a)
	waitFor(t, name+" ready for share file operations", func() bool { return f.svc.ShareFileOpReady(n.ID) == nil })
	return n
}

// TestShareFileOpStreamsWithoutBuffering (contract v45): a 64 MiB upload
// flows from the caller's reader through the controller's node listener
// (mutual TLS) to the agent's handler while the controller never runs
// more than a few MiB ahead of what the member consumed; the member sees
// the controller's SHA-256 trailer and the result comes back.
func TestShareFileOpStreamsWithoutBuffering(t *testing.T) {
	f := newFixture(t)
	const size = 64 << 20
	var produced, consumed, maxAhead atomic.Int64
	n := fileNode(t, f, "edge-a", func(ctx context.Context, op apiv1.ShareFileOp, body io.Reader, sha func() string) apiv1.ShareFileOpResult {
		h := sha256.New()
		buf := make([]byte, 256<<10)
		for {
			k, err := body.Read(buf)
			h.Write(buf[:k])
			consumed.Add(int64(k))
			if ahead := produced.Load() - consumed.Load(); ahead > maxAhead.Load() {
				maxAhead.Store(ahead)
			}
			time.Sleep(time.Millisecond) // a slow disk
			if err == io.EOF {
				break
			}
			if err != nil {
				return apiv1.ShareFileOpResult{Code: apiv1.CodeUnavailable, Message: err.Error()}
			}
		}
		got := hex.EncodeToString(h.Sum(nil))
		if sha() != got {
			return apiv1.ShareFileOpResult{Code: apiv1.CodeUnavailable, Message: "sha mismatch " + sha()}
		}
		return apiv1.ShareFileOpResult{Size: consumed.Load(), SHA256: got}
	})
	op := apiv1.ShareFileOp{Kind: apiv1.ShareFileOpUpload, ShareID: apiv1.NewID(apiv1.PrefixShare), Path: "big/blob.bin", Size: size}
	res, err := f.svc.ShareFileOp(f.ctx, n.ID, op, &genReader{n: size, produced: &produced})
	if err != nil {
		t.Fatal(err)
	}
	if res.Size != size || res.SHA256 != genSHA(size) {
		t.Fatalf("result %+v", res)
	}
	if a := maxAhead.Load(); a > 16<<20 {
		t.Fatalf("controller ran %d bytes ahead of the member: the body was buffered", a)
	}
	t.Logf("max bytes in flight: %d", maxAhead.Load())
	if len(f.svc.fops.pending(n.ID, anyKind)) != 0 {
		t.Fatal("operation left pending")
	}
}

// TestShareFileOpFailures: a short body cuts the member's stream (it
// never sees a clean end), a member error comes back with its code, a
// result that does not match what was sent is refused, deletes carry no
// body, and nodes that are offline or run an older agent are refused
// before anything is queued.
func TestShareFileOpFailures(t *testing.T) {
	f := newFixture(t)
	var mu sync.Mutex
	var bodyErr error
	var lastSHA string
	n := fileNode(t, f, "edge-b", func(ctx context.Context, op apiv1.ShareFileOp, body io.Reader, sha func() string) apiv1.ShareFileOpResult {
		if op.Kind == apiv1.ShareFileOpDelete {
			if body != nil || op.Path != "gone.txt" {
				return apiv1.ShareFileOpResult{Code: apiv1.CodeInternal, Message: "unexpected delete"}
			}
			return apiv1.ShareFileOpResult{Size: 7}
		}
		k, err := io.Copy(io.Discard, body)
		mu.Lock()
		bodyErr, lastSHA = err, sha()
		mu.Unlock()
		switch op.Path {
		case "refuse.txt":
			return apiv1.ShareFileOpResult{Code: apiv1.CodeFailedPrecondition, Message: "share is paused"}
		case "lie.txt":
			return apiv1.ShareFileOpResult{Size: k, SHA256: genSHA(1)}
		}
		if err != nil {
			return apiv1.ShareFileOpResult{Code: apiv1.CodeUnavailable, Message: err.Error()}
		}
		return apiv1.ShareFileOpResult{Size: k, SHA256: sha()}
	})
	share := apiv1.NewID(apiv1.PrefixShare)
	up := func(p string, size int64, r io.Reader) (apiv1.ShareFileOpResult, error) {
		return f.svc.ShareFileOp(f.ctx, n.ID, apiv1.ShareFileOp{Kind: apiv1.ShareFileOpUpload, ShareID: share, Path: p, Size: size}, r)
	}
	// Short body: the caller's error, and the member's read broke.
	_, err := up("short.bin", 1<<20, &genReader{n: 1 << 20, failAt: 1000})
	wantCode(t, err, apiv1.CodeInvalidArgument)
	waitFor(t, "member saw the broken stream", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return bodyErr != nil && lastSHA == ""
	})
	// Member refusal keeps its code.
	_, err = up("refuse.txt", 10, &genReader{n: 10})
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	// A member result that does not match the stream.
	_, err = up("lie.txt", 10, &genReader{n: 10})
	wantCode(t, err, apiv1.CodeInternal)
	// Empty file.
	if res, err := up("empty.txt", 0, &genReader{n: 0}); err != nil || res.Size != 0 || res.SHA256 != genSHA(0) {
		t.Fatalf("empty upload: %+v %v", res, err)
	}
	// Delete.
	if res, err := f.svc.ShareFileOp(f.ctx, n.ID, apiv1.ShareFileOp{Kind: apiv1.ShareFileOpDelete, ShareID: share, Path: "gone.txt"}, nil); err != nil || res.Size != 7 {
		t.Fatalf("delete: %+v %v", res, err)
	}
	// Invalid operation.
	_, err = up("../x", 1, &genReader{n: 1})
	wantCode(t, err, apiv1.CodeInvalidArgument)

	// An agent without the capability, and a node that never connected.
	c, old := f.node("edge-old")
	run(t, f.agent(c, "edge-old"))
	waitFor(t, "old agent online", func() bool { return f.health(old.ID).Connectivity == apiv1.ConnOnline })
	_, err = f.svc.ShareFileOp(f.ctx, old.ID, apiv1.ShareFileOp{Kind: apiv1.ShareFileOpDelete, ShareID: share, Path: "a"}, nil)
	wantCode(t, err, apiv1.CodeFailedPrecondition)
	_, err = f.svc.ShareFileOp(f.ctx, apiv1.NewID(apiv1.PrefixNode), apiv1.ShareFileOp{Kind: apiv1.ShareFileOpDelete, ShareID: share, Path: "a"}, nil)
	wantCode(t, err, apiv1.CodeUnavailable)
}

// TestShareFileOpCanceledBeforeClaim: an operation whose caller gave up
// before the member took it is withdrawn and never delivered afterwards.
func TestShareFileOpCanceledBeforeClaim(t *testing.T) {
	f := newFixture(t)
	n := fileNode(t, f, "edge-c", func(ctx context.Context, op apiv1.ShareFileOp, body io.Reader, sha func() string) apiv1.ShareFileOpResult {
		return apiv1.ShareFileOpResult{}
	})
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	_, err := f.svc.ShareFileOp(ctx, n.ID, apiv1.ShareFileOp{Kind: apiv1.ShareFileOpDelete, ShareID: apiv1.NewID(apiv1.PrefixShare), Path: "a"}, nil)
	if !errors.Is(err, &apiv1.Error{Code: apiv1.CodeCanceled}) {
		t.Fatalf("canceled caller: %v", err)
	}
	if len(f.svc.fops.pending(n.ID, anyKind)) != 0 {
		t.Fatal("canceled operation still pending")
	}
}
