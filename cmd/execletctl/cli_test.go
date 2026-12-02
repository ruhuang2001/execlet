package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/ruhuang2001/execlet/internal/daemon"
	"github.com/ruhuang2001/execlet/internal/daemon/membackend"
	sandbox "github.com/ruhuang2001/execlet/sandbox-go"
)

type cliHarness struct {
	t   *testing.T
	be  *membackend.Backend
	url string
}

func newCLIHarness(t *testing.T) *cliHarness {
	t.Helper()
	be := membackend.New()
	store := daemon.New(be, daemon.WithCancelGrace(10_000_000))
	srv := httptest.NewServer(daemon.NewHandler(store, "test"))
	t.Cleanup(srv.Close)
	return &cliHarness{t: t, be: be, url: srv.URL}
}

type result struct {
	code   int
	stdout string
	stderr string
}

func TestMCPObservationFailureReturnsLookupIdentity(t *testing.T) {
	be := membackend.New()
	be.Programs["once"] = func(context.Context, []string) (string, string, int) { return "observed later", "", 17 }
	store := daemon.New(be)
	sb, err := store.Create(t.Context(), daemon.CreateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	upstream := daemon.NewHandler(store, "test")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/events") {
			http.Error(w, "observation unavailable", http.StatusServiceUnavailable)
			return
		}
		upstream.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	client, err := sandbox.NewClient(sandbox.Config{Domain: server.URL, MaxRetries: -1})
	if err != nil {
		t.Fatal(err)
	}
	tools := sandboxTools{client: client, cache: t.TempDir()}
	res, value, err := respond(tools.runTool(t.Context(), runInput{SandboxID: sb.ID, Command: []string{"once"}}))
	fields, ok := value.(map[string]string)
	if err != nil || !res.IsError || !ok || fields["execution_id"] == "" || fields["code"] != "observation_failed" {
		t.Fatalf("MCP observation failure: result=%+v fields=%v err=%v", res, value, err)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(text, fields["execution_id"]) || !strings.Contains(text, "unconfirmed") || !strings.Contains(text, "get_execution") {
		t.Fatalf("text-only client cannot recover: %q", text)
	}
	lookup := getInput{SandboxID: sb.ID, ExecutionID: fields["execution_id"]}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	out, err := tools.getTool(ctx, lookup)
	for err == nil && out.value.(map[string]any)["state"] == "running" {
		time.Sleep(time.Millisecond)
		out, err = tools.getTool(ctx, lookup)
	}
	history, listErr := store.ListExecutions(sb.ID)
	if err != nil || listErr != nil || len(history) != 1 || !strings.Contains(out.summary, "exit 17") || !strings.Contains(out.summary, "observed later") {
		t.Fatalf("lookup: %s history=%v errors=%v/%v", out.summary, history, err, listErr)
	}
}

func (h *cliHarness) invoke(args ...string) result {
	h.t.Helper()
	var out, errOut bytes.Buffer
	code := run(append([]string{"--domain", h.url}, args...), &out, &errOut)
	return result{code: code, stdout: out.String(), stderr: errOut.String()}
}

func TestGitTopLevelResolvesOnlyWorkspaceRoots(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip(err)
	}
	ctx := context.Background()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "tracked.txt")

	root, err := gitTopLevel(ctx, dir)
	if err != nil || root == "" {
		t.Fatalf("workspace root not recognized: %q, %v", root, err)
	}
	nested := filepath.Join(dir, "nested")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if root, err := gitTopLevel(ctx, nested); !errors.Is(err, errNotGitRoot) || root != "" {
		t.Fatalf("nested directory must not select the parent repository: %q, %v", root, err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Skip(err)
	}
	if root, err := gitTopLevel(ctx, link); err != nil || root == "" {
		t.Fatalf("symlinked workspace root not recognized: %q, %v", root, err)
	}
	outside, err := os.MkdirTemp("", "git-top-level-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(outside) })
	if root, err := gitTopLevel(ctx, outside); !errors.Is(err, errNotGitRoot) || root != "" {
		t.Fatalf("directory outside any repository must not select one: %q, %v", root, err)
	}
}

func TestVersionAndHelp(t *testing.T) {
	h := newCLIHarness(t)
	if got := h.invoke("version"); got.code != 0 || strings.TrimSpace(got.stdout) != version {
		t.Fatalf("version = %+v", got)
	}
	help := h.invoke("help")
	if help.code != 0 || !strings.Contains(help.stdout, "usage:") {
		t.Fatalf("help = %+v", help)
	}
	for _, flag := range []string{
		"--sandbox", "--image", "--memory", "--pids-limit", "--nano-cpus",
		"--network", "--timeout", "--timeout-action", "--idle-timeout",
		"--idle-action", "--exec-timeout", "--rm", "--domain", "--api-key",
	} {
		if !strings.Contains(help.stdout, flag) {
			t.Errorf("help does not document %s", flag)
		}
	}
	if !strings.Contains(help.stdout, "global flags (before the command):") {
		t.Errorf("help must document global flag placement: %s", help.stdout)
	}
	if got := h.invoke("nonsense"); got.code != 2 {
		t.Fatalf("unknown command = %+v", got)
	}
}

func TestRunPrintsStatusLinesAndStreamsOutput(t *testing.T) {
	h := newCLIHarness(t)
	h.be.Programs["echo"] = func(_ context.Context, args []string) (string, string, int) {
		return strings.Join(args, " ") + "\n", "", 0
	}

	got := h.invoke("run", "--", "echo", "hello")
	if got.code != 0 {
		t.Fatalf("run = %+v", got)
	}
	if got.stdout != "hello\n" {
		t.Errorf("stdout = %q, want only command output", got.stdout)
	}
	if !strings.Contains(got.stderr, "sandbox: sbx_") ||
		!strings.Contains(got.stderr, "(created; remove with: execletctl kill sbx_") {
		t.Errorf("missing sandbox status line: %q", got.stderr)
	}
	if !strings.Contains(got.stderr, "execution: exe_") {
		t.Errorf("missing execution line: %q", got.stderr)
	}
	if !strings.Contains(got.stderr, "completed (exited), exit 0") {
		t.Errorf("missing final status line: %q", got.stderr)
	}
}

func TestRunWithExistingSandboxPrintsBareID(t *testing.T) {
	h := newCLIHarness(t)
	h.be.Programs["true"] = func(context.Context, []string) (string, string, int) { return "", "", 0 }
	sb, err := h.be.Create(context.Background(), daemon.ContainerSpec{Image: "alpine:3.20", MemoryMB: 64})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	_ = sb

	created := h.invoke("run", "--", "true")
	if created.code != 0 {
		t.Fatalf("create run = %+v", created)
	}
	id := firstSandboxID(t, created.stderr)

	got := h.invoke("run", "--sandbox", id, "--", "true")
	if got.code != 0 {
		t.Fatalf("run = %+v", got)
	}
	if !strings.Contains(got.stderr, "sandbox: "+id+"\n") {
		t.Errorf("existing sandbox line = %q", got.stderr)
	}
	if strings.Contains(got.stderr, "(created") {
		t.Errorf("an existing sandbox was reported as created: %q", got.stderr)
	}
}

func firstSandboxID(t *testing.T, stderr string) string {
	t.Helper()
	for _, line := range strings.Split(stderr, "\n") {
		if id, ok := strings.CutPrefix(line, "sandbox: "); ok {
			id, _, _ = strings.Cut(id, " ")
			return id
		}
	}
	t.Fatalf("no sandbox line in %q", stderr)
	return ""
}

func TestRunExitCodesAndHints(t *testing.T) {
	cases := []struct {
		name   string
		code   int
		want   int
		hint   string
		reason string
	}{
		{name: "exit 1 passes through", code: 1, want: 1},
		{name: "exit 42 passes through", code: 42, want: 42},
		{name: "exit 125 passes through", code: 125, want: 125},
		{name: "exit 126 collapses", code: 126, want: 1},
		{name: "exit 127 collapses", code: 127, want: 1},
		{name: "exit 137 is not a command code", code: 137, want: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newCLIHarness(t)
			code := tc.code
			h.be.Programs["exit"] = func(context.Context, []string) (string, string, int) { return "", "", code }

			got := h.invoke("run", "--", "exit")
			if got.code != tc.want {
				t.Fatalf("exit code = %d, want %d (stderr %q)", got.code, tc.want, got.stderr)
			}
		})
	}
}

