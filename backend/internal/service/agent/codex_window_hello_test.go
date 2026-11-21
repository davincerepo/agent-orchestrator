package agent

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/codexops"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type fakeWindowNative struct {
	observation           ports.CodexCapacityObservation
	readErr               error
	read                  func(context.Context) (ports.CodexCapacityObservation, error)
	hello                 func(context.Context, func() error, func()) (string, error)
	starts, reads, closes int
}

func (n *fakeWindowNative) ReadCapacity(ctx context.Context) (ports.CodexCapacityObservation, error) {
	n.reads++
	if n.read != nil {
		return n.read(ctx)
	}
	return n.observation, n.readErr
}
func (n *fakeWindowNative) Hello(ctx context.Context, admit func() error, started func()) (string, error) {
	onStarted := func() { n.starts++; started() }
	if n.hello != nil {
		return n.hello(ctx, admit, onStarted)
	}
	if err := admit(); err != nil {
		return "", err
	}
	onStarted()
	return "hello_completed", nil
}
func (n *fakeWindowNative) Close() error { n.closes++; return nil }

type fakeWindowFactory struct {
	fakeCodexAccountFactory
	native          *fakeWindowNative
	prepare         func(context.Context)
	reason, scratch string
	account         ports.CodexAccountContext
}

func (f *fakeWindowFactory) PrepareWindowHello(ctx context.Context, account ports.CodexAccountContext, dir string) (ports.CodexWindowHelloNative, string) {
	f.account, f.scratch = account, dir
	if f.prepare != nil {
		f.prepare(ctx)
	}
	if f.reason != "" {
		return nil, f.reason
	}
	return f.native, ""
}

func eligibleWindowQuota(at time.Time) ports.CodexCapacityObservation {
	fiveMins, weekMins := int64(300), int64(10080)
	past, future := at.Add(-time.Hour), at.Add(time.Hour)
	return ports.CodexCapacityObservation{
		Overall: &domain.CodexCapacityBucket{LimitID: "codex", Reached: domain.CodexCapacityNotReached,
			Primary:   &domain.CodexCapacityWindow{UsedPercent: 0, WindowDurationMinutes: &fiveMins, ResetsAt: &past},
			Secondary: &domain.CodexCapacityWindow{UsedPercent: 10, WindowDurationMinutes: &weekMins, ResetsAt: &future}},
		ObservedAt: at, WindowHelloEvidence: &ports.CodexWindowHelloEvidence{CanonicalGroup: true, Complete: true},
	}
}

func windowServiceFixture(t *testing.T) (*Service, *fakeWindowFactory, *atomic.Bool) {
	t.Helper()
	root := t.TempDir()
	f := &fakeWindowFactory{native: &fakeWindowNative{}}
	m := newCodexAccountManager(context.Background(), filepath.Join(root, "accounts"), "", "", filepath.Join(root, "global"), f, nil, codexops.NewGate())
	at := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return at }
	m.accountStoreReady = true
	setTestDeviceAccount(m, testCodexDeviceAccount{AccountID: "expected"})
	m.catalog.records["expected"] = codexAccountRecord{
		Snapshot: domain.CodexAccountSnapshot{ID: "expected", Status: domain.CodexAccountStatusValid, AuthMethod: domain.CodexAuthMethodChatGPT, Authentication: domain.AgentAuthenticationObservation{State: domain.AgentAuthenticationAuthorized}},
		Home:     filepath.Join(root, "saved"), ProviderAccountID: "provider-account", VerifiedAt: at,
	}
	identity := &atomic.Bool{}
	identity.Store(true)
	m.windowHelloIdentity = func(codexAccountRecord) bool { return identity.Load() }
	// State tests inject scratch admission separately from the production
	// filesystem policy, which is exercised by TestWindowHelloScratchPolicy.
	m.windowHelloScratch = func() (string, func(), error) {
		dir := t.TempDir()
		return dir, func() { _ = os.RemoveAll(dir) }, nil
	}
	f.native.observation = eligibleWindowQuota(at)
	return &Service{codexAccounts: m}, f, identity
}

