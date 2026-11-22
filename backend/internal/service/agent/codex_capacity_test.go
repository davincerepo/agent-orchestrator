package agent

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestCodexCapacitySingleFlight(t *testing.T) {
	now := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	started, release := make(chan struct{}, 1), make(chan struct{})
	client := &fakeCodexAccountClient{
		capacityStarted: started, capacityRelease: release,
		capacity: ports.CodexCapacityObservation{ObservedAt: now, Overall: &domain.CodexCapacityBucket{LimitID: "codex", Reached: domain.CodexCapacityNotReached, Primary: &domain.CodexCapacityWindow{UsedPercent: 25}}},
	}
	supported := domain.CodexCapabilityObservation{State: domain.CodexCapabilitySupported, ReasonCode: domain.CodexCapabilityReasonSupported, Reason: "supported"}
	factory := &fakeCodexAccountFactory{capabilities: domain.CodexAccountCapabilities{AccountRead: supported, CapacityRead: supported}, open: func(ports.CodexAccountContext) (ports.CodexAccountClient, error) { return client, nil }}
	manager := newTestCodexAccountManager(t, factory, nil)
	manager.now = func() time.Time { return now }
	manager.capacity.now = manager.now
	record := codexCapacityTestRecord(t.TempDir(), testAccountID, domain.CodexAccountSourceManaged, now)
	done := make(chan struct{}, 2)
	for range 2 {
		go func() {
			_, _ = manager.capacity.ensureOne(context.Background(), record, factory.capabilities, false)
			done <- struct{}{}
		}()
	}
	<-started
	close(release)
	<-done
	<-done
	if factory.opens != 1 {
		t.Fatalf("opens = %d, want one", factory.opens)
	}
	if _, err := manager.capacity.ensureOne(context.Background(), record, factory.capabilities, false); err != nil {
		t.Fatal(err)
	}
	if factory.opens != 1 {
		t.Fatalf("fresh cache opened %d clients, want one", factory.opens)
	}
	if got := manager.capacity.snapshot(record.Snapshot.ID); got.State != domain.CodexCapacityAvailable {
		t.Fatalf("snapshot = %#v", got)
	}
}

func TestCodexCapacityRequestCancellationDoesNotCancelSharedRead(t *testing.T) {
	now := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	started, release := make(chan struct{}, 1), make(chan struct{})
	client := &fakeCodexAccountClient{
		capacityStarted: started, capacityRelease: release,
		capacity: ports.CodexCapacityObservation{ObservedAt: now, Overall: &domain.CodexCapacityBucket{LimitID: "codex", Reached: domain.CodexCapacityNotReached, Primary: &domain.CodexCapacityWindow{UsedPercent: 35}}},
	}
	supported := domain.CodexCapabilityObservation{State: domain.CodexCapabilitySupported}
	factory := &fakeCodexAccountFactory{capabilities: domain.CodexAccountCapabilities{CapacityRead: supported}, open: func(ports.CodexAccountContext) (ports.CodexAccountClient, error) { return client, nil }}
	manager := newTestCodexAccountManager(t, factory, nil)
	manager.now = func() time.Time { return now }
	manager.capacity.now = manager.now
	record := codexCapacityTestRecord(t.TempDir(), "existing", domain.CodexAccountSourceManaged, now)
	waitCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := manager.capacity.ensureOne(waitCtx, record, factory.capabilities, false)
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("wait error = %v, want context cancellation", err)
	}
	close(release)
	if _, err := manager.capacity.ensureOne(context.Background(), record, factory.capabilities, false); err != nil {
		t.Fatalf("join shared read: %v", err)
	}
	if got := manager.capacity.snapshot(record.Snapshot.ID); got.State != domain.CodexCapacityAvailable {
		t.Fatalf("shared read was cancelled: %#v", got)
	}
}

