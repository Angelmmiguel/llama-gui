// Package library implements the model library: GGUF parsing, local scanning, Hugging Face lookups,
// memory-fit estimation, a starter catalog and a download queue.
package library

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
)

// Sentinel errors from ParseGGUF.
var (
	ErrNotGGUF     = errors.New("not a GGUF file")
	ErrUnsupported = errors.New("unsupported GGUF version")
	ErrTruncated   = errors.New("GGUF header is truncated")
	ErrTooLarge    = errors.New("GGUF header exceeds the read limit")
	ErrMalformed   = errors.New("malformed GGUF header")
)

const (
	maxKeyLen    = 1 << 12
	maxValueLen  = 1 << 20 // longest string value we keep; longer ones are skipped
	maxKVCount   = 1 << 20
	maxArrayKeep = 1 << 10 // per-layer integer arrays we read (head counts)
	maxDepth     = 4
)

// Metadata is the subset of a GGUF header the library needs.
type Metadata struct {
	Architecture    string `json:"architecture"`
	Name            string `json:"name"`
	FileType        int    `json:"file_type"` // llama_ftype, -1 when absent
	Quant           string `json:"quant"`     // label for FileType, empty when unknown
	ParamCount      uint64 `json:"param_count"`
	BlockCount      int    `json:"block_count"`
	ContextLength   int    `json:"context_length"`
	EmbeddingLength int    `json:"embedding_length"`
	HeadCount       int    `json:"head_count"`
	HeadCountKV     int    `json:"head_count_kv"` // the largest per-layer value when it varies
	// KVHeadsTotal and AttentionLayers are the sum of the per-layer KV head counts and the layers
	// with any, when the header gives them per layer; zero when it gives one value for all.
	KVHeadsTotal    int `json:"kv_heads_total,omitempty"`
	AttentionLayers int `json:"attention_layers,omitempty"`
	// FullAttentionInterval says every n-th layer attends and the others are recurrent (Qwen3-Next).
	FullAttentionInterval int `json:"full_attention_interval,omitempty"`
	// SlidingWindow is the window of the sliding-window layers, and SlidingLayers their count when
	// the header has the per-layer pattern.
	SlidingWindow int `json:"sliding_window,omitempty"`
	SlidingLayers int `json:"sliding_layers,omitempty"`
	// The state-space (Mamba-style) dimensions of recurrent layers, zero without any.
	SSMConvKernel int    `json:"ssm_conv_kernel,omitempty"`
	SSMInnerSize  int    `json:"ssm_inner_size,omitempty"`
	SSMStateSize  int    `json:"ssm_state_size,omitempty"`
	SSMGroupCount int    `json:"ssm_group_count,omitempty"`
	KeyLength     int    `json:"key_length"` // per-head K dimension, 0 when absent
	ValueLength   int    `json:"value_length"`
	ExpertCount   int    `json:"expert_count"`
	TensorCount   uint64 `json:"tensor_count"`
	Alignment     int    `json:"alignment"`
	IsMoE         bool   `json:"is_moe"`
	IsMMProj      bool   `json:"is_mmproj"`
	MTPLayers     int    `json:"mtp_layers"` // Multi Token Prediction heads, 0 without
	// DecisionType is set on a decision model, which llama-server answers at /v1/systemone:
	// laya, openjev, lev or kev, read from <arch>.decision.type.
	DecisionType string `json:"decision_type,omitempty"`
}

// ftypeLabels maps llama_ftype values to their usual names.
var ftypeLabels = map[int]string{
	0: "F32", 1: "F16", 2: "Q4_0", 3: "Q4_1", 7: "Q8_0", 8: "Q5_0", 9: "Q5_1", 10: "Q2_K",
	11: "Q3_K_S", 12: "Q3_K_M", 13: "Q3_K_L", 14: "Q4_K_S", 15: "Q4_K_M", 16: "Q5_K_S",
	17: "Q5_K_M", 18: "Q6_K", 19: "IQ2_XXS", 20: "IQ2_XS", 21: "Q2_K_S", 22: "IQ3_XS",
	23: "IQ3_XXS", 24: "IQ1_S", 25: "IQ4_NL", 26: "IQ3_S", 27: "IQ3_M", 28: "IQ2_S", 29: "IQ2_M",
	30: "IQ4_XS", 31: "IQ1_M", 32: "BF16", 36: "TQ1_0", 37: "TQ2_0", 38: "MXFP4",
}

// limitedReader tracks the bytes consumed so hostile headers cannot make us read without bound.
type limitedReader struct {
	r   *bufio.Reader
	pos int64
	max int64
}

