package library

import "strings"

// Verdicts of a memory estimate.
const (
	VerdictFitsGPU        = "fits_gpu"
	VerdictPartialOffload = "partial_offload"
	VerdictOffloadExperts = "offload_experts"
	VerdictFitsRAM        = "fits_ram" // host-only: no GPU memory, so the verdict is about RAM
	VerdictTooLarge       = "too_large"
)

const (
	// The compute buffer is a base plus a context-linked term. With flash attention, llama.cpp's
	// default on GPUs, it barely grows with context: a 9B model measured 0.13 GB at 16k cells.
	computeBase     = 300_000_000
	computePerCtx   = 150_000_000.0 / 65536
	kvCellPad       = 256 // llama.cpp pads the KV cache to a multiple of this many cells
	ubatch          = 512 // llama-server's default -ub, which the sliding-window cache keeps room for
	fallbackKVPerGB = 16 << 10
	recurrentElem   = 4 // recurrent state is f32 whatever the cache type
)

// swaPeriods are the architectures whose header gives a sliding window but not the pattern: one
// layer in every n attends to all of the context and the others only to the window, as llama.cpp
// hard-codes them.
var swaPeriods = map[string]int{"gemma2": 2, "gemma3": 6, "cohere2": 4, "gpt-oss": 2}

// Hardware is the memory available to models. VRAMBytes is the sum over GPUs, zero for host-only.
// HeadroomBytes is kept free on each device for the desktop, driver and other processes.
type Hardware struct {
	VRAMBytes     int64 `json:"vram_bytes"`
	RAMBytes      int64 `json:"ram_bytes"`
	HeadroomBytes int64 `json:"headroom_bytes"`
}

// Fit is the memory estimate of one model file at a context and cache type.
type Fit struct {
	WeightsBytes   int64  `json:"weights_bytes"`
	KVBytes        int64  `json:"kv_bytes"`
	ComputeBytes   int64  `json:"compute_bytes"`
	TotalBytes     int64  `json:"total_bytes"`
	Verdict        string `json:"verdict"`
	OffloadPercent int    `json:"offload_percent"` // share of the total that spills to RAM
	MoE            bool   `json:"moe"`
	Estimated      bool   `json:"estimated"`  // KV came from a rule of thumb: metadata was incomplete
	Calibrated     bool   `json:"calibrated"` // numbers are the router's measurements
}

// cacheElemSize is the bytes per KV element of a cache type: f16 is 2, and the quantised types are
// block sizes (q8_0 is 34 bytes per 32 values).
func cacheElemSize(t string) float64 {
	switch strings.ToLower(t) {
	case "f32":
		return 4
	case "q8_0":
		return 34.0 / 32
	case "q5_1":
		return 24.0 / 32
	case "q5_0":
		return 22.0 / 32
	case "q4_1":
		return 20.0 / 32
	case "q4_0", "iq4_nl":
		return 18.0 / 32
	}
	return 2 // f16, bf16 and anything unknown
}

