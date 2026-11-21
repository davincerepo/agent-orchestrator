package agent

import (
	"context"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestWindowHelloRetainedTerminalLogin(t *testing.T) {
	for _, status := range []domain.CodexAccountLoginStatus{
		domain.CodexAccountLoginCompleted, domain.CodexAccountLoginCancelled,
		domain.CodexAccountLoginExpired, domain.CodexAccountLoginFailed,
	} {
		for _, stage := range []string{"entry", "after_quota", "before_start"} {
			t.Run(string(status)+"/"+stage, func(t *testing.T) {
				s, f, _ := windowServiceFixture(t)
				m := s.codexAccounts
				login := &accountLoginOperation{snapshot: domain.CodexAccountLoginOperation{
					OperationID: "retained-login", Status: status,
				}, terminalHandle: "retained-terminal"}
				retain := func() { m.mu.Lock(); m.login = login; m.mu.Unlock() }
				switch stage {
				case "entry":
					retain()
				case "after_quota":
					f.native.read = func(context.Context) (ports.CodexCapacityObservation, error) {
						retain()
						return f.native.observation, nil
					}
				case "before_start":
					f.native.hello = func(_ context.Context, admit func() error, started func()) (string, error) {
						retain()
						if err := admit(); err != nil {
							return "", err
						}
						started()
						return "hello_completed", nil
					}
				}
				result, err := s.SendCodexWindowHello(context.Background(), "expected")
				if err != nil || result.Outcome != "sent" || result.ReasonCode != "hello_completed" || result.DispatchState != "completed" || f.native.reads != 1 || f.native.starts != 1 {
					t.Fatalf("retained %s login blocked normal handling: result=%+v reads=%d starts=%d err=%v", status, result, f.native.reads, f.native.starts, err)
				}
				if m.login != login || m.login.snapshot.OperationID != "retained-login" || m.login.snapshot.Status != status || m.login.terminalHandle != "retained-terminal" {
					t.Fatal("terminal login record was changed or removed")
				}
			})
		}
	}
}

func TestWindowHelloNonterminalLoginStillBlocks(t *testing.T) {
	for _, status := range []domain.CodexAccountLoginStatus{
		domain.CodexAccountLoginPending, domain.CodexAccountLoginVerifying,
		domain.CodexAccountLoginUnauthorized, domain.CodexAccountLoginRetryable, "",
	} {
		t.Run(string(status), func(t *testing.T) {
			s, f, _ := windowServiceFixture(t)
			m := s.codexAccounts
			login := &accountLoginOperation{snapshot: domain.CodexAccountLoginOperation{OperationID: "active-login", Status: status}}
			m.login = login
			result, err := s.SendCodexWindowHello(context.Background(), "expected")
			if err != nil || result.ReasonCode != "operation_in_progress" || result.DispatchState != "not_dispatched" || f.native.reads != 0 || f.native.starts != 0 {
				t.Fatalf("active login admitted: result=%+v err=%v", result, err)
			}
			if _, reason := m.windowHelloRecord("expected"); reason != "operation_in_progress" {
				t.Fatalf("repeated record guard reason=%s", reason)
			}
			record, _ := m.catalog.record("expected")
			if m.windowHelloSameIdentity(record) {
				t.Fatal("repeated identity guard admitted active login")
			}
			if m.login != login || m.login.snapshot.Status != status {
				t.Fatal("active login record was changed")
			}
		})
	}
}

func TestWindowHelloTerminalLoginCannotBypassExclusiveGate(t *testing.T) {
	for _, pending := range []bool{false, true} {
		name := "held"
		if pending {
			name = "pending"
		}
		t.Run(name, func(t *testing.T) {
			s, f, _ := windowServiceFixture(t)
			m := s.codexAccounts
			login := &accountLoginOperation{snapshot: domain.CodexAccountLoginOperation{OperationID: "retained-login", Status: domain.CodexAccountLoginCompleted}}
			m.login = login
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if pending {
				release, err := m.operationGate.AcquireShared(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				done := make(chan error, 1)
				go func() {
					lease, err := m.operationGate.AcquireExclusive(ctx)
					if err == nil {
						lease.Release()
					}
					done <- err
				}()
				defer func() { release(); cancel(); <-done }()
				for !m.operationGate.ExclusivePendingOrHeld() {
					select {
					case <-ctx.Done():
						t.Fatal("exclusive intent was not published")
					case <-time.After(time.Millisecond):
					}
				}
			} else {
				lease, err := m.operationGate.AcquireExclusive(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer lease.Release()
			}
			result, err := s.SendCodexWindowHello(ctx, "expected")
			if err != nil || result.ReasonCode != "operation_in_progress" || result.DispatchState != "not_dispatched" || f.native.reads != 0 || f.native.starts != 0 || m.login != login {
				t.Fatalf("exclusive gate bypassed: result=%+v err=%v", result, err)
			}
		})
	}
}
