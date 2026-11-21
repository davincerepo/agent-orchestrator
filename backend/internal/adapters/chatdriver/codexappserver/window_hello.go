package codexappserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	codexagent "github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/codex"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	aoprocess "github.com/aoagents/agent-orchestrator/backend/internal/process"
)

const windowEventLimit = 64 << 10
const windowOutputLimit = 1 << 20

var errWindowOutputLimit = errors.New("Codex window hello output limit")

type windowProcess interface {
	Start() error
	Wait() error
}

type windowCommandFunc func(context.Context, string, string, []string, []string, io.Writer, io.Writer) windowProcess

func newWindowCommand(ctx context.Context, bin, dir string, env, args []string, stdout, stderr io.Writer) windowProcess {
	cmd := aoprocess.CommandContext(ctx, bin, args...)
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, env, stdout, stderr
	return boundWindowCleanup(cmd)
}

type windowExec struct {
	cmd                   *exec.Cmd
	cancelling, cancelled chan struct{}
}

func boundWindowCleanup(cmd *exec.Cmd) *windowExec {
	aoprocess.ConfigureTreeCancellation(cmd)
	cmd.WaitDelay = 5 * time.Second
	p := &windowExec{cmd: cmd, cancelling: make(chan struct{}), cancelled: make(chan struct{})}
	treeCancel := cmd.Cancel
	cmd.Cancel = func() error {
		close(p.cancelling)
		// Tree cancellation (bounded by internal/process) and WaitDelay share
		// the same five seconds rather than running two budgets sequentially.
		go func() { _ = treeCancel(); close(p.cancelled) }()
		return nil
	}
	return p
}

func (p *windowExec) Start() error { return p.cmd.Start() }
func (p *windowExec) Wait() error {
	err := p.cmd.Wait()
	select {
	case <-p.cancelling:
		<-p.cancelled
	default:
	}
	return err
}

func windowHelloArgs(dir string) []string {
	return []string{"-c", `cli_auth_credentials_store="file"`, "exec", "--ephemeral", "--ignore-user-config", "--ignore-rules", "--skip-git-repo-check", "--sandbox", "read-only", "--json", "-C", dir, "--", "hello"}
}

func windowAccountArgs() []string {
	return []string{"-c", `cli_auth_credentials_store="file"`, "--ignore-user-config", "--ignore-rules", "app-server"}
}

// windowHelloEnv is an allowlist, including case-insensitive Windows names.
// Credentials, provider/model/config overrides and runtime injection never pass.
func windowHelloEnv(inherited []string, home string) []string {
	allowed := map[string]bool{}
	for _, key := range strings.Fields("SYSTEMROOT WINDIR COMSPEC SYSTEMDRIVE USERPROFILE HOMEDRIVE HOMEPATH HOME TEMP TMP TMPDIR PATH PATHEXT LANG LC_ALL LC_CTYPE HTTP_PROXY HTTPS_PROXY ALL_PROXY NO_PROXY SSL_CERT_FILE SSL_CERT_DIR REQUESTS_CA_BUNDLE CURL_CA_BUNDLE") {
		allowed[key] = true
	}
	result := make([]string, 0, len(allowed)+1)
	seen := map[string]bool{}
	for _, entry := range inherited {
		key, _, ok := strings.Cut(entry, "=")
		upper := strings.ToUpper(key)
		if ok && allowed[upper] && !seen[upper] {
			result = append(result, entry)
			seen[upper] = true
		}
	}
	return append(result, "CODEX_HOME="+home)
}

type windowHelloNative struct {
	factory  *AccountFactory
	bin, dir string
	env      []string
	command  windowCommandFunc
}

var _ ports.CodexWindowHelloFactory = (*AccountFactory)(nil)

// PrepareWindowHello pins only AO's managed native executable. Help probes
// parse the exact isolated surfaces without starting a model or quota request.
func (f *AccountFactory) PrepareWindowHello(ctx context.Context, account ports.CodexAccountContext, dir string) (ports.CodexWindowHelloNative, string) {
	if !account.Managed || !filepath.IsAbs(account.Home) || !filepath.IsAbs(dir) {
		return nil, "account_not_ready"
	}
	info, err := os.Lstat(account.Home)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !managedHomePrivate(account.Home, info) {
		return nil, "account_not_ready"
	}
	resolve := f.windowResolve
	if resolve == nil {
		resolve = codexagent.ResolveManagedCodexBinary
	}
	bin, err := resolve(ctx)
	if err != nil || !filepath.IsAbs(bin) {
		return nil, "managed_binary_unavailable"
	}
	command := f.windowCommand
	if command == nil {
		command = newWindowCommand
	}
	n := &windowHelloNative{factory: f, bin: bin, dir: dir, env: windowHelloEnv(os.Environ(), account.Home), command: command}
	execArgs := windowHelloArgs(dir)
	for _, args := range [][]string{
		append(execArgs[:len(execArgs)-2], "--help"),
		append(windowAccountArgs(), "--help"),
	} {
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		budget := &windowOutputBudget{cancel: cancel}
		cmd := command(probeCtx, bin, dir, n.env, args, &windowDiscard{budget: budget}, &windowDiscard{budget: budget})
		err := cmd.Start()
		if err == nil {
			err = cmd.Wait()
		}
		ctxErr := probeCtx.Err()
		cancel()
		if err != nil || ctxErr != nil || budget.exceededLimit() {
			var exit *exec.ExitError
			if errors.As(err, &exit) && ctxErr == nil && !budget.exceededLimit() {
				return nil, "native_surface_unsupported"
			}
			return nil, "native_surface_unknown"
		}
	}
	return n, ""
}

