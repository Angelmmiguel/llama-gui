package proxy

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Angelmmiguel/llama-gui/internal/fakellama"
)

// An OpenRouter Decisions request as a client such as holaclaw sends it.
const openRouterDecision = `{"model":"julia-1","session_id":"s-1","user":"u-1","provider":{"allow_fallbacks":false},
"trace":{"trace_id":"t-1"},"assets":{},"state":{"ticket":"I was charged twice"},"questions":{
"route":{"type":"choice","instructions":"Which team?","criteria":{"billing":"Payments","shipping":null}},
"angry":{"type":"noul","instructions":"Is the customer angry?"},
"urgency":{"type":"score","instructions":"How urgent?","criteria":["low","high"]}}}`

// newDecisionFixture is a proxy over a fake router with a decision model, julia-1, and a chat
// model, a. Neither is loaded; both may load on demand.
func newDecisionFixture(t *testing.T, opts Options) *fixture {
	t.Helper()
	preset := t.TempDir() + "/preset.ini"
	if err := os.WriteFile(preset, []byte("version = 1\n\n[julia-1]\nmodel = /models/Julia-1-Q8_0.gguf\n\n[a]\nmodel = /models/a.gguf\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fo := fakellama.Options{Host: "127.0.0.1", Preset: preset}
	fo.ApplyEnv(func(string) string { return "" })
	fake, err := fakellama.New(fo, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	up := httptest.NewServer(fake.Handler())
	t.Cleanup(up.Close)
	if opts.Policy == nil {
		opts.Policy = allow{"julia-1": true, "a": true}
	}
	f := &fixture{t: t, upstream: up, sink: &memSink{}}
	f.start(opts)
	return f
}

func decode(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("%v: %s", err, s)
	}
	return m
}

func TestDecisionsTranslatesOpenRouter(t *testing.T) {
	var touched atomic.Int64
	f := newDecisionFixture(t, Options{Capture: true, Touch: func(string) { touched.Add(1) }})
	resp := f.post(DecisionsPath, openRouterDecision)
	body := drain(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	got := decode(t, body)
	answers, _ := got["answers"].(map[string]any)
	usage, _ := got["usage"].(map[string]any)
	id, _ := got["id"].(string)
	if len(answers) != 3 || got["model"] != "julia-1" || got["provider"] != "llama.cpp" || !strings.HasPrefix(id, "gen-dec-") {
		t.Errorf("answer %s", body)
	}
	if usage["cost"] != 0.0 || usage["output_tokens"] != 0.0 || usage["input_tokens"].(float64) <= 0 {
		t.Errorf("usage %v", usage)
	}

	r := f.sink.wait(t, 1)[0]
	if r.Endpoint != DecisionsPath || r.Model != "julia-1" || r.Status != 200 || r.Timings.PromptN == 0 {
		t.Errorf("record %+v", r)
	}
	if touched.Load() != 2 {
		t.Errorf("touches %d, want one at the start and one at the end", touched.Load())
	}
	f.sink.mu.Lock()
	sent := string(f.sink.bodies[0].Request)
	f.sink.mu.Unlock()
	for _, field := range []string{"session_id", "provider", "trace", `"user"`, "assets"} {
		if strings.Contains(sent, field) {
			t.Errorf("%s reached upstream: %s", field, sent)
		}
	}
	if !strings.Contains(sent, `"questions"`) || !strings.Contains(sent, `"state"`) {
		t.Errorf("sent %s", sent)
	}
}

func TestDecisionsErrors(t *testing.T) {
	f := newDecisionFixture(t, Options{MaxBody: 4 << 10})
	for _, tc := range []struct {
		name, body string
		status     int
		message    string
	}{
		{"not a decision model", `{"model":"a","state":"x","questions":{"q":{"type":"noul","instructions":"?"}}}`, 400, "not a decision model"},
		{"box", `{"model":"julia-1","state":"x","questions":{"q":{"type":"box","instructions":"Where?"}}}`, 400, "must be one of"},
		{"assets", `{"model":"julia-1","state":"img","assets":{"img":{"type":"image_url"}},"questions":{"q":{"type":"noul"}}}`, 400, "assets are not supported"},
		{"not JSON", `{"model":`, 400, "JSON object"},
		{"not an object", `[1]`, 400, "JSON object"},
		{"unknown model", `{"model":"nope","state":"x","questions":{"q":{"type":"noul"}}}`, 400, "not found"},
		{"too large", `{"state":"` + strings.Repeat("x", 8<<10) + `"}`, 413, "too large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := f.post(DecisionsPath, tc.body)
			body := drain(t, resp)
			e, _ := decode(t, body)["error"].(map[string]any)
			msg, _ := e["message"].(string)
			if resp.StatusCode != tc.status || e["code"] != float64(tc.status) || !strings.Contains(msg, tc.message) {
				t.Errorf("%d %s", resp.StatusCode, body)
			}
		})
	}

	resp, err := http.Get(f.front.URL + DecisionsPath)
	if err != nil {
		t.Fatal(err)
	}
	if body := drain(t, resp); resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != "POST, OPTIONS" {
		t.Errorf("GET: %d %s", resp.StatusCode, body)
	}
}

func TestSystemOneIsMeasured(t *testing.T) {
	f := newDecisionFixture(t, Options{})
	const req = `{"model":"julia-1","state":"x","questions":{"q":{"type":"noul","instructions":"?"}}}`
	for _, path := range []string{"/v1/systemone", SystemOneAliasPath} {
		resp := f.post(path, req)
		body := drain(t, resp)
		if got := decode(t, body); resp.StatusCode != 200 || got["id"] != nil || got["answers"] == nil {
			t.Errorf("%s: System One answers pass unchanged: %d %s", path, resp.StatusCode, body)
		}
	}
	records := f.sink.wait(t, 2)
	if records[0].Endpoint != "/v1/systemone" || records[1].Endpoint != SystemOneAliasPath || records[1].Timings.PromptN == 0 {
		t.Errorf("records %+v", records)
	}
}

func TestDecisionsAgainstCaptures(t *testing.T) {
	for _, tc := range []struct {
		file   string
		status int
	}{
		{"systemone.json", 200},
		{"systemone-not-decision.json", 501},
		{"systemone-box.json", 400},
		{"systemone-batch.json", 500},
	} {
		t.Run(tc.file, func(t *testing.T) {
			capture, err := os.ReadFile("../llama/testdata/" + tc.file)
			if err != nil {
				t.Fatal(err)
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/systemone" {
					t.Errorf("upstream path %s", r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(tc.status)
				_, _ = w.Write(capture)
			}))
			defer upstream.Close()
			target, _ := url.Parse(upstream.URL)
			p := New(Options{Upstream: func() (*url.URL, bool) { return target, true }, Logger: slog.New(slog.DiscardHandler)})
			w := httptest.NewRecorder()
			p.ServeHTTP(w, httptest.NewRequest(http.MethodPost, DecisionsPath, strings.NewReader(`{"model":"julia-1"}`)))

			got := decode(t, w.Body.String())
			switch tc.status {
			case 200:
				var want map[string]any
				_ = json.Unmarshal(capture, &want)
				answers, _ := got["answers"].(map[string]any)
				route, _ := answers["route"].(map[string]any)
				if w.Code != 200 || route["choice"] != "billing" || got["model"] != want["model"] || got["provider"] != "llama.cpp" {
					t.Errorf("%d %s", w.Code, w.Body)
				}
			case 501:
				e, _ := got["error"].(map[string]any)
				if w.Code != 400 || e["code"] != 400.0 || e["message"] != "This model is not a decision model" {
					t.Errorf("%d %s", w.Code, w.Body)
				}
			default:
				if w.Code != tc.status || strings.TrimSpace(w.Body.String()) != strings.TrimSpace(string(capture)) {
					t.Errorf("errors pass unchanged: %d %s", w.Code, w.Body)
				}
			}
			if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") || w.Header().Get("Content-Length") != "" {
				t.Errorf("headers %v", w.Header())
			}
		})
	}
}