func TestWindowHelloQuotaAdmission(t *testing.T) {
	tests := []struct {
		name            string
		change          func(*ports.CodexCapacityObservation, time.Time)
		outcome, reason string
	}{
		{"eligible", nil, "sent", "hello_completed"},
		{"swapped windows", func(o *ports.CodexCapacityObservation, _ time.Time) {
			o.Overall.Primary, o.Overall.Secondary = o.Overall.Secondary, o.Overall.Primary
		}, "sent", "hello_completed"},
		{"weekly exhausted and future five hour", func(o *ports.CodexCapacityObservation, at time.Time) {
			future := at.Add(time.Hour)
			o.Overall.Primary.ResetsAt = &future
			o.Overall.Secondary.UsedPercent = 100
		}, "exhausted", "weekly_exhausted"},
		{"future five hour", func(o *ports.CodexCapacityObservation, at time.Time) {
			future := at.Add(time.Hour)
			o.Overall.Primary.ResetsAt = &future
		}, "not_due", "five_hour_not_expired"},
		{"expired nonzero five hour", func(o *ports.CodexCapacityObservation, _ time.Time) { o.Overall.Primary.UsedPercent = 20 }, "unknown", "five_hour_state_unknown"},
		{"equal reset", func(o *ports.CodexCapacityObservation, at time.Time) { o.Overall.Primary.ResetsAt = &at }, "unknown", "five_hour_state_unknown"},
		{"missing window", func(o *ports.CodexCapacityObservation, _ time.Time) { o.Overall.Secondary = nil }, "unknown", "quota_incomplete"},
		{"partial", func(o *ports.CodexCapacityObservation, _ time.Time) { o.Partial = true }, "unknown", "quota_incomplete"},
		{"no direct evidence", func(o *ports.CodexCapacityObservation, _ time.Time) { o.WindowHelloEvidence = nil }, "unknown", "quota_incomplete"},
		{"incomplete evidence", func(o *ports.CodexCapacityObservation, _ time.Time) { o.WindowHelloEvidence.Complete = false }, "unknown", "quota_incomplete"},
		{"conflicting group", func(o *ports.CodexCapacityObservation, _ time.Time) { o.WindowHelloEvidence.CanonicalGroup = false }, "unknown", "quota_group_unknown"},
		{"other group", func(o *ports.CodexCapacityObservation, _ time.Time) { o.Overall.LimitID = "spark" }, "unknown", "quota_group_unknown"},
		{"expired weekly", func(o *ports.CodexCapacityObservation, at time.Time) {
			past := at.Add(-time.Second)
			o.Overall.Secondary.ResetsAt = &past
		}, "unknown", "quota_incomplete"},
		{"zero reset", func(o *ports.CodexCapacityObservation, _ time.Time) {
			zero := time.Unix(0, 0)
			o.Overall.Primary.ResetsAt = &zero
		}, "unknown", "quota_incomplete"},
		{"missing weekly duration", func(o *ports.CodexCapacityObservation, _ time.Time) { o.Overall.Secondary.WindowDurationMinutes = nil }, "unknown", "quota_incomplete"},
		{"duplicate duration", func(o *ports.CodexCapacityObservation, _ time.Time) {
			o.Overall.Secondary.WindowDurationMinutes = o.Overall.Primary.WindowDurationMinutes
		}, "unknown", "quota_incomplete"},
		{"invalid percent", func(o *ports.CodexCapacityObservation, _ time.Time) { o.Overall.Secondary.UsedPercent = math.NaN() }, "unknown", "quota_incomplete"},
		{"over range", func(o *ports.CodexCapacityObservation, _ time.Time) { o.Overall.Secondary.UsedPercent = 101 }, "unknown", "quota_incomplete"},
		{"spend refusal", func(o *ports.CodexCapacityObservation, _ time.Time) { o.Overall.Reached = domain.CodexCapacityReached }, "exhausted", "applicable_limit_reached"},
		{"credits and extra bucket cannot rescue weekly", func(o *ports.CodexCapacityObservation, _ time.Time) {
			o.AdditionalBuckets = []domain.CodexCapacityBucket{*o.Overall}
			o.ResetCredits = &domain.CodexResetCreditsSummary{AvailableCount: 20}
			o.Overall.Secondary.UsedPercent = 100
		}, "exhausted", "weekly_exhausted"},
		{"extra bucket cannot supply overall", func(o *ports.CodexCapacityObservation, _ time.Time) {
			o.AdditionalBuckets = []domain.CodexCapacityBucket{*o.Overall}
			o.Overall = nil
		}, "unknown", "quota_group_unknown"},
		{"stale observation", func(o *ports.CodexCapacityObservation, at time.Time) { o.ObservedAt = at.Add(-time.Minute) }, "unknown", "clock_invalid"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, f, _ := windowServiceFixture(t)
			if tc.change != nil {
				tc.change(&f.native.observation, s.codexAccounts.now())
			}
			result, err := s.SendCodexWindowHello(context.Background(), "expected")
			if err != nil || result.Outcome != tc.outcome || result.ReasonCode != tc.reason {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if tc.outcome == "sent" {
				if f.native.starts != 1 || result.DispatchState != "completed" || result.ProcessStartedAt == nil {
					t.Fatalf("dispatch=%+v starts=%d", result, f.native.starts)
				}
			} else if f.native.starts != 0 || result.DispatchState != "not_dispatched" {
				t.Fatalf("unexpected send: %+v", result)
			}
			if f.native.reads != 1 || f.native.closes != 1 || !f.account.Managed || f.account.Home != s.codexAccounts.catalog.records["expected"].Home {
				t.Fatalf("did not use one isolated direct read: %+v", f)
			}
			if _, err := os.Stat(f.scratch); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("scratch not cleaned: %v", err)
			}
			lease, err := s.codexAccounts.operationGate.AcquireExclusive(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			lease.Release()
			if s.codexAccounts.windowHelloInFlight || s.codexAccounts.factory.(*fakeWindowFactory).opens != 0 {
				t.Fatal("guard leak or ordinary account API side effect")
			}
		})
	}
}

