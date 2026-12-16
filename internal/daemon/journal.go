package daemon

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Journal struct {
	mu        sync.Mutex
	dir       string
	owner     string
	key       [32]byte
	lock      *os.File
	failure   error
	metrics   *metrics
	fileLocks [256]sync.Mutex
	seed      maphash.Seed
}

func OpenJournal(dir, owner string) (*Journal, error) {
	if owner == "" {
		return nil, errors.New("recovery requires a stable owner")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("state directory must be a private directory (0700)")
	}
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	lockInfo, err := lock.Stat()
	if err != nil || !lockInfo.Mode().IsRegular() || lockInfo.Mode().Perm()&0o077 != 0 {
		_ = lock.Close()
		return nil, errors.New("state lock must be a private regular file")
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("state directory already in use: %w", err)
	}
	j := &Journal{dir: dir, owner: owner, lock: lock, key: invocationFingerprintKey, seed: maphash.MakeSeed()}
	header := journalHeader{Version: 1, Owner: owner, Key: j.key}
	err = j.read("metadata.json", &header)
	if errors.Is(err, os.ErrNotExist) {
		entries, readErr := os.ReadDir(dir)
		err = readErr
		for _, entry := range entries {
			if entry.Name() == "lock" {
				continue
			}
			if strings.HasPrefix(entry.Name(), ".write-") {
				path := filepath.Join(dir, entry.Name())
				info, statErr := os.Lstat(path)
				if statErr != nil {
					err = statErr
					break
				}
				if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
					err = errors.New("stale state temp must be a private regular file")
					break
				}
				if removeErr := os.Remove(path); removeErr != nil {
					err = removeErr
					break
				}
				continue
			}
			err = errors.New("metadata missing from nonempty state directory")
			break
		}
		if err == nil {
			err = j.write("metadata.json", header)
		}
	} else if err == nil && (header.Version != 1 || header.Owner != owner || header.Key == [32]byte{}) {
		err = errors.New("state directory version or owner mismatch")
	}
	if err != nil {
		_ = j.Close()
		return nil, err
	}
	j.key = header.Key
	return j, nil
}

func (j *Journal) Close() error {
	for i := range j.fileLocks {
		j.fileLocks[i].Lock()
	}
	defer func() {
		for i := len(j.fileLocks) - 1; i >= 0; i-- {
			j.fileLocks[i].Unlock()
		}
	}()
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.failure == nil {
		j.failure = errors.New("state directory is closed")
	}
	return j.lock.Close()
}

func (j *Journal) health() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.failure
}

func (j *Journal) setFailure(err error) {
	if err == nil {
		return
	}
	j.mu.Lock()
	if j.failure == nil {
		j.failure = err
	}
	j.mu.Unlock()
}

const (
	waitAppend     = `execlet_journal_lock_wait_seconds{operation="append"}`
	waitCheckpoint = `execlet_journal_lock_wait_seconds{operation="checkpoint"}`
	waitRemove     = `execlet_journal_lock_wait_seconds{operation="remove"}`
	waitWrite      = `execlet_journal_lock_wait_seconds{operation="write"}`
	syncAppend     = `execlet_journal_sync_seconds{operation="append"}`
	syncWrite      = `execlet_journal_sync_seconds{operation="write"}`
	syncDir        = `execlet_journal_sync_seconds{operation="directory"}`
)

func (j *Journal) lockFile(name, series string) (*sync.Mutex, error) {
	started := time.Now()
	lock := &j.fileLocks[maphash.String(j.seed, name)%uint64(len(j.fileLocks))]
	lock.Lock()
	err := j.health()
	if j.metrics != nil {
		j.metrics.observe(series, started)
	}
	if err != nil {
		lock.Unlock()
		return nil, err
	}
	return lock, nil
}

func (j *Journal) syncFile(file *os.File, series string) error {
	started := time.Now()
	err := file.Sync()
	if j.metrics != nil {
		j.metrics.observe(series, started)
	}
	return err
}

func (j *Journal) syncDirectory() error {
	f, err := os.Open(j.dir)
	if err != nil {
		return err
	}
	return errors.Join(j.syncFile(f, syncDir), f.Close())
}

func (j *Journal) read(name string, value any) error {
	info, err := os.Lstat(filepath.Join(j.dir, name))
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return errors.New("recovery records must be private regular files")
	}
	f, err := os.Open(filepath.Join(j.dir, name))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, 8*MaxOutputBytes+1))
	if err != nil {
		return err
	}
	if len(data) > 8*MaxOutputBytes {
		return errors.New("oversized recovery record")
	}
	return json.Unmarshal(data, value, json.RejectUnknownMembers(true))
}

