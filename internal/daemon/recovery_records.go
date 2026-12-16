package daemon

import (
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"strings"
	"time"
)

type storedSandbox struct {
	VolumeCreatePhase volumeCreatePhase `json:"volume_create_phase,omitempty"`
	TerminalIDs       []string          `json:"terminal_ids,omitempty"`
	HasTerminals      bool              `json:"has_terminals,omitzero"`
	Version           int               `json:"version"`
	Sandbox           Sandbox           `json:"sandbox"`
	Container         string            `json:"container"`
	Env               map[string]string `json:"env"`
	LastActivity      time.Time         `json:"last_activity"`
	Executions        []string          `json:"executions"`
}
type storedExecution struct {
	RecoveryToken string    `json:"recovery_token,omitempty"`
	OutputTail    bool      `json:"output_tail,omitzero"`
	Version       int       `json:"version"`
	Execution     Execution `json:"execution"`
	Key           string    `json:"key"`
	EnvDigest     [32]byte  `json:"env_digest"`
	EnvCount      int       `json:"env_count"`
	StdinDigest   [32]byte  `json:"stdin_digest"`
	TimeoutMS     *int64    `json:"timeout_ms"`
	Events        []Event   `json:"events"`
	OutputLost    bool      `json:"output_lost"`
}
type journalHeader struct {
	Version int      `json:"version"`
	Owner   string   `json:"owner"`
	Key     [32]byte `json:"fingerprint_key"`
}

