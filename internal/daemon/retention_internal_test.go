package daemon

import (
	"strings"
	"testing"
	"time"
)

func TestPruneOutputContinuesPastBusySandbox(t *testing.T) {
	first := &sandbox{id: "first", running: make(map[string]*execution)}
	second := &sandbox{id: "second", running: make(map[string]*execution)}
	s := &Sandboxes{
		maxRetainedOutput: 8,
		order:             []*sandbox{first, second},
	}
	for i := range 2 {
		log := newEventLog()
		log.metrics = &s.metrics
		log.appendOutput(EventStdout, []byte(strings.Repeat("x", 8)))
		finished := time.Unix(int64(i+1), 0)
		second.executions = append(second.executions, &execution{
			id:       string(rune('a' + i)),
			state:    ExecCompleted,
			finished: &finished,
			log:      log,
		})
	}
	first.mu.Lock()
	defer first.mu.Unlock()

	s.pruneOutput()

	if got := s.metrics.retainedOutput.Load(); got != 8 {
		t.Fatalf("retained output = %d, want 8 after pruning the later sandbox", got)
	}
	if len(second.executions) != 1 || second.executions[0].id != "b" {
		t.Fatalf("remaining executions = %+v, want newest execution b", second.executions)
	}
}
