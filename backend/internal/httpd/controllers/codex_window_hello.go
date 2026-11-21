package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apispec"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	agentsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/agent"
)

type codexWindowHelloService interface {
	SendCodexWindowHello(context.Context, string) (agentsvc.CodexWindowHelloResult, error)
}

func (c *CodexAccountsController) windowHello(w http.ResponseWriter, r *http.Request) {
	svc, ok := c.Svc.(codexWindowHelloService)
	if !ok {
		apispec.NotImplemented(w, r, "POST", "/api/v1/agents/codex/window-hello")
		return
	}
	request, err := decodeWindowHello(r)
	if err != nil {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "INVALID_JSON", "Invalid JSON body", nil)
		return
	}
	if strings.TrimSpace(request.ExpectedActiveAccountID) == "" {
		envelope.WriteAPIError(w, r, http.StatusBadRequest, "bad_request", "EXPECTED_ACTIVE_ACCOUNT_ID_REQUIRED", "Expected active account ID is required", nil)
		return
	}
	result, err := svc.SendCodexWindowHello(r.Context(), request.ExpectedActiveAccountID)
	if err != nil {
		// Never pass an unexpected adapter/provider error through the envelope.
		envelope.WriteAPIError(w, r, http.StatusInternalServerError, "internal_error", "WINDOW_HELLO_FAILED", "Window hello could not be evaluated", nil)
		return
	}
	envelope.WriteJSON(w, http.StatusOK, CodexWindowHelloResponse(result))
}

func decodeWindowHello(r *http.Request) (CodexWindowHelloRequest, error) {
	var result CodexWindowHelloRequest
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return result, errors.New("invalid content type")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1025))
	if err != nil || len(body) > 1024 {
		return result, errors.New("invalid body size")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	open, err := dec.Token()
	if err != nil || open != json.Delim('{') {
		return result, errors.New("invalid object")
	}
	seen := false
	for dec.More() {
		key, err := dec.Token()
		if err != nil || key != "expectedActiveAccountId" || seen {
			return result, errors.New("invalid field")
		}
		seen = true
		var value *string
		if err := dec.Decode(&value); err != nil || value == nil {
			return result, errors.New("invalid account ID")
		}
		result.ExpectedActiveAccountID = *value
	}
	if close, err := dec.Token(); err != nil || close != json.Delim('}') {
		return result, errors.New("invalid object")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF || dec.InputOffset() > 1024 {
		return result, errors.New("invalid trailing data")
	}
	return result, nil
}