func TestRunOOMAndTimeoutHints(t *testing.T) {
	h := newCLIHarness(t)
	h.be.Streamers["oom"] = func(_ context.Context, _ func([]byte, []byte) error) int {
		return 137
	}
	if hintFor(&fakeOOM{}) != "increase --memory or reduce the command's memory use" {
		t.Error("oom hint is missing")
	}
	if hintFor(&fakeTimeout{}) != "increase --timeout or --exec-timeout" {
		t.Error("timeout hint is missing")
	}
	if hintFor(&fakeEvicted{}) != "the container was stopped outside execletd" {
		t.Error("evicted hint is missing")
	}
	if hintFor(&fakeBusy{}) != "wait for the running execution or cancel it" {
		t.Error("busy hint is missing")
	}
	if hintFor(&fakeAuth{}) != "set a valid SANDBOX_API_KEY or --api-key" {
		t.Error("auth hint is missing")
	}
	if hintFor(&fakeNotFound{}) != "check the sandbox and execution IDs" {
		t.Error("404 hint is missing")
	}
}

func TestRunCreationFlagsWithSandboxAreRejected(t *testing.T) {
	h := newCLIHarness(t)
	got := h.invoke("run", "--sandbox", "sbx_1", "--memory", "64", "--", "true")
	if got.code != 1 {
		t.Fatalf("exit = %d, want 1", got.code)
	}
	if !strings.Contains(got.stderr, "cannot be combined with --sandbox") {
		t.Errorf("stderr = %q", got.stderr)
	}
}