func TestDecisionsResponseKeepsWhatUpstreamSays(t *testing.T) {
	status, out := decisionsResponse(200, []byte(`{"id":"own","answers":{},"usage":{"input_tokens":3,"cost":1},"extra":true}`), "gen-dec-1-X")
	got := decode(t, string(out))
	usage, _ := got["usage"].(map[string]any)
	if status != 200 || got["id"] != "own" || got["extra"] != true || usage["cost"] != 1.0 || usage["output_tokens"] != 0.0 {
		t.Errorf("%d %s", status, out)
	}
	if status, out := decisionsResponse(502, []byte("not json"), "x"); status != 502 || string(out) != "not json" {
		t.Errorf("%d %s", status, out)
	}
	if status, out := decisionsResponse(501, []byte(`{"error":"plain"}`), "x"); status != 501 || string(out) != `{"error":"plain"}` {
		t.Errorf("an error in another shape passes unchanged: %d %s", status, out)
	}
}

func TestBufferedResponseBounds(t *testing.T) {
	b := &bufferedResponse{header: http.Header{}}
	_, _ = b.Write(make([]byte, maxJSONBody))
	_, _ = b.Write([]byte("x"))
	if !b.over || b.body.Len() != 0 || b.status != 200 {
		t.Errorf("over %v, kept %d, status %d", b.over, b.body.Len(), b.status)
	}
}
