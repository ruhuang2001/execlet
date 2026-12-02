package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

func TestBackoffIsCappedAndJittered(t *testing.T) {
	for attempt := 0; attempt < 12; attempt++ {
		d := backoff(attempt, 0)
		if d > maxBackoff {
			t.Fatalf("attempt %d: backoff %v exceeds the %v cap", attempt, d, maxBackoff)
		}
		if d < 0 {
			t.Fatalf("attempt %d: negative backoff %v", attempt, d)
		}
	}
	if d := backoff(0, 0); d > baseBackoff {
		t.Errorf("attempt 0 backoff = %v, want at most %v", d, baseBackoff)
	}
	if d := backoff(10, 0); d > maxBackoff {
		t.Errorf("attempt 10 backoff = %v, want at most %v", d, maxBackoff)
	}
}

func TestBackoffHonoursRetryAfter(t *testing.T) {
	if got := backoff(5, 7*time.Second); got != 7*time.Second {
		t.Fatalf("backoff with Retry-After = %v, want 7s", got)
	}
}

func TestRetryBoundaries(t *testing.T) {
	cases := []struct {
		status int
		retry  bool
	}{
		{http.StatusTooManyRequests, true},
		{http.StatusInternalServerError, true},
		{http.StatusBadGateway, true},
		{http.StatusServiceUnavailable, true},
		{http.StatusGatewayTimeout, true},
		{http.StatusBadRequest, false},
		{http.StatusUnauthorized, false},
		{http.StatusNotFound, false},
		{http.StatusConflict, false},
		{http.StatusRequestEntityTooLarge, false},
	}
	for _, tc := range cases {
		if got := retryableStatus(tc.status); got != tc.retry {
			t.Errorf("retryableStatus(%d) = %v, want %v", tc.status, got, tc.retry)
		}
	}
}

func TestGetRetriesThenSucceeds(t *testing.T) {
	f := newFakeServer(t)
	var calls atomic.Int32
	f.setHandler(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) < 3 {
			writeAPIError(w, http.StatusServiceUnavailable, "unavailable", "try later")
			return
		}
		writeJSON(w, http.StatusOK, Sandbox{ID: "sbx_1", State: StateRunning})
	})

	c := f.client(t, 3)
	sb, err := c.GetSandbox(context.Background(), "sbx_1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if sb.ID != "sbx_1" {
		t.Errorf("sandbox = %+v", sb)
	}
	if n := calls.Load(); n != 3 {
		t.Errorf("%d attempts, want 3", n)
	}
}

func TestGetStopsAtRetryLimit(t *testing.T) {
	f := newFakeServer(t)
	f.setHandler(func(w http.ResponseWriter, _ *http.Request) {
		writeAPIError(w, http.StatusServiceUnavailable, "unavailable", "down")
	})

	c := f.client(t, 2)
	_, err := c.GetSandbox(context.Background(), "sbx_1")
	if err == nil {
		t.Fatal("get succeeded, want the exhausted retries")
	}
	var sdkErr *Error
	if !errors.As(err, &sdkErr) || !sdkErr.Retryable() {
		t.Fatalf("err = %v, want a retryable *Error", err)
	}
	if n := f.count(http.MethodGet, "/v1/sandboxes/sbx_1"); n != 3 {
		t.Errorf("%d attempts, want 3", n)
	}
}

func TestNonRetryableErrorIsAttemptedOnce(t *testing.T) {
	f := newFakeServer(t)
	f.setHandler(func(w http.ResponseWriter, _ *http.Request) {
		writeAPIError(w, http.StatusNotFound, "not_found", "no such sandbox")
	})

	c := f.client(t, 5)
	_, err := c.GetSandbox(context.Background(), "sbx_1")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if n := f.count(http.MethodGet, "/v1/sandboxes/sbx_1"); n != 1 {
		t.Errorf("%d attempts, want 1: a 404 is not retried", n)
	}
}