func TestRunWithoutCommand(t *testing.T) {
	h := newCLIHarness(t)
	if got := h.invoke("run"); got.code != 2 {
		t.Fatalf("exit = %d, want 2", got.code)
	}
}

func TestRunCodeShorthand(t *testing.T) {
	h := newCLIHarness(t)
	var got []string
	h.be.Programs["python3"] = func(_ context.Context, args []string) (string, string, int) {
		got = args
		return "ok\n", "", 0
	}
	res := h.invoke("run", "--", "code", "print(1)")
	if res.code != 0 {
		t.Fatalf("run = %+v", res)
	}
	if len(got) != 2 || got[0] != "-c" || got[1] != "print(1)" {
		t.Errorf("argv = %v, want [-c print(1)]", got)
	}
}

func TestRunRemoveKillsSandbox(t *testing.T) {
	h := newCLIHarness(t)
	h.be.Programs["true"] = func(context.Context, []string) (string, string, int) { return "", "", 0 }

	got := h.invoke("run", "--rm", "--", "true")
	if got.code != 0 {
		t.Fatalf("run = %+v", got)
	}
	id := firstSandboxID(t, got.stderr)
	list := h.invoke("list")
	if strings.Contains(list.stdout, id) {
		line := ""
		for _, l := range strings.Split(list.stdout, "\n") {
			if strings.HasPrefix(l, id+" ") {
				line = l
			}
		}
		if !strings.Contains(line, " killed ") {
			t.Errorf("sandbox %s survived --rm: %q", id, line)
		}
	}
}

func TestListAndLifecycle(t *testing.T) {
	h := newCLIHarness(t)
	h.be.Programs["true"] = func(context.Context, []string) (string, string, int) { return "", "", 0 }
	runResult := h.invoke("run", "--", "true")
	id := firstSandboxID(t, runResult.stderr)

	list := h.invoke("list")
	if list.code != 0 || !strings.Contains(list.stdout, id+" running") {
		t.Fatalf("list = %+v", list)
	}

	for _, step := range []struct {
		command string
		state   string
	}{
		{"pause", "paused"},
		{"resume", "running"},
		{"kill", "killed"},
	} {
		got := h.invoke(step.command, id)
		if got.code != 0 {
			t.Fatalf("%s = %+v", step.command, got)
		}
		if !strings.Contains(got.stdout, id+" "+step.state) {
			t.Errorf("%s printed %q, want state %s", step.command, got.stdout, step.state)
		}
	}
}

