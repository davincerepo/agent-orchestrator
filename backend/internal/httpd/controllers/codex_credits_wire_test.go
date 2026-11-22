package controllers

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// These fixtures use the production DTO projection and Go JSON encoder.
// Consumer tests keep a byte-identical copy, without a cross-repository dependency.
func TestCodexCreditsWireFixtures(t *testing.T) {
	at := time.Date(2026, 11, 21, 20, 59, 0, 0, time.UTC)
	creditAt := at.Add(-time.Minute)
	later := at.Add(30 * time.Second)
	balance, other := "12.3400", "-0.25"
	known := domain.CodexCapacitySnapshot{CreditsReported: true,
		State: domain.CodexCapacityExhausted, Freshness: domain.AgentReadinessFresh,
		ObservedAt: &at, CheckedAt: &at, AttemptedAt: &at,
		ReasonCode: domain.CodexCapacityReasonExhausted, Reason: "Limit reached.",
		Overall: &domain.CodexCapacityBucket{LimitID: "codex", Reached: domain.CodexCapacityReached,
			Primary: &domain.CodexCapacityWindow{UsedPercent: 0}, Secondary: &domain.CodexCapacityWindow{UsedPercent: 100}},
		Credits: &domain.CodexCredits{Balance: &balance, ObservedAt: creditAt},
	}
	b := known
	b.Credits = &domain.CodexCredits{Balance: &other, ObservedAt: creditAt}
	fresh := domain.CodexCapacitySnapshot{CreditsReported: true,
		State: domain.CodexCapacityUnknown, Freshness: domain.AgentReadinessFresh,
		ObservedAt: &later, CheckedAt: &later, AttemptedAt: &later,
		ReasonCode: domain.CodexCapacityReasonCheckInconclusive, Reason: "No trustworthy windows.",
	}
	unknown := fresh
	unknown.Credits = &domain.CodexCredits{ObservedAt: later}
	cleared := domain.CodexCapacitySnapshot{CreditsReported: true, State: domain.CodexCapacityUnknown, Freshness: domain.AgentReadinessStale,
		ReasonCode: domain.CodexCapacityReasonInvalidated, Reason: "Account invalidated."}
	cold := domain.CodexCapacitySnapshot{State: domain.CodexCapacityUnknown, Freshness: domain.AgentReadinessStale,
		AttemptedAt: &later, ReasonCode: domain.CodexCapacityReasonCheckFailed, Reason: "Read failed."}
	failure := known
	failure.Freshness = domain.AgentReadinessStale
	failure.AttemptedAt = &later
	failure.ReasonCode = domain.CodexCapacityReasonCheckFailed
	failure.Reason = "Read failed."
	sparse := fresh
	sparse.CreditsReported = false
	unobserved := cold
	unobserved.AttemptedAt = nil
	unobserved.ReasonCode = domain.CodexCapacityReasonNotChecked
	snapshots := map[string]domain.CodexCapacitySnapshot{
		"unobserved": unobserved, "sparseOmitted": sparse, "initial": known, "accountB": b, "fullAbsent": fresh, "nativeNull": fresh, "malformedObject": fresh,
		"unknownBalance": unknown, "clearedAccount": cleared, "coldFailure": cold, "readFailure": failure,
	}
	fixtures := map[string]CodexAccountCapacityResponse{}
	for name, snapshot := range snapshots {
		fixtures[name] = newCodexCapacityResponse(snapshot)
	}
	raw, err := json.MarshalIndent(fixtures, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	var fields map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"fullAbsent", "nativeNull", "malformedObject", "clearedAccount"} {
		if string(fields[name]["creditsReported"]) != "true" {
			t.Fatalf("%s lost authoritative credits clear: %s", name, raw)
		}
	}
	if string(fields["coldFailure"]["creditsReported"]) != "false" || len(fields["coldFailure"]["credits"]) != 0 {
		t.Fatalf("cold failure invented credits evidence: %s", raw)
	}
	expected, err := os.ReadFile("testdata/codex-credits-wire.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, expected) {
		t.Fatalf("producer wire fixture drift:\n%s", raw)
	}
}
