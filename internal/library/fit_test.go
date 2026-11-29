package library

import (
	"math"
	"testing"
)

const gb = 1_000_000_000

func TestEstimateKV(t *testing.T) {
	// Llama-3.1-8B: 32 layers, 8 KV heads, head dim 128. f16 KV is 128 KiB per token.
	meta := Metadata{BlockCount: 32, HeadCount: 32, HeadCountKV: 8, EmbeddingLength: 4096}
	hw := Hardware{VRAMBytes: 24 * gb, RAMBytes: 32 * gb}
	f := Estimate(meta, 5*gb, 8192, "f16", "f16", 1, hw)
	if f.KVBytes != 8192*131072 || f.Estimated {
		t.Errorf("f16 kv %d estimated=%v", f.KVBytes, f.Estimated)
	}
	if want := int64(300_000_000 + 150_000_000.0*8192/65536); f.ComputeBytes != want {
		t.Errorf("compute %d want %d", f.ComputeBytes, want)
	}
	q := Estimate(meta, 5*gb, 8192, "q8_0", "q8_0", 1, hw)
	if r := float64(q.KVBytes) / float64(f.KVBytes); math.Abs(r-1.0625/2) > 1e-6 {
		t.Errorf("q8_0 ratio %v", r)
	}
	if p := Estimate(meta, 5*gb, 8192, "f16", "f16", 4, hw); p.KVBytes != 4*f.KVBytes {
		t.Errorf("parallel kv %d", p.KVBytes)
	}
	if f.TotalBytes != f.WeightsBytes+f.KVBytes+f.ComputeBytes || f.Verdict != VerdictFitsGPU {
		t.Errorf("%+v", f)
	}
}

// qwen35 is the header of Qwen3.5-9B and its fine-tunes such as Ornith-1.5-9B: one layer in four
// attends, and the rest are gated delta-net layers with a recurrent state.
var qwen35 = Metadata{
	Architecture: "qwen35", BlockCount: 32, EmbeddingLength: 4096, HeadCount: 16, HeadCountKV: 4,
	KeyLength: 256, ValueLength: 256, FullAttentionInterval: 4,
	SSMConvKernel: 4, SSMInnerSize: 4096, SSMStateSize: 128, SSMGroupCount: 16,
}

func TestEstimateHybrid(t *testing.T) {
	const gib = 1 << 30
	attnPerCell := int64(8 * 4 * 512 * 2)               // 8 attention layers, f16 K and V
	statePerSlot := int64(24 * (3*8192 + 128*4096) * 4) // 24 recurrent layers, f32 state
	hw := Hardware{VRAMBytes: 12 * gib, RAMBytes: 32 * gib, HeadroomBytes: 2 * gib}
	f := Estimate(qwen35, 5_910_782_848, 32768, "f16", "f16", 1, hw)
	if f.Estimated || f.KVBytes != 32768*attnPerCell+statePerSlot {
		t.Errorf("kv %d, want %d", f.KVBytes, 32768*attnPerCell+statePerSlot)
	}
	// Ornith-1.5-9B Q4_K_M at 32k used 6.7 GB of a 12 GB RTX 3060.
	if f.Verdict != VerdictFitsGPU || f.TotalBytes > 7*gib {
		t.Errorf("Q4_K_M at 32k: %s, %.2f GiB", f.Verdict, float64(f.TotalBytes)/gib)
	}
	// Qwen3.5-9B on the same card measured 0.69 GiB of context at -c 16384 with four slots.
	if p := Estimate(qwen35, 5*gb, 4096, "f16", "f16", 4, hw); math.Abs(float64(p.KVBytes)/gib-0.69) > 0.02 {
		t.Errorf("four slots: %.3f GiB of context", float64(p.KVBytes)/gib)
	}
}

