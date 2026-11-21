package codexappserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type fakeWindowProcess struct{ start, wait func() error }

func (p fakeWindowProcess) Start() error {
	if p.start != nil {
		return p.start()
	}
	return nil
}
func (p fakeWindowProcess) Wait() error {
	if p.wait != nil {
		return p.wait()
	}
	return nil
}

func nativeWindowFixture(t *testing.T) (*AccountFactory, ports.CodexAccountContext, string) {
	t.Helper()
	home, dir := t.TempDir(), t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	protectManagedHomeForTest(t, home)
	f := NewAccountFactoryWithResolver(func(context.Context) (string, error) { t.Fatal("ordinary resolver must not run"); return "", nil }, nil)
	f.windowResolve = func(context.Context) (string, error) { return filepath.Join(dir, "managed-codex.exe"), nil }
	f.windowCommand = func(context.Context, string, string, []string, []string, io.Writer, io.Writer) windowProcess {
		return fakeWindowProcess{}
	}
	return f, ports.CodexAccountContext{Home: home, Managed: true}, dir
}

func TestWindowHelloNativeFixedExecutionAndIsolation(t *testing.T) {
	f, account, dir := nativeWindowFixture(t)
	t.Setenv("OPENAI_API_KEY", "secret-key")
	t.Setenv("OPENAI_BASE_URL", "https://untrusted.invalid")
	t.Setenv("NODE_OPTIONS", "--require injection")
	t.Setenv("CODEX_HOME", "untrusted")
	var commands [][]string
	f.windowCommand = func(_ context.Context, bin, workdir string, env, args []string, stdout, stderr io.Writer) windowProcess {
		if bin != filepath.Join(dir, "managed-codex.exe") || workdir != dir {
			t.Fatal("binary or workspace escaped")
		}
		if !slices.Contains(env, "CODEX_HOME="+account.Home) {
			t.Fatal("missing private context")
		}
		for _, v := range env {
			if strings.Contains(v, "secret-key") || strings.Contains(v, "untrusted") || strings.Contains(v, "injection") {
				t.Fatal("inherited override leaked")
			}
		}
		commands = append(commands, slices.Clone(args))
		return fakeWindowProcess{wait: func() error {
			if args[len(args)-1] == "--help" {
				return nil
			}
			_, _ = io.WriteString(stderr, "private provider text")
			_, err := io.WriteString(stdout, "{\"type\":\"thread.started\"}\n{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"private reply\"}}\n{\"type\":\"turn.completed\"}\n")
			return err
		}}
	}
	n, reason := f.PrepareWindowHello(context.Background(), account, dir)
	if reason != "" {
		t.Fatal(reason)
	}
	defer n.Close()
	admitted, started := 0, 0
	reason, err := n.Hello(context.Background(), func() error { admitted++; return nil }, func() { started++ })
	if reason != "hello_completed" || err != nil || admitted != 1 || started != 1 {
		t.Fatalf("reason=%s err=%v", reason, err)
	}
	want := []string{"-c", `cli_auth_credentials_store="file"`, "exec", "--ephemeral", "--ignore-user-config", "--ignore-rules", "--skip-git-repo-check", "--sandbox", "read-only", "--json", "-C", dir, "--", "hello"}
	if len(commands) != 3 || !slices.Equal(commands[2], want) || commands[0][len(commands[0])-1] != "--help" || !slices.Equal(commands[1], append(windowAccountArgs(), "--help")) {
		t.Fatalf("argv=%#v", commands)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatal("workspace was not empty")
	}
}

func TestWindowHelloEnvironmentAllowlist(t *testing.T) {
	in := []string{"Path=runtime", "PATH=duplicate", "HOME=os-home", "HTTPS_PROXY=transport", "SSL_CERT_FILE=trust", "codex_home=wrong", "OpenAI_Api_Key=secret", "CODEX_MODEL=model", "AO_SESSION_ID=session", "NODE_OPTIONS=inject", "LD_PRELOAD=inject", "PYTHONPATH=inject", "BASH_ENV=inject"}
	out := windowHelloEnv(in, "private")
	want := []string{"Path=runtime", "HOME=os-home", "HTTPS_PROXY=transport", "SSL_CERT_FILE=trust", "CODEX_HOME=private"}
	if !slices.Equal(out, want) {
		t.Fatalf("env=%#v", out)
	}
}

func TestWindowHelloCommandUsesTreeCancellationAndCleanupBudget(t *testing.T) {
	p := newWindowCommand(context.Background(), "fixture-binary", "fixture-dir", []string{"CODEX_HOME=fixture"}, []string{"fixed"}, io.Discard, io.Discard).(*windowExec)
	if p.cmd.Cancel == nil || p.cmd.WaitDelay != 5*time.Second || p.cmd.Dir != "fixture-dir" || !slices.Equal(p.cmd.Env, []string{"CODEX_HOME=fixture"}) {
		t.Fatal("process isolation or cancellation configuration changed")
	}
}

