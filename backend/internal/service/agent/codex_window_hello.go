package agent

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// CodexWindowHelloResult describes only the fixed model hello. Starting an
// auth/quota client does not change dispatchState. No native output is retained.
type CodexWindowHelloResult struct {
	AccountID        string     `json:"accountId"`
	Outcome          string     `json:"outcome" enum:"sent,unsupported,not_ready,account_changed,unknown,exhausted,not_due,send_failed,timed_out,cancelled"`
	ReasonCode       string     `json:"reasonCode" enum:"hello_completed,native_surface_unsupported,auth_method_unsupported,managed_binary_unavailable,native_surface_unknown,account_not_ready,operation_in_progress,active_account_changed,quota_read_failed,quota_incomplete,quota_group_unknown,five_hour_state_unknown,quota_not_fresh,clock_invalid,weekly_exhausted,applicable_limit_reached,five_hour_not_expired,process_start_failed,native_send_failed,native_result_unknown,output_limit_exceeded,operation_timeout,operation_cancelled"`
	DispatchState    string     `json:"dispatchState" enum:"not_dispatched,may_have_dispatched,completed"`
	FinishedAt       time.Time  `json:"finishedAt"`
	QuotaCheckedAt   *time.Time `json:"quotaCheckedAt,omitempty" nullable:"false"`
	ProcessStartedAt *time.Time `json:"processStartedAt,omitempty" nullable:"false"`
}