func TestEstimateLayerKinds(t *testing.T) {
	hw := Hardware{VRAMBytes: 24 * gb, RAMBytes: 32 * gb}
	// Per-layer KV heads with zeros for the Mamba layers, as Nemotron-H writes them.
	perLayer := Metadata{
		BlockCount: 4, HeadCount: 8, HeadCountKV: 2, KVHeadsTotal: 3, AttentionLayers: 2, KeyLength: 128,
		SSMConvKernel: 4, SSMInnerSize: 1024, SSMStateSize: 16, SSMGroupCount: 1,
	}
	want := int64(3*256*2*8192 + 2*(3*(1024+32)+16*1024)*4)
	if f := Estimate(perLayer, gb, 8192, "f16", "f16", 1, hw); f.KVBytes != want || f.Estimated {
		t.Errorf("per-layer heads: %d, want %d", f.KVBytes, want)
	}
	// A pure state-space model keeps no KV cache, only the state.
	mamba := Metadata{BlockCount: 64, SSMConvKernel: 4, SSMInnerSize: 5120, SSMStateSize: 16}
	short, long := Estimate(mamba, gb, 4096, "f16", "f16", 1, hw), Estimate(mamba, gb, 65536, "f16", "f16", 1, hw)
	if short.Estimated || short.KVBytes != 64*(3*5120+16*5120)*4 || long.KVBytes != short.KVBytes {
		t.Errorf("mamba: %+v, %+v", short, long)
	}
	// Gemma 3: five layers in six keep only the 1024-token window.
	gemma := Metadata{Architecture: "gemma3", BlockCount: 48, HeadCount: 16, HeadCountKV: 8, KeyLength: 128, SlidingWindow: 1024}
	perCell := int64(8 * 256 * 2)
	if f := Estimate(gemma, gb, 32768, "f16", "f16", 1, hw); f.KVBytes != perCell*(8*32768+40*1536) {
		t.Errorf("gemma3: %d", f.KVBytes)
	}
	// A pattern in the header wins over the architecture's, and a short context is not padded up
	// to the window.
	gemma.SlidingLayers = 24
	if f := Estimate(gemma, gb, 1024, "f16", "f16", 1, hw); f.KVBytes != perCell*48*1024 {
		t.Errorf("gemma3 short context: %d", f.KVBytes)
	}
	if f := Estimate(gemma, gb, 32768, "f16", "f16", 1, hw); f.KVBytes != perCell*(24*32768+24*1536) {
		t.Errorf("gemma3 with a pattern: %d", f.KVBytes)
	}
}

func TestEstimateFallback(t *testing.T) {
	f := Estimate(Metadata{}, 10*gb, 8192, "", "", 1, Hardware{VRAMBytes: 24 * gb})
	if !f.Estimated || f.KVBytes <= 0 {
		t.Errorf("%+v", f)
	}
}

func TestVerdicts(t *testing.T) {
	dense := Metadata{BlockCount: 32, HeadCount: 32, HeadCountKV: 8, KeyLength: 128}
	moe := dense
	moe.ExpertCount, moe.IsMoE = 64, true
	hw := Hardware{VRAMBytes: 24 * gb, RAMBytes: 32 * gb, HeadroomBytes: gb}
	cases := []struct {
		name    string
		meta    Metadata
		file    int64
		hw      Hardware
		verdict string
		pct     bool
	}{
		{"fits", dense, 10 * gb, hw, VerdictFitsGPU, false},
		{"partial", dense, 30 * gb, hw, VerdictPartialOffload, true},
		{"experts", moe, 30 * gb, hw, VerdictOffloadExperts, true},
		{"too large", dense, 80 * gb, hw, VerdictTooLarge, false},
		{"host fits", dense, 10 * gb, Hardware{RAMBytes: 32 * gb}, VerdictFitsRAM, false},
		{"host too large", dense, 40 * gb, Hardware{RAMBytes: 32 * gb}, VerdictTooLarge, false},
		{"headroom matters", dense, 22500 * 1e6, hw, VerdictPartialOffload, true},
	}
	for _, c := range cases {
		f := Estimate(c.meta, c.file, 8192, "f16", "f16", 1, c.hw)
		if f.Verdict != c.verdict || (f.OffloadPercent > 0) != c.pct {
			t.Errorf("%s: %s (%d%%), want %s; %+v", c.name, f.Verdict, f.OffloadPercent, c.verdict, f)
		}
	}
	// A KV cache larger than VRAM cannot be saved by moving experts.
	f := Estimate(moe, 30*gb, 8192*32, "f16", "f16", 1, hw)
	if f.Verdict == VerdictOffloadExperts {
		t.Errorf("experts verdict with huge KV: %+v", f)
	}
}

func TestCalibrate(t *testing.T) {
	meta := Metadata{BlockCount: 32, HeadCount: 32, HeadCountKV: 8, KeyLength: 128}
	hw := Hardware{VRAMBytes: 24 * gb, RAMBytes: 8 * gb}
	est := Estimate(meta, 20*gb, 8192, "f16", "f16", 1, hw)
	got := Calibrate(est, Measured{ModelBytes: 26 * gb, ContextBytes: gb, ComputeBytes: gb}, hw)
	if !got.Calibrated || got.Estimated || got.WeightsBytes != 26*gb || got.TotalBytes != 28*gb || got.Verdict != VerdictPartialOffload {
		t.Errorf("%+v", got)
	}
	if same := Calibrate(est, Measured{}, hw); same != est {
		t.Errorf("zero measurement changed the fit: %+v", same)
	}
}