func TestCodexCapacityReadsShareTwoProcessLimit(t *testing.T) {
	now := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	started, release := make(chan struct{}, 3), make(chan struct{})
	client := &fakeCodexAccountClient{
		capacityStarted: started, capacityRelease: release,
		capacity: ports.CodexCapacityObservation{ObservedAt: now, Overall: &domain.CodexCapacityBucket{LimitID: "codex", Reached: domain.CodexCapacityNotReached, Primary: &domain.CodexCapacityWindow{UsedPercent: 1}}},
	}
	supported := domain.CodexCapabilityObservation{State: domain.CodexCapabilitySupported}
	factory := &fakeCodexAccountFactory{capabilities: domain.CodexAccountCapabilities{CapacityRead: supported}, open: func(ports.CodexAccountContext) (ports.CodexAccountClient, error) { return client, nil }}
	manager := newTestCodexAccountManager(t, factory, nil)
	manager.now = func() time.Time { return now }
	manager.capacity.now = manager.now
	done := make(chan struct{}, 3)
	for _, id := range []string{"one", "two", "three"} {
		record := codexCapacityTestRecord(t.TempDir(), id, domain.CodexAccountSourceManaged, now)
		go func() {
			_, _ = manager.capacity.ensureOne(context.Background(), record, factory.capabilities, false)
			done <- struct{}{}
		}()
	}
	<-started
	<-started
	select {
	case <-started:
		t.Fatal("third Codex app-server read started before a process slot was released")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-done
	<-done
	<-done
}

func TestCodexCapacityFailurePreservesLastKnownStateAsStale(t *testing.T) {
	now := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	client := &fakeCodexAccountClient{capacityErr: errors.New("provider unavailable")}
	supported := domain.CodexCapabilityObservation{State: domain.CodexCapabilitySupported}
	factory := &fakeCodexAccountFactory{capabilities: domain.CodexAccountCapabilities{CapacityRead: supported}, open: func(ports.CodexAccountContext) (ports.CodexAccountClient, error) { return client, nil }}
	manager := newTestCodexAccountManager(t, factory, nil)
	manager.now = func() time.Time { return now }
	manager.capacity.now = manager.now
	record := codexCapacityTestRecord(t.TempDir(), "existing", domain.CodexAccountSourceManaged, now)
	manager.capacity.updateFromEvent(record.Snapshot.ID, ports.CodexCapacityObservation{
		ObservedAt: now, Partial: true,
		CreditsReported: true, Credits: &domain.CodexCredits{Balance: creditsTestBalance("12.34"), ObservedAt: now},
		Overall: &domain.CodexCapacityBucket{LimitID: "codex", Reached: domain.CodexCapacityNotReached, Primary: &domain.CodexCapacityWindow{UsedPercent: 55}},
	})
	manager.capacity.invalidate(record.Snapshot.ID, false)
	snapshot, err := manager.capacity.ensureOne(context.Background(), record, factory.capabilities, true)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.State != domain.CodexCapacityAvailable || snapshot.Freshness != domain.AgentReadinessStale || snapshot.ReasonCode != domain.CodexCapacityReasonCheckFailed {
		t.Fatalf("failure did not preserve stale known state: %#v", snapshot)
	}
	if snapshot.Credits == nil || *snapshot.Credits.Balance != "12.34" || !snapshot.Credits.ObservedAt.Equal(now) {
		t.Fatal("failed read changed credits/time")
	}
}

func TestCodexCapacityRevokedAccessTokenDoesNotRefreshOrRetry(t *testing.T) {
	now := time.Date(2026, 9, 11, 9, 30, 0, 0, time.UTC)
	email := "person@example.com"
	var capacityReads atomic.Int32
	var refreshReads atomic.Int32
	client := &fakeCodexAccountClient{
		readFn: func(_ context.Context, _ bool) (ports.CodexAccountObservation, error) {
			refreshReads.Add(1)
			return ports.CodexAccountObservation{}, errors.New("capacity must not refresh authentication")
		},
		capacityFn: func(context.Context) (ports.CodexCapacityObservation, error) {
			capacityReads.Add(1)
			return ports.CodexCapacityObservation{}, ports.ErrCodexOAuthTokenRevoked
		},
	}
	supported := domain.CodexCapabilityObservation{State: domain.CodexCapabilitySupported}
	factory := &fakeCodexAccountFactory{capabilities: domain.CodexAccountCapabilities{CapacityRead: supported}, open: func(ports.CodexAccountContext) (ports.CodexAccountClient, error) { return client, nil }}
	manager := newTestCodexAccountManager(t, factory, nil)
	manager.now = func() time.Time { return now }
	manager.capacity.now = manager.now
	record := commitAuthorizedCodexCapacityTestRecord(t, manager, "cf1012ed-4416-47c1-bc84-926069374db6", email, now)

	snapshot, err := manager.capacity.ensureOne(context.Background(), record, factory.capabilities, true)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.State != domain.CodexCapacityUnknown || snapshot.ReasonCode != domain.CodexCapacityReasonSkippedSignedOut {
		t.Fatalf("capacity after rejection = %#v", snapshot)
	}
	if capacityReads.Load() != 1 || refreshReads.Load() != 0 {
		t.Fatalf("capacity reads = %d, refresh reads = %d", capacityReads.Load(), refreshReads.Load())
	}
	latest, _ := manager.catalog.record(record.Snapshot.ID)
	if latest.Snapshot.Authentication.State != domain.AgentAuthenticationUnauthorized {
		t.Fatalf("definitive rejection was not routed to authentication: %#v", latest.Snapshot.Authentication)
	}
}

func TestCodexCapacitySuccessDoesNotMutateAuthentication(t *testing.T) {
	now := time.Date(2026, 9, 11, 9, 30, 0, 0, time.UTC)
	email := "person@example.com"
	client := &fakeCodexAccountClient{capacity: ports.CodexCapacityObservation{ObservedAt: now}}
	supported := domain.CodexCapabilityObservation{State: domain.CodexCapabilitySupported}
	factory := &fakeCodexAccountFactory{capabilities: domain.CodexAccountCapabilities{CapacityRead: supported}, open: func(ports.CodexAccountContext) (ports.CodexAccountClient, error) { return client, nil }}
	manager := newTestCodexAccountManager(t, factory, nil)
	manager.now = func() time.Time { return now }
	manager.capacity.now = manager.now
	record := commitAuthorizedCodexCapacityTestRecord(t, manager, "72eef9ac-8f87-47bb-a8cc-e9380823688d", email, now)
	record, _ = manager.catalog.record(record.Snapshot.ID)
	before := record.Snapshot.Authentication

	if _, err := manager.capacity.ensureOne(context.Background(), record, factory.capabilities, true); err != nil {
		t.Fatal(err)
	}
	latest, _ := manager.catalog.record(record.Snapshot.ID)
	if !reflect.DeepEqual(latest.Snapshot.Authentication, before) {
		t.Fatalf("capacity success mutated authentication: before=%#v after=%#v", before, latest.Snapshot.Authentication)
	}
	verified, reauthenticationRequired := manager.authenticationVerification(record.Snapshot.ID)
	if verified || reauthenticationRequired {
		t.Fatalf("capacity success mutated authentication evidence: verified=%t reauthentication=%t", verified, reauthenticationRequired)
	}
}

func TestCodexCapacityDefinitiveRejectionRequiresSignInAgain(t *testing.T) {
	now := time.Date(2026, 9, 11, 9, 30, 0, 0, time.UTC)
	email := "person@example.com"
	var capacityReads atomic.Int32
	var refreshReads atomic.Int32
	client := &fakeCodexAccountClient{
		readFn: func(_ context.Context, refresh bool) (ports.CodexAccountObservation, error) {
			if !refresh {
				return ports.CodexAccountObservation{}, errors.New("refresh was not requested")
			}
			refreshReads.Add(1)
			return ports.CodexAccountObservation{Authentication: domain.AgentAuthenticationAuthorized, Method: domain.CodexAuthMethodChatGPT, Email: &email}, nil
		},
		capacityFn: func(context.Context) (ports.CodexCapacityObservation, error) {
			capacityReads.Add(1)
			return ports.CodexCapacityObservation{}, ports.ErrCodexOAuthTokenRevoked
		},
	}
	supported := domain.CodexCapabilityObservation{State: domain.CodexCapabilitySupported}
	factory := &fakeCodexAccountFactory{capabilities: domain.CodexAccountCapabilities{CapacityRead: supported}, open: func(ports.CodexAccountContext) (ports.CodexAccountClient, error) { return client, nil }}
	manager := newTestCodexAccountManager(t, factory, nil)
	manager.now = func() time.Time { return now }
	manager.capacity.now = manager.now
	record := commitAuthorizedCodexCapacityTestRecord(t, manager, "6661e336-c326-4885-b20f-719b5a073a14", email, now)

	snapshot, err := manager.capacity.ensureOne(context.Background(), record, factory.capabilities, true)
	if err != nil {
		t.Fatal(err)
	}
	if capacityReads.Load() != 1 || refreshReads.Load() != 0 {
		t.Fatalf("capacity reads = %d, refresh reads = %d", capacityReads.Load(), refreshReads.Load())
	}
	latest, _ := manager.catalog.record(record.Snapshot.ID)
	if latest.Snapshot.Authentication.State != domain.AgentAuthenticationUnauthorized || latest.Snapshot.Authentication.ReasonCode != domain.AgentReadinessReasonUnauthorized {
		t.Fatalf("revoked account authentication = %#v", latest.Snapshot.Authentication)
	}
	if snapshot.State != domain.CodexCapacityUnknown || snapshot.ReasonCode != domain.CodexCapacityReasonSkippedSignedOut {
		t.Fatalf("revoked account capacity = %#v", snapshot)
	}
	manager.mu.Lock()
	reauthenticationRequired := manager.auth[record.Snapshot.ID].reauthenticationRequired
	manager.mu.Unlock()
	if !reauthenticationRequired {
		t.Fatal("revoked account was not marked for reauthentication")
	}
}

func TestCodexCapacityTemporaryFailureDoesNotSignAccountOut(t *testing.T) {
	now := time.Date(2026, 9, 11, 9, 30, 0, 0, time.UTC)
	email := "person@example.com"
	client := &fakeCodexAccountClient{capacityErr: ports.ErrCodexCapacityProviderUnavailable}
	supported := domain.CodexCapabilityObservation{State: domain.CodexCapabilitySupported}
	factory := &fakeCodexAccountFactory{capabilities: domain.CodexAccountCapabilities{CapacityRead: supported}, open: func(ports.CodexAccountContext) (ports.CodexAccountClient, error) { return client, nil }}
	manager := newTestCodexAccountManager(t, factory, nil)
	manager.now = func() time.Time { return now }
	manager.capacity.now = manager.now
	record := commitAuthorizedCodexCapacityTestRecord(t, manager, "ff2e5860-7276-4843-92e9-07905cc763a6", email, now)

	snapshot, err := manager.capacity.ensureOne(context.Background(), record, factory.capabilities, true)
	if err != nil {
		t.Fatal(err)
	}
	latest, _ := manager.catalog.record(record.Snapshot.ID)
	if latest.Snapshot.Authentication.State != domain.AgentAuthenticationAuthorized {
		t.Fatalf("transient failure signed the account out: %#v", latest.Snapshot.Authentication)
	}
	if snapshot.ReasonCode != domain.CodexCapacityReasonProviderUnavailable {
		t.Fatalf("temporary failure = %#v", snapshot)
	}
}

func TestCodexCapacityFailureClassificationIsSpecificAndSafe(t *testing.T) {
	for _, test := range []struct {
		name     string
		err      error
		wantCode string
	}{
		{"timeout", context.DeadlineExceeded, domain.CodexCapacityReasonCheckTimeout},
		{"interrupted", context.Canceled, domain.CodexCapacityReasonCheckStopped},
		{"revoked OAuth token", ports.ErrCodexOAuthTokenRevoked, domain.CodexCapacityReasonSkippedSignedOut},
		{"provider rejected", ports.ErrCodexCapacityRequestRejected, domain.CodexCapacityReasonProviderRejected},
		{"provider unavailable", ports.ErrCodexCapacityProviderUnavailable, domain.CodexCapacityReasonProviderUnavailable},
		{"unknown", errors.New("private provider response with secret-token"), domain.CodexCapacityReasonCheckFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			code, reason := classifyCodexCapacityReadFailure(test.err)
			if code != test.wantCode {
				t.Fatalf("code = %q, want %q", code, test.wantCode)
			}
			if reason == "" || reason == test.err.Error() {
				t.Fatalf("reason was empty or retained the raw error: %q", reason)
			}
		})
	}
}