func TestWindowHelloFreshnessAtStart(t *testing.T) {
	for _, tc := range []struct {
		name   string
		delta  time.Duration
		reason string
	}{{"stale", 6 * time.Second, "quota_not_fresh"}, {"clock reversal", -time.Second, "clock_invalid"}} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, _ := windowServiceFixture(t)
			at := s.codexAccounts.now()
			f.native.hello = func(_ context.Context, admit func() error, _ func()) (string, error) {
				s.codexAccounts.now = func() time.Time { return at.Add(tc.delta) }
				return "", admit()
			}
			result, _ := s.SendCodexWindowHello(context.Background(), "expected")
			if result.ReasonCode != tc.reason || result.DispatchState != "not_dispatched" {
				t.Fatalf("result=%+v", result)
			}
		})
	}
}

func TestWindowHelloIdentityAndReadFailures(t *testing.T) {
	for _, name := range []string{"mismatch", "not initialized", "signed out", "legacy", "wrong auth", "bad identity", "read failed", "drift after read", "drift before start", "drift after start", "gate busy", "login busy"} {
		t.Run(name, func(t *testing.T) {
			s, f, identity := windowServiceFixture(t)
			m := s.codexAccounts
			want := "account_not_ready"
			switch name {
			case "mismatch":
				m.deviceAccountID = "other"
				want = "active_account_changed"
			case "not initialized":
				m.accountStoreReady = false
			case "signed out":
				m.catalog.updateSnapshot("expected", func(s *domain.CodexAccountSnapshot) { s.Authentication.State = domain.AgentAuthenticationUnauthorized })
			case "legacy":
				r := m.catalog.records["expected"]
				r.ProviderAccountID = ""
				m.catalog.records["expected"] = r
			case "wrong auth":
				m.catalog.updateSnapshot("expected", func(s *domain.CodexAccountSnapshot) { s.AuthMethod = domain.CodexAuthMethodAPIKey })
				want = "auth_method_unsupported"
			case "bad identity":
				identity.Store(false)
			case "read failed":
				f.native.readErr = errors.New("secret provider text")
				want = "quota_read_failed"
			case "drift after read":
				f.native.read = func(context.Context) (ports.CodexCapacityObservation, error) {
					identity.Store(false)
					return f.native.observation, nil
				}
				want = "active_account_changed"
			case "drift before start":
				f.native.hello = func(_ context.Context, admit func() error, _ func()) (string, error) {
					identity.Store(false)
					return "", admit()
				}
				want = "active_account_changed"
			case "drift after start":
				f.native.hello = func(ctx context.Context, admit func() error, started func()) (string, error) {
					if err := admit(); err != nil {
						return "", err
					}
					started()
					identity.Store(false)
					<-ctx.Done()
					return "", ctx.Err()
				}
				want = "active_account_changed"
			case "gate busy":
				lease, err := m.operationGate.AcquireExclusive(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				defer lease.Release()
				want = "operation_in_progress"
			case "login busy":
				m.login = &accountLoginOperation{}
				want = "operation_in_progress"
			}
			result, _ := s.SendCodexWindowHello(context.Background(), "expected")
			if result.ReasonCode != want {
				t.Fatalf("result=%+v", result)
			}
			if name == "drift after start" {
				if result.DispatchState != "may_have_dispatched" {
					t.Fatalf("result=%+v", result)
				}
			} else if f.native.starts != 0 || result.DispatchState != "not_dispatched" {
				t.Fatalf("unexpected send: %+v", result)
			}
		})
	}
}

func TestWindowHelloConcurrentAndDispatchFailures(t *testing.T) {
	s, f, _ := windowServiceFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	f.prepare = func(context.Context) { close(entered); <-release }
	done := make(chan CodexWindowHelloResult, 1)
	go func() { r, _ := s.SendCodexWindowHello(context.Background(), "expected"); done <- r }()
	<-entered
	r, _ := s.SendCodexWindowHello(context.Background(), "expected")
	if r.ReasonCode != "operation_in_progress" {
		t.Fatalf("result=%+v", r)
	}
	close(release)
	if result := <-done; result.Outcome != "sent" {
		t.Fatalf("result=%+v", result)
	}
	for _, reason := range []string{"process_start_failed", "native_send_failed", "native_result_unknown", "output_limit_exceeded"} {
		t.Run(reason, func(t *testing.T) {
			s, f, _ := windowServiceFixture(t)
			f.native.hello = func(_ context.Context, admit func() error, started func()) (string, error) {
				if err := admit(); err != nil {
					return "", err
				}
				if reason != "process_start_failed" {
					started()
				}
				return reason, nil
			}
			r, _ := s.SendCodexWindowHello(context.Background(), "expected")
			want := "may_have_dispatched"
			if reason == "process_start_failed" {
				want = "not_dispatched"
			}
			if r.Outcome != "send_failed" || r.ReasonCode != reason || r.DispatchState != want {
				t.Fatalf("result=%+v", r)
			}
		})
	}
}

func TestWindowHelloCancellation(t *testing.T) {
	for _, started := range []bool{false, true} {
		for _, deadline := range []bool{false, true} {
			t.Run(time.Duration(map[bool]int{false: 0, true: 1}[started]).String()+time.Duration(map[bool]int{false: 0, true: 1}[deadline]).String(), func(t *testing.T) {
				s, f, _ := windowServiceFixture(t)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if deadline {
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, 20*time.Millisecond)
					defer stop()
				}
				f.native.hello = func(call context.Context, admit func() error, onStarted func()) (string, error) {
					if err := admit(); err != nil {
						return "", err
					}
					if started {
						onStarted()
					}
					if !deadline {
						cancel()
					}
					<-call.Done()
					return "", call.Err()
				}
				r, _ := s.SendCodexWindowHello(ctx, "expected")
				want, dispatch := "cancelled", "not_dispatched"
				if deadline {
					want = "timed_out"
				}
				if started {
					dispatch = "may_have_dispatched"
				}
				if r.Outcome != want || r.DispatchState != dispatch || f.native.closes != 1 {
					t.Fatalf("result=%+v", r)
				}
			})
		}
	}
}