func TestCreateIsAttemptedExactlyOnce(t *testing.T) {
	f := newFakeServer(t)
	f.setHandler(func(w http.ResponseWriter, _ *http.Request) {
		writeAPIError(w, http.StatusServiceUnavailable, "unavailable", "down")
	})

	c := f.client(t, 5)
	_, err := c.CreateSandbox(context.Background(), CreateSandboxRequest{})
	if err == nil {
		t.Fatal("create succeeded, want the failure")
	}
	if n := f.count(http.MethodPost, "/v1/sandboxes"); n != 1 {
		t.Errorf("%d create attempts, want exactly 1", n)
	}
}

func TestStartCarriesIdempotencyKey(t *testing.T) {
	f := newFakeServer(t)
	var calls atomic.Int32
	f.setHandler(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1:
			writeAPIError(w, http.StatusServiceUnavailable, "unavailable", "down")
		case 2:
			writeAPIError(w, http.StatusBadGateway, "backend_error", "start unconfirmed; retained execution exe_1")
		default:
			writeJSON(w, http.StatusOK, Execution{ID: "exe_1", SandboxID: "sbx_1", State: "running"})
		}
	})

	c := f.client(t, 2)
	if ex, err := c.StartExecution(t.Context(), "sbx_1", ExecuteRequest{Command: []string{"true"}}); err != nil || ex == nil || ex.ID != "exe_1" {
		t.Fatalf("confirmed replay: %+v, %v", ex, err)
	}
	if n := f.count(http.MethodPost, "/v1/sandboxes/sbx_1/executions"); n != 3 {
		t.Fatalf("%d attempts, want 3", n)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var keys []string
	for _, r := range f.requests {
		if r.method == http.MethodPost && r.path == "/v1/sandboxes/sbx_1/executions" {
			var req ExecuteRequest
			if err := jsonUnmarshal(r.body, &req); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			keys = append(keys, req.IdempotencyKey)
		}
	}
	if len(keys) != 3 || keys[0] == "" || keys[0] != keys[1] || keys[0] != keys[2] {
		t.Fatalf("idempotency keys = %q, want one non-empty key reused", keys)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestStartCanceledAfterDiscoveryBeforeDispatch(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var paths []string
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/v1/capabilities":
			cancel()
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"capabilities":["execution.stdin.v1"]}`))}, nil
		default:
			return nil, errors.New("unexpected dispatch")
		}
	})
	c, err := NewClient(Config{Domain: "http://fixture", HTTPClient: &http.Client{Transport: transport}, MaxRetries: -1})
	if err != nil {
		t.Fatal(err)
	}
	ex, err := c.StartExecution(ctx, "s", ExecuteRequest{Command: []string{"cat"}, Stdin: "hi"})
	if ex != nil || !errors.Is(err, ErrCanceled) || !errors.Is(err, context.Canceled) || !slices.Equal(paths, []string{"/v1/capabilities"}) {
		t.Fatalf("execution = %+v, err = %v, requests = %v; only discovery should be dispatched", ex, err, paths)
	}
}

func TestCanceledFirstDialDoesNotStartDuringRecovery(t *testing.T) {
	f := newFakeServer(t)
	c := f.client(t, -1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var dials atomic.Int32
	transport := c.httpClient.Transport.(*http.Transport)
	transport.DialContext = func(dialCtx context.Context, network, address string) (net.Conn, error) {
		if dials.Add(1) == 1 {
			cancel()
			return nil, context.Canceled
		}
		return new(net.Dialer).DialContext(dialCtx, network, address)
	}
	ex, err := c.StartExecution(ctx, "s", ExecuteRequest{Command: []string{"true"}})
	if n := f.count(http.MethodPost, "/v1/sandboxes/s/executions"); ex != nil || !errors.Is(err, ErrCanceled) || !errors.Is(err, context.Canceled) || n != 0 {
		t.Fatalf("canceled while dialing: starts = %d, execution = %+v, error = %v", n, ex, err)
	}
}

func TestStartCanceledDuringBackoffConfirmsOnceWithOriginalKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		const start = "/v1/sandboxes/s/executions"
		var keys, paths []string
		transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			paths = append(paths, r.Method+" "+r.URL.Path)
			body := `{"id":"e","sandbox_id":"s","state":"running"}`
			switch r.URL.Path {
			case start:
				var req ExecuteRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				_ = r.Body.Close()
				keys = append(keys, req.IdempotencyKey)
				if len(keys) == 1 {
					truncated := io.MultiReader(strings.NewReader(`{"id":`), iotest.ErrReader(io.ErrUnexpectedEOF))
					return &http.Response{StatusCode: http.StatusCreated, Body: io.NopCloser(truncated)}, nil
				}
			case start + "/e/cancel":
			case start + "/e":
				body = `{"id":"e","sandbox_id":"s","state":"completed","termination_reason":"canceled"}`
			default:
				t.Errorf("unexpected request %s", r.URL)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		c, err := NewClient(Config{Domain: "http://fixture", HTTPClient: &http.Client{Transport: transport}})
		if err != nil {
			t.Fatal(err)
		}
		var ex *Execution
		done := make(chan struct{})
		go func() {
			ex, err = c.StartExecution(ctx, "s", ExecuteRequest{Command: []string{"sleep", "60"}})
			close(done)
		}()
		synctest.Wait()
		if len(keys) != 1 || keys[0] == "" {
			t.Fatalf("before cancel: start keys = %q", keys)
		}
		cancel()
		<-done
		if !errors.Is(err, ErrCanceled) || !errors.Is(err, context.Canceled) || ex == nil || ex.ID != "e" || ex.State != "completed" || ex.TerminationReason == nil || *ex.TerminationReason != ReasonCanceled {
			t.Errorf("unconfirmed execution: %+v, %v", ex, err)
		}
		if !slices.Equal(keys, []string{keys[0], keys[0]}) || !slices.Equal(paths, []string{"POST " + start, "POST " + start, "POST " + start + "/e/cancel", "GET " + start + "/e"}) {
			t.Fatalf("start keys = %q, requests = %v", keys, paths)
		}
	})
}

func TestStartErrorsPreserveEvidenceAcrossRetries(t *testing.T) {
	const legacy = "start unconfirmed; sandbox retired; retained execution exe_first; cleanup unconfirmed: unavailable"
	for _, tc := range []struct {
		name, message, field, wantID, key string
		statuses                          []int
	}{
		{"legacy", legacy, "", "exe_first", "", []int{502, 409}},
		{"structured", "start unconfirmed", "exe_wire", "exe_wire", "caller-key", []int{502, 502, 409}},
		{"persistence unavailable", "accepted but not persisted", "exe_disk", "exe_disk", "", []int{503, 409}},
		{"initial conflict", "", "", "", "", []int{409}},
		{"gateway without identity", "upstream unavailable", "", "", "", []int{502, 409}},
		{"exhausted status", "", "", "", "", []int{503, 503, 503, 503}},
		{"exhausted transport", "", "", "", "", []int{0, 0, 0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeServer(t)
			const path = "/v1/sandboxes/s/executions"
			f.setHandler(func(w http.ResponseWriter, r *http.Request) {
				i := f.count(http.MethodPost, path) - 1
				if i < 0 || i >= len(tc.statuses) {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					w.WriteHeader(400)
					return
				}
				switch tc.statuses[i] {
				case 502, 503:
					status := tc.statuses[i]
					code := "backend_error"
					if status == 503 {
						code = "unavailable"
					}
					body := map[string]string{"code": code, "message": tc.message}
					if i != 0 && tc.field != "" {
						body["execution_id"], body["message"] = "exe_later", "later warning"
					} else if tc.field != "" {
						body["execution_id"] = tc.field
					}
					writeJSON(w, status, body)
				case 409:
					writeAPIError(w, 409, "invalid_state", "sandbox is killed")
				case 0:
					panic(http.ErrAbortHandler)
				}
			})
			_, err := f.client(t, 0).StartExecution(t.Context(), "s", ExecuteRequest{Command: []string{"true"}, IdempotencyKey: tc.key})
			e, ok := errors.AsType[*Error](err)
			if !ok || e.IdempotencyKey == "" || (tc.key != "" && e.IdempotencyKey != tc.key) {
				t.Fatalf("missing start key: %+v", e)
			}
			if tc.wantID != "" {
				wantCode := map[int]string{502: "backend_error", 503: "unavailable"}[tc.statuses[0]]
				if e.StatusCode != tc.statuses[0] || e.Code != wantCode || e.Message != tc.message || e.Execution == nil || e.Execution.ID != tc.wantID || e.Execution.SandboxID != "s" || errors.Is(err, ErrInvalidState) {
					t.Fatalf("lost first retained identity: error = %+v, execution = %+v", *e, e.Execution)
				}
			} else if e.StatusCode != tc.statuses[len(tc.statuses)-1] || e.Execution != nil || (e.StatusCode == 409 && !errors.Is(err, ErrInvalidState)) {
				t.Fatalf("unexpected start error: %+v", *e)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.requests) != len(tc.statuses) {
				t.Fatalf("requests = %d, want %d", len(f.requests), len(tc.statuses))
			}
			for _, r := range f.requests {
				var sent ExecuteRequest
				if err := json.Unmarshal(r.body, &sent); err != nil || sent.IdempotencyKey != e.IdempotencyKey {
					t.Fatalf("sent key = %q, reported key = %q, decode = %v", sent.IdempotencyKey, e.IdempotencyKey, err)
				}
			}
		})
	}
}

func TestContextDoneStopsRetrying(t *testing.T) {
	f := newFakeServer(t)
	f.setHandler(func(w http.ResponseWriter, _ *http.Request) {
		writeAPIError(w, http.StatusServiceUnavailable, "unavailable", "down")
	})

	c := f.client(t, 10)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.GetSandbox(ctx, "sbx_1")
	if err == nil {
		t.Fatal("get succeeded, want the context failure")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("took %v; retries must stop when the context ends", elapsed)
	}
}

func TestErrorMatchesSentinels(t *testing.T) {
	cases := []struct {
		err    *Error
		target error
	}{
		{&Error{StatusCode: http.StatusNotFound}, ErrNotFound},
		{&Error{StatusCode: http.StatusUnauthorized}, ErrUnauthorized},
		{&Error{Code: "busy"}, ErrBusy},
		{&Error{Code: "invalid_state"}, ErrInvalidState},
		{&Error{Code: "cancel_unconfirmed"}, ErrCancelUnconfirmed},
		{&Error{Code: "canceled"}, ErrCanceled},
		{&Error{Code: "timeout"}, ErrTimeout},
		{&Error{Code: "oom"}, ErrOOM},
		{&Error{Code: "evicted"}, ErrEvicted},
	}
	for _, tc := range cases {
		if !errors.Is(tc.err, tc.target) {
			t.Errorf("%+v does not match %v", tc.err, tc.target)
		}
	}

	code := 3
	nonzero := &Error{Code: "nonzero_exit", Execution: &Execution{ExitCode: &code}}
	if !errors.Is(nonzero, ErrNonZeroExit) {
		t.Error("a nonzero execution does not match ErrNonZeroExit")
	}
	zero := 0
	ok := &Error{Code: "exited", Execution: &Execution{ExitCode: &zero}}
	if errors.Is(ok, ErrNonZeroExit) {
		t.Error("a zero exit matched ErrNonZeroExit")
	}
}

func TestOutcomeSentinelsAreExclusive(t *testing.T) {
	oomExit := 137
	oom := ReasonOOM
	err := outcomeError(&Execution{ExitCode: &oomExit, TerminationReason: &oom})
	if !errors.Is(err, ErrOOM) {
		t.Fatalf("err = %v, want ErrOOM", err)
	}
	if errors.Is(err, ErrNonZeroExit) {
		t.Error("an OOM kill also matched ErrNonZeroExit")
	}

	for _, tc := range []struct {
		reason Reason
		want   error
	}{
		{ReasonTimeout, ErrTimeout},
		{ReasonCanceled, ErrCanceled},
		{ReasonEvicted, ErrEvicted},
	} {
		code := 1
		reason := tc.reason
		got := outcomeError(&Execution{ExitCode: &code, TerminationReason: &reason})
		if !errors.Is(got, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.reason, got, tc.want)
		}
		if implementsIs(got, ErrNonZeroExit) {
			t.Errorf("%s also matched ErrNonZeroExit", tc.reason)
		}
	}

	code := 3
	exited := ReasonExited
	plain := outcomeError(&Execution{ExitCode: &code, TerminationReason: &exited})
	if !errors.Is(plain, ErrNonZeroExit) {
		t.Fatalf("err = %v, want ErrNonZeroExit", plain)
	}
	for _, other := range []error{ErrOOM, ErrTimeout, ErrCanceled, ErrEvicted} {
		if implementsIs(plain, other) {
			t.Errorf("a plain non-zero exit also matched %v", other)
		}
	}

	timeout := ReasonTimeout
	var sdkErr *Error
	if errors.As(outcomeError(&Execution{ExitCode: &code, TerminationReason: &timeout}), &sdkErr) {
		if strings.Contains(sdkErr.Message, "lifetime") {
			t.Errorf("timeout message still claims a lifetime expiry: %q", sdkErr.Message)
		}
	}
}

func TestOutcomeErrorKeepsOutput(t *testing.T) {
	code := 2
	reason := ReasonOOM
	ex := &Execution{ID: "exe_1", ExitCode: &code, TerminationReason: &reason, Stdout: "out", Stderr: "err"}
	err := outcomeError(ex)
	if !errors.Is(err, ErrOOM) {
		t.Fatalf("err = %v, want ErrOOM", err)
	}
	var sdkErr *Error
	if !errors.As(err, &sdkErr) || sdkErr.Execution != ex {
		t.Fatalf("error lost the execution: %+v", sdkErr)
	}
	if sdkErr.Execution.Stdout != "out" || sdkErr.Execution.Stderr != "err" {
		t.Error("error lost the output")
	}

	zero := 0
	exited := ReasonExited
	if err := outcomeError(&Execution{ExitCode: &zero, TerminationReason: &exited}); err != nil {
		t.Errorf("a clean exit returned %v", err)
	}
}

func TestFilesRoundTrip(t *testing.T) {
	f := newFakeServer(t)
	f.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			if got := r.URL.Query().Get("path"); got != "/work/out.txt" {
				t.Errorf("path = %q", got)
			}
			if ct := r.Header.Get("Content-Type"); ct != "application/octet-stream" {
				t.Errorf("content-type = %q", ct)
			}
			w.WriteHeader(http.StatusNoContent)
		case http.MethodGet:
			_, _ = w.Write([]byte("stored"))
		default:
			http.NotFound(w, r)
		}
	})

	c := f.client(t, 3)
	if err := c.WriteFile(context.Background(), "sbx_1", "/work/out.txt", []byte("data")); err != nil {
		t.Fatalf("write: %v", err)
	}
	data, err := c.ReadFile(context.Background(), "sbx_1", "/work/out.txt")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(data) != "stored" {
		t.Errorf("read %q, want stored", data)
	}
}

func TestArchiveAndTerminalWritesRejectRedirects(t *testing.T) {
	for _, status := range []int{http.StatusSeeOther, http.StatusTemporaryRedirect} {
		for _, custom := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/custom=%v", status, custom), func(t *testing.T) {
				f := newFakeServer(t)
				var hops atomic.Int32
				f.setHandler(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/v1/capabilities":
						writeJSON(w, 200, map[string][]string{"capabilities": {"files.archive.v1", "terminals.v1"}})
					case "/next":
						hops.Add(1)
						w.WriteHeader(200)
					default:
						http.Redirect(w, r, "/next", status)
					}
				})
				cfg := Config{Domain: f.srv.URL}
				if custom {
					cfg.HTTPClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
				}
				c, err := NewClient(cfg)
				if err != nil {
					t.Fatal(err)
				}
				for _, err := range []error{c.WriteArchive(t.Context(), "s", "/tmp", []byte("tar")), c.TerminalInput(t.Context(), "s", "pty", []byte("input"))} {
					if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != status {
						t.Errorf("write = %v, want original HTTP %d", err, status)
					}
				}
				if hops.Load() != 0 || f.count(http.MethodPut, "/v1/sandboxes/s/files/archive") != 1 || f.count(http.MethodPost, "/v1/sandboxes/s/terminals/pty/input") != 1 {
					t.Fatalf("writes must stop at the first response; redirect target received %d requests", hops.Load())
				}
				if custom {
					if _, err := c.ReadArchive(t.Context(), "s", "/tmp"); err != nil || hops.Load() != 1 {
						t.Errorf("ordinary GET lost configured redirect policy: err = %v, hops = %d", err, hops.Load())
					}
				}
			})
		}
	}
}

func TestClientDefaults(t *testing.T) {
	t.Setenv("SANDBOX_DOMAIN", "localhost:9999")
	t.Setenv("SANDBOX_API_KEY", "env-key")
	c, err := NewClient(Config{})
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	if c.domain != "http://localhost:9999" {
		t.Errorf("domain = %q, want the scheme added", c.domain)
	}
	if c.apiKey != "env-key" {
		t.Errorf("api key = %q", c.apiKey)
	}
	if c.maxRetries != 3 {
		t.Errorf("maxRetries = %d, want the default 3", c.maxRetries)
	}

	disabled, err := NewClient(Config{Domain: "http://x", MaxRetries: -1})
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	if disabled.maxRetries != 0 {
		t.Errorf("maxRetries = %d, want 0 when negative", disabled.maxRetries)
	}

	if _, err := NewClient(Config{Domain: "http://"}); err == nil {
		t.Error("a domain without a host was accepted")
	}
}

func TestTimeRoundTrips(t *testing.T) {
	var sb Sandbox
	err := jsonUnmarshal([]byte(`{"created_at":"2026-01-02T03:04:05Z","expires_at":null}`), &sb)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if sb.CreatedAt.UTC().Format(time.RFC3339) != "2026-01-02T03:04:05Z" {
		t.Errorf("created_at = %v", sb.CreatedAt)
	}
	if sb.ExpiresAt != nil {
		t.Errorf("expires_at = %v, want nil", sb.ExpiresAt)
	}
}

func jsonUnmarshal(data []byte, v any) error {
	return json.Unmarshal(data, v)
}

func implementsIs(err, target error) bool {
	var sdkErr *Error
	return errors.As(err, &sdkErr) && sdkErr.Is(target)
}

func TestAdditiveFieldsRejectLegacyServer(t *testing.T) {
	f := newFakeServer(t)
	f.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/capabilities" {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, Execution{ID: "exe_legacy", SandboxID: "sbx_legacy"})
	})
	c := f.client(t, -1)
	for _, req := range []ExecuteRequest{
		{Command: []string{"true"}, Env: map[string]string{"X": "Y"}},
		{Command: []string{"true"}, Cwd: "/tmp"},
		{Command: []string{"true"}, Stdin: "payload"},
		{Command: []string{"true"}, TimeoutMS: new(int64(0))},
	} {
		_, err := c.StartExecution(t.Context(), "sbx_legacy", req)
		value, ok := errors.AsType[*Error](err)
		if !ok || value.Code != "incompatible_server" {
			t.Fatalf("unsafe old-server dispatch: %v", err)
		}
	}
	for _, req := range []CreateSandboxRequest{{Env: map[string]string{"X": "Y"}}, {MaxConcurrentExecutions: new(2)}} {
		_, err := c.CreateSandbox(t.Context(), req)
		value, ok := errors.AsType[*Error](err)
		if !ok || value.Code != "incompatible_server" {
			t.Fatalf("unsafe old-server create: %v", err)
		}
	}
	if f.count(http.MethodPost, "/v1/sandboxes") != 0 || f.count(http.MethodPost, "/v1/sandboxes/sbx_legacy/executions") != 0 {
		t.Fatal("rejected fields must cause no mutation")
	}
	if _, err := c.StartExecution(t.Context(), "sbx_legacy", ExecuteRequest{Command: []string{"true"}}); err != nil {
		t.Fatal(err)
	}
}

func TestCapabilitiesBatchedAndKillExecutionValidatesConfirmation(t *testing.T) {
	f := newFakeServer(t)
	mode := "nonterminal"
	f.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/capabilities":
			writeJSON(w, http.StatusOK, map[string]any{
				"capabilities": []string{"execution.env-cwd.v1", "execution.stdin.v1", "execution.concurrent.v1", "e2b.background.v1"},
			})
		case "/v1/sandboxes":
			writeJSON(w, http.StatusCreated, Sandbox{ID: "sbx_1", State: StateRunning})
		case "/v1/sandboxes/sbx_1/executions":
			writeJSON(w, http.StatusCreated, Execution{ID: "exe_1", SandboxID: "sbx_1", State: "running"})
		case "/v1/sandboxes/sbx_1/executions/exe_1/kill":
			switch mode {
			case "nonterminal":
				writeJSON(w, http.StatusOK, CommandKill{Execution: Execution{ID: "exe_1", SandboxID: "sbx_1", State: "running"}, Signaled: true})
			case "mismatch":
				exited := ReasonExited
				writeJSON(w, http.StatusOK, CommandKill{Execution: Execution{ID: "exe_1", SandboxID: "sbx_1", State: "completed", TerminationReason: &exited}, Signaled: true})
			case "missing-signaled":
				exited := ReasonExited
				code := 0
				writeJSON(w, http.StatusOK, map[string]any{"execution": Execution{ID: "exe_1", SandboxID: "sbx_1", State: "completed", TerminationReason: &exited, ExitCode: &code}})
			case "null-signaled":
				exited := ReasonExited
				code := 0
				writeJSON(w, http.StatusOK, map[string]any{"execution": Execution{ID: "exe_1", SandboxID: "sbx_1", State: "completed", TerminationReason: &exited, ExitCode: &code}, "signaled": nil})
			default:
				canceled := ReasonCanceled
				code := 137
				writeJSON(w, http.StatusOK, CommandKill{Execution: Execution{ID: "exe_1", SandboxID: "sbx_1", State: "completed", TerminationReason: &canceled, ExitCode: &code}, Signaled: true})
			}
		default:
			http.NotFound(w, r)
		}
	})

	c := f.client(t, -1)
	if _, err := c.CreateSandbox(t.Context(), CreateSandboxRequest{
		Env:                     map[string]string{"A": "B"},
		MaxConcurrentExecutions: new(2),
	}); err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if got := f.count(http.MethodGet, "/v1/capabilities"); got != 1 {
		t.Fatalf("CreateSandbox capability requests = %d, want 1", got)
	}

	if _, err := c.StartExecution(t.Context(), "sbx_1", ExecuteRequest{
		Command: []string{"cat"},
		Env:     map[string]string{"A": "B"},
		Cwd:     "/tmp",
		Stdin:   "hi",
	}); err != nil {
		t.Fatalf("StartExecution: %v", err)
	}
	if got := f.count(http.MethodGet, "/v1/capabilities"); got != 1 {
		t.Fatalf("total capability requests after StartExecution = %d, want 1 per client", got)
	}

	for _, badMode := range []string{"nonterminal", "mismatch", "missing-signaled", "null-signaled"} {
		mode = badMode
		_, err := c.KillExecution(t.Context(), "sbx_1", "exe_1")
		sdkErr, ok := errors.AsType[*Error](err)
		if !ok || sdkErr.Code != "backend_error" || sdkErr.Execution == nil || sdkErr.Execution.ID != "exe_1" {
			t.Fatalf("KillExecution(%s) = %v, want backend_error with execution identity", badMode, err)
		}
	}
	mode = "ok"
	killed, err := c.KillExecution(t.Context(), "sbx_1", "exe_1")
	if err != nil || !killed.Signaled {
		t.Fatalf("KillExecution(ok) = %+v, %v", killed, err)
	}
}

func TestFileListRejectsMissingMetadataButAcceptsRootOwner(t *testing.T) {
	f := newFakeServer(t)
	c := f.client(t, -1)
	for _, field := range []string{"uid", "gid", "type", ""} {
		entry := map[string]any{"name": "f", "size": 0, "mode": 0, "mtime": "2026-01-01T00:00:00Z", "is_dir": false, "type": "future-type", "uid": 0, "gid": 0}
		delete(entry, field)
		f.setHandler(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/capabilities" {
				writeJSON(w, 200, map[string]any{"capabilities": []string{"files.list.v1"}})
				return
			}
			writeJSON(w, 200, map[string]any{"entries": []any{entry}})
		})
		page, err := c.ListFiles(t.Context(), "s", "/", ListFilesOptions{})
		if field != "" && err == nil {
			t.Fatalf("missing %q silently decoded: %+v", field, page)
		}
		if field == "" && (err != nil || len(page.Entries) != 1 || page.Entries[0].Type != "future-type" || page.Entries[0].UID != 0) {
			t.Fatalf("valid root-owned entry: %+v, %v", page, err)
		}
	}
}

func TestFileCapabilityDiscovery(t *testing.T) {
	f := newFakeServer(t)
	const path = "/v1/capabilities"
	flags := []string{"files.list.v1", "files.archive.v1"}
	f.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			t.Errorf("unexpected feature request %s", r.URL.Path)
		}
		writeJSON(w, http.StatusOK, map[string]any{"capabilities": flags})
	})
	c := f.client(t, -1)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if err := c.RequireCapabilities(t.Context(), flags...); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if got := f.count(http.MethodGet, path); got != 1 {
		t.Fatalf("concurrent discovery made %d requests", got)
	}
	for _, status := range []int{401, 403, 503} {
		fresh := f.client(t, -1)
		f.setHandler(func(w http.ResponseWriter, _ *http.Request) { writeAPIError(w, status, "failed", "failed") })
		_, err := fresh.ReadArchive(t.Context(), "s", "/")
		if e, ok := errors.AsType[*Error](err); !ok || e.StatusCode != status || e.Code != "failed" {
			t.Fatalf("discovery status %d: %v", status, err)
		}
		f.setHandler(func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, map[string]any{"capabilities": flags}) })
		if err := fresh.RequireCapabilities(t.Context(), flags...); err != nil {
			t.Fatalf("failed discovery poisoned cache: %v", err)
		}
	}
	flags = []string{"unrelated"}
	refresh, err := c.Capabilities(t.Context())
	if err != nil || len(refresh) != 1 || refresh[0] != "unrelated" {
		t.Fatalf("explicit refresh: %v, %v", refresh, err)
	}
	refresh[0] = "files.archive.v1"
	before := f.count(http.MethodGet, path)
	_, listErr := c.ListFiles(t.Context(), "s", "/", ListFilesOptions{})
	_, readErr := c.ReadArchive(t.Context(), "s", "/")
	for _, err := range []error{listErr, readErr, c.WriteArchive(t.Context(), "s", "/", nil)} {
		if e, ok := errors.AsType[*Error](err); !ok || e.Code != "incompatible_server" {
			t.Fatalf("unsupported file operation: %v", err)
		}
	}
	if got := f.count(http.MethodGet, path); got != before {
		t.Fatalf("refreshed cache ignored: %d extra requests", got-before)
	}
}