func TestCodexCapacityClientStartFailureDoesNotExposeRawError(t *testing.T) {
	now := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	supported := domain.CodexCapabilityObservation{State: domain.CodexCapabilitySupported}
	factory := &fakeCodexAccountFactory{
		capabilities: domain.CodexAccountCapabilities{CapacityRead: supported},
		open: func(ports.CodexAccountContext) (ports.CodexAccountClient, error) {
			return nil, errors.New("failed to start with secret-token")
		},
	}
	manager := newTestCodexAccountManager(t, factory, nil)
	manager.now = func() time.Time { return now }
	manager.capacity.now = manager.now
	record := codexCapacityTestRecord(t.TempDir(), "existing", domain.CodexAccountSourceManaged, now)

	snapshot, err := manager.capacity.ensureOne(context.Background(), record, factory.capabilities, true)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.ReasonCode != domain.CodexCapacityReasonClientStartFailed {
		t.Fatalf("reason code = %q, want %q", snapshot.ReasonCode, domain.CodexCapacityReasonClientStartFailed)
	}
	if snapshot.Reason == "" || snapshot.Reason == "failed to start with secret-token" {
		t.Fatalf("reason was empty or retained the raw error: %q", snapshot.Reason)
	}
}

func codexCapacityTestRecord(home, id string, source domain.CodexAccountSource, now time.Time) codexAccountRecord {
	return codexAccountRecord{Home: home, Snapshot: domain.CodexAccountSnapshot{
		ID: id, Source: source, Status: domain.CodexAccountStatusValid,
		Authentication: successfulAuthentication(now, domain.AgentAuthenticationAuthorized, domain.AgentReadinessReasonAuthorized, "authorized"),
		AuthMethod:     domain.CodexAuthMethodChatGPT,
	}}
}