// SendCodexWindowHello sends no arbitrary caller content and never initializes,
// reconciles, selects or changes an account. Console owns scheduling/cooldown.
func (s *Service) SendCodexWindowHello(ctx context.Context, expectedActiveAccountID string) (result CodexWindowHelloResult, err error) {
	result = CodexWindowHelloResult{AccountID: expectedActiveAccountID, DispatchState: "not_dispatched"}
	m := s.codexAccounts
	now := func() time.Time { return time.Now().UTC() }
	if m != nil {
		now = func() time.Time { return m.now().UTC() }
	}
	started := now()
	defer func() {
		result.FinishedAt = now().UTC()
		if m != nil {
			m.logger.Info("Codex window hello finished", "reason", result.ReasonCode, "dispatch_state", result.DispatchState, "duration_ms", max(int64(0), min(int64(50000), result.FinishedAt.Sub(started).Milliseconds())))
		}
	}()
	finish := func(outcome, reason string) (CodexWindowHelloResult, error) {
		result.Outcome, result.ReasonCode = outcome, reason
		return result, nil
	}
	if m == nil || m.operationGate == nil {
		return finish("not_ready", "account_not_ready")
	}
	workCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	stopDaemonCancel := context.AfterFunc(m.ctx, cancel)
	defer stopDaemonCancel()
	if m.ctx.Err() != nil {
		cancel()
	}
	contextResult := func(cause error) (CodexWindowHelloResult, error) {
		if errors.Is(cause, context.DeadlineExceeded) {
			return finish("timed_out", "operation_timeout")
		}
		return finish("cancelled", "operation_cancelled")
	}
	if workCtx.Err() != nil {
		return contextResult(workCtx.Err())
	}
	m.mu.Lock()
	if m.windowHelloInFlight || (m.login != nil && !terminalLoginStatus(m.login.snapshot.Status)) {
		m.mu.Unlock()
		return finish("not_ready", "operation_in_progress")
	}
	m.windowHelloInFlight = true
	m.mu.Unlock()
	defer func() { m.mu.Lock(); m.windowHelloInFlight = false; m.mu.Unlock() }()
	// AcquireShared is deliberately called directly, even for a saved home.
	release, gateErr := m.operationGate.AcquireShared(workCtx)
	if gateErr != nil {
		if workCtx.Err() != nil {
			return contextResult(workCtx.Err())
		}
		return finish("not_ready", "operation_in_progress")
	}
	defer release()
	record, reason := m.windowHelloRecord(expectedActiveAccountID)
	if reason != "" {
		switch reason {
		case "auth_method_unsupported":
			return finish("unsupported", reason)
		case "active_account_changed":
			return finish("account_changed", reason)
		default:
			return finish("not_ready", reason)
		}
	}
	if !m.windowHelloSameIdentity(record) {
		return finish("not_ready", "account_not_ready")
	}
	factory, ok := m.factory.(ports.CodexWindowHelloFactory)
	if !ok {
		return finish("unsupported", "native_surface_unsupported")
	}
	createScratch := m.windowHelloScratch
	if createScratch == nil {
		createScratch = m.createWindowHelloScratch
	}
	dir, cleanup, scratchErr := createScratch()
	if scratchErr != nil {
		return finish("not_ready", "account_not_ready")
	}
	defer cleanup()
	record.useSavedHome = true
	native, reason := factory.PrepareWindowHello(workCtx, m.accountContext(record), dir)
	if workCtx.Err() != nil {
		if native != nil {
			_ = native.Close()
		}
		return contextResult(workCtx.Err())
	}
	if reason != "" || native == nil {
		if reason == "native_surface_unsupported" {
			return finish("unsupported", reason)
		}
		if reason != "managed_binary_unavailable" && reason != "account_not_ready" {
			reason = "native_surface_unknown"
		}
		return finish("not_ready", reason)
	}
	defer native.Close()
	readCtx, readCancel := context.WithTimeout(workCtx, 10*time.Second)
	readStarted := now()
	observation, readErr := native.ReadCapacity(readCtx)
	readCancel()
	checked := now().UTC()
	if workCtx.Err() != nil {
		return contextResult(workCtx.Err())
	}
	if !m.windowHelloSameIdentity(record) {
		return finish("account_changed", "active_account_changed")
	}
	if readErr != nil {
		return finish("unknown", "quota_read_failed")
	}
	if readStarted.Before(started) {
		return finish("unknown", "clock_invalid")
	}
	if !observation.Partial && observation.WindowHelloEvidence != nil && observation.WindowHelloEvidence.Complete {
		result.QuotaCheckedAt = &checked
	}
	admit := func() error {
		if workCtx.Err() != nil {
			return workCtx.Err()
		}
		if !m.windowHelloSameIdentity(record) {
			return ports.ErrCodexGlobalAccountChanged
		}
		outcome, why := windowHelloQuota(observation, readStarted, checked, now())
		if why != "" {
			result.Outcome, result.ReasonCode = outcome, why
			return errWindowHelloAdmission
		}
		return nil
	}
	if admissionErr := admit(); admissionErr != nil {
		if errors.Is(admissionErr, ports.ErrCodexGlobalAccountChanged) {
			return finish("account_changed", "active_account_changed")
		}
		if errors.Is(admissionErr, errWindowHelloAdmission) {
			return result, nil
		}
		return contextResult(admissionErr)
	}
	execCtx, execCancel := context.WithTimeout(workCtx, 30*time.Second)
	defer execCancel()
	// External changes cannot recall an already submitted turn. Monitor them
	// during execution as well as at the exact Start and success boundaries.
	drift := make(chan struct{})
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-execCtx.Done():
				return
			case <-ticker.C:
				if !m.windowHelloSameIdentity(record) {
					close(drift)
					execCancel()
					return
				}
			}
		}
	}()
	reason, sendErr := native.Hello(execCtx, admit, func() { at := now().UTC(); result.ProcessStartedAt = &at; result.DispatchState = "may_have_dispatched" })
	execErr := execCtx.Err()
	execCancel()
	<-monitorDone
	select {
	case <-drift:
		return finish("account_changed", "active_account_changed")
	default:
	}
	if !m.windowHelloSameIdentity(record) || errors.Is(sendErr, ports.ErrCodexGlobalAccountChanged) {
		return finish("account_changed", "active_account_changed")
	}
	if errors.Is(sendErr, errWindowHelloAdmission) {
		return result, nil
	}
	if workCtx.Err() != nil {
		return contextResult(workCtx.Err())
	}
	if execErr != nil {
		return contextResult(execErr)
	}
	if sendErr != nil {
		return finish("send_failed", "native_send_failed")
	}
	if result.ProcessStartedAt != nil && (result.ProcessStartedAt.Before(checked) || now().Before(*result.ProcessStartedAt)) {
		return finish("send_failed", "native_result_unknown")
	}
	if reason == "hello_completed" && result.ProcessStartedAt != nil {
		result.DispatchState = "completed"
		return finish("sent", reason)
	}
	switch reason {
	case "process_start_failed", "native_send_failed", "native_result_unknown", "output_limit_exceeded":
	default:
		reason = "native_result_unknown"
	}
	return finish("send_failed", reason)
}

var errWindowHelloAdmission = errors.New("window hello admission refused")

func (m *codexAccountManager) createWindowHelloScratch() (string, func(), error) {
	root := filepath.Join(filepath.Dir(m.catalog.root), "window-hello")
	if err := ensurePrivateDirectory(root); err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp(root, "attempt-")
	if err != nil {
		return "", nil, err
	}
	// The exact generated child is the only removal target; never a home/root.
	cleanup := func() { _ = os.RemoveAll(dir) }
	if err := ensurePrivateDirectory(dir); err != nil {
		cleanup()
		return "", nil, err
	}
	return dir, cleanup, nil
}