// Estimate predicts the memory a model needs. ctx is the context per slot and parallel the slot
// count, because llama-server's -c is the total and splits it across slots (pass -c / -np).
//
// KV is cells x KV heads x (K head dim + V head dim) x element size, summed over the layers that
// attend, which is what llama.cpp allocates. Recurrent layers of hybrid models (Qwen3-Next, Jamba,
// Nemotron-H) keep a fixed state per slot instead, and sliding-window layers (Gemma 3, gpt-oss) only
// the window. Padding beyond 256 cells is ignored; Calibrate replaces the estimate once the router
// has measured the model. Weights are the file size, and the compute buffer is 0.3 GB plus 0.15 GB
// per 64k cells.
func Estimate(meta Metadata, fileBytes int64, ctx int, cacheTypeK, cacheTypeV string, parallel int, hw Hardware) Fit {
	parallel = max(parallel, 1)
	cells := padCells(int64(max(ctx, 0)) * int64(parallel))

	f := Fit{WeightsBytes: fileBytes, MoE: meta.IsMoE || meta.ExpertCount > 1}
	nKV := meta.HeadCountKV
	if nKV == 0 {
		nKV = meta.HeadCount // no GQA: llama.cpp defaults n_head_kv to n_head
	}
	kHead := meta.KeyLength
	if kHead == 0 && meta.HeadCount > 0 {
		kHead = meta.EmbeddingLength / meta.HeadCount
	}
	vHead := meta.ValueLength
	if vHead == 0 {
		vHead = kHead
	}
	recurrent := meta.SSMInnerSize > 0 && meta.SSMStateSize > 0
	attnLayers, heads := meta.BlockCount, meta.BlockCount*nKV
	switch {
	case meta.KVHeadsTotal > 0:
		attnLayers, heads = meta.AttentionLayers, meta.KVHeadsTotal
	case meta.FullAttentionInterval > 1:
		attnLayers = meta.BlockCount / meta.FullAttentionInterval
		heads = attnLayers * nKV
	case recurrent && meta.HeadCount == 0:
		attnLayers, heads = 0, 0 // a pure state-space model such as Mamba
	}
	if meta.BlockCount > 0 && ((heads > 0 && kHead > 0) || (recurrent && heads == 0)) {
		var kv float64
		if attnLayers > 0 {
			perHead := float64(kHead)*cacheElemSize(cacheTypeK) + float64(vHead)*cacheElemSize(cacheTypeV)
			perLayer := float64(heads) / float64(attnLayers) * perHead
			swa := slidingLayers(meta, attnLayers)
			window := min(cells, padCells(int64(meta.SlidingWindow)*int64(parallel)+ubatch))
			kv = perLayer * (float64(attnLayers-swa)*float64(cells) + float64(swa)*float64(window))
		}
		if recurrent {
			// Layers that do not attend are recurrent; a hybrid with both in every layer (Falcon-H1)
			// has no layer left over, so all of them count.
			layers := meta.BlockCount - attnLayers
			if layers <= 0 {
				layers = meta.BlockCount
			}
			conv := max(meta.SSMConvKernel-1, 0) * (meta.SSMInnerSize + 2*meta.SSMGroupCount*meta.SSMStateSize)
			state := meta.SSMStateSize * meta.SSMInnerSize
			kv += float64(layers) * float64(parallel) * float64(conv+state) * recurrentElem
		}
		f.KVBytes = int64(kv)
	} else {
		perCell := float64(fileBytes) / 1e9 * fallbackKVPerGB * (cacheElemSize(cacheTypeK) + cacheElemSize(cacheTypeV)) / 4
		f.KVBytes = int64(perCell * float64(cells))
		f.Estimated = true
	}
	f.ComputeBytes = computeBase + int64(computePerCtx*float64(cells))
	f.finish(hw)
	return f
}

func padCells(n int64) int64 { return (n + kvCellPad - 1) / kvCellPad * kvCellPad }

// slidingLayers is how many of the attention layers only keep the sliding window.
func slidingLayers(meta Metadata, attnLayers int) int {
	if meta.SlidingWindow <= 0 {
		return 0
	}
	if meta.SlidingLayers > 0 {
		return min(meta.SlidingLayers, attnLayers)
	}
	if n := swaPeriods[meta.Architecture]; n > 0 {
		return attnLayers - attnLayers/n
	}
	return 0
}

// finish sums the total and picks the verdict.
func (f *Fit) finish(hw Hardware) {
	f.TotalBytes = f.WeightsBytes + f.KVBytes + f.ComputeBytes
	f.OffloadPercent = 0
	ram := max(hw.RAMBytes-hw.HeadroomBytes, 0)
	if hw.VRAMBytes <= 0 {
		f.Verdict = VerdictTooLarge
		if f.TotalBytes <= ram {
			f.Verdict = VerdictFitsRAM
		}
		return
	}
	vram := max(hw.VRAMBytes-hw.HeadroomBytes, 0)
	switch {
	case f.TotalBytes <= vram:
		f.Verdict = VerdictFitsGPU
	case f.TotalBytes <= vram+ram:
		f.OffloadPercent = int((f.TotalBytes - vram) * 100 / f.TotalBytes) // spill share, rounded down
		f.Verdict = VerdictPartialOffload
		// Offloading experts moves only weights, so the KV cache and compute buffer must fit alone.
		if f.MoE && f.KVBytes+f.ComputeBytes <= vram {
			f.Verdict = VerdictOffloadExperts
		}
	default:
		f.Verdict = VerdictTooLarge
	}
}

// Measured is what the router reports for a loaded model (memory.effective, summed over devices).
type Measured struct {
	ModelBytes   int64
	ContextBytes int64
	ComputeBytes int64
}

// Calibrate replaces the estimate's numbers with the router's measurements and re-derives the
// verdict. An all-zero measurement (model not loaded) leaves the estimate untouched.
func Calibrate(f Fit, m Measured, hw Hardware) Fit {
	if m.ModelBytes <= 0 && m.ContextBytes <= 0 && m.ComputeBytes <= 0 {
		return f
	}
	f.WeightsBytes, f.KVBytes, f.ComputeBytes = m.ModelBytes, m.ContextBytes, m.ComputeBytes
	f.Estimated, f.Calibrated = false, true
	f.finish(hw)
	return f
}