func commitAuthorizedCodexCapacityTestRecord(t *testing.T, manager *codexAccountManager, operationID, email string, now time.Time) codexAccountRecord {
	t.Helper()
	manager.catalog.newID = func() string { return testAccountID }
	record := commitTestAccount(t, manager.catalog, manager.pendingRoot, operationID, ports.CodexAccountObservation{
		Authentication: domain.AgentAuthenticationAuthorized,
		Method:         domain.CodexAuthMethodChatGPT,
		Email:          &email,
	})
	manager.catalog.updateSnapshot(record.Snapshot.ID, func(snapshot *domain.CodexAccountSnapshot) {
		snapshot.Authentication = successfulAuthentication(now, domain.AgentAuthenticationAuthorized, domain.AgentReadinessReasonAuthorized, "authorized")
	})
	record, _ = manager.catalog.record(record.Snapshot.ID)
	return record
}

func TestCodexCapacityHeadlineMatrix(t *testing.T) {
	now := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name    string
		used    float64
		reached domain.CodexCapacityReachedState
		want    domain.CodexCapacityState
	}{
		{"available", 74.9, domain.CodexCapacityNotReached, domain.CodexCapacityAvailable},
		{"near threshold", 75, domain.CodexCapacityNotReached, domain.CodexCapacityNearLimit},
		{"one hundred", 100, domain.CodexCapacityNotReached, domain.CodexCapacityExhausted},
		{"provider reached", 12, domain.CodexCapacityReached, domain.CodexCapacityExhausted},
	} {
		t.Run(test.name, func(t *testing.T) {
			observation := ports.CodexCapacityObservation{ObservedAt: now, Overall: &domain.CodexCapacityBucket{
				LimitID: "codex", Reached: test.reached,
				Primary: &domain.CodexCapacityWindow{UsedPercent: test.used},
			}}
			got := capacitySnapshotFromObservation(observation, now, now)
			if got.State != test.want {
				t.Fatalf("state = %q, want %q", got.State, test.want)
			}
		})
	}
}

