package daemon

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

type EventType string

const (
	EventStdout    EventType = "stdout"
	EventStderr    EventType = "stderr"
	EventTruncated EventType = "truncated"
	EventComplete  EventType = "complete"
)

type Event struct {
	ID         uint64
	Type       EventType
	Data       []byte
	LimitBytes int
	Execution  *Execution
}

type eventLog struct {
	mu      sync.Mutex
	changed chan struct{}

	keepTail                   bool
	events                     []Event
	nextID                     uint64
	stdoutOffset, stderrOffset int64
	retained                   int
	outputEvents               int
	truncated                  bool
	complete                   bool
	stdout                     strings.Builder
	stderr                     strings.Builder
	stdoutSkip, stderrSkip     int
	indexed                    int
	onFirstOutput              func()
	metrics                    *metrics
	journal                    *eventJournal
	failure                    error
}

func newEventLog() *eventLog {
	return &eventLog{}
}

func (l *eventLog) notifyLocked() {
	if l.changed != nil {
		close(l.changed)
		l.changed = nil
	}
}

func (l *eventLog) appendOutput(kind EventType, chunk []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.complete || l.failure != nil || len(chunk) == 0 || (l.truncated && !l.keepTail) {
		return
	}
	for len(chunk) > 0 {
		n := min(len(chunk), MaxEventDataBytes)
		if n < len(chunk) {
			if cut := runeBoundary(chunk, n); cut > 0 {
				n = cut
			}
		}
		if l.keepTail {
			if !l.recordOutputLocked(kind, chunk[:n]) {
				return
			}
			chunk = chunk[n:]
			continue
		}
		if l.outputEvents >= MaxOutputEvents {
			l.truncateLocked()
			return
		}
		if room := MaxOutputBytes - l.retained; room < n {
			if room <= 0 {
				l.truncateLocked()
				return
			}
			n = room
			if n < len(chunk) {
				if cut := runeBoundary(chunk, n); cut > 0 {
					n = cut
				} else if _, size := utf8.DecodeRune(chunk); size > n {
					n = 0
				}
			}
			if n > 0 && !l.recordOutputLocked(kind, chunk[:n]) {
				return
			}
			l.truncateLocked()
			return
		}
		if !l.recordOutputLocked(kind, chunk[:n]) {
			return
		}
		chunk = chunk[n:]
	}
}

func (l *eventLog) makeRoomForTailLocked(size int) {
	if l.retained+size <= MaxOutputBytes && l.outputEvents < MaxOutputEvents {
		return
	}
	first := 0
	for l.retained+size > MaxOutputBytes || l.outputEvents >= MaxOutputEvents {
		l.dropOutputLocked(first)
		first++
	}
	l.markPrefixLocked(first)
}

func (l *eventLog) dropOutputLocked(i int) {
	ev := &l.events[i]
	switch ev.Type {
	case EventStdout:
		l.stdoutOffset += int64(len(ev.Data))
		if i < l.indexed {
			l.stdoutSkip += len(ev.Data)
		}
	case EventStderr:
		l.stderrOffset += int64(len(ev.Data))
		if i < l.indexed {
			l.stderrSkip += len(ev.Data)
		}
	default:
		return
	}
	l.retained -= len(ev.Data)
	if l.metrics != nil {
		l.metrics.retainedOutput.Add(-int64(len(ev.Data)))
	}
	ev.Data = nil
	l.outputEvents--
}

func (l *eventLog) markPrefixLocked(first int) {
	marker := l.events[first-1].ID
	l.events = l.events[first-1:]
	l.events[0] = Event{ID: marker, Type: EventTruncated, LimitBytes: MaxOutputBytes}
	l.truncated = true
	if l.indexed <= first || l.stdoutSkip+l.stderrSkip >= MaxOutputBytes/8 {
		l.resetOutputLocked()
	} else {
		l.indexed -= first - 1
	}
}

func (l *eventLog) resetOutputLocked() {
	l.indexed, l.stdoutSkip, l.stderrSkip = 0, 0, 0
	l.stdout.Reset()
	l.stderr.Reset()
}

func (l *eventLog) resumeOutput(gap *OutputGap) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.complete || l.failure != nil {
		return
	}
	if !l.keepTail {
		if !l.truncated {
			l.truncateLocked()
		}
		return
	}
	if l.stdoutOffset == gap.StdoutOffset && l.stderrOffset == gap.StderrOffset {
		return
	}
	marker := Event{ID: l.nextID + 1, Type: EventTruncated, LimitBytes: MaxOutputBytes}
	cp := eventCheckpoint{Events: []Event{marker}, StdoutOffset: gap.StdoutOffset, StderrOffset: gap.StderrOffset, Truncated: true}
	if l.journal != nil && !l.persistedLocked(l.journal.checkpoint(cp)) {
		return
	}
	l.restoreEvents(cp.Events, cp.StdoutOffset, cp.StderrOffset, cp.Truncated)
	l.notifyLocked()
}

