package cli

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/daemonmeta"
	"github.com/aoagents/agent-orchestrator/backend/internal/runfile"
)

func TestVersionBuildMetadata(t *testing.T) {
	previousVersion, previousCommit, previousDate := Version, Commit, Date
	previousBuild, previousFlavor := daemonmeta.BuildNumber, desktopFlavor
	t.Cleanup(func() {
		Version, Commit, Date = previousVersion, previousCommit, previousDate
		daemonmeta.BuildNumber, desktopFlavor = previousBuild, previousFlavor
	})
	Version, Commit, Date = "0.15.3", "abc123def456", "2026-11-22T11:00:00Z"
	daemonmeta.BuildNumber, desktopFlavor = "abc123def-261122190000", "fleet-portable"
	setConfigEnv(t)
	t.Setenv("AO_FLEET_BUILD_NUMBER", "runtime-must-not-override-the-build")

	for _, arg := range []string{"version", "-v", "--version"} {
		out, _, err := executeCLI(t, Deps{}, arg)
		if err != nil || !strings.Contains(out, "AO Fleet 0.15.3 build abc123def-261122190000") {
			t.Fatalf("ao %s: output=%q err=%v", arg, out, err)
		}
	}
	out, _, err := executeCLI(t, Deps{}, "version", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var metadata map[string]string
	if err := json.Unmarshal([]byte(out), &metadata); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"version": Version, "buildNumber": daemonmeta.BuildNumber, "commit": Commit, "date": Date} {
		if metadata[key] != want {
			t.Errorf("%s = %q, want %q", key, metadata[key], want)
		}
	}
}

func TestStatusReportsRunningDaemonBuild(t *testing.T) {
	cfg := setConfigEnv(t)
	if err := runfile.Write(cfg.runFile, runfile.Info{PID: os.Getpid(), Port: 12345, StartedAt: time.Unix(100, 0).UTC()}); err != nil {
		t.Fatal(err)
	}
	deps := Deps{
		ProcessAlive: func(pid int) bool { return pid == os.Getpid() },
		HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			status := "ok"
			if req.URL.Path == "/readyz" {
				status = "ready"
			}
			body, _ := json.Marshal(map[string]any{
				"status": status, "service": daemonmeta.ServiceName, "pid": os.Getpid(),
				"version": "0.77.88", "buildNumber": "def456abc-261122190001",
			})
			return jsonResponse(http.StatusOK, string(body)), nil
		})},
	}
	out, _, err := executeCLI(t, deps, "status", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var status daemonStatus
	if err := json.Unmarshal([]byte(out), &status); err != nil {
		t.Fatal(err)
	}
	if status.State != stateReady || status.Version != "0.77.88" || status.BuildNumber != "def456abc-261122190001" {
		t.Fatalf("status did not report the running daemon's build: %s", out)
	}
	out, _, err = executeCLI(t, deps, "status")
	if err != nil || !strings.Contains(out, "version: 0.77.88") || !strings.Contains(out, "build: def456abc-261122190001") {
		t.Fatalf("status output=%q err=%v", out, err)
	}
}
