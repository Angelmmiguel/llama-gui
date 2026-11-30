package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Angelmmiguel/llama-gui/internal/app"
	"github.com/Angelmmiguel/llama-gui/internal/builds"
	"github.com/Angelmmiguel/llama-gui/internal/store"
)

// fakeAPI answers canned JSON per "METHOD path" and records what it was asked.
type fakeAPI struct {
	mu      sync.Mutex
	answers map[string]string
	status  map[string]int
	calls   []string
	srv     *httptest.Server
}

func newFakeAPI(t *testing.T, answers map[string]string) *fakeAPI {
	t.Helper()
	f := &fakeAPI{answers: answers, status: map[string]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.RequestURI()
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, strings.TrimSpace(key+" "+string(body)))
		answer, ok := f.answers[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"no such route: `+key+`"}`)
			return
		}
		if code := f.status[key]; code != 0 {
			w.WriteHeader(code)
		}
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPI) run(args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	args = append(args, "--addr", strings.TrimPrefix(f.srv.URL, "http://"))
	code := run(args, noEnv, &out, &errOut)
	return code, out.String(), errOut.String()
}

const buildsAnswer = `{"builds":[
	{"id":"b2-cpu","tag":"b2","release_tag":"v1","channel":"stable","backend":"cpu","active":true,"supported":true},
	{"id":"b1-cpu","tag":"b1","release_tag":"b1","channel":"nightly","backend":"cpu"},
	{"id":"b1-vulkan","tag":"b1","release_tag":"b1","channel":"nightly","backend":"vulkan","supported":true}]}`

func TestStatusCommand(t *testing.T) {
	f := newFakeAPI(t, map[string]string{
		"GET /api/v1/status": `{"state":"running","pid":7,"version":"v9","uptime_seconds":61,"capture":"meta","models_loaded":1,
			"update_available":true,"update":{"latest":"v2"},"active_build":{"id":"b2-cpu"}}`,
		"GET /api/v1/slots": `{"models":[{"id":"smol","slots":[{"id":1,"state":"decode","total":10,"n_ctx":100,"speed":12.5}]}]}`,
	})
	code, out, errOut := f.run("status")
	if code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	for _, want := range []string{"running (pid 7)", "v9", "b2-cpu", "v2 available", "1 loaded", "smol/1 decode, 10/100 tokens, 12.5 tok/s"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestStatusWithNothingListening(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := strings.TrimPrefix(srv.URL, "http://")
	srv.Close()
	code, _, errOut := cli(t, "status", "--addr", addr)
	if code != 1 || !strings.Contains(errOut, "is the service running") {
		t.Errorf("%d %q", code, errOut)
	}
}

func TestAddrFromEnv(t *testing.T) {
	f := newFakeAPI(t, map[string]string{"GET /api/v1/library/local": `{"models":[]}`})
	env := func(k string) string {
		if k == "LLAMA_GUI_ADDR" {
			return strings.TrimPrefix(f.srv.URL, "http://")
		}
		return ""
	}
	if code := run([]string{"models", "list"}, env, &bytes.Buffer{}, &bytes.Buffer{}); code != 0 {
		t.Errorf("exit %d", code)
	}
}

func TestLogsCommand(t *testing.T) {
	f := newFakeAPI(t, map[string]string{
		"GET /api/v1/logs?limit=2": `{"lines":[
			{"ts":"2026-01-01T00:00:02Z","level":"warn","model":"smol","message":"newer"},
			{"ts":"2026-01-01T00:00:01Z","level":"info","raw":"older raw"}]}`,
	})
	code, out, errOut := f.run("logs", "-n", "2")
	if code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 || !strings.HasSuffix(lines[0], "older raw") || !strings.HasSuffix(lines[1], "[smol] newer") {
		t.Errorf("oldest first: %q", lines)
	}
}

func TestLogsFollow(t *testing.T) {
	f := newFakeAPI(t, map[string]string{
		"GET /api/v1/logs/stream?backlog=100": "event: log\nid: 1\ndata: {\"level\":\"info\",\"message\":\"one\"}\n\n" +
			"event: event\ndata: {\"kind\":\"x\",\"message\":\"not a line\"}\n\n" +
			"event: log\nid: 2\ndata: {\"level\":\"info\",\"message\":\"two\"}\n\n",
	})
	code, out, errOut := f.run("logs", "-f")
	if code != 0 {
		t.Fatalf("%d %s", code, errOut)
	}
	if !strings.Contains(out, "one") || !strings.Contains(out, "two") || strings.Contains(out, "not a line") {
		t.Errorf("%q", out)
	}
}

func TestLlamaListAndAvailable(t *testing.T) {
	f := newFakeAPI(t, map[string]string{
		"GET /api/v1/builds":                          buildsAnswer,
		"GET /api/v1/builds/available?channel=stable": `{"releases":[{"tag":"v1","channel":"stable","options":[{"backend":"cpu"},{"backend":"cuda","reason":"no GPU"}]}]}`,
	})
	code, out, _ := f.run("llama", "list")
	if code != 0 || !strings.Contains(out, "active") || !strings.Contains(out, "unsupported") {
		t.Errorf("%d %s", code, out)
	}
	code, out, _ = f.run("llama", "available", "--channel", "stable")
	if code != 0 || !strings.Contains(out, "v1") || !strings.Contains(out, "cpu") || strings.Contains(out, "cuda") {
		t.Errorf("%d %s", code, out)
	}
}

func TestLlamaInstallWaits(t *testing.T) {
	jobPoll = time.Millisecond
	f := newFakeAPI(t, map[string]string{
		"POST /api/v1/builds/install": `{"id":"b3-cpu"}`,
		"GET /api/v1/builds/jobs":     `{"jobs":[{"id":"b3-cpu","state":"downloading","done":1,"total":2}]}`,
	})
	go func() {
		time.Sleep(10 * time.Millisecond)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.answers["GET /api/v1/builds/jobs"] = `{"jobs":[{"id":"b3-cpu","state":"done"}]}`
	}()
	code, out, errOut := f.run("llama", "install", "b3", "--backend", "cpu")
	if code != 0 || !strings.Contains(out, "downloading 50%") || !strings.Contains(out, "installed b3-cpu") {
		t.Errorf("%d %q %q", code, out, errOut)
	}
	if want := `POST /api/v1/builds/install {"backend":"cpu","version":"b3"}`; f.calls[0] != want {
		t.Errorf("call %q", f.calls[0])
	}
}

func TestLlamaInstallFailures(t *testing.T) {
	jobPoll = time.Millisecond
	f := newFakeAPI(t, map[string]string{
		"POST /api/v1/builds/install": `{"id":"b3-cpu"}`,
		"GET /api/v1/builds/jobs":     `{"jobs":[{"id":"b3-cpu","state":"failed","error":"digest mismatch"}]}`,
	})
	code, _, errOut := f.run("llama", "install", "b3")
	if code != 1 || !strings.Contains(errOut, "digest mismatch") {
		t.Errorf("%d %q", code, errOut)
	}

	f = newFakeAPI(t, map[string]string{
		"POST /api/v1/builds/install": `{"id":"b3-cpu"}`,
		"GET /api/v1/builds/jobs":     `{"jobs":[]}`,
	})
	code, out, _ := f.run("llama", "install", "b3")
	if code != 0 || !strings.Contains(out, "already installed") {
		t.Errorf("%d %q", code, out)
	}

	f = newFakeAPI(t, map[string]string{"POST /api/v1/builds/install": `{"error":"invalid backend"}`})
	f.status["POST /api/v1/builds/install"] = http.StatusBadRequest
	code, _, errOut = f.run("llama", "install", "b3")
	if code != 1 || !strings.Contains(errOut, "invalid backend") {
		t.Errorf("%d %q", code, errOut)
	}
}

func TestLlamaUseAndRemove(t *testing.T) {
	f := newFakeAPI(t, map[string]string{
		"GET /api/v1/builds":                  buildsAnswer,
		"POST /api/v1/builds/b2-cpu/activate": `{"active":"b2-cpu"}`,
		"POST /api/v1/builds/b1-cpu/activate": `{"active":"b1-cpu"}`,
		"DELETE /api/v1/builds/b1-vulkan":     ``,
	})
	for _, version := range []string{"v1", "b2", "b2-cpu"} {
		if code, out, errOut := f.run("llama", "use", version); code != 0 || !strings.Contains(out, "b2-cpu") {
			t.Errorf("use %s: %d %q %q", version, code, out, errOut)
		}
	}
	if code, _, errOut := f.run("llama", "use", "b1"); code != 1 || !strings.Contains(errOut, "b1-cpu, b1-vulkan") {
		t.Errorf("ambiguous: %d %q", code, errOut)
	}
	if code, _, errOut := f.run("llama", "use", "b9"); code != 1 || !strings.Contains(errOut, "not installed") {
		t.Errorf("missing: %d %q", code, errOut)
	}
	if code, out, errOut := f.run("llama", "remove", "b1-vulkan"); code != 0 || !strings.Contains(out, "removed") {
		t.Errorf("remove: %d %q %q", code, out, errOut)
	}
}

func TestModelsCommand(t *testing.T) {
	f := newFakeAPI(t, map[string]string{
		"GET /api/v1/library/local":       `{"models":[{"path":"smol.gguf","quant":"Q8_0","size_bytes":1610612736,"status":"loaded","router_id":"smol"},{"path":"other.gguf","status":"unloaded"}]}`,
		"POST /api/v1/models/smol/load":   `{"id":"smol"}`,
		"POST /api/v1/models/smol/unload": `{"id":"smol"}`,
	})
	if code, out, _ := f.run("models", "list"); code != 0 || !strings.Contains(out, "smol.gguf") || !strings.Contains(out, "1.5 GiB") || !strings.Contains(out, "loaded") {
		t.Errorf("%d %q", code, out)
	}
	for _, sub := range []string{"load", "unload"} {
		if code, out, errOut := f.run("models", sub, "smol"); code != 0 || !strings.Contains(out, sub) {
			t.Errorf("%s: %d %q %q", sub, code, out, errOut)
		}
	}
	if code, _, errOut := f.run("models", "load", "other"); code != 1 || !strings.Contains(errOut, "no such route") {
		t.Errorf("%d %q", code, errOut)
	}
	for _, args := range [][]string{{"models", "pull"}, {"models", "rm"}, {"models", "rm", "a", "b"}} {
		if code, _, errOut := f.run(args...); code != 2 || !strings.Contains(errOut, args[1]) {
			t.Errorf("%v: %d %q", args, code, errOut)
		}
	}
}

func TestModelsPull(t *testing.T) {
	saved := jobPoll
	jobPoll = time.Millisecond
	t.Cleanup(func() { jobPoll = saved })
	const running = `{"jobs":[{"id":"dl-1","state":"downloading","done":5,"total":10}]}`
	f := newFakeAPI(t, map[string]string{
		"GET /api/v1/library/repo?repo=u%2Fm": `{"repo":{"best":"b","variants":[{"id":"a","download_files":["a.gguf"]},{"id":"b","download_files":["b.gguf","mmproj.gguf"]}]}}`,
		"POST /api/v1/library/downloads":      `{"id":"dl-1","state":"queued"}`,
		"GET /api/v1/library/downloads":       running,
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			f.mu.Lock()
			polled := len(f.calls) > 2
			if polled {
				f.answers["GET /api/v1/library/downloads"] = `{"jobs":[{"id":"dl-1","state":"done"}]}`
			}
			f.mu.Unlock()
			if polled {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	code, out, errOut := f.run("models", "pull", "u/m")
	<-done
	if code != 0 || !strings.Contains(out, "downloading 50%") || !strings.Contains(out, "done") {
		t.Errorf("%d %q %q", code, out, errOut)
	}
	if !slices.Contains(f.calls, `POST /api/v1/library/downloads {"files":["b.gguf","mmproj.gguf"],"repo":"u/m"}`) {
		t.Errorf("calls %q", f.calls)
	}

	f.answers["GET /api/v1/library/downloads"] = `{"jobs":[{"id":"dl-1","state":"failed","error":"disk"}]}`
	code, _, errOut = f.run("models", "pull", "u/m", "sub/x.gguf")
	if code != 1 || !strings.Contains(errOut, "disk") {
		t.Errorf("%d %q", code, errOut)
	}
	if !slices.Contains(f.calls, `POST /api/v1/library/downloads {"files":["sub/x.gguf"],"repo":"u/m"}`) {
		t.Errorf("calls %q", f.calls)
	}

	f.status["POST /api/v1/library/downloads"] = http.StatusUnauthorized
	f.answers["POST /api/v1/library/downloads"] = `{"error":"a token may be required"}`
	if code, _, errOut := f.run("models", "pull", "u/m", "x.gguf"); code != 1 || !strings.Contains(errOut, "token") {
		t.Errorf("%d %q", code, errOut)
	}
}

func TestModelsRm(t *testing.T) {
	f := newFakeAPI(t, map[string]string{"DELETE /api/v1/library/local?path=a+b.gguf": `{"path":"a b.gguf"}`})
	if code, out, errOut := f.run("models", "rm", "a b.gguf"); code != 0 || !strings.Contains(out, "removed a b.gguf") {
		t.Errorf("%d %q %q", code, out, errOut)
	}
	if code, _, errOut := f.run("models", "rm", "other.gguf"); code != 1 || !strings.Contains(errOut, "no such route") {
		t.Errorf("%d %q", code, errOut)
	}
}

// doctorEnv points doctor at temporary directories and local sites.
func doctorEnv(t *testing.T) (dirs struct{ data, builds, models string }, flags []string) {
	t.Helper()
	root := t.TempDir()
	dirs.data, dirs.builds, dirs.models = filepath.Join(root, "data"), filepath.Join(root, "builds"), filepath.Join(root, "models")
	if err := os.MkdirAll(dirs.models, 0o750); err != nil {
		t.Fatal(err)
	}
	site := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(site.Close)
	saved := doctorSites
	t.Cleanup(func() { doctorSites = saved })
	doctorSites = []struct{ name, url string }{{"Up", site.URL}, {"Down", "http://127.0.0.1:1"}}
	return dirs, []string{"doctor", "--data", dirs.data, "--builds", dirs.builds, "--models", dirs.models}
}

func setActive(t *testing.T, dataDir, id string) {
	t.Helper()
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dataDir, app.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := st.SetKV(context.Background(), builds.ActiveBuildKey, id); err != nil {
		t.Fatal(err)
	}
}

func TestDoctorPassesWithAWorkingBuild(t *testing.T) {
	dirs, args := doctorEnv(t)
	setActive(t, dirs.data, "b1-cpu")
	bin := filepath.Join(dirs.builds, "b1-cpu", "llama-server")
	if err := os.MkdirAll(filepath.Dir(bin), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho 'version: 1 (build 2, commit 3)'\n"), 0o700); err != nil { //nolint:gosec
		t.Fatal(err)
	}
	code, out, _ := cli(t, args...)
	if code != 0 {
		t.Errorf("exit %d:\n%s", code, out)
	}
	for _, want := range []string{
		"PASS  builds", "PASS  data", "PASS  models", "disk", "gpu",
		"PASS  network      Up is reachable", "WARN  network      Down is not reachable",
		"PASS  active build b1-cpu runs: version: 1 (build 2, commit 3)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestDoctorFailsWhenTheBuildDoesNotRun(t *testing.T) {
	dirs, args := doctorEnv(t)
	setActive(t, dirs.data, "b1-cpu")
	code, out, _ := cli(t, args...)
	if code != 1 || !strings.Contains(out, "FAIL  active build") {
		t.Errorf("exit %d:\n%s", code, out)
	}
}

func TestDoctorFailsOnAnUnusableDirectory(t *testing.T) {
	_, args := doctorEnv(t)
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	args = append(args, "--builds", filepath.Join(file, "sub"))
	code, out, _ := cli(t, args...)
	if code != 1 || !strings.Contains(out, "FAIL  builds") {
		t.Errorf("exit %d:\n%s", code, out)
	}
	if !strings.Contains(out, "WARN  active build none yet") {
		t.Errorf("no database yet:\n%s", out)
	}
}

// With LLAMA_GUI_LLAMA_DIR the build to check is that one, whatever the database says, and
// the builds directory is not doctor's to create.
func TestDoctorChecksTheExternalBuild(t *testing.T) {
	dirs, args := doctorEnv(t)
	setActive(t, dirs.data, "b1-cuda")
	ext := t.TempDir()
	args = append(args, "--llama-dir", ext)

	code, out, _ := cli(t, args...)
	if code != 1 || !strings.Contains(out, "FAIL  active build the external build in "+ext+" does not run") {
		t.Errorf("no llama-server: exit %d:\n%s", code, out)
	}

	script := "#!/bin/sh\nif [ \"$1\" = --list-devices ]; then printf 'Available devices:\\n  CUDA0: NVIDIA GeForce RTX 3060\\n'; else echo 'version: 1 (build 2, commit 3)'; fi\n"
	if err := os.WriteFile(filepath.Join(ext, "llama-server"), []byte(script), 0o700); err != nil { //nolint:gosec
		t.Fatal(err)
	}
	code, out, _ = cli(t, args...)
	if code != 0 {
		t.Errorf("exit %d:\n%s", code, out)
	}
	for _, want := range []string{
		"PASS  active build the external build in " + ext + " runs: version: 1 (build 2, commit 3)",
		"PASS  gpu devices  CUDA0: NVIDIA GeForce RTX 3060",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "builds") || strings.Contains(out, "b1-cuda") {
		t.Errorf("the builds directory or the database's build was checked:\n%s", out)
	}
	if _, err := os.Stat(dirs.builds); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the builds directory was touched: %v", err)
	}
}

func TestDoctorRejectsBadConfig(t *testing.T) {
	if code, _, errOut := cli(t, "doctor", "--capture", "nope"); code != 2 || !strings.Contains(errOut, "capture") {
		t.Errorf("%d %q", code, errOut)
	}
	if code, out, _ := cli(t, "doctor", "-h"); code != 0 || !strings.Contains(out, "usage:") {
		t.Errorf("%d %q", code, out)
	}
}

func TestDoctorChecksThatAGPUBuildSeesAGPU(t *testing.T) {
	for name, tc := range map[string]struct{ devices, want string }{
		"sees it": {"  CUDA0: NVIDIA GeForce RTX 3060 (11962 MiB, 11849 MiB free)", "PASS  gpu devices  CUDA0: NVIDIA GeForce RTX 3060"},
		"blind":   {"  (none)", "WARN  gpu devices  b1-cuda sees no GPU"},
	} {
		t.Run(name, func(t *testing.T) {
			dirs, args := doctorEnv(t)
			setActive(t, dirs.data, "b1-cuda")
			bin := filepath.Join(dirs.builds, "b1-cuda", "llama-server")
			if err := os.MkdirAll(filepath.Dir(bin), 0o750); err != nil {
				t.Fatal(err)
			}
			script := "#!/bin/sh\nif [ \"$1\" = --list-devices ]; then printf 'Available devices:\\n" + tc.devices + "\\n'; else echo 'version: 1'; fi\n"
			if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { //nolint:gosec
				t.Fatal(err)
			}
			code, out, _ := cli(t, args...)
			if code != 0 || !strings.Contains(out, tc.want) {
				t.Errorf("exit %d, want %q in:\n%s", code, tc.want, out)
			}
		})
	}
}
