package daemon

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
)

type standbyIntent struct {
	SandboxID string     `json:"sandbox_id"`
	Profile   prewarmKey `json:"profile"`
	Container string     `json:"container,omitempty"`
}

func (i standbyIntent) filename() string { return "standby-" + i.SandboxID + ".json" }

func (j *Journal) readStandbyIntents(entries []os.DirEntry, sandboxes, containers map[string]bool) ([]standbyIntent, error) {
	var intents []standbyIntent
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "standby-") {
			continue
		}
		var i standbyIntent
		if err := j.read(entry.Name(), &i); err != nil {
			return nil, fmt.Errorf("read standby intent: %w", err)
		}
		if !validStateID(i.SandboxID, "sbx_") || i.filename() != entry.Name() || sandboxes[i.SandboxID] {
			return nil, errors.New("invalid or delivered standby identity")
		}
		if i.Container != "" {
			if _, err := hex.DecodeString(i.Container); err != nil || len(i.Container) != 64 || containers[i.Container] {
				return nil, errors.New("invalid or duplicate standby container ID")
			}
			containers[i.Container] = true
		}
		p := i.Profile
		if !templateDigest.MatchString(p.Image) || p.MemoryMB < MinMemoryMB || int64(p.MemoryMB) > math.MaxInt64>>20 || p.PidsLimit < MinPidsLimit || p.NanoCPUs <= 0 {
			return nil, errors.New("invalid standby reservation")
		}
		intents = append(intents, i)
	}
	return intents, nil
}

func (s *Sandboxes) restoreStandby(ctx context.Context, i standbyIntent, owned map[string]bool) error {
	policy, limited := s.backend.(*PolicyBackend)
	id := i.Container
	if id != "" && !owned[id] {
		s.journal.remove(i.filename())
		return s.journal.health()
	}
	if id == "" {
		resolved, err := s.resolveStandby(ctx, &i)
		switch {
		case errors.Is(err, ErrCreateUnconfirmed):
			id = PendingStandbyCreatePrefix + i.SandboxID
		case err != nil:
			return err
		default:
			id = resolved
		}
	}
	delete(owned, id)
	if limited {
		policy.allocations[id] = i.Profile.standbySpec(i.SandboxID, s.journal.owner)
	}
	s.reservationLive[i.SandboxID] = false
	s.retryIDs[id] = removalRetry{standby: &i}
	if i.Container != "" {
		s.retryRemoval(ctx, id)
	}
	return nil
}

func (s *Sandboxes) resolveStandby(ctx context.Context, i *standbyIntent) (string, error) {
	b := s.backend
	if p, ok := b.(*PolicyBackend); ok {
		b = p.Backend
	}
	id, err := resolvePendingCreate(ctx, b, i.SandboxID, s.owner)
	if err != nil {
		return "", err
	}
	i.Container = id
	if s.journal != nil {
		if err := s.journal.write(i.filename(), i); err != nil {
			return "", err
		}
	}
	return id, nil
}
