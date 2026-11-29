package fakellama

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// decisionFile stands in for the `<arch>.decision.type` key a real build reads from the GGUF:
// the fake reads no files, so the model's file name decides.
var decisionFile = regexp.MustCompile(`(?i)julia|kev|laya|decision`)

func (m *model) isDecision() bool {
	for _, e := range m.kvs {
		if e.key == "model" {
			return decisionFile.MatchString(e.val)
		}
	}
	return decisionFile.MatchString(m.id)
}

// handleSystemOne answers like a decision model: the shapes and messages follow the
// systemone captures in internal/llama/testdata, the probabilities are made up.
func (s *Server) handleSystemOne(w http.ResponseWriter, r *http.Request) {
	body := readJSON(r)
	if body == nil {
		writeErr(w, 400, "invalid_request_error", "[json.exception.parse_error.101] parse error")
		return
	}
	id := str(body["model"])
	if id == "" && len(s.models) != 1 {
		writeErr(w, 400, "invalid_request_error", "model name is missing from the request")
		return
	}
	m := s.pick(id)
	if m == nil {
		s.unknownModel(w, id)
		return
	}
	if err := s.ensureLoaded(r, m); err != nil {
		if errors.Is(err, errNotLoaded) {
			s.notLoaded(w, m)
		}
		return
	}
	if !m.isDecision() {
		writeErr(w, 501, "not_supported_error", "This model is not a decision model")
		return
	}
	if _, ok := body["state"]; !ok {
		writeErr(w, 400, "invalid_request_error", `"state" must be provided`)
		return
	}
	questions, _ := body["questions"].(map[string]any)
	if len(questions) == 0 {
		writeErr(w, 400, "invalid_request_error", `"questions" must be a non-empty object`)
		return
	}
	answers := map[string]any{}
	for name, q := range questions {
		answer, msg := decide(q)
		if msg != "" {
			writeErr(w, 400, "invalid_request_error", "questions."+name+": "+msg)
			return
		}
		answers[name] = answer
	}
	writeJSON(w, 200, map[string]any{"model": m.id, "answers": answers,
		"usage": map[string]any{"input_tokens": len(strings.Fields(fmt.Sprint(body["state"], questions))), "output_tokens": 0}})
}

// decide answers one question, favouring the first option, or says what is wrong with it.
func decide(q any) (map[string]any, string) {
	question, _ := q.(map[string]any)
	switch typ := str(question["type"]); typ {
	case "noul":
		return map[string]any{"type": typ, "noul": 0.75}, ""
	case "choice":
		criteria, _ := question["criteria"].(map[string]any)
		if len(criteria) == 0 {
			return nil, `"criteria" must be a non-empty object`
		}
		options := make([]string, 0, len(criteria))
		for k := range criteria {
			options = append(options, k)
		}
		slices.Sort(options)
		probs := spread(len(options))
		out := map[string]any{}
		for i, o := range options {
			out[o] = probs[i]
		}
		return map[string]any{"type": typ, "choice": options[0], "probabilities": out, "confidence": probs[0]}, ""
	case "score":
		levels, _ := question["criteria"].([]any)
		if len(levels) < 2 || len(levels) > 10 {
			return nil, `"criteria" must be an array of 2 to 10 levels`
		}
		probs := spread(len(levels))
		legend, out := map[string]any{}, map[string]any{}
		score := 0.0
		for i, l := range levels {
			k := strconv.Itoa(i)
			legend[k], out[k] = fmt.Sprint(l), probs[i]
			score += float64(i) * probs[i]
		}
		return map[string]any{"type": typ, "score": score, "legend": legend, "probabilities": out, "confidence": probs[0]}, ""
	default:
		return nil, `"type" must be one of: choice, score, noul`
	}
}

// spread gives the first of n outcomes 0.8 and shares the rest evenly.
func spread(n int) []float64 {
	out := make([]float64, n)
	out[0] = 0.8
	for i := 1; i < n; i++ {
		out[i] = 0.2 / float64(n-1)
	}
	return out
}
