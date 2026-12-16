package daemon_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ruhuang2001/execlet/internal/daemon"
)

func collect(t *testing.T, st *daemon.Stream) []daemon.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out []daemon.Event
	for {
		events, done, err := st.Next(ctx)
		if err != nil {
			t.Fatalf("next: %v", err)
		}
		out = append(out, events...)
		if done {
			return out
		}
	}
}

func TestEventStream(t *testing.T) {
	ctx := context.Background()

	t.Run("ids are dense and complete is last", func(t *testing.T) {
		h := newHarness(t)
		h.be.Programs["echo"] = memEcho
		sb := h.create(daemon.CreateRequest{})
		ex, _, err := h.s.StartExecution(ctx, sb.ID, daemon.ExecuteRequest{Command: []string{"echo", "a", "b"}})
		wantNoError(t, err)
		h.waitCompleted(sb.ID, ex.ID)

		st, err := h.s.Events(sb.ID, ex.ID, 0)
		wantNoError(t, err)
		defer st.Close()
		events := collect(t, st)

		if len(events) != 2 {
			t.Fatalf("got %d events, want 2: %+v", len(events), events)
		}
		for i, ev := range events {
			if ev.ID != uint64(i+1) {
				t.Fatalf("event %d has ID %d, want %d", i, ev.ID, i+1)
			}
		}
		if events[len(events)-1].Type != daemon.EventComplete {
			t.Fatalf("last event = %s, want complete", events[len(events)-1].Type)
		}
		complete := events[len(events)-1].Execution
		if complete == nil || complete.Stdout != "a\nb\n" {
			t.Fatalf("complete payload = %+v", complete)
		}
	})

	t.Run("replay from zero reproduces the retained output", func(t *testing.T) {
		h := newHarness(t)
		sb := h.create(daemon.CreateRequest{})
		payload := strings.Repeat("0123456789", 5000)
		h.be.Programs["flood"] = memFlood
		ex, _, err := h.s.StartExecution(ctx, sb.ID, daemon.ExecuteRequest{
			Command: []string{"flood", "50000"},
		})
		wantNoError(t, err)
		done := h.waitCompleted(sb.ID, ex.ID)
		if done.Stdout != payload {
			t.Fatalf("retained %d bytes, want %d", len(done.Stdout), len(payload))
		}

		st, err := h.s.Events(sb.ID, ex.ID, 0)
		wantNoError(t, err)
		defer st.Close()
		var replayed strings.Builder
		for _, ev := range collect(t, st) {
			if ev.Type == daemon.EventStdout {
				replayed.Write(ev.Data)
			}
		}
		if replayed.String() != done.Stdout {
			t.Fatalf("replayed %d bytes, retained %d; they must be identical",
				replayed.Len(), len(done.Stdout))
		}
	})

	t.Run("chunks are at most 32 KiB", func(t *testing.T) {
		h := newHarness(t)
		sb := h.create(daemon.CreateRequest{})
		h.be.Programs["flood"] = memFlood
		ex, _, err := h.s.StartExecution(ctx, sb.ID, daemon.ExecuteRequest{
			Command: []string{"flood", "100000"},
		})
		wantNoError(t, err)
		h.waitCompleted(sb.ID, ex.ID)

		st, err := h.s.Events(sb.ID, ex.ID, 0)
		wantNoError(t, err)
		defer st.Close()
		events := collect(t, st)
		var chunks int
		for _, ev := range events {
			if ev.Type == daemon.EventStdout {
				chunks++
				if len(ev.Data) > daemon.MaxEventDataBytes {
					t.Fatalf("stdout chunk is %d bytes, limit is %d", len(ev.Data), daemon.MaxEventDataBytes)
				}
			}
		}
		if want := (100000 + daemon.MaxEventDataBytes - 1) / daemon.MaxEventDataBytes; chunks != want {
			t.Fatalf("got %d chunks, want %d", chunks, want)
		}
	})

	t.Run("last-event-id resumes without duplication", func(t *testing.T) {
		h := newHarness(t)
		sb := h.create(daemon.CreateRequest{})
		h.be.Programs["flood"] = memFlood
		ex, _, err := h.s.StartExecution(ctx, sb.ID, daemon.ExecuteRequest{Command: []string{"flood", "70000"}})
		wantNoError(t, err)
		h.waitCompleted(sb.ID, ex.ID)

		all, err := h.s.Events(sb.ID, ex.ID, 0)
		wantNoError(t, err)
		every := collect(t, all)
		all.Close()

		for _, resumeAfter := range []uint64{1, 2, 3} {
			st, err := h.s.Events(sb.ID, ex.ID, resumeAfter)
			wantNoError(t, err)
			rest := collect(t, st)
			st.Close()

			if len(rest) != len(every)-int(resumeAfter) {
				t.Fatalf("resume after %d returned %d events, want %d",
					resumeAfter, len(rest), len(every)-int(resumeAfter))
			}
			if rest[0].ID != resumeAfter+1 {
				t.Fatalf("resume after %d started at %d", resumeAfter, rest[0].ID)
			}
		}
	})

	t.Run("next never re-delivers an event", func(t *testing.T) {
		h := newHarness(t)
		sb := h.create(daemon.CreateRequest{})
		h.be.Programs["flood"] = memFlood
		ex, _, err := h.s.StartExecution(ctx, sb.ID, daemon.ExecuteRequest{Command: []string{"flood", "10"}})
		wantNoError(t, err)
		h.waitCompleted(sb.ID, ex.ID)

		st, err := h.s.Events(sb.ID, ex.ID, 0)
		wantNoError(t, err)
		defer st.Close()
		seen := map[uint64]bool{}
		for i := 0; i < 4; i++ {
			events, _, err := st.Next(ctx)
			if err != nil {
				t.Fatalf("next: %v", err)
			}
			for _, ev := range events {
				if seen[ev.ID] {
					t.Fatalf("event %d delivered twice", ev.ID)
				}
				seen[ev.ID] = true
			}
		}
	})
}

