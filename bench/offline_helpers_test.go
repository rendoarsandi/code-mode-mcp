package bench

import (
	"math"
	"strings"
	"testing"
)

func TestScoreStringSet(t *testing.T) {
	expected := map[string]bool{
		"Alpha": true,
		"Beta":  true,
		"Gamma": true,
	}

	t.Run("deduplicated exact match ignores duplicate got entries", func(t *testing.T) {
		var m AccuracyMetric
		scoreStringSet(&m, expected, []string{"Alpha", "Alpha", "Beta", "Gamma", "Beta"}, true)
		if !m.Passed {
			t.Fatalf("expected Passed=true, got false (tp=%d fp=%d fn=%d)", m.TruePos, m.FalsePos, m.FalseNeg)
		}
		if m.TruePos != 3 || m.FalsePos != 0 || m.FalseNeg != 0 {
			t.Fatalf("expected tp=3 fp=0 fn=0, got tp=%d fp=%d fn=%d", m.TruePos, m.FalsePos, m.FalseNeg)
		}
		if m.Precision != 1.0 || m.Recall != 1.0 || m.F1 != 1.0 {
			t.Fatalf("expected P=R=F1=1.0, got P=%v R=%v F1=%v", m.Precision, m.Recall, m.F1)
		}
	})

	t.Run("deduplicated counts unique false positives and false negatives", func(t *testing.T) {
		var m AccuracyMetric
		scoreStringSet(&m, expected, []string{"Alpha", "Alpha", "Extra", "Extra"}, true)
		if m.Passed {
			t.Fatalf("expected Passed=false, got true")
		}
		if m.TruePos != 1 || m.FalsePos != 1 || m.FalseNeg != 2 {
			t.Fatalf("expected tp=1 fp=1 fn=2, got tp=%d fp=%d fn=%d", m.TruePos, m.FalsePos, m.FalseNeg)
		}
		wantP, wantR, wantF1 := computePRF1(1, 1, 2)
		if m.Precision != wantP || m.Recall != wantR || m.F1 != wantF1 {
			t.Fatalf("expected P=%v R=%v F1=%v, got P=%v R=%v F1=%v", wantP, wantR, wantF1, m.Precision, m.Recall, m.F1)
		}
	})

	t.Run("non-deduplicated preserves duplicate slice counts", func(t *testing.T) {
		var m AccuracyMetric
		scoreStringSet(&m, expected, []string{"Alpha", "Alpha", "Extra", "Extra"}, false)
		if m.Passed {
			t.Fatalf("expected Passed=false, got true")
		}
		if m.TruePos != 2 || m.FalsePos != 2 || m.FalseNeg != 2 {
			t.Fatalf("expected tp=2 fp=2 fn=2, got tp=%d fp=%d fn=%d", m.TruePos, m.FalsePos, m.FalseNeg)
		}
		wantP, wantR, wantF1 := computePRF1(2, 2, 2)
		if m.Precision != wantP || m.Recall != wantR || m.F1 != wantF1 {
			t.Fatalf("expected P=%v R=%v F1=%v, got P=%v R=%v F1=%v", wantP, wantR, wantF1, m.Precision, m.Recall, m.F1)
		}
	})

	t.Run("non-deduplicated exact match passes", func(t *testing.T) {
		var m AccuracyMetric
		scoreStringSet(&m, expected, []string{"Gamma", "Alpha", "Beta"}, false)
		if !m.Passed || m.TruePos != 3 || m.FalsePos != 0 || m.FalseNeg != 0 || m.F1 != 1.0 {
			t.Fatalf("unexpected metric: %+v", m)
		}
	})
}

func TestScoreBoolChecks(t *testing.T) {
	t.Run("all true passes with F1=1", func(t *testing.T) {
		var m AccuracyMetric
		scoreBoolChecks(&m, []bool{true, true, true, true})
		if !m.Passed || m.TruePos != 4 || m.FalsePos != 0 || m.FalseNeg != 0 {
			t.Fatalf("unexpected counts: %+v", m)
		}
		if m.Precision != 1.0 || m.Recall != 1.0 || m.F1 != 1.0 {
			t.Fatalf("expected P=R=F1=1.0, got P=%v R=%v F1=%v", m.Precision, m.Recall, m.F1)
		}
	})

	t.Run("mixed checks compute recall and F1", func(t *testing.T) {
		var m AccuracyMetric
		scoreBoolChecks(&m, []bool{true, false, true, false})
		if m.Passed {
			t.Fatalf("expected Passed=false")
		}
		if m.TruePos != 2 || m.FalsePos != 0 || m.FalseNeg != 2 {
			t.Fatalf("expected tp=2 fp=0 fn=2, got tp=%d fp=%d fn=%d", m.TruePos, m.FalsePos, m.FalseNeg)
		}
		wantP, wantR, wantF1 := computePRF1(2, 0, 2)
		if m.Precision != wantP || m.Recall != wantR || m.F1 != wantF1 {
			t.Fatalf("expected P=%v R=%v F1=%v, got P=%v R=%v F1=%v", wantP, wantR, wantF1, m.Precision, m.Recall, m.F1)
		}
	})

	t.Run("all false yields zero scores", func(t *testing.T) {
		var m AccuracyMetric
		scoreBoolChecks(&m, []bool{false, false})
		if m.Passed || m.TruePos != 0 || m.FalseNeg != 2 || m.Precision != 0 || m.Recall != 0 || m.F1 != 0 {
			t.Fatalf("unexpected metric: %+v", m)
		}
	})
}