func TestInspect(t *testing.T) {
	h := newCLIHarness(t)
	runResult := h.invoke("run", "--pids-limit", "256", "--nano-cpus", "500000000", "--network", "none", "--", "echo", "x")
	id := firstSandboxID(t, runResult.stderr)
	got := h.invoke("inspect", id)
	if got.code != 0 || !strings.Contains(got.stdout, "id: "+id) ||
		!strings.Contains(got.stdout, "state: running") ||
		!strings.Contains(got.stdout, "pids_limit: 256\n") ||
		!strings.Contains(got.stdout, "nano_cpus: 500000000\n") ||
		!strings.Contains(got.stdout, "network: none\n") {
		t.Fatalf("inspect = %+v", got)
	}
}

func TestRunAndFilesListPreserveMetadataAndTruncation(t *testing.T) {
	h := newCLIHarness(t)
	h.be.Programs["loud"] = func(_ context.Context, _ []string) (string, string, int) {
		return strings.Repeat("a", daemon.MaxOutputBytes+128), "", 0
	}
	got := h.invoke("run", "--", "loud")
	if got.code != 0 {
		t.Fatalf("run = %+v", got)
	}
	if !strings.Contains(got.stderr, "execletctl: output truncated") {
		t.Errorf("run stderr missing truncation notice: %q", got.stderr)
	}

	id := firstSandboxID(t, got.stderr)
	execID := ""
	for _, line := range strings.Split(got.stderr, "\n") {
		if v, ok := strings.CutPrefix(line, "execution: "); ok {
			execID = v
		}
	}
	logsRes := h.invoke("logs", id, execID)
	if !strings.Contains(logsRes.stderr, "execletctl: output truncated") {
		t.Errorf("logs stderr missing truncation notice: %q", logsRes.stderr)
	}

	if _, err := h.be.WriteFile(context.Background(), h.be.IDs()[0], "/work/hello.txt", []byte("hi")); err != nil {
		t.Fatal(err)
	}
	listed := h.invoke("files", "list", id, "/work")
	if listed.code != 0 {
		t.Fatalf("files list = %+v", listed)
	}
	var page struct {
		Entries []map[string]any `json:"entries"`
	}
	if err := json.Unmarshal([]byte(listed.stdout), &page); err != nil || len(page.Entries) != 1 {
		t.Fatalf("parse files list %q: %v", listed.stdout, err)
	}
	if page.Entries[0]["type"] != "file" {
		t.Fatalf("files list dropped entry type metadata: %+v", page.Entries[0])
	}
}

func TestLogs(t *testing.T) {
	h := newCLIHarness(t)
	h.be.Programs["echo"] = func(_ context.Context, args []string) (string, string, int) {
		return strings.Join(args, " ") + "\n", "warning\n", 0
	}
	runResult := h.invoke("run", "--", "echo", "logged")
	execID := ""
	for _, line := range strings.Split(runResult.stderr, "\n") {
		if id, ok := strings.CutPrefix(line, "execution: "); ok {
			execID = id
		}
	}
	if execID == "" {
		t.Fatalf("no execution line in %q", runResult.stderr)
	}
	id := firstSandboxID(t, runResult.stderr)

	got := h.invoke("logs", id, execID)
	if got.code != 0 {
		t.Fatalf("logs = %+v", got)
	}
	if got.stdout != "logged\n" {
		t.Errorf("logs stdout = %q", got.stdout)
	}
	if !strings.Contains(got.stderr, "warning") {
		t.Errorf("logs stderr = %q", got.stderr)
	}
}

func TestAuthErrorPrintsHint(t *testing.T) {
	be := membackend.New()
	store := daemon.New(be)
	srv := httptest.NewServer(daemon.NewHandler(store, "test").WithAPIKey("secret"))
	t.Cleanup(srv.Close)

	var out, errOut bytes.Buffer
	code := run([]string{"--domain", srv.URL, "list"}, &out, &errOut)
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), "hint: set a valid SANDBOX_API_KEY or --api-key") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

func TestConnectionRefusedHint(t *testing.T) {
	var out, errOut bytes.Buffer
	code := run([]string{"--domain", "http://127.0.0.1:1", "list"}, &out, &errOut)
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), "hint: start execletd or set SANDBOX_DOMAIN") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

type fakeOOM struct{}

func (*fakeOOM) Error() string { return "oom" }

func (e *fakeOOM) Is(target error) bool {
	return target.Error() == "sandbox: killed by the kernel OOM killer"
}

type fakeTimeout struct{}

func (*fakeTimeout) Error() string { return "timeout" }