func (l *eventLog) recordOutputLocked(kind EventType, data []byte) bool {
	if !l.recordLocked(outputChange{Stream: kind, Data: data}) {
		return false
	}
	l.appendOutputLocked(kind, data)
	return true
}

func (l *eventLog) appendOutputLocked(kind EventType, data []byte) {
	if l.keepTail {
		l.makeRoomForTailLocked(len(data))
	}
	if l.outputEvents == 0 && l.onFirstOutput != nil {
		l.onFirstOutput()
	}
	l.appendLocked(Event{Type: kind, Data: bytes.Clone(data)})
	l.outputEvents++
	l.retained += len(data)
	if l.metrics != nil {
		l.metrics.retainedOutput.Add(int64(len(data)))
	}
}

func runeBoundary(chunk []byte, limit int) int {
	if limit >= len(chunk) {
		return limit
	}
	for i := limit; i > 0; i-- {
		if utf8.RuneStart(chunk[i]) {
			return i
		}
	}
	return 0
}

func incompleteRuneTail(chunk []byte) int {
	for i := 1; i < utf8.UTFMax && i <= len(chunk); i++ {
		start := len(chunk) - i
		if !utf8.RuneStart(chunk[start]) {
			continue
		}
		if utf8.FullRune(chunk[start:]) {
			return 0
		}
		return i
	}
	return 0
}

func (l *eventLog) markLost() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.truncated {
		l.truncateLocked()
	}
}

func (l *eventLog) truncateLocked() {
	if !l.recordLocked(outputChange{Stream: EventTruncated}) {
		return
	}
	l.appendTruncationLocked()
}

func (l *eventLog) appendTruncationLocked() {
	l.truncated = true
	l.appendLocked(Event{Type: EventTruncated, LimitBytes: MaxOutputBytes})
}

func (l *eventLog) appendLocked(ev Event) {
	if l.failure != nil {
		l.notifyLocked()
		return
	}
	l.nextID++
	ev.ID = l.nextID
	l.events = append(l.events, ev)
	l.notifyLocked()
}

func (l *eventLog) completedEvents() []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.complete || l.failure != nil || len(l.events) == 0 {
		return nil
	}
	last := l.events[len(l.events)-1]
	if last.Type != EventComplete || last.Execution == nil {
		return nil
	}
	return l.events
}

func (l *eventLog) eventsAfterLocked(after uint64) ([]Event, bool) {
	i := len(l.events)
	if i > 0 && after < l.nextID {
		first := l.events[0].ID
		if after < first {
			i = 0
		} else {
			i = int(after - first + 1)
		}
	}
	events := slices.Clone(l.events[i:])
	if n := len(events); n > 0 && events[n-1].Type == EventComplete && events[n-1].Execution != nil {
		stdout, stderr, truncated := l.outputLocked()
		ex := *events[n-1].Execution
		ex.Stdout, ex.Stderr, ex.OutputTruncated = stdout, stderr, truncated
		events[n-1].Execution = &ex
	}
	return events, l.complete && i+len(events) >= len(l.events)
}

func (l *eventLog) wait(ctx context.Context, after uint64) ([]Event, bool, error) {
	for {
		l.mu.Lock()
		if l.failure != nil {
			err := l.failure
			l.mu.Unlock()
			return nil, false, err
		}
		events, done := l.eventsAfterLocked(after)
		if len(events) > 0 || done {
			l.mu.Unlock()
			return events, done, nil
		}
		if l.changed == nil {
			l.changed = make(chan struct{})
		}
		ch := l.changed
		l.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-ch:
		}
	}
}

func (l *eventLog) truncatedOutput() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.truncated
}

func (l *eventLog) retainedBytes() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.retained
}

func (l *eventLog) output() (stdout, stderr string, truncated bool, stdoutOffset, stderrOffset int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	stdout, stderr, truncated = l.outputLocked()
	return stdout, stderr, truncated, l.stdoutOffset, l.stderrOffset
}

func (l *eventLog) outputLocked() (stdout, stderr string, truncated bool) {
	added := l.events[l.indexed:]
	if l.indexed == 0 && len(added) > 0 {
		var stdoutBytes, stderrBytes int
		for _, ev := range added {
			switch ev.Type {
			case EventStdout:
				stdoutBytes += len(ev.Data)
			case EventStderr:
				stderrBytes += len(ev.Data)
			}
		}
		if l.keepTail && l.truncated && !l.complete {
			stdoutBytes += stdoutBytes / 8
			stderrBytes += stderrBytes / 8
		}
		l.stdout.Grow(stdoutBytes)
		l.stderr.Grow(stderrBytes)
	}
	for _, ev := range added {
		switch ev.Type {
		case EventStdout:
			l.stdout.Write(ev.Data)
		case EventStderr:
			l.stderr.Write(ev.Data)
		}
	}
	l.indexed = len(l.events)
	return l.stdout.String()[l.stdoutSkip:], l.stderr.String()[l.stderrSkip:], l.truncated
}

func (l *eventLog) lastEventID() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.nextID
}