func TestWindowHelloScratchPolicy(t *testing.T) {
	s, f, _ := windowServiceFixture(t)
	m := s.codexAccounts
	m.windowHelloScratch = nil
	dir, cleanup, err := m.createWindowHelloScratch()
	if err != nil {
		// Preserve the production rejection; never repair host permissions in tests.
		t.Logf("production scratch admission unavailable in this fixture: %v", err)
		volumeRoot := filepath.VolumeName(m.catalog.root) + string(filepath.Separator)
		if volumeRoot != string(filepath.Separator) && validateCodexDirectoryAncestors(volumeRoot) != nil {
			t.Log("volume root fails the existing ancestor policy; managed homes on this volume also cannot pass that policy")
		}
		r, callErr := s.SendCodexWindowHello(context.Background(), "expected")
		if callErr != nil || r.ReasonCode != "account_not_ready" || f.native.reads != 0 || f.native.starts != 0 {
			t.Fatalf("unsafe scratch admitted: %+v err=%v", r, callErr)
		}
		return
	}
	if validateCodexDirectory(dir, true) != nil {
		t.Fatal("scratch not private")
	}
	cleanup()
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("scratch not removed")
	}
}

func TestWindowHelloBudgetsAndSafeLogs(t *testing.T) {
	s, f, _ := windowServiceFixture(t)
	var logs bytes.Buffer
	s.codexAccounts.logger = slog.New(slog.NewTextHandler(&logs, nil))
	checkDeadline := func(ctx context.Context, maxDuration time.Duration) {
		t.Helper()
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > maxDuration || time.Until(deadline) < maxDuration-time.Second {
			t.Fatalf("deadline not bounded by %v", maxDuration)
		}
	}
	f.prepare = func(ctx context.Context) { checkDeadline(ctx, 45*time.Second) }
	f.native.read = func(ctx context.Context) (ports.CodexCapacityObservation, error) {
		checkDeadline(ctx, 10*time.Second)
		return f.native.observation, nil
	}
	f.native.hello = func(ctx context.Context, admit func() error, started func()) (string, error) {
		checkDeadline(ctx, 30*time.Second)
		if err := admit(); err != nil {
			return "", err
		}
		started()
		return "", errors.New("secret-native-output")
	}
	r, _ := s.SendCodexWindowHello(context.Background(), "expected")
	if r.Outcome != "send_failed" || strings.Contains(logs.String(), "secret-native-output") || strings.Contains(logs.String(), "expected") || strings.Contains(logs.String(), f.account.Home) {
		t.Fatalf("result=%+v log=%s", r, logs.String())
	}
	if !strings.Contains(logs.String(), "reason=native_send_failed") || !strings.Contains(logs.String(), "dispatch_state=may_have_dispatched") {
		t.Fatal("missing safe audit facts")
	}
}

func TestWindowHelloDaemonCancellation(t *testing.T) {
	s, f, _ := windowServiceFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.codexAccounts.ctx = ctx
	r, _ := s.SendCodexWindowHello(context.Background(), "expected")
	if r.Outcome != "cancelled" || r.DispatchState != "not_dispatched" || f.native.reads != 0 {
		t.Fatalf("result=%+v", r)
	}
}

func TestWindowHelloPreparationFailureCleansAdmission(t *testing.T) {
	for _, reason := range []string{"native_surface_unsupported", "managed_binary_unavailable", "native_surface_unknown", "account_not_ready"} {
		t.Run(reason, func(t *testing.T) {
			s, f, _ := windowServiceFixture(t)
			f.reason = reason
			r, _ := s.SendCodexWindowHello(context.Background(), "expected")
			if r.ReasonCode != reason || r.DispatchState != "not_dispatched" || f.native.reads != 0 || f.native.starts != 0 || s.codexAccounts.windowHelloInFlight {
				t.Fatalf("result=%+v", r)
			}
			if _, err := os.Stat(f.scratch); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("scratch leaked")
			}
			lease, err := s.codexAccounts.operationGate.AcquireExclusive(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			lease.Release()
		})
	}
}