func TestTruncation(t *testing.T) {
	ctx := context.Background()

	t.Run("live tail snapshots keep each stream at its own offset", func(t *testing.T) {
		h := newHarness(t)
		sb := h.create(daemon.CreateRequest{})
		chunks := make(chan [2][]byte)
		defer close(chunks)
		h.be.Streamers["tail"] = func(_ context.Context, write func([]byte, []byte) error) int {
			for chunk := range chunks {
				if err := write(chunk[0], chunk[1]); err != nil {
					return 1
				}
			}
			return 0
		}
		ex, _, err := h.s.StartExecution(t.Context(), sb.ID, daemon.ExecuteRequest{Command: []string{"tail"}, OutputTail: true})
		wantNoError(t, err)
		st, err := h.s.Events(sb.ID, ex.ID, 0)
		wantNoError(t, err)
		defer st.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		var want [2]strings.Builder
		const window = daemon.MaxOutputBytes / daemon.MaxEventDataBytes
		for i := range window + 9 {
			var chunk [2][]byte
			part := strings.Repeat(string(rune('A'+i)), daemon.MaxEventDataBytes)
			chunk[i%2] = []byte(part)
			want[i%2].WriteString(part)
			select {
			case chunks <- chunk:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			_, _, err := st.Next(ctx)
			wantNoError(t, err)
			if i+1 < window {
				continue
			}
			got, err := h.s.GetExecution(sb.ID, ex.ID)
			wantNoError(t, err)
			dropped := i + 1 - window
			out, stderr := (dropped+1)/2*daemon.MaxEventDataBytes, dropped/2*daemon.MaxEventDataBytes
			if got.StdoutOffset != int64(out) || got.StderrOffset != int64(stderr) ||
				got.Stdout != want[0].String()[out:] || got.Stderr != want[1].String()[stderr:] {
				t.Fatalf("snapshot after %d chunks: stdout %d@%d, stderr %d@%d", i+1, len(got.Stdout), got.StdoutOffset, len(got.Stderr), got.StderrOffset)
			}
		}
	})

	t.Run("byte limit", func(t *testing.T) {
		h := newHarness(t)
		sb := h.create(daemon.CreateRequest{})
		h.be.Streamers["spew"] = func(_ context.Context, write func([]byte, []byte) error) int {
			chunk := make([]byte, 32<<10)
			for i := range chunk {
				chunk[i] = 'x'
			}
			for i := 0; i < 33; i++ {
				if err := write(chunk, nil); err != nil {
					return 1
				}
			}
			return 0
		}
		ex, _, err := h.s.StartExecution(ctx, sb.ID, daemon.ExecuteRequest{Command: []string{"spew"}})
		wantNoError(t, err)
		done := h.waitCompleted(sb.ID, ex.ID)

		if !done.OutputTruncated {
			t.Fatal("output_truncated = false after exceeding 1 MiB")
		}
		if got := len(done.Stdout); got != daemon.MaxOutputBytes {
			t.Fatalf("retained %d bytes, want exactly %d", got, daemon.MaxOutputBytes)
		}
		if *done.ExitCode != 0 {
			t.Fatalf("exit = %d, want 0: hitting the limit must not stop the process", *done.ExitCode)
		}

		st, err := h.s.Events(sb.ID, ex.ID, 0)
		wantNoError(t, err)
		defer st.Close()
		var truncated int
		var last daemon.EventType
		for _, ev := range collect(t, st) {
			if ev.Type == daemon.EventTruncated {
				truncated++
				if ev.LimitBytes != daemon.MaxOutputBytes {
					t.Fatalf("truncated limit_bytes = %d, want %d", ev.LimitBytes, daemon.MaxOutputBytes)
				}
			}
			last = ev.Type
		}
		if truncated != 1 {
			t.Fatalf("got %d truncated events, want exactly 1", truncated)
		}
		if last != daemon.EventComplete {
			t.Fatalf("last event = %s, want complete", last)
		}
	})

	t.Run("event limit", func(t *testing.T) {
		h := newHarness(t)
		sb := h.create(daemon.CreateRequest{})
		h.be.Streamers["drip"] = func(_ context.Context, write func([]byte, []byte) error) int {
			for i := 0; i < daemon.MaxOutputEvents+100; i++ {
				if err := write([]byte("x"), nil); err != nil {
					return 1
				}
			}
			return 0
		}
		ex, _, err := h.s.StartExecution(ctx, sb.ID, daemon.ExecuteRequest{Command: []string{"drip"}})
		wantNoError(t, err)
		done := h.waitCompleted(sb.ID, ex.ID)
		if !done.OutputTruncated {
			t.Fatal("output_truncated = false after exceeding the event bound")
		}

		st, err := h.s.Events(sb.ID, ex.ID, 0)
		wantNoError(t, err)
		defer st.Close()
		events := collect(t, st)
		var output int
		for _, ev := range events {
			switch ev.Type {
			case daemon.EventStdout, daemon.EventStderr:
				output++
			}
		}
		if output > daemon.MaxOutputEvents {
			t.Fatalf("%d output events, limit is %d", output, daemon.MaxOutputEvents)
		}
		if events[len(events)-1].Type != daemon.EventComplete {
			t.Fatalf("last event = %s, want complete", events[len(events)-1].Type)
		}
	})

	t.Run("stderr counts against the same budget", func(t *testing.T) {
		h := newHarness(t)
		sb := h.create(daemon.CreateRequest{})
		h.be.Streamers["spew"] = func(_ context.Context, write func([]byte, []byte) error) int {
			chunk := make([]byte, 32<<10)
			for i := 0; i < 16; i++ {
				if err := write(chunk, nil); err != nil {
					return 1
				}
			}
			for i := 0; i < 16; i++ {
				if err := write(nil, chunk); err != nil {
					return 1
				}
			}
			return 0
		}
		ex, _, err := h.s.StartExecution(ctx, sb.ID, daemon.ExecuteRequest{Command: []string{"spew"}})
		wantNoError(t, err)
		done := h.waitCompleted(sb.ID, ex.ID)
		if len(done.Stdout) != daemon.MaxOutputBytes/2 || len(done.Stderr) != daemon.MaxOutputBytes/2 {
			t.Fatalf("stdout=%d stderr=%d, want half the budget each", len(done.Stdout), len(done.Stderr))
		}
		if done.OutputTruncated {
			t.Fatal("output_truncated = true with exactly the budget used")
		}
	})
}

func memFlood(_ context.Context, args []string) (string, string, int) {
	n := 0
	for _, a := range args {
		for _, ch := range a {
			n = n*10 + int(ch-'0')
		}
	}
	pattern := "0123456789"
	var b strings.Builder
	for b.Len() < n {
		b.WriteString(pattern)
	}
	return b.String()[:n], "", 0
}

func TestUTF8SurvivesChunkBoundaries(t *testing.T) {
	ctx := context.Background()

	t.Run("a rune straddling the per-event limit", func(t *testing.T) {
		h := newHarness(t)
		sb := h.create(daemon.CreateRequest{})
		pad := strings.Repeat("a", daemon.MaxEventDataBytes-1)
		h.be.Streamers["spew"] = func(_ context.Context, write func([]byte, []byte) error) int {
			if err := write([]byte(pad+"中文\n"), nil); err != nil {
				return 1
			}
			return 0
		}
		ex, _, err := h.s.StartExecution(ctx, sb.ID, daemon.ExecuteRequest{Command: []string{"spew"}})
		wantNoError(t, err)
		done := h.waitCompleted(sb.ID, ex.ID)
		want := pad + "中文\n"
		if done.Stdout != want {
			t.Fatalf("retained output lost bytes across the boundary: %d bytes, want %d", len(done.Stdout), len(want))
		}

		st, err := h.s.Events(sb.ID, ex.ID, 0)
		wantNoError(t, err)
		defer st.Close()
		var replayed strings.Builder
		for _, ev := range collect(t, st) {
			if ev.Type != daemon.EventStdout {
				continue
			}
			payload, err := json.Marshal(map[string]string{"data": string(ev.Data)})
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			var back struct{ Data string }
			if err := json.Unmarshal(payload, &back); err != nil {
				t.Fatalf("decode: %v", err)
			}
			replayed.WriteString(back.Data)
		}
		if replayed.String() != want {
			t.Fatalf("SSE round trip changed the output: %q", replayed.String())
		}
	})

	t.Run("a stream that ends mid-sequence is delivered at EOF", func(t *testing.T) {
		h := newHarness(t)
		sb := h.create(daemon.CreateRequest{})
		h.be.Streamers["odd"] = func(_ context.Context, write func([]byte, []byte) error) int {
			if err := write([]byte{'a', 0xe4, 0xb8}, nil); err != nil {
				return 1
			}
			return 0
		}
		ex, _, err := h.s.StartExecution(ctx, sb.ID, daemon.ExecuteRequest{Command: []string{"odd"}})
		wantNoError(t, err)
		done := h.waitCompleted(sb.ID, ex.ID)
		if done.Stdout != "a\xe4\xb8" {
			t.Fatalf("stdout = % x, want the raw bytes at EOF", done.Stdout)
		}
	})
}

func TestEventStreamRejectsACursorBeyondTheLog(t *testing.T) {
	h := newHarness(t)
	sb := h.create(daemon.CreateRequest{})
	h.be.Programs["echo"] = memEcho
	ex, _, err := h.s.StartExecution(context.Background(), sb.ID, daemon.ExecuteRequest{Command: []string{"echo", "hi"}})
	wantNoError(t, err)
	h.waitCompleted(sb.ID, ex.ID)

	if _, err := h.s.Events(sb.ID, ex.ID, 99); err == nil {
		t.Fatal("a cursor beyond the newest event was accepted")
	} else {
		wantCode(t, err, daemon.CodeInvalidRequest)
	}

	newest, err := h.s.LastEventID(sb.ID, ex.ID)
	wantNoError(t, err)
	st, err := h.s.Events(sb.ID, ex.ID, newest)
	wantNoError(t, err)
	defer st.Close()
	if events, _, err := st.Next(context.Background()); err != nil || len(events) != 0 {
		t.Fatalf("resume at the newest ID returned %d events, err %v", len(events), err)
	}
}

func TestExecutionHistoryIsPruned(t *testing.T) {
	h := newHarness(t)
	h.be.Programs["echo"] = memEcho
	sb := h.create(daemon.CreateRequest{TimeoutSeconds: ptr(0)})

	firstID := ""
	for i := 0; i < daemon.MaxExecutionsPerSandbox+5; i++ {
		key := fmt.Sprintf("key-%d", i)
		ex, _, err := h.s.StartExecution(context.Background(), sb.ID, daemon.ExecuteRequest{
			Command:        []string{"echo", "x"},
			IdempotencyKey: key,
		})
		wantNoError(t, err)
		if firstID == "" {
			firstID = ex.ID
		}
		h.waitCompleted(sb.ID, ex.ID)
	}

	list, err := h.s.ListExecutions(sb.ID)
	wantNoError(t, err)
	if len(list) != daemon.MaxExecutionsPerSandbox {
		t.Fatalf("history holds %d executions, want %d", len(list), daemon.MaxExecutionsPerSandbox)
	}
	if _, err := h.s.GetExecution(sb.ID, firstID); err == nil {
		t.Fatal("the oldest execution survived the retention limit")
	}

	ex, created, err := h.s.StartExecution(context.Background(), sb.ID, daemon.ExecuteRequest{
		Command:        []string{"echo", "x"},
		IdempotencyKey: "key-0",
	})
	wantNoError(t, err)
	if !created {
		t.Fatal("a pruned idempotency key reported an existing execution")
	}
	h.waitCompleted(sb.ID, ex.ID)
}

func TestOpenStreamLimit(t *testing.T) {
	h := newHarness(t)
	sb := h.create(daemon.CreateRequest{})
	ex, _, err := h.s.StartExecution(context.Background(), sb.ID, daemon.ExecuteRequest{Command: []string{"true"}})
	wantNoError(t, err)
	h.waitCompleted(sb.ID, ex.ID)

	var streams []*daemon.Stream
	defer func() {
		for _, st := range streams {
			st.Close()
		}
	}()
	for range daemon.MaxStreamsPerSandbox {
		st, err := h.s.Events(sb.ID, ex.ID, 0)
		wantNoError(t, err)
		streams = append(streams, st)
	}
	_, err = h.s.Events(sb.ID, ex.ID, 0)
	wantCode(t, err, daemon.CodeRateLimited)
	streams[0].Close()
	st, err := h.s.Events(sb.ID, ex.ID, 0)
	wantNoError(t, err)
	st.Close()
}
