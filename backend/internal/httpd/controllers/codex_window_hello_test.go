package controllers_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	agentsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/agent"
)

type fakeHelloAccounts struct {
	fakeCodexAccounts
	calls    int
	expected string
	err      error
}

func (f *fakeHelloAccounts) SendCodexWindowHello(_ context.Context, id string) (agentsvc.CodexWindowHelloResult, error) {
	f.calls++
	f.expected = id
	return agentsvc.CodexWindowHelloResult{AccountID: id, Outcome: "not_due", ReasonCode: "five_hour_not_expired", DispatchState: "not_dispatched", FinishedAt: time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)}, f.err
}

func TestWindowHelloHTTPStrictContract(t *testing.T) {
	for _, tc := range []struct {
		name, body, media, code string
		status                  int
	}{
		{"valid", `{"expectedActiveAccountId":" exact "}`, "application/json", "", 200},
		{"missing", `{}`, "application/json", "EXPECTED_ACTIVE_ACCOUNT_ID_REQUIRED", 400},
		{"empty", `{"expectedActiveAccountId":" "}`, "application/json", "EXPECTED_ACTIVE_ACCOUNT_ID_REQUIRED", 400},
		{"unknown", `{"expectedActiveAccountId":"a","prompt":"hello"}`, "application/json", "INVALID_JSON", 400},
		{"case variant", `{"ExpectedActiveAccountId":"a"}`, "application/json", "INVALID_JSON", 400},
		{"duplicate", `{"expectedActiveAccountId":"a","expectedActiveAccountId":"b"}`, "application/json", "INVALID_JSON", 400},
		{"trailing", `{"expectedActiveAccountId":"a"} {}`, "application/json", "INVALID_JSON", 400},
		{"null", `null`, "application/json", "INVALID_JSON", 400},
		{"null field", `{"expectedActiveAccountId":null}`, "application/json", "INVALID_JSON", 400},
		{"array", `[]`, "application/json", "INVALID_JSON", 400},
		{"type", `{"expectedActiveAccountId":1}`, "application/json", "INVALID_JSON", 400},
		{"wrong media", `{"expectedActiveAccountId":"a"}`, "text/plain", "INVALID_JSON", 400},
		{"large", `{"expectedActiveAccountId":"a"}` + strings.Repeat(" ", 1100) + `{}`, "application/json", "INVALID_JSON", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeHelloAccounts{}
			router := httpd.NewRouterWithControl(config.Config{}, slog.New(slog.DiscardHandler), nil, httpd.APIDeps{CodexAccounts: f}, httpd.ControlDeps{})
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/v1/agents/codex/window-hello", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", tc.media)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != tc.status || tc.code != "" && !strings.Contains(w.Body.String(), tc.code) {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if tc.status == 200 {
				var body map[string]any
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if len(body) != 5 || body["accountId"] != " exact " || f.expected != " exact " || f.calls != 1 {
					t.Fatalf("body=%s calls=%d", w.Body.String(), f.calls)
				}
			} else if f.calls != 0 {
				t.Fatal("service invoked for invalid body")
			}
		})
	}
}

func TestWindowHelloHTTPGuardAndUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name, host, origin     string
		unwired, providerError bool
		want                   int
	}{
		{"remote host", "host.invalid", "", false, false, 403},
		{"browser", "127.0.0.1", "app://renderer", false, false, 403},
		{"unwired", "127.0.0.1", "", true, false, 501},
		{"redacted error", "127.0.0.1", "", false, true, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeHelloAccounts{}
			if tc.providerError {
				f.err = errors.New("secret-provider-error")
			}
			deps := httpd.APIDeps{CodexAccounts: f}
			if tc.unwired {
				deps.CodexAccounts = &fakeCodexAccounts{}
			}
			router := httpd.NewRouterWithControl(config.Config{AllowedOrigins: []string{"app://renderer"}}, slog.New(slog.DiscardHandler), nil, deps, httpd.ControlDeps{})
			req := httptest.NewRequest(http.MethodPost, "http://"+tc.host+"/api/v1/agents/codex/window-hello", strings.NewReader(`{"expectedActiveAccountId":"a"}`))
			req.Header.Set("Content-Type", "application/json")
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != tc.want || strings.Contains(w.Body.String(), "secret-provider-error") {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
			if !tc.providerError && f.calls != 0 {
				t.Fatal("guard invoked service")
			}
		})
	}
}
