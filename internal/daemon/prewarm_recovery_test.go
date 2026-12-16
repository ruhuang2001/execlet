package daemon

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type stalledRemoval struct{ Backend }

func (stalledRemoval) Remove(ctx context.Context, _ string) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestOrphanRemovalDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		check := func(ctx context.Context, want time.Duration) {
			t.Helper()
			start := time.Now()
			errs := RemoveContainers(ctx, stalledRemoval{}, []string{"orphan"})
			if !errors.Is(errs[0], context.DeadlineExceeded) || time.Since(start) != want {
				t.Fatalf("removal returned %v after %v, want deadline after %v", errs, time.Since(start), want)
			}
		}
		check(t.Context(), shutdownBudget)
		ctx, cancel := context.WithTimeout(t.Context(), 2*shutdownBudget)
		defer cancel()
		check(ctx, 2*shutdownBudget)
	})
}

type standbyRemovalProbe struct {
	*volumeRecoveryBackend
	beforeRemove func(string)
}

func (b *standbyRemovalProbe) Remove(ctx context.Context, id string) error {
	b.beforeRemove(id)
	if err := b.volumeRecoveryBackend.Remove(ctx, id); err != nil {
		return err
	}
	return errors.New("DELETE reply lost")
}

func TestStandbyCleanupCommitsIdentityBeforeDelete(t *testing.T) {
	for _, fault := range []string{"lost reply", "journal offline"} {
		t.Run(fault, func(t *testing.T) {
			s := volumeStore(t, volumeDiskStub{}, 1)
			s.owner = s.journal.owner
			key := prewarmKey{Image: "sha256:" + strings.Repeat("a", 64), MemoryMB: 64, PidsLimit: 128, NanoCPUs: 500_000_000, Network: NetworkNone}
			intent := standbyIntent{SandboxID: newID("sbx_"), Profile: key}
			if err := s.journal.write(intent.filename(), intent); err != nil {
				t.Fatal(err)
			}
			b := &standbyRemovalProbe{volumeRecoveryBackend: &volumeRecoveryBackend{live: map[string]string{}}}
			policy, err := NewPolicyBackend(b, DeploymentPolicy{MaxSandboxes: 1, MemoryMB: 64, Pids: 128, NanoCPUs: key.NanoCPUs, Images: []string{key.Image}, Networks: []NetworkMode{NetworkNone}})
			if err != nil {
				t.Fatal(err)
			}
			s.backend = policy
			if err := s.restoreStandby(t.Context(), intent, nil); err != nil {
				t.Fatal(err)
			}
			pending := PendingStandbyCreatePrefix + intent.SandboxID
			exact := strings.Repeat("b", 64)
			calls := 0
			b.beforeRemove = func(id string) {
				calls++
				var record standbyIntent
				if err := s.journal.read(intent.filename(), &record); err != nil || record.Container != exact || id != exact {
					t.Fatalf("DELETE %s before durable identification: %+v, %v", id, record, err)
				}
				if !s.removalPending(exact) || s.removalPending(pending) || !policy.allocations[exact].Standby || policy.standbyCount(key) != 1 || policy.Usage().Sandboxes != 1 {
					t.Fatal("DELETE before moving the retry and its reservation to the verified ID")
				}
			}
			b.live[intent.SandboxID] = exact
			if fault == "journal offline" {
				s.journal.failure = errors.New("disk offline")
			}
			s.runRemovalPass(t.Context())
			if fault == "journal offline" {
				if calls != 0 || !s.removalPending(pending) || b.live[intent.SandboxID] != exact || !policy.allocations[pending].Standby {
					t.Fatal("failed checkpoint allowed deletion or released the reservation")
				}
				return
			}
			if calls != 1 || len(b.live) != 0 || !s.removalPending(exact) {
				t.Fatal("lost DELETE reply must leave only an exact-ID retry")
			}
			other := strings.Repeat("c", 64)
			b.live[intent.SandboxID] = other
			s.runRemovalPass(t.Context())
			if calls != 2 || b.live[intent.SandboxID] != other || len(s.retryIDs) != 0 || len(s.reservationLive) != 0 || policy.Usage().Sandboxes != 0 {
				t.Fatal("exact-ID 404 must release capacity without following the old name")
			}
			if err := s.journal.read(intent.filename(), &standbyIntent{}); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("resolved standby intent survived cleanup: %v", err)
			}
		})
	}
}