func (l *limitedReader) take(n uint64) error {
	if n > uint64(l.max-l.pos) { //nolint:gosec // pos never exceeds max
		return ErrTooLarge
	}
	return nil
}

func (l *limitedReader) full(p []byte) error {
	if err := l.take(uint64(len(p))); err != nil {
		return err
	}
	if _, err := io.ReadFull(l.r, p); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return ErrTruncated
		}
		return err
	}
	l.pos += int64(len(p))
	return nil
}

func (l *limitedReader) skip(n uint64) error {
	if err := l.take(n); err != nil {
		return err
	}
	// Discard in bounded steps so a lying length on a short stream fails as truncated.
	for n > 0 {
		step := min(n, 1<<20)
		d, err := l.r.Discard(int(step))
		l.pos += int64(d)
		n -= uint64(d) //nolint:gosec // Discard returns a non-negative count
		if err != nil {
			if errors.Is(err, io.EOF) {
				return ErrTruncated
			}
			return err
		}
	}
	return nil
}

func (l *limitedReader) u32() (uint32, error) {
	var b [4]byte
	if err := l.full(b[:]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b[:]), nil
}

func (l *limitedReader) u64() (uint64, error) {
	var b [8]byte
	if err := l.full(b[:]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b[:]), nil
}

// str reads a string of at most limit bytes; longer ones are skipped and returned as ok=false.
func (l *limitedReader) str(limit uint64) (s string, ok bool, err error) {
	n, err := l.u64()
	if err != nil {
		return "", false, err
	}
	if n > limit {
		return "", false, l.skip(n)
	}
	if err := l.take(n); err != nil {
		return "", false, err
	}
	b := make([]byte, n)
	if err := l.full(b); err != nil {
		return "", false, err
	}
	return string(b), true, nil
}

// scalarSize returns the byte size of a fixed-size GGUF value type, or 0.
func scalarSize(t uint32) uint64 {
	switch t {
	case 0, 1, 7:
		return 1
	case 2, 3:
		return 2
	case 4, 5, 6:
		return 4
	case 10, 11, 12:
		return 8
	}
	return 0
}

// readInt reads a fixed-size value of type t, returning it as an integer when it is one.
func (l *limitedReader) readInt(t uint32) (v uint64, isInt bool, err error) {
	var b [8]byte
	n := scalarSize(t)
	if n == 0 {
		return 0, false, ErrMalformed
	}
	if err := l.full(b[:n]); err != nil {
		return 0, false, err
	}
	switch t {
	case 0, 7:
		return uint64(b[0]), true, nil
	case 1:
		return uint64(int64(int8(b[0]))), true, nil //nolint:gosec // sign extension is intended
	case 2:
		return uint64(binary.LittleEndian.Uint16(b[:])), true, nil
	case 3:
		return uint64(int64(int16(binary.LittleEndian.Uint16(b[:])))), true, nil //nolint:gosec // sign extension is intended
	case 4:
		return uint64(binary.LittleEndian.Uint32(b[:])), true, nil
	case 5:
		return uint64(int64(int32(binary.LittleEndian.Uint32(b[:])))), true, nil //nolint:gosec // sign extension is intended
	case 10, 11:
		return binary.LittleEndian.Uint64(b[:]), true, nil
	}
	return 0, false, nil // floats
}

