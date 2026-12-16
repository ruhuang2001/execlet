package daemon

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func BenchmarkRetainedSnapshot(b *testing.B) {
	for _, cold := range []bool{false, true} {
		name := "Cached"
		if cold {
			name = "FirstRead"
		}
		b.Run(name, func(b *testing.B) {
			log := populatedTailLog(false)
			ex := &execution{log: log, command: []string{"test"}}
			b.ReportAllocs()
			for b.Loop() {
				if cold {
					log.stdout.Reset()
					log.indexed = 0
				}
				if len(ex.snapshot().Stdout) != MaxOutputBytes {
					b.Fatal("incomplete retained output")
				}
			}
		})
	}
}

func BenchmarkRollingTail(b *testing.B) {
	for _, interleaved := range []bool{false, true} {
		streams := "OneStream"
		if interleaved {
			streams = "InterleavedStreams"
		}
		for _, readEvery := range []int{0, 1, 100} {
			read := "AppendOnly"
			switch readEvery {
			case 1:
				read = "ReadEveryAppend"
			case 100:
				read = "ReadEvery100Appends"
			}
			b.Run(streams+"/"+read, func(b *testing.B) {
				benchmarkRollingTail(b, interleaved, readEvery)
			})
		}
	}
}

func benchmarkRollingTail(b *testing.B, interleaved bool, readEvery int) {
	log := populatedTailLog(interleaved)
	oldOut, oldErr, _, _, _ := log.output()
	chunk := bytes.Repeat([]byte("y"), MaxOutputBytes/MaxOutputEvents)
	streams := [...]EventType{EventStdout, EventStderr}
	b.ReportAllocs()
	b.SetBytes(int64(len(chunk)))
	appends := 0
	for b.Loop() {
		kind := EventStdout
		if interleaved {
			kind = streams[appends%len(streams)]
		}
		log.appendOutput(kind, chunk)
		appends++
		if readEvery == 1 || (readEvery > 1 && appends%readEvery == 0) {
			log.output()
		}
	}
	stdout, stderr, truncated, outOffset, errOffset := log.output()
	droppedErr := 0
	if interleaved {
		droppedErr = appends / 2
	}
	if !truncated || len(stdout) != len(oldOut) || len(stderr) != len(oldErr) ||
		log.retainedBytes() != MaxOutputBytes || outOffset != int64((appends-droppedErr)*len(chunk)) ||
		errOffset != int64(droppedErr*len(chunk)) || log.nextID != uint64(MaxOutputEvents+appends) {
		b.Fatalf("after %d appends retained %d + %d bytes at offsets %d, %d", appends, len(stdout), len(stderr), outOffset, errOffset)
	}
	for _, value := range []string{oldOut, oldErr} {
		for i := range len(value) {
			if value[i] != 'x' {
				b.Fatal("a previously published snapshot changed")
			}
		}
	}
}

func BenchmarkOutputReaders(b *testing.B) {
	log := populatedTailLog(true)
	log.output()
	b.ReportAllocs()
	b.SetParallelism(4)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			stdout, stderr, _, _, _ := log.output()
			if len(stdout)+len(stderr) != MaxOutputBytes {
				b.Error("cached output changed while readers overlapped")
			}
		}
	})
}