func validStateID(id, prefix string) bool {
	if len(id) != len(prefix)+16 || !strings.HasPrefix(id, prefix) {
		return false
	}
	for _, c := range id[len(prefix):] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func recoveredOptions(value storedSandbox) (sandboxOptions, error) {
	v := value.Sandbox
	v.TimeoutSeconds = int(min(int64(v.TimeoutSeconds), math.MaxInt64/int64(time.Second)))
	v.IdleTimeoutSeconds = int(min(int64(v.IdleTimeoutSeconds), math.MaxInt64/int64(time.Second)))
	return (CreateRequest{Runtime: v.Runtime, Image: &v.Image, MemoryMB: &v.MemoryMB, PidsLimit: &v.PidsLimit, NanoCPUs: &v.NanoCPUs, Network: &v.Network, TimeoutSeconds: &v.TimeoutSeconds, TimeoutAction: &v.TimeoutAction, IdleTimeoutSeconds: &v.IdleTimeoutSeconds, IdleTimeoutAction: &v.IdleTimeoutAction, MaxConcurrentExecutions: &v.MaxConcurrentExecutions, Env: value.Env, Mounts: v.Mounts}).resolve()
}

func validateStoredExecution(value storedExecution) error {
	v := value.Execution
	if t := value.RecoveryToken; t != "" && (len(t) < 20 || len(t) > 128 || value.Version < 2) {
		return errors.New("invalid guest recovery identity")
	}
	if len(v.Command) == 0 || v.StartedAt.IsZero() || v.PID < 0 || len(value.Key) > MaxIdempotencyKey || value.EnvCount < 0 || value.EnvCount > MaxEnvEntries {
		return errors.New("invalid recovered invocation")
	}
	if v.StdoutOffset < 0 || v.StderrOffset < 0 || max(v.StdoutOffset, v.StderrOffset) > math.MaxInt64-MaxOutputBytes {
		return errors.New("invalid recovered output offsets")
	}
	if (v.StdoutOffset != 0 || v.StderrOffset != 0) && (!value.OutputTail || !v.OutputTruncated) {
		return errors.New("unexpected recovered output offsets")
	}
	bytes, outputEvents := 0, 0
	completed, truncated := false, false
	firstID := uint64(1)
	if value.OutputTail && len(value.Events) > 0 && value.Events[0].Type == EventTruncated && v.OutputTruncated {
		firstID = value.Events[0].ID
	}
	for i, ev := range value.Events {
		if completed || ev.ID == 0 || ev.ID >= math.MaxUint64-1 || ev.ID != firstID+uint64(i) || len(ev.Data) > MaxEventDataBytes {
			return errors.New("invalid recovered event order")
		}
		switch ev.Type {
		case EventStdout, EventStderr:
			if len(ev.Data) == 0 || ev.Execution != nil || ev.LimitBytes != 0 || (truncated && !value.OutputTail) {
				return errors.New("invalid recovered output event")
			}
			bytes += len(ev.Data)
			outputEvents++
		case EventTruncated:
			if truncated || !v.OutputTruncated || ev.Execution != nil || len(ev.Data) != 0 || ev.LimitBytes != MaxOutputBytes {
				return errors.New("invalid recovered truncation")
			}
			truncated = true
		case EventComplete:
			completed = true
			if len(ev.Data) != 0 || ev.LimitBytes != 0 || ev.Execution == nil || !reflect.DeepEqual(*ev.Execution, v) {
				return errors.New("invalid recovered terminal event")
			}
		default:
			return errors.New("unknown recovered event")
		}
	}
	if outputEvents > MaxOutputEvents || bytes > MaxOutputBytes || (v.State == ExecCompleted) != completed {
		return errors.New("inconsistent recovered execution output")
	}
	if completed && (v.FinishedAt == nil || v.TerminationReason == nil) {
		return errors.New("missing recovered terminal outcome")
	}
	return nil
}

type recoveryRecords struct {
	sandboxes  []storedSandbox
	executions map[string][]storedExecution
	sandboxIDs map[string]bool
	containers map[string]bool
}

func (j *Journal) loadRecords(entries []os.DirEntry) (*recoveryRecords, error) {
	var sandboxes []storedSandbox
	executions := map[string][]storedExecution{}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "sbx_") || !strings.HasSuffix(name, ".json") {
			continue
		}
		if strings.Contains(name, "-exe_") {
			var value storedExecution
			if err := j.read(name, &value); err != nil {
				return nil, fmt.Errorf("read execution record: %w", err)
			}
			ex := value.Execution
			if (value.Version != 1 && value.Version != 2) || name != ex.SandboxID+"-"+ex.ID+".json" || !validStateID(ex.ID, "exe_") || !validStateID(ex.SandboxID, "sbx_") || (ex.State != ExecRunning && ex.State != ExecCompleted) {
				return nil, errors.New("invalid execution record")
			}
			if len(value.Events) > MaxOutputEvents+2 {
				return nil, errors.New("excess recovery events")
			}
			executions[ex.SandboxID] = append(executions[ex.SandboxID], value)
		} else {
			var value storedSandbox
			if err := j.read(name, &value); err != nil {
				return nil, fmt.Errorf("read sandbox record: %w", err)
			}
			if value.Version != 1 || !validStateID(value.Sandbox.ID, "sbx_") || name != value.Sandbox.ID+".json" {
				return nil, errors.New("invalid sandbox record")
			}
			sandboxes = append(sandboxes, value)
		}
	}
	seen := map[string]bool{}
	containers := map[string]bool{}
	for _, value := range sandboxes {
		v := value.Sandbox
		if _, err := recoveredOptions(value); err != nil {
			return nil, err
		}
		if seen[v.ID] || (value.Container != "" && containers[value.Container]) || v.CreatedAt.IsZero() || value.LastActivity.IsZero() || value.Executions == nil {
			return nil, errors.New("invalid sandbox recovery identity or manifest")
		}
		if v.State != StatePending && v.State != StateRunning && v.State != StatePaused && v.State != StateKilled {
			return nil, errors.New("invalid recovered sandbox state")
		}
		if phase := value.VolumeCreatePhase; phase != "" && ((phase != volumePreparing && phase != volumeDispatching) || len(v.Mounts) == 0 || value.Container != "" || (v.State != StatePending && v.State != StateKilled)) {
			return nil, errors.New("invalid volume create phase")
		}
		if strings.HasPrefix(value.Container, PendingVolumeCreatePrefix) &&
			(value.Container != PendingVolumeCreatePrefix+v.ID || len(v.Mounts) == 0 || v.State != StateKilled) {
			return nil, errors.New("invalid pending volume attachment record")
		}
		seen[v.ID], containers[value.Container] = true, true
		ids, keys := map[string]bool{}, map[string]bool{}
		for _, item := range executions[v.ID] {
			if err := validateStoredExecution(item); err != nil {
				return nil, err
			}
			if ids[item.Execution.ID] || (item.Key != "" && keys[item.Key]) {
				return nil, errors.New("duplicate recovered execution or idempotency key")
			}
			ids[item.Execution.ID], keys[item.Key] = true, true
		}
		for _, id := range value.Executions {
			if !ids[id] {
				return nil, errors.New("missing execution record for live sandbox")
			}
			delete(ids, id)
		}
		items := executions[v.ID]
		kept := make([]storedExecution, 0, len(value.Executions))
		for _, item := range items {
			id := item.Execution.ID
			if ids[id] {
				j.removeExecution(v.ID, id)
				continue
			}
			kept = append(kept, item)
		}
		executions[v.ID] = kept
	}
	if err := j.health(); err != nil {
		return nil, err
	}
	for id := range executions {
		if !seen[id] {
			return nil, errors.New("execution record has no sandbox manifest")
		}
	}
	return &recoveryRecords{sandboxes: sandboxes, executions: executions, sandboxIDs: seen, containers: containers}, nil
}
