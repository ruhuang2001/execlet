package main

import (
	"bytes"
	"sync"
	"unicode/utf8"

	"github.com/ruhuang2001/execlet/internal/guestprotocol"
)

const tailPageBytes = 64 << 10

type tailChunk struct {
	stderr bool
	data   []byte
}

type jobTail struct {
	mu         sync.Mutex
	chunks     []tailChunk
	size       int
	baseOut    int64
	baseErr    int64
	endOut     int64
	endErr     int64
	outCarry   []byte
	errCarry   []byte
	keepPrefix bool
	changed    chan struct{}
}

type tailWriter struct {
	tail   *jobTail
	stderr bool
}

func (w tailWriter) Write(p []byte) (int, error) {
	t := w.tail
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(p)
	if t.keepPrefix {
		t.append(w.stderr, p)
		return n, nil
	}
	carry := &t.outCarry
	if w.stderr {
		carry = &t.errCarry
	}
	if len(*carry) > 0 {
		p = append(*carry, p...)
	}
	end := fullRunePrefix(p)
	*carry = bytes.Clone(p[end:])
	t.append(w.stderr, p[:end])
	return n, nil
}

func fullRunePrefix(p []byte) int {
	for i := len(p) - 1; i >= max(0, len(p)-utf8.UTFMax+1); i-- {
		if utf8.RuneStart(p[i]) {
			if !utf8.FullRune(p[i:]) {
				return i
			}
			break
		}
	}
	return len(p)
}

func (t *jobTail) flush() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.append(false, t.outCarry)
	t.append(true, t.errCarry)
	t.outCarry, t.errCarry = nil, nil
}

func (t *jobTail) append(stderr bool, p []byte) {
	dropped := t.keepPrefix && t.endOut+t.endErr > int64(t.size)
	if stderr {
		t.endErr += int64(len(p))
	} else {
		t.endOut += int64(len(p))
	}
	for !dropped && len(p) > 0 {
		part := p[:min(len(p), 32<<10)]
		if t.keepPrefix {
			if t.size >= 1<<20 {
				break
			}
			part = part[:min(len(part), 1<<20-t.size)]
			merged := false
			for i := len(t.chunks) - 1; i >= 0; i-- {
				last := &t.chunks[i]
				if last.stderr != stderr {
					continue
				}
				if len(last.data)+len(part) <= 32<<10 {
					last.data = append(last.data, part...)
					t.size += len(part)
					p = p[len(part):]
					merged = true
					break
				}
				break
			}
			if merged {
				continue
			}
			if len(t.chunks) >= 4096 {
				break
			}
		} else if len(part) < len(p) {
			part = part[:fullRunePrefix(part)]
		}
		t.chunks = append(t.chunks, tailChunk{stderr, bytes.Clone(part)})
		t.size += len(part)
		p = p[len(part):]
		for t.size > 1<<20 || len(t.chunks) > 4096 {
			old := t.chunks[0]
			if old.stderr {
				t.baseErr += int64(len(old.data))
			} else {
				t.baseOut += int64(len(old.data))
			}
			t.size -= len(old.data)
			t.chunks[0] = tailChunk{}
			t.chunks = t.chunks[1:]
		}
	}
	select {
	case t.changed <- struct{}{}:
	default:
	}
}

func (t *jobTail) read(r protocol.Request, result *protocol.Result) {
	t.mu.Lock()
	defer t.mu.Unlock()
	out, errOut := t.baseOut, t.baseErr
	result.Next, result.ErrNext = max(out, r.Offset), max(errOut, r.ErrOffset)
	for _, chunk := range t.chunks {
		pos, next, data, other := &out, &result.Next, &result.Stdout, result.Stderr
		if chunk.stderr {
			pos, next, data, other = &errOut, &result.ErrNext, &result.Stderr, result.Stdout
		}
		start := *pos
		*pos += int64(len(chunk.data))
		if *pos <= *next {
			continue
		}
		if len(other) != 0 {
			break
		}
		n := *pos - *next
		if int64(len(*data))+n > tailPageBytes {
			break
		}
		*data = append(*data, chunk.data[*next-start:*next-start+n]...)
		*next += n
		if len(*data) == tailPageBytes {
			break
		}
	}
	if t.keepPrefix && len(result.Stdout) == 0 && len(result.Stderr) == 0 {
		result.Next, result.ErrNext = t.endOut, t.endErr
	}
}

func (t *jobTail) canResume(r protocol.Request) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return r.OutputTail != t.keepPrefix && r.Offset >= 0 && r.Offset <= t.endOut &&
		r.ErrOffset >= 0 && r.ErrOffset <= t.endErr
}
