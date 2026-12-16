package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenJournalRemovesStaleMetadataWrite(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, ".write-crash")
	if err := os.WriteFile(stale, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}

	journal, err := OpenJournal(dir, "test-owner")
	if err != nil {
		t.Fatalf("OpenJournal with an interrupted metadata write: %v", err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale write file still exists after OpenJournal: %v", err)
	}
	if err := journal.Close(); err != nil {
		t.Fatalf("close journal: %v", err)
	}
}