func BenchmarkSSEReplay(b *testing.B) {
	for _, after := range []uint64{0, MaxOutputEvents / 2} {
		name := "FullWindow"
		if after != 0 {
			name = "HalfWindowCursor"
		}
		b.Run(name, func(b *testing.B) {
			log := populatedTailLog(true)
			log.mu.Lock()
			log.appendLocked(Event{Type: EventComplete, Execution: new(Execution)})
			log.complete = true
			log.mu.Unlock()
			store := New(nil)
			ex := &execution{id: "exe_replay", log: log, state: ExecCompleted}
			store.byID["sbx_replay"] = &sandbox{id: "sbx_replay", state: StateRunning, executions: []*execution{ex}}
			h := NewHandler(store, "bench")
			req := httptest.NewRequestWithContext(b.Context(), http.MethodGet, "/", nil)
			req.SetPathValue("sandbox_id", "sbx_replay")
			req.SetPathValue("execution_id", ex.id)
			req.Header.Set("Last-Event-ID", strconv.FormatUint(after, 10))
			var body bytes.Buffer
			b.ReportAllocs()
			for b.Loop() {
				body.Reset()
				w := &httptest.ResponseRecorder{Body: &body}
				h.streamEvents(w, req)
				if w.Code != http.StatusOK || body.Len() < MaxOutputBytes {
					b.Fatalf("replay status=%d bytes=%d", w.Code, body.Len())
				}
			}
			if bytes.Count(body.Bytes(), []byte("\nevent: ")) != MaxOutputEvents-int(after)+1 || !bytes.Contains(body.Bytes(), []byte("\nevent: complete\n")) {
				b.Fatal("incomplete event replay")
			}
		})
	}
}

func BenchmarkExecutionAdmission(b *testing.B) {
	for _, slots := range []int{1, 8} {
		b.Run(fmt.Sprintf("%dRunning", slots), func(b *testing.B) {
			id := "sbx_benchmark"
			sb := &sandbox{
				id:          id,
				state:       StateRunning,
				opts:        sandboxOptions{maxConcurrentExecutions: slots},
				running:     make(map[string]*execution, slots),
				idempotency: make(map[string]*execution),
			}
			for index := range slots {
				executionID := "exe_" + strconv.Itoa(index)
				sb.running[executionID] = &execution{id: executionID, state: ExecRunning}
			}
			store := &Sandboxes{byID: map[string]*sandbox{id: sb}, fingerprintKey: invocationFingerprintKey}
			request := ExecuteRequest{Command: []string{"true"}}
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					if _, _, err := store.StartExecution(b.Context(), id, request); CodeOf(err) != CodeBusy {
						b.Errorf("StartExecution error = %v, want busy", err)
					}
				}
			})
		})
	}
}

func BenchmarkHistoricalRetention(b *testing.B) {
	for _, initial := range []int{MaxRetainedSandboxes, 2 * MaxRetainedSandboxes} {
		b.Run(strconv.Itoa(initial)+"Records", func(b *testing.B) {
			store := retainedSandboxStore(initial)
			store.maxRetainedSandboxes = initial
			next := initial
			b.ReportAllocs()
			for b.Loop() {
				id := "sbx_bench_" + strconv.Itoa(next)
				item := &sandbox{id: id, state: StateKilled, running: make(map[string]*execution)}
				store.mu.Lock()
				store.byID[id] = item
				store.order = append(store.order, item)
				store.mu.Unlock()
				next++
				store.pruneKilled()
			}
			if len(store.order) != store.maxRetainedSandboxes {
				b.Fatalf("kept %d records", len(store.order))
			}
		})
	}
}

func populatedTailLog(interleaved bool) *eventLog {
	log := newEventLog()
	log.keepTail = true
	chunk := make([]byte, MaxOutputBytes/MaxOutputEvents)
	for index := range chunk {
		chunk[index] = 'x'
	}
	for index := range MaxOutputEvents {
		kind := EventStdout
		if interleaved && index%2 != 0 {
			kind = EventStderr
		}
		log.appendOutput(kind, chunk)
	}
	log.output()
	return log
}

func retainedSandboxStore(count int) *Sandboxes {
	store := &Sandboxes{
		maxRetainedSandboxes: MaxRetainedSandboxes,
		byID:                 make(map[string]*sandbox, count),
		order:                make([]*sandbox, 0, count+1),
	}
	for index := range count {
		id := "sbx_initial_" + strconv.Itoa(index)
		item := &sandbox{id: id, state: StateKilled, running: map[string]*execution{}}
		store.byID[id] = item
		store.order = append(store.order, item)
	}
	return store
}
