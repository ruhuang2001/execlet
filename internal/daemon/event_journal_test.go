package daemon

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestEventJournalRestoresCheckpointWithoutAppends(t *testing.T) {
	const (
		owner       = "event-journal-test-owner"
		sandboxID   = "sbx_0000000000000001"
		executionID = "exe_0000000000000001"
	)
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := OpenJournal(dir, owner)
	if err != nil {
		t.Fatal(err)
	}
	name := sandboxID + "-" + executionID + ".events"
	want := Event{ID: 1, Type: EventStdout, Data: []byte("checkpoint output")}
	journal := &eventJournal{store: store, name: name}
	if err := journal.checkpoint(eventCheckpoint{Events: []Event{want}}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if len(data) == 0 {
		t.Fatal("checkpoint is empty")
	}
	if data[len(data)-1] != '\n' || journal.size != len(data) {
		t.Fatalf("checkpoint framing/size = %q/%d, want newline and %d bytes", data[len(data)-1:], journal.size, len(data))
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = OpenJournal(dir, owner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close restored journal: %v", err)
		}
	})
	log := newEventLog()
	item := storedExecution{
		Version: 2,
		Execution: Execution{
			ID:        executionID,
			SandboxID: sandboxID,
			Command:   []string{"cat"},
			StartedAt: time.Now(),
			State:     ExecRunning,
		},
	}
	if err := (&eventJournal{store: store, name: name}).restore(log, item); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(log.events, []Event{want}) {
		t.Fatalf("restored events = %#v, want %#v", log.events, []Event{want})
	}
}
