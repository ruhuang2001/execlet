package dockerbackend

import (
	"bytes"
	"io"
	"sync"

	"github.com/ruhuang2001/execlet/internal/daemon"
)

const bufferCap = 1 << 20

type tailWriter struct {
	stream *bufferedStream
	last   **bufferedStream
}

func (w tailWriter) Write(p []byte) (int, error) {
	if prev := *w.last; prev != nil && prev != w.stream {
		prev.waitForNextRead()
	}
	*w.last = w.stream
	return w.stream.Write(p)
}

type bufferedStream struct {
	mu      sync.Mutex
	cond    *sync.Cond
	buf     bytes.Buffer
	closed  bool
	waiting bool
	gap     *daemon.OutputGap
}

func (b *bufferedStream) resumeAt(gap *daemon.OutputGap) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.buf.Len() > 0 || b.gap != nil {
		b.cond.Wait()
	}
	b.gap = gap
	b.cond.Broadcast()
}

func newBufferedStream() *bufferedStream {
	b := &bufferedStream{}
	b.cond = sync.NewCond(&b.mu)
	return b
}

func (b *bufferedStream) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	total := 0
	for len(p) > 0 {
		for b.closed {
			return total, io.ErrClosedPipe
		}
		room := bufferCap - b.buf.Len()
		if room <= 0 {
			b.cond.Wait()
			continue
		}
		n := min(room, len(p))
		b.buf.Write(p[:n])
		total += n
		p = p[n:]
		b.cond.Broadcast()
	}
	return total, nil
}

func (b *bufferedStream) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.buf.Len() == 0 && b.gap == nil && !b.closed {
		b.waiting = true
		b.cond.Broadcast()
		b.cond.Wait()
		b.waiting = false
	}
	if b.gap != nil {
		gap := b.gap
		b.gap = nil
		b.cond.Broadcast()
		return 0, gap
	}
	if b.buf.Len() == 0 {
		return 0, io.EOF
	}
	n := copy(p, b.buf.Bytes())
	b.buf.Next(n)
	b.cond.Broadcast()
	return n, nil
}

func (b *bufferedStream) waitForNextRead() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for !b.closed && (!b.waiting || b.buf.Len() != 0 || b.gap != nil) {
		b.cond.Wait()
	}
}

func (b *bufferedStream) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	b.cond.Broadcast()
	return nil
}

var (
	_ io.Writer = (*bufferedStream)(nil)
	_ io.Reader = (*bufferedStream)(nil)
)
