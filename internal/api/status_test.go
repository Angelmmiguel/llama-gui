package api

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Angelmmiguel/llama-gui/internal/builds"
	"github.com/Angelmmiguel/llama-gui/internal/supervisor"
	"github.com/Angelmmiguel/llama-gui/internal/telemetry"
)

func TestStatus(t *testing.T) {
	h := newHarness(t)
	h.builds.list = []builds.Manifest{{ID: "b1-cpu", Tag: "b1", Backend: "cpu"}}
	h.builds.active = "b1-cpu"
	h.telemetry.snap.Models = []telemetry.Model{{ID: "a", Status: "loaded"}, {ID: "b", Status: "unloaded"}}
	code, body := h.sendJSON(t, http.MethodGet, "/api/v1/status", "")
	if code != http.StatusOK {
		t.Fatalf("code %d", code)
	}
	active, _ := body["active_build"].(map[string]any)
	if body["state"] != "running" || body["version"] != "v1" || body["capture"] != "bodies" || body["log_verbosity"] != 3.0 || body["uptime_seconds"] != 90.0 ||
		body["models_loaded"] != 1.0 || body["update_available"] != true || active["id"] != "b1-cpu" || active["tag"] != "b1" || active["backend"] != "cpu" {
		t.Errorf("body %v", body)
	}
}

func TestStatusWithoutABuild(t *testing.T) {
	h := newHarness(t)
	_, body := h.sendJSON(t, http.MethodGet, "/api/v1/status", "")
	if v, ok := body["active_build"]; !ok || v != nil {
		t.Errorf("active_build = %v", v)
	}
}

// The build is external before its probe has succeeded too, which is when the web app has
// no build to tell it from.
func TestStatusSaysTheBuildIsExternal(t *testing.T) {
	h := newHarness(t)
	_, body := h.sendJSON(t, http.MethodGet, "/api/v1/status", "")
	if body["external_build"] != false {
		t.Errorf("external_build = %v", body["external_build"])
	}
	h.builds.external = true
	_, body = h.sendJSON(t, http.MethodGet, "/api/v1/status", "")
	if body["external_build"] != true || body["active_build"] != nil {
		t.Errorf("body %v", body)
	}
}

func TestHardwareListsAreNeverNull(t *testing.T) {
	h := newHarness(t)
	_, body := h.sendJSON(t, http.MethodGet, "/api/v1/hardware", "")
	for _, key := range []string{"gpus", "render_nodes"} {
		if list, ok := body[key].([]any); !ok || len(list) != 0 {
			t.Errorf("%s: %v", key, body[key])
		}
	}
}

func TestHardware(t *testing.T) {
	h := newHarness(t)
	code, body := h.sendJSON(t, http.MethodGet, "/api/v1/hardware", "")
	cpu, _ := body["cpu"].(map[string]any)
	if code != http.StatusOK || cpu["model"] != "x" {
		t.Errorf("%d %v", code, body)
	}
}

func TestServerControl(t *testing.T) {
	h := newHarness(t)
	h.table(t, []route{
		{"start", http.MethodPost, "/api/v1/server/start", "", http.StatusAccepted, ""},
		{"stop", http.MethodPost, "/api/v1/server/stop", "", http.StatusOK, ""},
		{"restart", http.MethodPost, "/api/v1/server/restart", "", http.StatusAccepted, ""},
		{"get is not allowed", http.MethodGet, "/api/v1/server/start", "", http.StatusMethodNotAllowed, ""},
	})
	if len(h.server.calls) != 3 {
		t.Errorf("calls %v", h.server.calls)
	}
	h.server.err = supervisor.ErrNoBuild
	h.table(t, []route{{"no build", http.MethodPost, "/api/v1/server/start", "", http.StatusConflict, "no llama-server build"}})
	h.server.err = errors.New("boom")
	code, body := h.sendJSON(t, http.MethodPost, "/api/v1/server/restart", "")
	if code != http.StatusInternalServerError || body["error"] != "internal error; see the server log" {
		t.Errorf("the cause may have reached the client: %d %v", code, body)
	}
}

func TestStatusSaysWhyTheFirstInstallIsWaiting(t *testing.T) {
	h := newHarness(t)
	_, body := h.sendJSON(t, http.MethodGet, "/api/v1/status", "")
	if _, ok := body["install_issue"]; ok {
		t.Errorf("an issue without one: %v", body)
	}
	retry := time.Date(2026, 11, 6, 9, 49, 53, 0, time.UTC)
	h.installIssue = &InstallIssue{Error: "github rate limit exceeded", RateLimited: true, RetryAt: retry}
	_, body = h.sendJSON(t, http.MethodGet, "/api/v1/status", "")
	issue, _ := body["install_issue"].(map[string]any)
	if issue["rate_limited"] != true || issue["error"] != "github rate limit exceeded" || issue["retry_at"] != "2026-11-06T09:49:53Z" {
		t.Errorf("%v", body)
	}
}