func (m *codexAccountManager) windowHelloRecord(expected string) (codexAccountRecord, string) {
	m.mu.Lock()
	ready := m.accountStoreReady && m.reconciliation.Status == domain.CodexDeviceReconciliationVerified && m.reconciliation.ActiveAccountVerified && m.deviceCredentialPresent
	active := m.deviceAccountID
	login := m.login != nil && !terminalLoginStatus(m.login.snapshot.Status)
	m.mu.Unlock()
	if login {
		return codexAccountRecord{}, "operation_in_progress"
	}
	if !ready || expected == "" {
		return codexAccountRecord{}, "account_not_ready"
	}
	if active != expected {
		return codexAccountRecord{}, "active_account_changed"
	}
	record, ok := m.catalog.record(expected)
	if !ok || record.Snapshot.Status != domain.CodexAccountStatusValid {
		return record, "account_not_ready"
	}
	if record.Snapshot.AuthMethod != domain.CodexAuthMethodChatGPT {
		return record, "auth_method_unsupported"
	}
	if record.ProviderAccountID == "" || record.VerifiedAt.IsZero() || record.Snapshot.Authentication.State != domain.AgentAuthenticationAuthorized {
		return record, "account_not_ready"
	}
	return record, ""
}

func (m *codexAccountManager) windowHelloSameIdentity(record codexAccountRecord) bool {
	current, reason := m.windowHelloRecord(record.Snapshot.ID)
	if reason != "" || current.ProviderAccountID != record.ProviderAccountID || current.Home != record.Home || canonicalPath(record.Home) == m.globalHome {
		return false
	}
	if m.windowHelloIdentity != nil {
		return m.windowHelloIdentity(record)
	}
	if validateCodexDirectory(record.Home, true) != nil {
		return false
	}
	saved, err := readOpaqueCredential(filepath.Join(record.Home, codexCredentialFilename))
	if err != nil {
		return false
	}
	device, err := readDeviceOpaqueCredential(m.globalCredentialPath())
	if err != nil {
		return false
	}
	for _, data := range [][]byte{saved, device} {
		identity, err := parseCodexCredentialIdentity(data)
		if err != nil || identity.Method != domain.CodexAuthMethodChatGPT || identity.ProviderAccountID != record.ProviderAccountID {
			return false
		}
	}
	return true
}

func windowHelloQuota(o ports.CodexCapacityObservation, readStarted, checked, dispatch time.Time) (string, string) {
	if readStarted.IsZero() || checked.Before(readStarted) || dispatch.Before(checked) || (!o.ObservedAt.IsZero() && (o.ObservedAt.Before(readStarted) || o.ObservedAt.After(checked))) {
		return "unknown", "clock_invalid"
	}
	freshAt := checked
	if !o.ObservedAt.IsZero() {
		freshAt = o.ObservedAt
	}
	if dispatch.Sub(freshAt) > 5*time.Second {
		return "unknown", "quota_not_fresh"
	}
	e := o.WindowHelloEvidence
	if e == nil || o.Partial || !e.Complete {
		return "unknown", "quota_incomplete"
	}
	if !e.CanonicalGroup || o.Overall == nil || o.Overall.LimitID != "codex" {
		return "unknown", "quota_group_unknown"
	}
	if o.Overall.Reached == domain.CodexCapacityReached {
		return "exhausted", "applicable_limit_reached"
	}
	var five, week *domain.CodexCapacityWindow
	for _, w := range []*domain.CodexCapacityWindow{o.Overall.Primary, o.Overall.Secondary} {
		if w == nil || w.WindowDurationMinutes == nil || w.ResetsAt == nil || w.ResetsAt.Unix() <= 0 || math.IsNaN(w.UsedPercent) || math.IsInf(w.UsedPercent, 0) || w.UsedPercent < 0 || w.UsedPercent > 100 {
			return "unknown", "quota_incomplete"
		}
		switch *w.WindowDurationMinutes {
		case 300:
			if five != nil {
				return "unknown", "quota_incomplete"
			}
			five = w
		case 10080:
			if week != nil {
				return "unknown", "quota_incomplete"
			}
			week = w
		default:
			return "unknown", "quota_incomplete"
		}
	}
	if five == nil || week == nil {
		return "unknown", "quota_incomplete"
	}
	if !week.ResetsAt.After(dispatch) {
		return "unknown", "quota_incomplete"
	}
	if week.UsedPercent == 100 {
		return "exhausted", "weekly_exhausted"
	}
	if five.UsedPercent == 0 && five.ResetsAt.After(dispatch) {
		return "not_due", "five_hour_not_expired"
	}
	if five.UsedPercent != 0 || !five.ResetsAt.Before(readStarted) {
		return "unknown", "five_hour_state_unknown"
	}
	return "", ""
}