func TestSparseCodexCapacityEventPreservesAdditionalBuckets(t *testing.T) {
	now := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	current := capacitySnapshotFromObservation(ports.CodexCapacityObservation{
		ObservedAt:        now,
		Plan:              testStringPointer("pro"),
		Overall:           &domain.CodexCapacityBucket{LimitID: "codex", Reached: domain.CodexCapacityNotReached, Primary: &domain.CodexCapacityWindow{UsedPercent: 40}},
		AdditionalBuckets: []domain.CodexCapacityBucket{{LimitID: "spark", Reached: domain.CodexCapacityNotReached, Primary: &domain.CodexCapacityWindow{UsedPercent: 10}}},
		ResetCredits:      &domain.CodexResetCreditsSummary{AvailableCount: 2},
	}, now, now)
	later := now.Add(time.Minute)
	merged := mergeCapacityObservation(current, ports.CodexCapacityObservation{
		ObservedAt: later, Partial: true,
		Overall:           &domain.CodexCapacityBucket{LimitID: "codex", Reached: domain.CodexCapacityReachUnknown, Secondary: &domain.CodexCapacityWindow{UsedPercent: 81}},
		AdditionalBuckets: []domain.CodexCapacityBucket{{LimitID: "event-only", Reached: domain.CodexCapacityReached}},
	}, later)
	if merged.Overall == nil || merged.Overall.Primary == nil || merged.Overall.Secondary == nil {
		t.Fatalf("sparse merge erased an overall window: %#v", merged.Overall)
	}
	if len(merged.AdditionalBuckets) != 1 || merged.AdditionalBuckets[0].LimitID != "spark" {
		t.Fatalf("sparse merge erased additional buckets: %#v", merged.AdditionalBuckets)
	}
	if merged.ResetCredits == nil || merged.ResetCredits.AvailableCount != 2 {
		t.Fatalf("sparse merge erased reset credits: %#v", merged.ResetCredits)
	}
	if merged.State != domain.CodexCapacityNearLimit || merged.UsedPercent == nil || *merged.UsedPercent != 81 {
		t.Fatalf("merged headline = %#v", merged)
	}
}

