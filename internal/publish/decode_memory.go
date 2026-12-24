package publish

import "sync"

// Memory of the decoders at work (contract section 6.5). A client that reads
// slowly keeps its decoder, and the stream, not the edge, decides how large
// that is. So every decoder is charged the most it can hold, before it is
// made, whatever its stream says later.

const (
	// decodeMemory bounds all decoders of the edge and the starts of bodies
	// kept for sending them unchanged.
	decodeMemory = 64 << 20
	// decodeServiceMemory bounds those of one service. What is left has room
	// for the largest decoder of another one.
	decodeServiceMemory = decodeMemory - 20<<20

	// decodeBlock is the buffer between a decoder and the client.
	decodeBlock = 32 << 10

	// brotliDecoderMemory is what a brotli decoder can hold besides its
	// window (andybalholm/brotli v1.3.0; TestDecoderMemory checks it):
	//
	//	256 literal codes  x  630 entries x 4 bytes    645 120
	//	256 command codes  x 1080 entries x 4 bytes  1 105 920
	//	256 distance codes x  920 entries x 4 bytes    942 080
	//	their 3 x 256 slices                            18 432
	//	block type and length codes                     12 336
	//	context maps and modes                          17 664
	//	the reader, its input buffer, decodeBlock       72 000
	//
	// together 2.7 MiB; a stream of 1.3 KB can ask for all of it.
	brotliDecoderMemory = 3 << 20
	// gzipDecoderMemory: window, code tables, input buffer, decodeBlock and
	// up to 64 KiB of the header's extra field, which the reader keeps.
	gzipDecoderMemory = 192 << 10
)

// decodeBudget counts the memory of decoders, in total and by service.
type decodeBudget struct {
	mu       sync.Mutex
	total    int64
	services map[string]int64
}

var decodeInUse decodeBudget

// Load is the memory in use.
func (b *decodeBudget) Load() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.total
}

func (b *decodeBudget) take(service string, n int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.total+n > decodeMemory || b.services[service]+n > decodeServiceMemory {
		return false
	}
	b.addLocked(service, n)
	return true
}

func (b *decodeBudget) give(service string, n int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.addLocked(service, -n)
}

func (b *decodeBudget) addLocked(service string, n int64) {
	if b.services == nil {
		b.services = map[string]int64{}
	}
	b.total += n
	if b.services[service] += n; b.services[service] == 0 {
		delete(b.services, service)
	}
}

// decodeShare is what one request holds of decodeInUse. It belongs to the
// request's goroutine.
type decodeShare struct {
	service string
	n       int64
}

func (s *decodeShare) grow(n int64) bool {
	if !decodeInUse.take(s.service, n) {
		return false
	}
	s.n += n
	return true
}

func (s *decodeShare) release() {
	if s.n != 0 {
		decodeInUse.give(s.service, s.n)
		s.n = 0
	}
}