func TestBuildTokenScenarioMetric(t *testing.T) {
	largeOutput := strings.Repeat("func ComputeOrderTotal(id int) int { return id * 42 }\n", 60)
	smallOutput := "ComputeOrderTotal: 1 match"

	nativeTurns := [][]ToolExchange{
		{
			{ToolName: "read_file", ArgsJSON: `{"path":"a.go"}`, Output: largeOutput},
			{ToolName: "read_file", ArgsJSON: `{"path":"b.go"}`, Output: largeOutput},
		},
		{
			{ToolName: "read_file", ArgsJSON: `{"path":"c.go"}`, Output: largeOutput},
		},
	}
	cmTurns := [][]ToolExchange{
		{
			{ToolName: "code_read", ArgsJSON: `{"code":"print(fs.grep('ComputeOrderTotal'))"}`, Output: smallOutput},
		},
	}

	got := buildTokenScenarioMetric(
		"Test scenario",
		"search",
		"code_mode",
		"1 code_read vs 3 read_file calls",
		true,
		nativeTurns,
		cmTurns,
	)

	wantNat := ComputeMultiTurnTokens(defaultBasePromptTokens, nativeTurns)
	wantCM := ComputeMultiTurnTokens(defaultBasePromptTokens, cmTurns)
	wantPayloadPct := math.Round((1.0-float64(wantCM.ToolResultTokens)/float64(wantNat.ToolResultTokens))*1000) / 10
	wantMultiTurnPct := math.Round((1.0-float64(wantCM.CumulativeInputTokens)/float64(wantNat.CumulativeInputTokens))*1000) / 10
	wantDelta := wantCM.CallInputTokens - wantNat.CallInputTokens

	if got.Name != "Test scenario" || got.Category != "search" || got.RecommendedWinner != "code_mode" || got.Notes != "1 code_read vs 3 read_file calls" {
		t.Fatalf("unexpected metadata: %+v", got)
	}
	if !got.VerifiedAccurate {
		t.Fatalf("expected VerifiedAccurate=true")
	}
	if got.Native != wantNat {
		t.Fatalf("Native mismatch: got %+v, want %+v", got.Native, wantNat)
	}
	if got.CodeMode != wantCM {
		t.Fatalf("CodeMode mismatch: got %+v, want %+v", got.CodeMode, wantCM)
	}
	if got.PayloadTokenSavingsPct != wantPayloadPct {
		t.Fatalf("PayloadTokenSavingsPct: got %v, want %v", got.PayloadTokenSavingsPct, wantPayloadPct)
	}
	if got.MultiTurnTokenSavingsPct != wantMultiTurnPct {
		t.Fatalf("MultiTurnTokenSavingsPct: got %v, want %v", got.MultiTurnTokenSavingsPct, wantMultiTurnPct)
	}
	if got.OutputTokenDelta != wantDelta {
		t.Fatalf("OutputTokenDelta: got %d, want %d", got.OutputTokenDelta, wantDelta)
	}

	// Verify native-winner control scenario and zero baseline handling.
	zeroMetric := buildTokenScenarioMetric("Control", "control", "native", "control note", false, nil, nil)
	if zeroMetric.VerifiedAccurate || zeroMetric.RecommendedWinner != "native" {
		t.Fatalf("unexpected control metadata: %+v", zeroMetric)
	}
	if zeroMetric.PayloadTokenSavingsPct != 0 {
		t.Fatalf("expected 0 payload savings for empty baseline, got %v", zeroMetric.PayloadTokenSavingsPct)
	}
	if zeroMetric.MultiTurnTokenSavingsPct != 0 {
		t.Fatalf("expected 0 multi-turn savings for equal empty turns, got %v", zeroMetric.MultiTurnTokenSavingsPct)
	}
	if zeroMetric.OutputTokenDelta != 0 {
		t.Fatalf("expected 0 output token delta, got %d", zeroMetric.OutputTokenDelta)
	}
}