func TestWindowHelloNativeSurfaceFailures(t *testing.T) {
	for _, tc := range []struct {
		name, reason                  string
		resolveErr, startErr, waitErr error
	}{
		{"missing managed", "managed_binary_unavailable", errors.New("secret path"), nil, nil},
		{"probe cannot start", "native_surface_unknown", nil, errors.New("secret path"), nil},
		{"unsupported flags", "native_surface_unsupported", nil, nil, &exec.ExitError{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, account, dir := nativeWindowFixture(t)
			if tc.resolveErr != nil {
				f.windowResolve = func(context.Context) (string, error) { return "", tc.resolveErr }
			}
			f.windowCommand = func(context.Context, string, string, []string, []string, io.Writer, io.Writer) windowProcess {
				return fakeWindowProcess{start: func() error { return tc.startErr }, wait: func() error { return tc.waitErr }}
			}
			n, reason := f.PrepareWindowHello(context.Background(), account, dir)
			if n != nil || reason != tc.reason {
				t.Fatalf("reason=%s", reason)
			}
		})
	}
}

func TestWindowHelloNativeDispatchAndOutput(t *testing.T) {
	for _, tc := range []struct {
		name, output, reason string
		startErr, waitErr    error
		admission            bool
	}{
		{"start failed", "", "process_start_failed", errors.New("secret"), nil, true},
		{"nonzero", "{\"type\":\"turn.completed\"}\n", "native_send_failed", nil, errors.New("secret"), true},
		{"missing terminal", "{\"type\":\"item.completed\"}\n", "native_result_unknown", nil, nil, true},
		{"failed plus completed", "{\"type\":\"turn.failed\",\"error\":{\"message\":\"secret\"}}\n{\"type\":\"turn.completed\"}\n", "native_send_failed", nil, nil, true},
		{"error plus completed", "{\"type\":\"error\"}\n{\"type\":\"turn.completed\"}\n", "native_send_failed", nil, nil, true},
		{"invalid json", "secret\n{\"type\":\"turn.completed\"}\n", "native_result_unknown", nil, nil, true},
		{"duplicate completion", "{\"type\":\"turn.completed\"}\n{\"type\":\"turn.completed\"}\n", "native_result_unknown", nil, nil, true},
		{"large event", strings.Repeat("x", windowEventLimit+1), "output_limit_exceeded", nil, nil, true},
		{"large total", strings.Repeat("{\"type\":\"item.completed\"}\n", 50000), "output_limit_exceeded", nil, nil, true},
		{"admission failed", "", "", nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, account, dir := nativeWindowFixture(t)
			n, reason := f.PrepareWindowHello(context.Background(), account, dir)
			if reason != "" {
				t.Fatal(reason)
			}
			starts := 0
			n.(*windowHelloNative).command = func(_ context.Context, _, _ string, _, _ []string, stdout, _ io.Writer) windowProcess {
				return fakeWindowProcess{start: func() error { return tc.startErr }, wait: func() error { _, _ = io.WriteString(stdout, tc.output); return tc.waitErr }}
			}
			denied := errors.New("denied")
			reason, err := n.Hello(context.Background(), func() error {
				if !tc.admission {
					return denied
				}
				return nil
			}, func() { starts++ })
			if reason != tc.reason || (!tc.admission && !errors.Is(err, denied)) {
				t.Fatalf("reason=%s err=%v", reason, err)
			}
			want := 1
			if !tc.admission || tc.startErr != nil {
				want = 0
			}
			if starts != want {
				t.Fatalf("starts=%d", starts)
			}
		})
	}
}