func (n *windowHelloNative) ReadCapacity(ctx context.Context) (ports.CodexCapacityObservation, error) {
	readCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	spawn := n.factory.windowSpawn
	if spawn == nil {
		spawn = spawnWindowAccountServer
	}
	proc, err := spawn(readCtx, n.bin, n.dir, n.env, windowAccountArgs())
	if err != nil {
		return ports.CodexCapacityObservation{}, ports.ErrCodexCapacityProviderUnavailable
	}
	client := &accountClient{proc: proc, log: slog.New(slog.DiscardHandler), events: make(chan ports.CodexAccountEvent, 16), done: make(chan struct{})}
	defer client.Close()
	reader := &windowBoundedReader{reader: proc.stdout, budget: &windowOutputBudget{cancel: cancel}}
	client.conn = newConn(proc.stdin, reader, client.log, func(context.Context, serverRequest) (any, error) { return nil, errors.New("unsupported request") })
	if err := initializeConnection(readCtx, client.conn); err != nil {
		return ports.CodexCapacityObservation{}, ports.ErrCodexCapacityProviderUnavailable
	}
	go client.pump()
	observation, readErr := client.ReadCapacity(readCtx)
	closeErr := client.Close()
	if readErr != nil {
		return ports.CodexCapacityObservation{}, readErr
	}
	if closeErr != nil || readCtx.Err() != nil {
		return ports.CodexCapacityObservation{}, ports.ErrCodexCapacityProviderUnavailable
	}
	return observation, nil
}

func (n *windowHelloNative) Hello(ctx context.Context, admit func() error, started func()) (string, error) {
	execCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	budget := &windowOutputBudget{cancel: cancel}
	output := &windowEvents{budget: budget}
	cmd := n.command(execCtx, n.bin, n.dir, n.env, windowHelloArgs(n.dir), output, &windowDiscard{budget: budget})
	if err := admit(); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "process_start_failed", nil
	}
	started()
	err := cmd.Wait()
	output.finish()
	if budget.exceededLimit() {
		return "output_limit_exceeded", nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil || output.failed {
		return "native_send_failed", nil
	}
	if output.invalid || output.completed != 1 {
		return "native_result_unknown", nil
	}
	return "hello_completed", nil
}

func (*windowHelloNative) Close() error { return nil }

func spawnWindowAccountServer(ctx context.Context, bin, dir string, env, args []string) (*process, error) {
	childCtx, cancel := context.WithCancel(ctx)
	cmd := aoprocess.CommandContext(childCtx, bin, args...)
	cmd.Dir, cmd.Env = dir, env
	p := boundWindowCleanup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	budget := &windowOutputBudget{cancel: cancel}
	cmd.Stderr = &windowDiscard{budget: budget}
	if err := p.Start(); err != nil {
		cancel()
		return nil, err
	}
	var once sync.Once
	return &process{stdin: stdin, stdout: &windowBoundedReader{reader: stdout, budget: budget}, stop: func() error {
		once.Do(func() { cancel(); _ = stdin.Close(); _ = p.Wait() })
		if budget.exceededLimit() {
			return errWindowOutputLimit
		}
		return nil
	}}, nil
}

type windowOutputBudget struct {
	mu       sync.Mutex
	total    int
	exceeded bool
	cancel   context.CancelFunc
}

func (b *windowOutputBudget) exceededLimit() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.exceeded
}

func (b *windowOutputBudget) add(count int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.total += count
	if b.exceeded || b.total > windowOutputLimit {
		b.exceeded = true
		b.cancel()
		return errWindowOutputLimit
	}
	return nil
}

type windowDiscard struct{ budget *windowOutputBudget }

func (w *windowDiscard) Write(p []byte) (int, error) {
	if err := w.budget.add(len(p)); err != nil {
		return 0, err
	}
	return len(p), nil
}

type windowBoundedReader struct {
	reader io.Reader
	budget *windowOutputBudget
	line   int
}

func (r *windowBoundedReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if limitErr := r.budget.add(n); limitErr != nil {
		return 0, limitErr
	}
	for _, c := range p[:n] {
		if c == '\n' {
			r.line = 0
		} else {
			r.line++
		}
		if r.line > windowEventLimit {
			_ = r.budget.add(windowOutputLimit + 1)
			return 0, errWindowOutputLimit
		}
	}
	return n, err
}

type windowEvents struct {
	budget          *windowOutputBudget
	line            []byte
	completed       int
	failed, invalid bool
}

func (w *windowEvents) Write(p []byte) (int, error) {
	if err := w.budget.add(len(p)); err != nil {
		return 0, err
	}
	for _, c := range p {
		if c == '\n' {
			w.event()
			continue
		}
		if len(w.line) >= windowEventLimit {
			_ = w.budget.add(windowOutputLimit + 1)
			return 0, errWindowOutputLimit
		}
		w.line = append(w.line, c)
	}
	return len(p), nil
}
func (w *windowEvents) finish() {
	if len(w.line) > 0 {
		w.event()
	}
}
func (w *windowEvents) event() {
	var event struct {
		Type string `json:"type"`
		Item struct {
			Type string `json:"type"`
		} `json:"item"`
	}
	if len(w.line) == 0 || json.Unmarshal(w.line, &event) != nil || event.Type == "" {
		w.invalid = true
	} else {
		switch event.Type {
		case "turn.completed":
			w.completed++
		case "turn.failed", "error":
			w.failed = true
		}
		if event.Item.Type == "error" {
			w.failed = true
		}
	}
	w.line = w.line[:0]
}
