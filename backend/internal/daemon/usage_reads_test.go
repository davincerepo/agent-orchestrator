package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	usagepipeline "github.com/aoagents/agent-orchestrator/backend/internal/observe/usage"
	usagesvc "github.com/aoagents/agent-orchestrator/backend/internal/service/usage"
)

type hourlyReadStore struct {
	read func(context.Context, domain.ProjectID) ([]domain.SessionHourlyUsage, error)
}

func (s hourlyReadStore) ListProjectSessionHourlyUsage(ctx context.Context, projectID domain.ProjectID) ([]domain.SessionHourlyUsage, error) {
	return s.read(ctx, projectID)
}

func (s hourlyReadStore) ListCompactSessionUsageAggregates(context.Context, domain.ProjectID) ([]domain.CompactSessionUsageAggregate, error) {
	panic("unexpected compact usage query")
}

type hourlyPipelineStore struct {
	path      string
	inventory chan struct{}
}

func (s hourlyPipelineStore) ListWatchableUsageSources(context.Context) ([]domain.UsageSourceRecord, error) {
	return []domain.UsageSourceRecord{{ID: 1, ArtifactPath: s.path, State: domain.UsageSourceActive}}, nil
}

func (s hourlyPipelineStore) ListFinalizingUsageSourceIDs(context.Context) ([]int64, error) {
	return nil, nil
}

func (s hourlyPipelineStore) HasPendingUsageDiscovery(context.Context) (bool, error) {
	s.inventory <- struct{}{}
	return false, nil
}

type hourlyIngestor func(context.Context, int64) (usagepipeline.IngestResult, error)

func (f hourlyIngestor) Ingest(ctx context.Context, id int64) (usagepipeline.IngestResult, error) {
	return f(ctx, id)
}

func TestFreshUsageSummaryHourlyFlushesBeforeReading(t *testing.T) {
	storeErr := errors.New("hourly store unavailable")
	for _, tc := range []struct {
		name          string
		storeErr      error
		cancelRequest bool
		wantErr       error
	}{
		{name: "success"},
		{name: "store error", storeErr: storeErr, wantErr: storeErr},
		{name: "request canceled", cancelRequest: true, wantErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "rollout.jsonl")
			if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			inventory := make(chan struct{}, 2)
			started := make(chan int64, 1)
			release := make(chan struct{})
			ingested := make(chan struct{})
			pipeline := usagepipeline.NewPipeline(hourlyPipelineStore{path: path, inventory: inventory}, hourlyIngestor(
				func(ctx context.Context, id int64) (usagepipeline.IngestResult, error) {
					started <- id
					select {
					case <-release:
						close(ingested)
						return usagepipeline.IngestResult{}, nil
					case <-ctx.Done():
						return usagepipeline.IngestResult{}, ctx.Err()
					}
				}), []string{root}, usagepipeline.CoordinatorConfig{Workers: 1})
			pipelineCtx, stopPipeline := context.WithCancel(context.Background())
			pipelineDone := pipeline.Start(pipelineCtx)
			t.Cleanup(func() {
				stopPipeline()
				select {
				case <-pipelineDone:
				case <-time.After(5 * time.Second):
					t.Error("usage pipeline did not stop")
				}
			})
			// A handled inventory notification proves the pipeline is live before
			// the read. Active sources remain unread until Flush requests work.
			pipeline.NotifyInventoryChanged()
			for range 2 {
				select {
				case <-inventory:
				case <-time.After(5 * time.Second):
					t.Fatal("usage pipeline did not load its inventory")
				}
			}
			readCtx, cancelRead := context.WithCancel(context.Background())
			defer cancelRead()
			want := []domain.SessionHourlyUsage{{SessionID: "active-session", Models: []domain.SessionModelHourlyUsage{{ModelID: "fixture-model"}}}}
			reader := freshUsageSummary{
				pipeline: pipeline,
				SummaryReader: usagesvc.NewSummaryReader(hourlyReadStore{read: func(ctx context.Context, projectID domain.ProjectID) ([]domain.SessionHourlyUsage, error) {
					if ctx != readCtx || projectID != "fixture-project" {
						t.Errorf("read context/project = %v/%q", ctx, projectID)
					}
					if tc.cancelRequest {
						return nil, ctx.Err()
					}
					select {
					case <-ingested:
					default:
						t.Error("hourly query ran before usage ingestion completed")
					}
					if tc.storeErr != nil {
						return nil, tc.storeErr
					}
					return want, nil
				}}),
			}
			type readResult struct {
				rows []domain.SessionHourlyUsage
				err  error
			}
			done := make(chan readResult, 1)
			go func() {
				rows, err := reader.ListProjectSessionHourly(readCtx, "fixture-project")
				done <- readResult{rows, err}
			}()
			select {
			case id := <-started:
				if id != 1 {
					t.Fatalf("ingested source = %d, want 1", id)
				}
			case result := <-done:
				t.Fatalf("hourly read returned before flushing: %+v", result)
			case <-time.After(5 * time.Second):
				t.Fatal("hourly read did not flush active usage")
			}
			select {
			case result := <-done:
				t.Fatalf("hourly read did not wait for ingestion: %+v", result)
			default:
			}
			if tc.cancelRequest {
				cancelRead()
			} else {
				close(release)
			}
			select {
			case result := <-done:
				if !errors.Is(result.err, tc.wantErr) {
					t.Fatalf("read error = %v, want %v", result.err, tc.wantErr)
				}
				if tc.wantErr == nil && !reflect.DeepEqual(result.rows, want) {
					t.Fatalf("hourly rows = %+v, want %+v", result.rows, want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("hourly read did not finish")
			}
		})
	}
}

func TestFreshUsageSummaryHourlyWithoutRunningPipeline(t *testing.T) {
	for _, pipeline := range []*usagepipeline.Pipeline{nil, {}} {
		reader := freshUsageSummary{pipeline: pipeline}
		if rows, err := reader.ListProjectSessionHourly(context.Background(), "fixture-project"); rows != nil || err == nil {
			t.Fatalf("unavailable reader returned rows = %+v, error = %v", rows, err)
		}
		reader.SummaryReader = usagesvc.NewSummaryReader(hourlyReadStore{read: func(context.Context, domain.ProjectID) ([]domain.SessionHourlyUsage, error) {
			return []domain.SessionHourlyUsage{{SessionID: "stored-session"}}, nil
		}})
		rows, err := reader.ListProjectSessionHourly(context.Background(), "fixture-project")
		if err != nil || len(rows) != 1 || rows[0].SessionID != "stored-session" {
			t.Fatalf("stored hourly usage = %+v, error = %v", rows, err)
		}
	}
}
