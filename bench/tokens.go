package bench

import (
	"unicode"
)

// EstimateTokens estimates BPE token count for code, prose, and JSON without
// external dependencies. It approximates cl100k_base / o200k_base behavior on
// source code and tool payloads (typically within ~5-10% of tiktoken) by
// splitting into identifier, number, whitespace, and punctuation runs.
//
// Offline benchmarks use this deterministic estimator; live benchmarks always
// record the exact token counts returned by the LLM API.
func EstimateTokens(text string) int {
	if len(text) == 0 {
		return 0
	}
	tokens := 0
	runes := []rune(text)
	n := len(runes)
	i := 0
	for i < n {
		r := runes[i]
		switch {
		case unicode.IsLetter(r) || r == '_':
			start := i
			i++
			for i < n && (unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i]) || runes[i] == '_') {
				i++
			}
			// Identifiers / words average ~4-5 chars per BPE token; camelCase/snake_case splits more often.
			segLen := i - start
			tokens += (segLen + 4) / 5
		case unicode.IsDigit(r):
			start := i
			i++
			for i < n && unicode.IsDigit(runes[i]) {
				i++
			}
			// BPE tokenizers typically chunk digits in groups of up to 3.
			segLen := i - start
			tokens += (segLen + 2) / 3
		case r == '\n':
			// Consecutive newlines or single newline usually merge into 1 token per 1-2 lines.
			start := i
			for i < n && runes[i] == '\n' {
				i++
			}
			segLen := i - start
			tokens += (segLen + 1) / 2
		case unicode.IsSpace(r):
			start := i
			for i < n && unicode.IsSpace(runes[i]) && runes[i] != '\n' {
				i++
			}
			// Indentation runs of 4 spaces usually compress into 1 token; single spaces merge with next word.
			segLen := i - start
			if segLen > 1 {
				tokens += (segLen + 3) / 4
			}
		default:
			// Punctuation / operators: common pairs (==, !=, :=, ->, ",\n) often merge, single symbols cost ~1.
			start := i
			i++
			for i < n && !unicode.IsLetter(runes[i]) && !unicode.IsDigit(runes[i]) && !unicode.IsSpace(runes[i]) && runes[i] != '_' {
				i++
			}
			segLen := i - start
			tokens += (segLen + 1) / 2
		}
	}
	if tokens == 0 {
		return 1
	}
	return tokens
}

// TurnTokenSummary summarizes single-pass and cumulative multi-turn token costs
// for an offline scenario.
type TurnTokenSummary struct {
	ToolCalls             int `json:"toolCalls"`
	Turns                 int `json:"turns"`
	CallInputTokens       int `json:"callInputTokens"`       // Assistant tool-call args (output tokens)
	ToolResultTokens      int `json:"toolResultTokens"`      // Raw tool response payload tokens
	CumulativeInputTokens int `json:"cumulativeInputTokens"` // Prompt tokens re-sent across all turns (incl. base system/user prompt)
}

// ComputeMultiTurnTokens models a real agent loop where turn t re-sends the
// base prompt plus all prior assistant tool-call messages and tool results,
// followed by one final synthesis turn.
//
// Each entry in turnCalls is a slice of (callArgs, toolOutput) pairs executed
// in parallel during that turn.
type ToolExchange struct {
	ToolName string
	ArgsJSON string
	Output   string
}

func ComputeMultiTurnTokens(basePromptTokens int, turns [][]ToolExchange) TurnTokenSummary {
	var sum TurnTokenSummary
	sum.Turns = len(turns) + 1 // tool turns + final answer turn
	historyTokens := basePromptTokens

	for _, turn := range turns {
		// This turn sends the current accumulated history as input prompt.
		sum.CumulativeInputTokens += historyTokens

		turnCallTokens := 0
		turnOutTokens := 0
		for _, ex := range turn {
			sum.ToolCalls++
			// Account for small JSON tool-call wrapper overhead (~12 tokens per call).
			cTok := 12 + EstimateTokens(ex.ToolName) + EstimateTokens(ex.ArgsJSON)
			oTok := 8 + EstimateTokens(ex.Output)
			turnCallTokens += cTok
			turnOutTokens += oTok
		}
		sum.CallInputTokens += turnCallTokens
		sum.ToolResultTokens += turnOutTokens
		historyTokens += turnCallTokens + turnOutTokens
	}
	// Final answer turn reads the full accumulated history once more.
	sum.CumulativeInputTokens += historyTokens
	return sum
}
