package usage

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestParseCodexUnchangedCumulativeWithLastUsage(t *testing.T) {
	first := codexTokenVector{InputTokens: 100, CachedInputTokens: 60, CacheWriteInputTokens: 10, OutputTokens: 20, ReasoningOutputTokens: 5, TotalTokens: 120}
	next := codexTokenVector{InputTokens: 160, CachedInputTokens: 90, CacheWriteInputTokens: 15, OutputTokens: 35, ReasoningOutputTokens: 8, TotalTokens: 195}
	last := codexTokenVector{InputTokens: 60, CachedInputTokens: 30, CacheWriteInputTokens: 5, OutputTokens: 15, ReasoningOutputTokens: 3, TotalTokens: 75}
	records := []jsonlRecord{
		{Offset: 0, Data: codexTokenLineWithLast("2026-07-01T10:00:00Z", first, first)},
		{Offset: 100, Data: codexTokenLineWithLast("2026-07-01T10:00:01Z", first, first)},
		// The parallel provider record must not become a second usage source.
		{Offset: 200, Data: []byte(strings.Replace(string(codexTokenLineWithLast("2026-07-01T10:00:02Z", last, next)), "token_count", "token_usage_record", 1))},
		{Offset: 300, Data: codexTokenLineWithLast("2026-07-01T10:00:03Z", last, next)},
		{Offset: 400, Data: codexTokenLineWithLast("2026-07-01T10:00:04Z", last, next)},
	}
	for _, batchSize := range []int{len(records), 1} {
		t.Run(fmt.Sprintf("batch_size_%d", batchSize), func(t *testing.T) {
			source := usageSource(domain.UsageSourceCodexRollout)
			var events []domain.ModelUsageEvent
			for start := 0; start < len(records); start += batchSize {
				end := min(start+batchSize, len(records))
				result := parseRecords(source, records[start:end], int64(end*100), time.Unix(1700000000, 0).UTC())
				state := parserStateFromResult(t, result, source.Source.Kind)
				if result.Cursor.AnomalyCount != 0 || result.Cursor.LastErrorCode != "" {
					t.Fatalf("batch %d cursor = %+v, want no duplicate anomaly", start, result.Cursor)
				}
				if result.Cursor.ByteOffset != int64(end*100) {
					t.Fatalf("batch %d offset = %d", start, result.Cursor.ByteOffset)
				}
				wantBaseline := first
				if end >= 4 {
					wantBaseline = next
				}
				if state.Codex.Baseline != wantBaseline {
					t.Fatalf("batch %d baseline = %+v, want %+v", start, state.Codex.Baseline, wantBaseline)
				}
				events = append(events, result.Events...)
				source.Source.ParserStateJSON = result.Cursor.ParserStateJSON
				source.Source.ByteOffset = result.Cursor.ByteOffset
			}
			if len(events) != 2 {
				t.Fatalf("events = %d, want two changed cumulative snapshots", len(events))
			}
			assertCanonicalEventTotals(t, events, 160, 90, 70, 35)
			if got := events[1].Tokens; tokenValue(got.InputTokens) != 60 || tokenValue(got.OutputTokens) != 15 {
				t.Fatalf("changed snapshot tokens = %+v, want the delta", got)
			}
		})
	}
}

func TestParseCodexDuplicatesPreserveResetAndContextFill(t *testing.T) {
	first := codexTokenVector{InputTokens: 100, CachedInputTokens: 60, OutputTokens: 20, TotalTokens: 120}
	reset := codexTokenVector{InputTokens: 10, CachedInputTokens: 5, OutputTokens: 2, TotalTokens: 12}
	next := codexTokenVector{InputTokens: 20, CachedInputTokens: 10, OutputTokens: 4, TotalTokens: 24}
	for _, tc := range []struct {
		name          string
		contextFill   bool
		wantEvents    int
		wantAnomalies int64
		wantInput     int64
		wantCached    int64
		wantOutput    int64
	}{
		{name: "counter reset", wantEvents: 2, wantAnomalies: 1, wantInput: 110, wantCached: 65, wantOutput: 22},
		{name: "context fill", contextFill: true, wantEvents: 3, wantInput: 120, wantCached: 70, wantOutput: 24},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := []jsonlRecord{{Data: codexTokenLineWithLast("2026-07-01T10:00:00Z", first, first)}}
			if tc.contextFill {
				records = append(records, jsonlRecord{Data: codexContextFillLine("2026-07-01T10:00:01Z", 258400)})
			}
			records = append(records,
				jsonlRecord{Data: codexTokenLineWithLast("2026-07-01T10:00:02Z", reset, reset)},
				jsonlRecord{Data: codexTokenLineWithLast("2026-07-01T10:00:03Z", reset, reset)},
				jsonlRecord{Data: codexTokenLineWithLast("2026-07-01T10:00:04Z", reset, next)},
				jsonlRecord{Data: codexTokenLineWithLast("2026-07-01T10:00:05Z", reset, next)},
			)
			result := parseRecords(usageSource(domain.UsageSourceCodexRollout), records, 600, time.Unix(1700000000, 0).UTC())
			state := parserStateFromResult(t, result, domain.UsageSourceCodexRollout)
			if len(result.Events) != tc.wantEvents || result.Cursor.AnomalyCount != tc.wantAnomalies || state.Codex.Baseline != next {
				t.Fatalf("events = %d, cursor = %+v, baseline = %+v", len(result.Events), result.Cursor, state.Codex.Baseline)
			}
			assertCanonicalEventTotals(t, result.Events, tc.wantInput, tc.wantCached, tc.wantInput-tc.wantCached, tc.wantOutput)
		})
	}
}

func TestParseCodexMissingCumulativePreservesLastFallback(t *testing.T) {
	last := codexTokenVector{InputTokens: 10, CachedInputTokens: 5, OutputTokens: 2, TotalTokens: 12}
	for _, totalField := range []string{
		"",
		`,"total_token_usage":null`,
		`,"total_token_usage":{}`,
		`,"total_token_usage":` + mustJSONTokenVector(codexTokenVector{}),
	} {
		t.Run("total"+totalField, func(t *testing.T) {
			var records []jsonlRecord
			for i := range 2 {
				records = append(records, jsonlRecord{Data: []byte(fmt.Sprintf(
					`{"timestamp":"2026-07-01T10:00:0%dZ","type":"event_msg","payload":{"type":"token_count","info":{"last_token_usage":%s%s}}}`,
					i, mustJSONTokenVector(last), totalField,
				))})
			}
			result := parseRecords(usageSource(domain.UsageSourceCodexRollout), records, 200, time.Unix(1700000000, 0).UTC())
			state := parserStateFromResult(t, result, domain.UsageSourceCodexRollout)
			if len(result.Events) != 2 || result.Cursor.AnomalyCount != 2 || state.Codex.Baseline != (codexTokenVector{}) {
				t.Fatalf("events = %d, cursor = %+v, baseline = %+v", len(result.Events), result.Cursor, state.Codex.Baseline)
			}
			assertCanonicalEventTotals(t, result.Events, 20, 10, 10, 4)
		})
	}
}
