package httpd

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWindowHelloLANBoundary(t *testing.T) {
	called := false
	h := lanControlBlock(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	for _, path := range []string{"/api/v1/agents/codex/window-hello", "/api/v1/agents/codex/window-hello/"} {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1"+path, nil)
		req.Header.Set("Authorization", "Bearer valid")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 404 || called {
			t.Fatalf("status=%d called=%v", w.Code, called)
		}
	}
	if isLANControlBlockedPath("/api/v1/agents/codex/window-hello-status") {
		t.Fatal("blocked sibling route")
	}
}