func (j *Journal) write(name string, value any) error {
	lock, err := j.lockFile(name, waitWrite)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	err = j.replaceFileLocked(name, func(f *os.File) error {
		return json.MarshalWrite(f, value)
	})
	j.setFailure(err)
	return err
}

func (j *Journal) replaceFileLocked(name string, write func(*os.File) error) error {
	f, err := os.CreateTemp(j.dir, ".write-*")
	if err != nil {
		return err
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
	if err = write(f); err != nil {
		return err
	}
	if err = j.syncFile(f, syncWrite); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(j.dir, name)); err != nil {
		return err
	}
	return j.syncDirectory()
}

func (j *Journal) remove(name string) {
	lock, err := j.lockFile(name, waitRemove)
	if err != nil {
		return
	}
	defer lock.Unlock()
	err = os.Remove(filepath.Join(j.dir, name))
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err == nil {
		err = j.syncDirectory()
	}
	j.setFailure(err)
}

func (s *Sandboxes) durableReady() error {
	if s.journal != nil && s.journal.health() != nil {
		return errorf(CodeUnavailable, "durable state unavailable; restart after repairing storage")
	}
	return nil
}

func (s *Sandboxes) saveSandboxLocked(sb *sandbox) error {
	return s.saveSandboxExceptLocked(sb, "")
}

func (s *Sandboxes) saveSandboxExceptLocked(sb *sandbox, omit string) error {
	if s.journal == nil || sb.forgotten {
		return nil
	}
	if err := s.journal.write(sb.id+".json", sb.manifestLocked(omit)); err != nil {
		return errorf(CodeUnavailable, "cannot persist sandbox state")
	}
	sb.dirty = false
	return nil
}

func (sb *sandbox) manifestLocked(omit string) storedSandbox {
	ids := make([]string, 0, len(sb.executions))
	for _, ex := range sb.executions {
		if ex.id != omit {
			ids = append(ids, ex.id)
		}
	}
	var terminalIDs []string
	for id, running := range sb.terminals {
		if running {
			terminalIDs = append(terminalIDs, id)
		}
	}
	slices.Sort(terminalIDs)
	return storedSandbox{
		Version: 1, Sandbox: sb.snapshot(), Container: sb.container, Env: sb.opts.env,
		VolumeCreatePhase: sb.volumeCreatePhase, LastActivity: sb.lastActivity, Executions: ids,
		TerminalIDs: terminalIDs, HasTerminals: len(terminalIDs) > 0,
	}
}

func (s *Sandboxes) forgetExecution(sb *sandbox, ex *execution) error {
	if ex.recoveryToken != "" && ex.completed() && sb.state != StateKilled {
		if err := s.acknowledgeJob(context.Background(), sb, ex); err != nil {
			return err
		}
	}
	if err := s.saveSandboxExceptLocked(sb, ex.id); err != nil {
		return err
	}
	s.journal.removeExecution(sb.id, ex.id)
	return s.journal.health()
}

func (j *Journal) removeExecution(sandboxID, executionID string) {
	base := sandboxID + "-" + executionID
	j.remove(base + ".json")
	j.remove(base + ".events")
}

func (s *Sandboxes) bindExecutionJournal(sb *sandbox, ex *execution) {
	ex.log.journal = &eventJournal{store: s.journal, name: sb.id + "-" + ex.id + ".events"}
	s.bindExecutionPersistence(sb, ex)
}

func (s *Sandboxes) bindExecutionPersistence(sb *sandbox, ex *execution) {
	ex.persist = func(snapshot Execution, events []Event) error {
		return s.saveExecution(ex, snapshot, events, ex.recoveryToken)
	}
	ex.forget = func() error { return s.forgetExecution(sb, ex) }
}

func (s *Sandboxes) saveExecution(ex *execution, snapshot Execution, events []Event, recoveryToken string) error {
	if s.journal == nil {
		return nil
	}
	snapshot.Stdout, snapshot.Stderr = "", ""
	if snapshot.State == ExecRunning && ex.log.journal.size == 0 {
		if err := ex.log.journal.checkpoint(ex.log.retainedCheckpoint()); err != nil {
			return err
		}
	}
	err := s.journal.write(ex.sandboxID+"-"+ex.id+".json", storedExecution{Version: 2, Execution: snapshot, RecoveryToken: recoveryToken, Key: ex.key, EnvDigest: ex.envDigest, EnvCount: ex.envCount, StdinDigest: ex.stdinDigest, TimeoutMS: ex.timeoutMS, Events: events, OutputLost: ex.outputLost, OutputTail: ex.log.keepTail})
	if err == nil && snapshot.State == ExecCompleted {
		s.journal.remove(ex.sandboxID + "-" + ex.id + ".events")
	}
	return err
}
