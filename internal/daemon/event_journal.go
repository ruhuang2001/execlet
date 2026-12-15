package daemon

import (
	"bufio"
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const maxEventJournalBytes = 4 * MaxOutputBytes

type eventJournal struct {
	store   *Journal
	name    string
	size    int
	changes int
}

type eventCheckpoint struct {
	Version      int     `json:"version"`
	Name         string  `json:"name"`
	Events       []Event `json:"events"`
	StdoutOffset int64   `json:"stdout_offset"`
	StderrOffset int64   `json:"stderr_offset"`
	Truncated    bool    `json:"truncated"`
}

type outputChange struct {
	After        uint64    `json:"after"`
	Stream       EventType `json:"stream"`
	Data         []byte    `json:"data,omitempty"`
	ResumeOffset *int64    `json:"resume_offset,omitempty"`
}

func (l *eventLog) recordLocked(change outputChange) bool {
	if l.failure != nil {
		return false
	}
	if l.journal == nil {
		return true
	}
	change.After = l.nextID
	return l.persistedLocked(l.journal.append(l, change))
}

func (l *eventLog) persistedLocked(err error) bool {
	if err != nil {
		l.failure = errorf(CodeUnavailable, "cannot persist execution output")
		l.truncated = true
		l.notifyLocked()
		return false
	}
	return true
}

func (l *eventLog) retainedCheckpoint() eventCheckpoint {
	return eventCheckpoint{Events: l.events, StdoutOffset: l.stdoutOffset, StderrOffset: l.stderrOffset, Truncated: l.truncated}
}

func (w *eventJournal) checkpoint(cp eventCheckpoint) error {
	lock, err := w.store.lockFile(w.name, waitCheckpoint)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	err = w.checkpointFileLocked(cp)
	w.store.setFailure(err)
	return err
}

func (w *eventJournal) checkpointFileLocked(cp eventCheckpoint) error {
	cp.Version, cp.Name = 1, w.name
	var size int
	err := w.store.replaceFileLocked(w.name, func(f *os.File) error {
		var writer io.Writer = f
		var buffer *bufio.Writer
		if len(cp.Events) > 64 {
			buffer = bufio.NewWriterSize(f, 128<<10)
			writer = buffer
		}
		encoder := jsontext.NewEncoder(writer)
		if err := json.MarshalEncode(encoder, cp); err != nil {
			return err
		}
		size = int(encoder.OutputOffset())
		if buffer != nil {
			return buffer.Flush()
		}
		return nil
	})
	if err != nil {
		return err
	}
	w.size, w.changes = size, 0
	return nil
}

func (w *eventJournal) append(l *eventLog, change outputChange) (err error) {
	j := w.store
	lock, err := j.lockFile(w.name, waitAppend)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	defer func() { j.setFailure(err) }()
	data, err := json.Marshal(change)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if w.size+len(data) > maxEventJournalBytes || w.changes >= 2*MaxOutputEvents {
		if err := w.checkpointFileLocked(l.retainedCheckpoint()); err != nil {
			return err
		}
		if j.metrics != nil {
			j.metrics.journalCheckpoints.Add(1)
		}
	}
	f, err := os.OpenFile(filepath.Join(j.dir, w.name), os.O_APPEND|os.O_WRONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	if _, err = f.Write(data); err == nil {
		err = j.syncFile(f, syncAppend)
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	w.size += len(data)
	w.changes++
	return nil
}

func (j *Journal) readEventLogs(entries []os.DirEntry, executions map[string][]storedExecution) (map[string]*eventLog, error) {
	logs := map[string]*eventLog{}
	for _, items := range executions {
		for _, item := range items {
			v := item.Execution
			name := v.SandboxID + "-" + v.ID + ".events"
			l := newEventLog()
			l.keepTail = item.OutputTail
			if item.Version == 2 && v.State == ExecRunning {
				if len(item.Events) != 0 {
					return nil, errors.New("live events in execution metadata")
				}
				l.journal = &eventJournal{store: j, name: name}
				if err := l.journal.restore(l, item); err != nil {
					return nil, fmt.Errorf("restore %s: %w", name, err)
				}
			} else {
				l.restoreEvents(item.Events, v.StdoutOffset, v.StderrOffset, v.OutputTruncated)
			}
			logs[name] = l
		}
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".write-") && entry.Type().IsRegular() {
			j.remove(name)
			continue
		}
		base, ok := strings.CutSuffix(name, ".events")
		if !ok {
			continue
		}
		sandboxID, executionID, ok := strings.Cut(base, "-")
		if ok && validStateID(sandboxID, "sbx_") && validStateID(executionID, "exe_") {
			if l := logs[name]; l == nil || l.journal == nil {
				j.remove(name)
			}
		}
	}
	return logs, j.health()
}

func (l *eventLog) restoreEvents(events []Event, stdoutOffset, stderrOffset int64, truncated bool) {
	previous := l.retained
	l.indexed, l.retained, l.outputEvents, l.nextID = 0, 0, 0, 0
	l.stdout.Reset()
	l.stderr.Reset()
	l.complete = false
	l.events = events
	l.stdoutOffset, l.stderrOffset, l.truncated = stdoutOffset, stderrOffset, truncated
	for _, ev := range events {
		l.nextID = ev.ID
		switch ev.Type {
		case EventStdout, EventStderr:
			l.retained += len(ev.Data)
			l.outputEvents++
		case EventTruncated:
			l.truncated = true
		case EventComplete:
			l.complete = true
		}
	}
	if l.metrics != nil {
		l.metrics.retainedOutput.Add(int64(l.retained - previous))
	}
}

func (w *eventJournal) restore(l *eventLog, item storedExecution) error {
	f, err := os.OpenFile(filepath.Join(w.store.dir, w.name), os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > maxEventJournalBytes {
		return errors.New("invalid live event journal file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxEventJournalBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxEventJournalBytes {
		return errors.New("oversized live event journal")
	}
	header, changes, ok := bytes.Cut(data, []byte{'\n'})
	if !ok {
		return errors.New("missing live event checkpoint")
	}
	var cp eventCheckpoint
	if err := json.Unmarshal(header, &cp, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	if cp.Version != 1 || cp.Name != w.name || len(cp.Events) > MaxOutputEvents+1 || cp.StdoutOffset < 0 || cp.StderrOffset < 0 {
		return errors.New("invalid live event checkpoint")
	}
	item.Events = cp.Events
	item.Execution.StdoutOffset, item.Execution.StderrOffset, item.Execution.OutputTruncated = cp.StdoutOffset, cp.StderrOffset, cp.Truncated
	if err := validateStoredExecution(item); err != nil {
		return err
	}
	l.restoreEvents(cp.Events, cp.StdoutOffset, cp.StderrOffset, cp.Truncated)
	w.size = len(header) + 1
	for len(changes) > 0 {
		line, rest, ok := bytes.Cut(changes, []byte{'\n'})
		if !ok {
			if err := f.Truncate(int64(w.size)); err != nil {
				return err
			}
			return f.Sync()
		}
		if w.changes >= 2*MaxOutputEvents {
			return errors.New("excess live event changes")
		}
		var change outputChange
		if err := json.Unmarshal(line, &change, json.RejectUnknownMembers(true)); err != nil {
			return err
		}
		if err := l.replayChange(change); err != nil {
			return fmt.Errorf("event following %d: %w", l.nextID, err)
		}
		w.changes++
		w.size += len(line) + 1
		changes = rest
	}
	return nil
}

func (l *eventLog) replayChange(c outputChange) error {
	if c.After != l.nextID || c.After >= math.MaxUint64-1 {
		return errors.New("invalid live event cursor")
	}
	switch c.Stream {
	case EventTruncated:
		if len(c.Data) != 0 || c.ResumeOffset != nil || l.truncated {
			return errors.New("invalid truncation")
		}
		l.appendTruncationLocked()
	case EventStdout, EventStderr:
		if c.ResumeOffset != nil {
			if !l.keepTail || *c.ResumeOffset < 0 || *c.ResumeOffset > math.MaxInt64-MaxOutputBytes || len(c.Data) != 0 {
				return errors.New("invalid stream resume")
			}
			l.replayLegacyResume(c.Stream, *c.ResumeOffset)
			return nil
		}
		if len(c.Data) == 0 || len(c.Data) > MaxEventDataBytes {
			return errors.New("invalid live output chunk")
		}
		if !l.keepTail && (l.truncated || l.retained+len(c.Data) > MaxOutputBytes || l.outputEvents >= MaxOutputEvents) {
			return errors.New("excess live output")
		}
		l.appendOutputLocked(c.Stream, c.Data)
	default:
		return errors.New("unknown live event change")
	}
	return nil
}

func (l *eventLog) replayLegacyResume(kind EventType, offset int64) {
	if l.outputEvents > 0 {
		for i := range l.events {
			l.dropOutputLocked(i)
		}
		l.markPrefixLocked(len(l.events))
	} else if !l.truncated {
		l.appendTruncationLocked()
	}
	if kind == EventStdout {
		l.stdoutOffset = offset
	} else {
		l.stderrOffset = offset
	}
}