func (e *fakeTimeout) Is(target error) bool {
	return target.Error() == "sandbox: execution timed out"
}

type fakeEvicted struct{}

func (*fakeEvicted) Error() string { return "evicted" }

func (e *fakeEvicted) Is(target error) bool {
	return target.Error() == "sandbox: container was stopped externally"
}

type fakeBusy struct{}

func (*fakeBusy) Error() string { return "busy" }

func (e *fakeBusy) Is(target error) bool {
	return target.Error() == "sandbox: another execution is running"
}

type fakeAuth struct{}

func (*fakeAuth) Error() string { return "unauthorized" }

func (e *fakeAuth) Is(target error) bool { return target.Error() == "sandbox: unauthorized" }

type fakeNotFound struct{}

func (*fakeNotFound) Error() string { return "not found" }

func (e *fakeNotFound) Is(target error) bool { return target.Error() == "sandbox: not found" }

var _ = json.Marshal

func TestRunForwardsExplicitZeroTimeouts(t *testing.T) {
	rf := &runFlags{given: map[string]bool{}}
	if req := rf.createRequest(); req.TimeoutSeconds != nil || req.IdleTimeoutSeconds != nil {
		t.Fatalf("unset flags produced timeouts: %+v", req)
	}

	rf.timeout = 0
	rf.idleTimeout = 0
	rf.given["timeout"] = true
	rf.given["idle-timeout"] = true
	req := rf.createRequest()
	if req.TimeoutSeconds == nil || *req.TimeoutSeconds != 0 {
		t.Fatalf("--timeout 0 was dropped: %+v", req.TimeoutSeconds)
	}
	if req.IdleTimeoutSeconds == nil || *req.IdleTimeoutSeconds != 0 {
		t.Fatalf("--idle-timeout 0 was dropped: %+v", req.IdleTimeoutSeconds)
	}
}

func TestRunRejectsNegativeTimeouts(t *testing.T) {
	for _, value := range []string{"-1", "-5"} {
		for _, flagName := range []string{"--timeout", "--idle-timeout", "--memory", "--nano-cpus"} {
			h := newCLIHarness(t)
			got := h.invoke("run", flagName, value, "--", "true")
			if got.code != 2 {
				t.Errorf("run with %s %s = %+v, want usage error", flagName, value, got)
			}
			if !strings.Contains(got.stderr, "must not be negative") {
				t.Errorf("%s %s stderr = %q", flagName, value, got.stderr)
			}
		}
	}
}

func TestRunRejectsBadResourceFlags(t *testing.T) {
	cases := []struct {
		name   string
		args   []string
		stderr string
	}{
		{"zero pids", []string{"--pids-limit", "0"}, "must be positive"},
		{"unknown network", []string{"--network", "host"}, "bridge"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newCLIHarness(t)
			args := append(append([]string{"run"}, tc.args...), "--", "true")
			got := h.invoke(args...)
			if got.code != 2 {
				t.Fatalf("run = %+v, want usage error", got)
			}
			if !strings.Contains(got.stderr, tc.stderr) {
				t.Errorf("stderr = %q, want %q in it", got.stderr, tc.stderr)
			}
		})
	}
}

func TestRunWithZeroTimeoutCreatesAnUndeadlinedSandbox(t *testing.T) {
	h := newCLIHarness(t)
	h.be.Programs["true"] = func(context.Context, []string) (string, string, int) { return "", "", 0 }

	got := h.invoke("run", "--timeout", "0", "--", "true")
	if got.code != 0 {
		t.Fatalf("run = %+v", got)
	}

	list := h.invoke("list")
	if list.code != 0 {
		t.Fatalf("list = %+v", list)
	}
	id := firstSandboxID(t, got.stderr)
	inspect := h.invoke("inspect", id)
	if inspect.code != 0 {
		t.Fatalf("inspect = %+v", inspect)
	}
	if !strings.Contains(inspect.stdout, "timeout_seconds: 0\n") {
		t.Errorf("inspect output does not report timeout_seconds 0: %q", inspect.stdout)
	}
	if !strings.Contains(inspect.stdout, "expires_at: null\n") {
		t.Errorf("inspect output reports a deadline for an undeadlined sandbox: %q", inspect.stdout)
	}
}