func TestWindowHelloNativeCancellation(t *testing.T) {
	f, account, dir := nativeWindowFixture(t)
	n, reason := f.PrepareWindowHello(context.Background(), account, dir)
	if reason != "" {
		t.Fatal(reason)
	}
	n.(*windowHelloNative).command = func(ctx context.Context, _, _ string, _, _ []string, _, _ io.Writer) windowProcess {
		return fakeWindowProcess{wait: func() error { <-ctx.Done(); return ctx.Err() }}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	starts := 0
	_, err := n.Hello(ctx, func() error { return nil }, func() { starts++ })
	if !errors.Is(err, context.DeadlineExceeded) || starts != 1 {
		t.Fatalf("err=%v starts=%d", err, starts)
	}
}

func TestWindowHelloDirectRPCUsesIsolatedSurface(t *testing.T) {
	f, account, dir := nativeWindowFixture(t)
	serverReads, clientWrites := io.Pipe()
	clientReads, serverWrites := io.Pipe()
	f.windowSpawn = func(_ context.Context, bin, workdir string, env, args []string) (*process, error) {
		if bin != filepath.Join(dir, "managed-codex.exe") || workdir != dir || !slices.Equal(args, windowAccountArgs()) || !slices.Contains(env, "CODEX_HOME="+account.Home) {
			t.Fatal("RPC escaped isolation")
		}
		return &process{stdin: clientWrites, stdout: clientReads, stop: func() error {
			_ = serverReads.Close()
			_ = clientWrites.Close()
			_ = clientReads.Close()
			return serverWrites.Close()
		}}, nil
	}
	go serveAccountTestProtocol(serverReads, serverWrites, map[string]any{"initialize": map[string]any{}, "account/rateLimits/read": map[string]any{"rateLimits": map[string]any{"limitId": "codex", "primary": map[string]any{"usedPercent": 0, "windowDurationMins": 300, "resetsAt": 1}, "secondary": map[string]any{"usedPercent": 1, "windowDurationMins": 10080, "resetsAt": 4102444800}}}})
	n, reason := f.PrepareWindowHello(context.Background(), account, dir)
	if reason != "" {
		t.Fatal(reason)
	}
	o, err := n.ReadCapacity(context.Background())
	if err != nil || o.WindowHelloEvidence == nil || !o.WindowHelloEvidence.Complete || !o.WindowHelloEvidence.CanonicalGroup || o.Partial {
		t.Fatalf("observation=%+v err=%v", o, err)
	}
}

func TestWindowHelloCanonicalEvidence(t *testing.T) {
	const bucket = `{"limitId":"codex","primary":{"usedPercent":0,"windowDurationMins":300,"resetsAt":1},"secondary":{"usedPercent":1,"windowDurationMins":10080,"resetsAt":4102444800}}`
	for _, tc := range []struct {
		name, body          string
		canonical, complete bool
	}{
		{"default", `{"rateLimits":` + bucket + `}`, true, true},
		{"missing", `{}`, true, false},
		{"missing weekly", `{"rateLimits":{"limitId":"codex","primary":{"usedPercent":0}}}`, true, false},
		{"explicit other", `{"rateLimits":` + strings.Replace(bucket, `"codex"`, `"spark"`, 1) + `}`, false, true},
		{"duplicate", `{"rateLimits":` + bucket + `,"rateLimitsByLimitId":{"codex":` + bucket + `}}`, false, true},
		{"conflicting", `{"rateLimits":` + bucket + `,"rateLimitsByLimitId":{"codex":{"primary":null}}}`, false, true},
		{"disguised duplicate", `{"rateLimits":` + bucket + `,"rateLimitsByLimitId":{"other":` + bucket + `}}`, false, true},
		{"extra bucket", `{"rateLimits":` + bucket + `,"rateLimitsByLimitId":{"spark":{"limitId":"spark","primary":{"usedPercent":0}}}}`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wire capacityReadEnvelope
			if err := json.Unmarshal([]byte(tc.body), &wire); err != nil {
				t.Fatal(err)
			}
			e := capacityObservationFromEnvelope(wire, time.Now(), false).WindowHelloEvidence
			if e.CanonicalGroup != tc.canonical || e.Complete != tc.complete {
				t.Fatalf("evidence=%+v", e)
			}
		})
	}
}

func TestWindowHelloRPCOverflowCannotAuthorize(t *testing.T) {
	f, account, dir := nativeWindowFixture(t)
	serverReads, clientWrites := io.Pipe()
	clientReads, serverWrites := io.Pipe()
	f.windowSpawn = func(context.Context, string, string, []string, []string) (*process, error) {
		return &process{stdin: clientWrites, stdout: clientReads, stop: func() error {
			_ = serverReads.Close()
			_ = clientWrites.Close()
			_ = clientReads.Close()
			_ = serverWrites.Close()
			return errWindowOutputLimit
		}}, nil
	}
	go serveAccountTestProtocol(serverReads, serverWrites, map[string]any{
		"initialize": map[string]any{}, "account/rateLimits/read": map[string]any{"rateLimits": map[string]any{"limitId": "codex", "primary": map[string]any{"usedPercent": 0, "windowDurationMins": 300, "resetsAt": 1}, "secondary": map[string]any{"usedPercent": 1, "windowDurationMins": 10080, "resetsAt": 4102444800}}},
	})
	n, reason := f.PrepareWindowHello(context.Background(), account, dir)
	if reason != "" {
		t.Fatal(reason)
	}
	o, err := n.ReadCapacity(context.Background())
	if err == nil || o.WindowHelloEvidence != nil {
		t.Fatalf("overflow retained admission evidence: %+v err=%v", o, err)
	}
}

func TestWindowHelloRPCReaderBounds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &windowBoundedReader{reader: strings.NewReader(strings.Repeat("x", windowEventLimit+1)), budget: &windowOutputBudget{cancel: cancel}}
	_, err := io.Copy(io.Discard, r)
	if !errors.Is(err, errWindowOutputLimit) || ctx.Err() == nil {
		t.Fatal("RPC event overflow was not cancelled")
	}
}
