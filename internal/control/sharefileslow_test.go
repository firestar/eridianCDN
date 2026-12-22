package control

import (
	"context"
	"io"
	"testing"
	"time"

	apiv1 "eridian/api/v1"
)

// TestShareFileReadSlowCaller: a caller that takes the bytes slowly but
// steadily gets the whole file although the member finished writing (into
// the connection's buffers) long before.
func TestShareFileReadSlowCaller(t *testing.T) {
	idle, rate := fileSendIdle, fileSendRate
	// Both scaled up about 200 times from 8 KiB/s and 5 minutes.
	fileSendIdle, fileSendRate = 2*time.Second, 1<<20
	t.Cleanup(func() { fileSendIdle, fileSendRate = idle, rate })
	f := newFixture(t)
	n := readNode(t, f, "edge-slow", func(_ context.Context, op apiv1.ShareFileOp) (io.ReadCloser, error) {
		return io.NopCloser(&genReader{n: op.Size}), nil
	}, nil)
	const size = 12 << 20
	r, err := f.svc.ShareFileRead(f.ctx, n.ID, readOp("slow.bin", size))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	buf := make([]byte, 32<<10)
	var got int64
	for {
		k, err := io.ReadFull(r, buf)
		if got += int64(k); err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			t.Fatalf("cut after %d of %d bytes: %v", got, int64(size), err)
		}
		time.Sleep(20 * time.Millisecond) // at most 1.6 MiB/s
	}
	if got != size {
		t.Fatalf("received %d bytes", got)
	}
}

// TestShareFileSendStalls: a member stops sending once nothing takes the
// bytes any more, but does not count time its disk needs.
func TestShareFileSendStalls(t *testing.T) {
	idle, rate := fileSendIdle, fileSendRate
	fileSendIdle, fileSendRate = 500*time.Millisecond, 1<<30
	t.Cleanup(func() { fileSendIdle, fileSendRate = idle, rate })
	f := newFixture(t)
	closed := make(chan struct{}, 2)
	n := readNode(t, f, "edge-stall", func(_ context.Context, op apiv1.ShareFileOp) (io.ReadCloser, error) {
		var r io.Reader = &genReader{n: op.Size}
		if op.Path == "slow-disk" {
			r = slowReader{r}
		}
		return notifyClose{r, closed}, nil
	}, nil)
	r, err := f.svc.ShareFileRead(f.ctx, n.ID, readOp("slow-disk", 1000))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(r); err != nil || len(b) != 1000 {
		t.Fatalf("slow disk: %d bytes %v", len(b), err)
	}
	r.Close()
	<-closed
	if r, err = f.svc.ShareFileRead(f.ctx, n.ID, readOp("stalled", 256<<20)); err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.ReadFull(r, make([]byte, 1000)); err != nil {
		t.Fatal(err)
	}
	select { // the caller never reads on
	case <-closed:
	case <-time.After(20 * time.Second):
		t.Fatal("a stalled transfer did not end")
	}
}

// slowReader is a disk that takes a second per read.
type slowReader struct{ io.Reader }

func (s slowReader) Read(p []byte) (int, error) {
	time.Sleep(time.Second)
	return s.Reader.Read(p)
}

// TestSendReaderClock: between two pieces the connection has idle, after
// the last one tail (its buffers still have to empty).
func TestSendReaderClock(t *testing.T) {
	const idle, tail = 200 * time.Millisecond, 1500 * time.Millisecond
	ended := func(reads int) time.Duration {
		done := make(chan struct{})
		r := &sendReader{r: &genReader{n: 200}, left: 200, cancel: func() { close(done) }, idle: idle, tail: tail}
		r.t = time.AfterFunc(time.Hour, r.cancel)
		for range reads {
			if n, err := r.Read(make([]byte, 100)); n != 100 || err != nil {
				t.Fatal(n, err)
			}
		}
		start := time.Now()
		<-done
		return time.Since(start)
	}
	if d := ended(1); d < idle/2 || d >= tail {
		t.Errorf("stalled in the middle: ended after %s", d)
	}
	if d := ended(2); d < tail/2 {
		t.Errorf("waiting for the answer: ended after %s", d)
	}
}
