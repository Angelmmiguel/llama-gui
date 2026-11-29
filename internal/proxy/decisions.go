package proxy

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
)

// Decision models answer typed questions at upstream's /v1/systemone, which takes TypeSafe's
// System One format. OpenRouter serves the same models at two paths of its own under /api/,
// so clients configured for it only need a new host.
const (
	// DecisionsPath is OpenRouter's Decisions API, an alpha whose envelope is translated here.
	DecisionsPath = "/api/alpha/decisions"
	// SystemOneAliasPath is where OpenRouter serves System One. It is forwarded unchanged.
	SystemOneAliasPath = "/api/v1/systemone"
	systemOnePath      = "/v1/systemone"
)

// openRouterOnly are request fields about OpenRouter's routing, billing and tracing.
var openRouterOnly = [...]string{"provider", "session_id", "trace", "user"}

// serveDecisions translates an OpenRouter Decisions request into System One, which shares the
// state and questions, and the answer back. Anything else in the body passes through, so
// fields either side adds later keep working.
func (p *Proxy) serveDecisions(w http.ResponseWriter, r *http.Request) {
	upstream := withPath(r, systemOnePath)
	if r.Method != http.MethodPost {
		if r.Method == http.MethodOptions {
			p.serve(w, upstream, DecisionsPath)
			return
		}
		w.Header().Set("Allow", "POST, OPTIONS")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "use POST")
		return
	}
	if p.refuseCrossSite(w, upstream) {
		return
	}
	body, err := p.readBody(w, r)
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request_error", "cannot read request body")
		return
	}
	body, err = decisionsRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	upstream.Body = http.NoBody
	if len(body) > 0 {
		upstream.Body = io.NopCloser(bytes.NewReader(body))
	}
	upstream.ContentLength = int64(len(body))
	upstream.Header.Del("Content-Length")

	buf := &bufferedResponse{header: http.Header{}}
	p.serve(buf, upstream, DecisionsPath)

	status, out := buf.status, buf.body.Bytes()
	if buf.over {
		status, out = http.StatusBadGateway, errorBody(http.StatusBadGateway, "server_error", "the answer was too large")
	} else {
		status, out = decisionsResponse(status, out, fmt.Sprintf("gen-dec-%d-%s", p.opts.Clock().Unix(), rand.Text()))
	}
	for name, values := range buf.header {
		w.Header()[name] = values
	}
	w.Header().Del("Content-Length")
	w.WriteHeader(status)
	_, _ = w.Write(out)
}

var errAssets = errors.New("assets are not supported: put images in state as image_url parts")

// decisionsRequest drops what only OpenRouter acts on. Assets have no System One equivalent
// that keeps their references, so they are refused rather than silently lost.
func decisionsRequest(body []byte) ([]byte, error) {
	var req map[string]json.RawMessage
	if err := json.Unmarshal(body, &req); err != nil || req == nil {
		return nil, errors.New("the body must be a JSON object")
	}
	if a, ok := req["assets"]; ok {
		var assets map[string]json.RawMessage
		if json.Unmarshal(a, &assets) != nil || len(assets) > 0 {
			return nil, errAssets
		}
		delete(req, "assets")
	}
	for _, k := range openRouterOnly {
		delete(req, k)
	}
	return json.Marshal(req)
}

// decisionsResponse adds the fields OpenRouter's answer has and System One's lacks. Upstream's
// 501, for a model that is not a decision model or cannot take images, becomes the 400 that
// OpenRouter gives for an unsupported request: a client should not retry it.
func decisionsResponse(status int, body []byte, id string) (int, []byte) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil || obj == nil {
		return status, body
	}
	if status == http.StatusNotImplemented {
		var e map[string]json.RawMessage
		if json.Unmarshal(obj["error"], &e) != nil || e == nil {
			return status, body
		}
		e["code"] = json.RawMessage(strconv.Itoa(http.StatusBadRequest))
		obj["error"] = mustMarshal(e)
		return http.StatusBadRequest, mustMarshal(obj)
	}
	if status != http.StatusOK {
		return status, body
	}
	setDefault(obj, "id", strconv.Quote(id))
	setDefault(obj, "provider", `"llama.cpp"`)
	var usage map[string]json.RawMessage
	if json.Unmarshal(obj["usage"], &usage) != nil || usage == nil {
		usage = map[string]json.RawMessage{}
	}
	setDefault(usage, "input_tokens", "0")
	setDefault(usage, "output_tokens", "0")
	setDefault(usage, "cost", "0")
	obj["usage"] = mustMarshal(usage)
	return status, mustMarshal(obj)
}

func setDefault(m map[string]json.RawMessage, key, value string) {
	if _, ok := m[key]; !ok {
		m[key] = json.RawMessage(value)
	}
}

// mustMarshal encodes values built from already-valid JSON, which cannot fail.
func mustMarshal(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func errorBody(status int, typ, msg string) []byte {
	return mustMarshal(map[string]any{"error": map[string]any{"code": status, "message": msg, "type": typ}})
}

// withPath is r aimed at another path, for a route served from a different upstream one.
func withPath(r *http.Request, path string) *http.Request {
	out := r.Clone(r.Context())
	out.URL.Path, out.URL.RawPath = path, ""
	return out
}

// bufferedResponse holds an answer for rewriting. Decision answers are small, and one past
// maxJSONBody is dropped rather than held.
type bufferedResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
	over   bool
}

func (b *bufferedResponse) Header() http.Header { return b.header }

func (b *bufferedResponse) WriteHeader(status int) {
	if b.status == 0 {
		b.status = status
	}
}

func (b *bufferedResponse) Write(p []byte) (int, error) {
	b.WriteHeader(http.StatusOK)
	if b.over || b.body.Len()+len(p) > maxJSONBody {
		b.over = true
		b.body.Reset()
		return len(p), nil
	}
	return b.body.Write(p)
}