func testStringPointer(value string) *string { return &value }

func TestCodexCreditsMergeOwnershipAndInvalidation(t *testing.T) {
	at := time.Date(2026, 11, 22, 1, 0, 0, 0, time.UTC)
	balance := "-0.25"
	has := false
	credits := &domain.CodexCredits{Balance: &balance, HasCredits: &has, ObservedAt: at}
	observation := ports.CodexCapacityObservation{Credits: credits, CreditsReported: true, ObservedAt: at}
	current := capacitySnapshotFromObservation(observation, at, at)
	*credits.Balance = "mutated"
	if *current.Credits.Balance != "-0.25" {
		t.Fatal("snapshot aliases source")
	}
	later := at.Add(time.Minute)
	omitted := mergeCapacityObservation(current, ports.CodexCapacityObservation{Partial: true, ObservedAt: later}, later)
	if !reflect.DeepEqual(omitted.Credits, current.Credits) || omitted.Credits == current.Credits {
		t.Fatal("sparse omission lost value/time or aliases")
	}
	cleared := mergeCapacityObservation(current, ports.CodexCapacityObservation{Partial: true, CreditsReported: true, ObservedAt: later}, later)
	if cleared.Credits != nil {
		t.Fatal("explicit null did not clear")
	}
	replacement := &domain.CodexCredits{Balance: creditsTestBalance("0"), ObservedAt: later}
	updated := mergeCapacityObservation(current, ports.CodexCapacityObservation{Partial: true, CreditsReported: true, Credits: replacement, ObservedAt: later}, later)
	if updated.Credits == nil || *updated.Credits.Balance != "0" || !updated.Credits.ObservedAt.Equal(later) || updated.Credits.HasCredits != nil {
		t.Fatal("replacement did not preserve new value, time and missing flag")
	}
	*replacement.Balance = "caller"
	if *updated.Credits.Balance != "0" {
		t.Fatal("updated credits alias source")
	}

	full := mergeCapacityObservation(current, ports.CodexCapacityObservation{ObservedAt: later}, later)
	if full.Credits != nil {
		t.Fatal("full absence retained credits")
	}
	manager := newTestCodexAccountManager(t, nil, nil)
	manager.capacity.now = func() time.Time { return at }
	manager.capacity.replace("A", current, "test")
	manager.capacity.replace("B", current, "test")
	*current.Credits.Balance = "outside"
	a := manager.capacity.snapshot("A")
	*a.Credits.HasCredits = true
	if *manager.capacity.snapshot("A").Credits.HasCredits || *manager.capacity.snapshot("B").Credits.HasCredits {
		t.Fatal("boolean pointer ownership leaked")
	}
	*a.Credits.Balance = "caller"
	if *manager.capacity.snapshot("A").Credits.Balance != "-0.25" || *manager.capacity.snapshot("B").Credits.Balance != "-0.25" {
		t.Fatal("snapshot/account ownership leaked")
	}
	retained := manager.capacity.preserveFailure("A", domain.CodexCapacityReasonCheckFailed, "failed")
	if retained.Credits == nil || !retained.Credits.ObservedAt.Equal(at) {
		t.Fatal("failure lost credits/time")
	}
	manager.capacity.invalidate("A", true)
	if manager.capacity.snapshot("A").Credits != nil || manager.capacity.snapshot("B").Credits == nil {
		t.Fatal("invalidation crossed accounts")
	}
	manager.capacity.removeAccounts([]string{"B"})
	if manager.capacity.snapshot("B").Credits != nil {
		t.Fatal("removal retained credits")
	}
}