// skipValue skips a value of type t, descending into arrays safely.
func (l *limitedReader) skipValue(t uint32, depth int) error {
	switch {
	case scalarSize(t) > 0:
		return l.skip(scalarSize(t))
	case t == 8:
		n, err := l.u64()
		if err != nil {
			return err
		}
		return l.skip(n)
	case t == 9:
		if depth >= maxDepth {
			return ErrMalformed
		}
		et, err := l.u32()
		if err != nil {
			return err
		}
		n, err := l.u64()
		if err != nil {
			return err
		}
		if sz := scalarSize(et); sz > 0 {
			if n > math.MaxUint64/sz {
				return ErrTooLarge
			}
			return l.skip(n * sz)
		}
		// Each element needs at least 8 bytes, so the read budget bounds this loop.
		for ; n > 0; n-- {
			if err := l.skipValue(et, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	return ErrMalformed
}

func toInt(v uint64) int {
	if v > math.MaxInt32 {
		return 0
	}
	return int(v)
}

// header checks the magic and version, and returns the tensor and key/value counts.
func (l *limitedReader) header() (tensors, kvs uint64, err error) {
	var magic [4]byte
	if err := l.full(magic[:]); err != nil {
		if errors.Is(err, ErrTruncated) {
			return 0, 0, ErrNotGGUF
		}
		return 0, 0, err
	}
	if string(magic[:]) != "GGUF" {
		return 0, 0, ErrNotGGUF
	}
	ver, err := l.u32()
	if err != nil {
		return 0, 0, err
	}
	if ver != 2 && ver != 3 {
		return 0, 0, fmt.Errorf("%w: %d", ErrUnsupported, ver)
	}
	if tensors, err = l.u64(); err != nil {
		return 0, 0, err
	}
	if kvs, err = l.u64(); err != nil {
		return 0, 0, err
	}
	if kvs > maxKVCount {
		return 0, 0, fmt.Errorf("%w: %d key/value pairs", ErrMalformed, kvs)
	}
	return tensors, kvs, nil
}

// MTP says how a GGUF file offers Multi Token Prediction.
type MTP string

// The answers of ScanMTP. A repo's file names don't say: they often leave MTP out, and a repo
// named for it can hold a main model without heads next to a companion file that has them.
const (
	MTPNone MTP = "none"
	// MTPHeads is a model with the heads built in, ready for --spec-type draft-mtp.
	MTPHeads MTP = "heads"
	// MTPCompanion holds only the heads, for use next to a main model.
	MTPCompanion MTP = "companion"
)

const (
	mtpKeySuffix       = ".nextn_predict_layers"
	companionSuffix    = "-assistant"
	decisionTypeSuffix = ".decision.type"
)

// ScanMTP reads only as far as it must, which is what makes asking about every quant of a repo
// affordable: converters write the model's keys before the tokenizer, whose vocabulary can take
// many MiB, so reaching the tokenizer means there is no answer further on.
func ScanMTP(r io.Reader, maxBytes int64) (MTP, error) {
	l := &limitedReader{r: bufio.NewReaderSize(r, 64<<10), max: maxBytes}
	_, kvCount, err := l.header()
	if err != nil {
		return MTPNone, err
	}
	var architecture string
	for range kvCount {
		key, ok, err := l.str(maxKeyLen)
		if err != nil {
			return MTPNone, err
		}
		if !ok {
			return MTPNone, ErrMalformed
		}
		if strings.HasPrefix(key, "tokenizer.") {
			return MTPNone, nil
		}
		t, err := l.u32()
		if err != nil {
			return MTPNone, err
		}
		switch {
		case t == 8 && key == "general.architecture":
			if architecture, _, err = l.str(maxValueLen); err != nil {
				return MTPNone, err
			}
		case scalarSize(t) > 0 && strings.HasSuffix(key, mtpKeySuffix):
			layers, isInt, err := l.readInt(t)
			if err != nil {
				return MTPNone, err
			}
			if isInt && layers > 0 {
				if strings.HasSuffix(architecture, companionSuffix) {
					return MTPCompanion, nil
				}
				return MTPHeads, nil
			}
		default:
			if err := l.skipValue(t, 0); err != nil {
				return MTPNone, err
			}
		}
	}
	return MTPNone, nil
}

// ParseGGUF reads a GGUF v2 or v3 header from r, consuming at most maxBytes. It never allocates
// more than a bounded amount for hostile input and returns one of the package's sentinel errors.
func ParseGGUF(r io.Reader, maxBytes int64) (Metadata, error) {
	l := &limitedReader{r: bufio.NewReaderSize(r, 64<<10), max: maxBytes}
	m := Metadata{FileType: -1, Alignment: 32}
	var kvCount uint64
	var err error
	if m.TensorCount, kvCount, err = l.header(); err != nil {
		return m, err
	}

	ints := map[string]uint64{} // keys with an architecture prefix, resolved once it is known
	arrays := map[string]intArray{}
	var general string
	var decisionKey, decisionType string
	for range kvCount {
		key, ok, err := l.str(maxKeyLen)
		if err != nil {
			return m, err
		}
		if !ok {
			return m, ErrMalformed
		}
		t, err := l.u32()
		if err != nil {
			return m, err
		}
		switch {
		case t == 8:
			s, ok, err := l.str(maxValueLen)
			if err != nil {
				return m, err
			}
			if ok {
				switch key {
				case "general.architecture":
					m.Architecture = s
				case "general.name":
					m.Name = s
				case "general.type":
					general = s
				default:
					if strings.HasSuffix(key, decisionTypeSuffix) {
						decisionKey, decisionType = key, s
					}
				}
			}
		case t == 9 && wantedKey(key):
			a, ok, err := l.intArray()
			if err != nil {
				return m, err
			}
			if ok {
				ints[key], arrays[key] = a.max, a
			}
		case t == 9:
			if err := l.skipValue(t, 0); err != nil {
				return m, err
			}
		case scalarSize(t) > 0 && (wantedKey(key) || strings.HasPrefix(key, "general.")):
			v, isInt, err := l.readInt(t)
			if err != nil {
				return m, err
			}
			if !isInt {
				continue
			}
			switch key {
			case "general.file_type":
				m.FileType = toInt(v)
			case "general.parameter_count":
				m.ParamCount = v
			case "general.alignment":
				if a := toInt(v); a > 0 {
					m.Alignment = a
				}
			default:
				ints[key] = v
			}
		default:
			if err := l.skipValue(t, 0); err != nil {
				return m, err
			}
		}
	}

	get := func(suffix string) int { return toInt(ints[m.Architecture+"."+suffix]) }
	m.BlockCount = get("block_count")
	m.ContextLength = get("context_length")
	m.EmbeddingLength = get("embedding_length")
	m.HeadCount = get("attention.head_count")
	m.HeadCountKV = get("attention.head_count_kv")
	if a, ok := arrays[m.Architecture+".attention.head_count_kv"]; ok && a.n == m.BlockCount {
		m.KVHeadsTotal, m.AttentionLayers = toInt(a.sum), a.nonzero
	}
	m.KeyLength = get("attention.key_length")
	m.ValueLength = get("attention.value_length")
	m.FullAttentionInterval = get("full_attention_interval")
	m.SlidingWindow = get("attention.sliding_window")
	if a, ok := arrays[m.Architecture+".attention.sliding_window_pattern"]; ok && a.n == m.BlockCount {
		m.SlidingLayers = a.nonzero
	}
	m.SSMConvKernel = get("ssm.conv_kernel")
	m.SSMInnerSize = get("ssm.inner_size")
	m.SSMStateSize = get("ssm.state_size")
	m.SSMGroupCount = get("ssm.group_count")
	m.ExpertCount = get("expert_count")
	m.IsMoE = m.ExpertCount > 1
	m.MTPLayers = get(strings.TrimPrefix(mtpKeySuffix, "."))
	m.Quant = ftypeLabels[m.FileType]
	m.IsMMProj = general == "mmproj" || m.Architecture == "clip"
	if decisionKey == m.Architecture+decisionTypeSuffix {
		m.DecisionType = decisionType
	}
	return m, nil
}

// wantedKey reports whether key is an architecture-prefixed integer we resolve after parsing.
func wantedKey(key string) bool {
	for _, s := range [...]string{
		".block_count", ".context_length", ".embedding_length", ".attention.head_count",
		".attention.head_count_kv", ".attention.key_length", ".attention.value_length", ".expert_count", mtpKeySuffix,
		".full_attention_interval", ".attention.sliding_window", ".attention.sliding_window_pattern",
		".ssm.conv_kernel", ".ssm.inner_size", ".ssm.state_size", ".ssm.group_count",
	} {
		if strings.HasSuffix(key, s) {
			return true
		}
	}
	return false
}

// intArray sums up a per-layer integer or bool array. Values that are not positive count as zero.
type intArray struct {
	max, sum   uint64
	n, nonzero int
}

// intArray reads an array, summing it up if it is a short integer array and skipping it otherwise.
func (l *limitedReader) intArray() (a intArray, ok bool, err error) {
	et, err := l.u32()
	if err != nil {
		return a, false, err
	}
	n, err := l.u64()
	if err != nil {
		return a, false, err
	}
	sz := scalarSize(et)
	if sz == 0 || et == 6 || et == 12 || n > maxArrayKeep {
		if sz > 0 {
			if n > math.MaxUint64/sz {
				return a, false, ErrTooLarge
			}
			return a, false, l.skip(n * sz)
		}
		for ; n > 0; n-- {
			if err := l.skipValue(et, 1); err != nil {
				return a, false, err
			}
		}
		return a, false, nil
	}
	a.n = toInt(n)
	for ; n > 0; n-- {
		v, _, err := l.readInt(et)
		if err != nil {
			return a, false, err
		}
		if int64(v) <= 0 || v > math.MaxInt32 { //nolint:gosec // a negative count reads as not positive
			continue
		}
		a.max, a.sum, a.nonzero = max(a.max, v), a.sum+v, a.nonzero+1
	}
	return a, true, nil
}