func creditsTestBalance(value string) *string { return &value }

func TestCodexCreditsConcurrentSnapshots(t *testing.T) {
	manager := newTestCodexAccountManager(t, nil, nil)
	at := time.Date(2026, 11, 22, 1, 0, 0, 0, time.UTC)
	manager.capacity.now = func() time.Time { return at }
	var workers sync.WaitGroup
	for range 4 {
		workers.Go(func() {
			for range 100 {
				observation := ports.CodexCapacityObservation{Partial: true, CreditsReported: true, Credits: &domain.CodexCredits{Balance: creditsTestBalance("0"), ObservedAt: at}, ObservedAt: at}
				manager.capacity.updateFromEvent("A", observation)
				*observation.Credits.Balance = "caller"
				snapshot := manager.capacity.snapshot("A")
				if *snapshot.Credits.Balance != "0" {
					t.Error("shared credits pointer")
				}
				*snapshot.Credits.Balance = "reader"
			}
		})
	}
	workers.Wait()
}

func TestCodexCreditsEvidenceFromReadsEventsFailureAndInvalidation(t *testing.T) {
	at := time.Date(2026, 11, 21, 20, 59, 0, 0, time.UTC)
	supported := domain.CodexCapabilityObservation{State: domain.CodexCapabilitySupported}
	client := &fakeCodexAccountClient{capacityErr: errors.New("mock read failure")}
	factory := &fakeCodexAccountFactory{capabilities: domain.CodexAccountCapabilities{CapacityRead: supported}, open: func(ports.CodexAccountContext) (ports.CodexAccountClient, error) { return client, nil }}
	manager := newTestCodexAccountManager(t, factory, nil)
	manager.now = func() time.Time { return at }
	manager.capacity.now = manager.now
	record := codexCapacityTestRecord(t.TempDir(), "existing", domain.CodexAccountSourceManaged, at)
	cold, err := manager.capacity.ensureOne(context.Background(), record, factory.capabilities, true)
	if err != nil {
		t.Fatal(err)
	}
	if cold.Credits != nil || cold.CreditsReported {
		t.Fatal("cold failed read invented credits evidence")
	}
	sparse := mergeCapacityObservation(cold, ports.CodexCapacityObservation{Partial: true, ObservedAt: at}, at)
	if sparse.CreditsReported {
		t.Fatal("sparse omission invented clear evidence")
	}
	known := ports.CodexCapacityObservation{Partial: true, CreditsReported: true, Credits: &domain.CodexCredits{Balance: creditsTestBalance("12.3400"), ObservedAt: at}, ObservedAt: at}
	manager.capacity.updateFromEvent(record.Snapshot.ID, known)
	manager.capacity.updateFromEvent("B", known)
	manager.capacity.invalidate(record.Snapshot.ID, false)
	failed, err := manager.capacity.ensureOne(context.Background(), record, factory.capabilities, true)
	if err != nil {
		t.Fatal(err)
	}
	if !failed.CreditsReported || failed.Credits == nil || *failed.Credits.Balance != "12.3400" || !failed.Credits.ObservedAt.Equal(at) {
		t.Fatal("warm failure lost evidence/value/time")
	}
	for _, observation := range []ports.CodexCapacityObservation{
		{ObservedAt: at},
		{Partial: true, CreditsReported: true, ObservedAt: at},
	} {
		snapshot := mergeCapacityObservation(failed, observation, at)
		if !snapshot.CreditsReported || snapshot.Credits != nil {
			t.Fatal("completed absent or explicit null did not clear")
		}
		next := mergeCapacityObservation(snapshot, ports.CodexCapacityObservation{Partial: true, ObservedAt: at}, at)
		if !next.CreditsReported || next.Credits != nil {
			t.Fatal("sparse omission erased clear evidence")
		}
	}
	manager.capacity.invalidate(record.Snapshot.ID, true)
	cleared := manager.capacity.snapshot(record.Snapshot.ID)
	if !cleared.CreditsReported || cleared.Credits != nil {
		t.Fatal("account invalidation did not establish clear")
	}
	afterFailure, err := manager.capacity.ensureOne(context.Background(), record, factory.capabilities, true)
	if err != nil {
		t.Fatal(err)
	}
	if !afterFailure.CreditsReported || afterFailure.Credits != nil {
		t.Fatal("failed read erased explicit invalidation")
	}
	afterFailure = manager.capacity.preserveFailure(record.Snapshot.ID, domain.CodexCapacityReasonCheckFailed, "mock failure")
	if !afterFailure.CreditsReported || afterFailure.Credits != nil {
		t.Fatal("failed gate erased explicit invalidation")
	}
	manager.capacity.updateFromEvent(record.Snapshot.ID, ports.CodexCapacityObservation{Partial: true, ObservedAt: at})
	if got := manager.capacity.snapshot(record.Snapshot.ID); !got.CreditsReported || got.Credits != nil {
		t.Fatal("cold sparse omission erased explicit clear")
	}
	other := manager.capacity.snapshot("B")
	if other.Credits == nil || *other.Credits.Balance != "12.3400" || !other.Credits.ObservedAt.Equal(at) {
		t.Fatal("account clear crossed B")
	}
}
