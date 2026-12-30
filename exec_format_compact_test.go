package main

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
)

func TestCompactJSONValueToBudget(t *testing.T) {
	type sampleStruct struct {
		Data string `json:"data"`
	}

	cases := []struct {
		name      string
		val       any
		limit     int
		depth     int
		wantExact string
		check     func(t *testing.T, got string)
	}{
		{
			name:      "limit_negative_returns_ellipsis",
			val:       "hello",
			limit:     -1,
			depth:     0,
			wantExact: `"..."`,
		},
		{
			name:      "limit_zero_returns_ellipsis",
			val:       123,
			limit:     0,
			depth:     0,
			wantExact: `"..."`,
		},
		{
			name:      "limit_four_returns_ellipsis",
			val:       "hi",
			limit:     4,
			depth:     0,
			wantExact: `"..."`,
		},
		{
			name:      "string_fits_in_limit",
			val:       "hello",
			limit:     10,
			depth:     0,
			wantExact: `"hello"`,
		},
		{
			name:  "string_truncated_to_limit",
			val:   strings.Repeat("a", 60),
			limit: 30,
			depth: 0,
			check: func(t *testing.T, got string) {
				if len(got) > 30 {
					t.Fatalf("len(%q) = %d, exceeds limit 30", got, len(got))
				}
				if !strings.Contains(got, "... (+") {
					t.Fatalf("expected truncated string marker, got %q", got)
				}
			},
		},
		{
			name:      "map_fits_within_depth_and_budget",
			val:       map[string]any{"a": 1, "b": "ok"},
			limit:     64,
			depth:     0,
			wantExact: `{"a":1,"b":"ok"}`,
		},
		{
			name:      "map_exceeds_budget_falls_back_to_key_count_summary",
			val:       map[string]any{"alpha": "1234567890", "beta": "1234567890"},
			limit:     12,
			depth:     0,
			wantExact: `"{2 keys}"`,
		},
		{
			name:      "map_at_max_depth_uses_key_count_summary",
			val:       map[string]any{"a": 1},
			limit:     64,
			depth:     maxCompactObjectDepth,
			wantExact: `"{1 keys}"`,
		},
		{
			name:      "map_summary_exceeds_tight_limit_returns_ellipsis",
			val:       map[string]any{"a": 1},
			limit:     8,
			depth:     maxCompactObjectDepth,
			wantExact: `"..."`,
		},
		{
			name:      "any_slice_fits_in_budget",
			val:       []any{1, "two", true},
			limit:     64,
			depth:     0,
			wantExact: `[1,"two",true]`,
		},
		{
			name:      "map_slice_fits_in_budget",
			val:       []map[string]any{{"k": "v"}},
			limit:     64,
			depth:     0,
			wantExact: `[{"k":"v"}]`,
		},
		{
			name:      "reflected_typed_int_slice",
			val:       []int{1, 2, 3},
			limit:     64,
			depth:     0,
			wantExact: `[1,2,3]`,
		},
		{
			name:  "reflected_typed_string_slice_tight_budget",
			val:   []string{"alpha", "beta", "gamma", "delta"},
			limit: 32,
			depth: 0,
			check: func(t *testing.T, got string) {
				if len(got) > 32 {
					t.Fatalf("len(%q) = %d, exceeds limit 32", got, len(got))
				}
				if !json.Valid([]byte(got)) {
					t.Fatalf("expected valid JSON, got %q", got)
				}
			},
		},
		{
			name:      "nil_value_encodes_null",
			val:       nil,
			limit:     5,
			depth:     0,
			wantExact: `null`,
		},
		{
			name:      "scalar_fits_in_limit",
			val:       42,
			limit:     5,
			depth:     0,
			wantExact: `42`,
		},
		{
			name:      "oversized_scalar_falls_back_to_byte_summary",
			val:       sampleStruct{Data: strings.Repeat("x", 50)},
			limit:     20,
			depth:     0,
			wantExact: `"... (61 bytes)"`,
		},
		{
			name:      "oversized_scalar_summary_exceeds_limit_returns_ellipsis",
			val:       1234567890,
			limit:     8,
			depth:     0,
			wantExact: `"..."`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := compactJSONValueToBudget(tc.val, tc.limit, tc.depth)
			if tc.wantExact != "" && got != tc.wantExact {
				t.Fatalf("compactJSONValueToBudget(%#v, %d, %d) = %q, want %q", tc.val, tc.limit, tc.depth, got, tc.wantExact)
			}
			if tc.check != nil {
				tc.check(t, got)
			}
			if !json.Valid([]byte(got)) {
				t.Fatalf("output is not valid JSON: %q", got)
			}
		})
	}
}

func TestCompactJSONSliceToBudget(t *testing.T) {
	cases := []struct {
		name      string
		slice     any
		limit     int
		depth     int
		wantExact string
		check     func(t *testing.T, got string)
	}{
		{
			name:      "empty_int_slice",
			slice:     []int{},
			limit:     32,
			depth:     0,
			wantExact: `[]`,
		},
		{
			name:      "int_slice_normal_budget",
			slice:     []int{10, 20, 30},
			limit:     64,
			depth:     0,
			wantExact: `[10,20,30]`,
		},
		{
			name:  "int_slice_truncated_budget",
			slice: []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10},
			limit: 36,
			depth: 0,
			check: func(t *testing.T, got string) {
				if len(got) > 36 {
					t.Fatalf("len(%q) = %d, exceeds limit 36", got, len(got))
				}
				if !strings.Contains(got, "more items)") {
					t.Fatalf("expected truncated slice marker, got %q", got)
				}
			},
		},
		{
			name:      "int_slice_summary_budget",
			slice:     []int{1, 2, 3, 4},
			limit:     12,
			depth:     0,
			wantExact: `"[4 items]"`,
		},
		{
			name:      "int_slice_ultra_tight_budget",
			slice:     []int{1, 2, 3, 4},
			limit:     6,
			depth:     0,
			wantExact: `"..."`,
		},
		{
			name:      "string_slice_normal_budget",
			slice:     []string{"alpha", "beta"},
			limit:     64,
			depth:     0,
			wantExact: `["alpha","beta"]`,
		},
		{
			name:  "string_slice_tight_budget",
			slice: []string{"alpha", "beta", "gamma", "delta", "epsilon"},
			limit: 38,
			depth: 1,
			check: func(t *testing.T, got string) {
				if len(got) > 38 {
					t.Fatalf("len(%q) = %d, exceeds limit 38", got, len(got))
				}
				if !strings.Contains(got, "items)") {
					t.Fatalf("expected compacted item marker, got %q", got)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := compactJSONSliceToBudget(reflect.ValueOf(tc.slice), tc.limit, tc.depth)
			if tc.wantExact != "" && got != tc.wantExact {
				t.Fatalf("compactJSONSliceToBudget(%#v, %d, %d) = %q, want %q", tc.slice, tc.limit, tc.depth, got, tc.wantExact)
			}
			if tc.check != nil {
				tc.check(t, got)
			}
			if !json.Valid([]byte(got)) {
				t.Fatalf("output is not valid JSON: %q", got)
			}
		})
	}
}

func TestExtractIntListFromAny(t *testing.T) {
	cases := []struct {
		name   string
		in     any
		want   string
		wantOK bool
	}{
		{name: "empty_int_slice", in: []int{}, want: "", wantOK: false},
		{name: "valid_int_slice", in: []int{1, 5, 10}, want: "1,5,10", wantOK: true},
		{name: "single_negative_int", in: []int{-3}, want: "-3", wantOK: true},
		{name: "empty_any_slice", in: []any{}, want: "", wantOK: false},
		{name: "valid_any_slice_mixed_numbers", in: []any{1, int64(2), int32(3), float64(4), float32(5)}, want: "1,2,3,4,5", wantOK: true},
		{name: "any_slice_invalid_element", in: []any{1, "two", 3}, want: "", wantOK: false},
		{name: "any_slice_nil_element", in: []any{1, nil}, want: "", wantOK: false},
		{name: "nil_input", in: nil, want: "", wantOK: false},
		{name: "string_input", in: "1,2,3", want: "", wantOK: false},
		{name: "scalar_int_input", in: 42, want: "", wantOK: false},
		{name: "string_slice_input", in: []string{"1", "2"}, want: "", wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := extractIntListFromAny(tc.in)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("extractIntListFromAny(%#v) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestExtractExactIntFromAny(t *testing.T) {
	const maxExactF32 = 1<<24 - 1

	type testCase struct {
		name   string
		in     any
		want   int
		wantOK bool
	}

	cases := []testCase{
		// int
		{name: "int_zero", in: 0, want: 0, wantOK: true},
		{name: "int_positive", in: 42, want: 42, wantOK: true},
		{name: "int_negative", in: -42, want: -42, wantOK: true},
		{name: "int_min", in: math.MinInt, want: math.MinInt, wantOK: true},
		{name: "int_max", in: math.MaxInt, want: math.MaxInt, wantOK: true},
		// int64
		{name: "int64_zero", in: int64(0), want: 0, wantOK: true},
		{name: "int64_min_int", in: int64(math.MinInt), want: math.MinInt, wantOK: true},
		{name: "int64_max_int", in: int64(math.MaxInt), want: math.MaxInt, wantOK: true},
		// int32
		{name: "int32_zero", in: int32(0), want: 0, wantOK: true},
		{name: "int32_min", in: int32(math.MinInt32), want: math.MinInt32, wantOK: true},
		{name: "int32_max", in: int32(math.MaxInt32), want: math.MaxInt32, wantOK: true},
		// float64 valid bounds
		{name: "float64_zero", in: float64(0), want: 0, wantOK: true},
		{name: "float64_neg_zero", in: math.Copysign(0, -1), want: 0, wantOK: true},
		// float64 rejected
		{name: "float64_above_max_exact", in: float64(1 << 53), want: 0, wantOK: false},
		{name: "float64_below_min_exact", in: float64(-(1 << 53)), want: 0, wantOK: false},
		{name: "float64_nan", in: math.NaN(), want: 0, wantOK: false},
		{name: "float64_pos_inf", in: math.Inf(1), want: 0, wantOK: false},
		{name: "float64_neg_inf", in: math.Inf(-1), want: 0, wantOK: false},
		{name: "float64_fractional_pos", in: 1.5, want: 0, wantOK: false},
		{name: "float64_fractional_neg", in: -0.25, want: 0, wantOK: false},
		// float32 valid bounds
		{name: "float32_zero", in: float32(0), want: 0, wantOK: true},
		{name: "float32_max_exact", in: float32(maxExactF32), want: maxExactF32, wantOK: true},
		{name: "float32_min_exact", in: float32(-maxExactF32), want: -maxExactF32, wantOK: true},
		// float32 rejected
		{name: "float32_above_max_exact", in: float32(1 << 24), want: 0, wantOK: false},
		{name: "float32_below_min_exact", in: float32(-(1 << 24)), want: 0, wantOK: false},
		{name: "float32_nan", in: float32(math.NaN()), want: 0, wantOK: false},
		{name: "float32_pos_inf", in: float32(math.Inf(1)), want: 0, wantOK: false},
		{name: "float32_neg_inf", in: float32(math.Inf(-1)), want: 0, wantOK: false},
		{name: "float32_fractional", in: float32(3.5), want: 0, wantOK: false},
		// unsupported types
		{name: "nil", in: nil, want: 0, wantOK: false},
		{name: "string", in: "42", want: 0, wantOK: false},
		{name: "uint", in: uint(42), want: 0, wantOK: false},
		{name: "bool", in: true, want: 0, wantOK: false},
		{name: "int16", in: int16(7), want: 0, wantOK: false},
	}

	maxInt64 := int64(math.MaxInt)
	minInt64 := int64(math.MinInt)
	maxExactF64 := int64(maxExactFloat64Int)
	if maxInt64 >= maxExactF64 {
		cases = append(cases,
			testCase{name: "float64_max_exact", in: float64(maxExactF64), want: int(maxExactF64), wantOK: true},
			testCase{name: "float64_min_exact", in: float64(-maxExactF64), want: int(-maxExactF64), wantOK: true},
		)
	} else {
		cases = append(cases,
			testCase{name: "float64_max_exact", in: float64(maxExactF64), want: 0, wantOK: false},
			testCase{name: "float64_min_exact", in: float64(-maxExactF64), want: 0, wantOK: false},
			testCase{name: "float64_max_int", in: float64(maxInt64), want: math.MaxInt, wantOK: true},
			testCase{name: "float64_min_int", in: float64(minInt64), want: math.MinInt, wantOK: true},
			testCase{name: "float64_above_max_int", in: float64(maxInt64 + 1), want: 0, wantOK: false},
			testCase{name: "float64_below_min_int", in: float64(minInt64 - 1), want: 0, wantOK: false},
		)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := extractExactIntFromAny(tc.in)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("extractExactIntFromAny(%#v) = (%d, %v), want (%d, %v)", tc.in, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestExtractExactIntSliceFromAny(t *testing.T) {
	cases := []struct {
		name   string
		in     any
		want   []int
		wantOK bool
	}{
		{name: "empty_typed_int_slice", in: []int{}, want: []int{}, wantOK: true},
		{name: "typed_int_slice", in: []int{1, -2, 3}, want: []int{1, -2, 3}, wantOK: true},
		{name: "empty_any_slice", in: []any{}, want: []int{}, wantOK: true},
		{name: "any_slice_valid_coercion", in: []any{1, int64(2), int32(-3), float64(4), float32(5)}, want: []int{1, 2, -3, 4, 5}, wantOK: true},
		{name: "any_slice_fractional_rejected", in: []any{1, 2.5}, want: nil, wantOK: false},
		{name: "any_slice_out_of_exact_bounds_rejected", in: []any{float64(1 << 53)}, want: nil, wantOK: false},
		{name: "any_slice_wrong_type_rejected", in: []any{1, "2"}, want: nil, wantOK: false},
		{name: "unsupported_nil", in: nil, want: nil, wantOK: false},
		{name: "unsupported_int64_slice", in: []int64{1, 2}, want: nil, wantOK: false},
		{name: "unsupported_string", in: "1,2", want: nil, wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := extractExactIntSliceFromAny(tc.in)
			if ok != tc.wantOK || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("extractExactIntSliceFromAny(%#v) = (%#v, %v), want (%#v, %v)", tc.in, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestExtractExactStringSliceFromAny(t *testing.T) {
	cases := []struct {
		name   string
		in     any
		want   []string
		wantOK bool
	}{
		{name: "empty_typed_string_slice", in: []string{}, want: []string{}, wantOK: true},
		{name: "typed_string_slice", in: []string{"a", "b"}, want: []string{"a", "b"}, wantOK: true},
		{name: "empty_any_slice", in: []any{}, want: []string{}, wantOK: true},
		{name: "any_slice_valid_strings", in: []any{"x", "", "y"}, want: []string{"x", "", "y"}, wantOK: true},
		{name: "any_slice_non_string_element", in: []any{"x", 42}, want: nil, wantOK: false},
		{name: "any_slice_nil_element", in: []any{nil}, want: nil, wantOK: false},
		{name: "unsupported_nil", in: nil, want: nil, wantOK: false},
		{name: "unsupported_string", in: "abc", want: nil, wantOK: false},
		{name: "unsupported_int_slice", in: []int{1}, want: nil, wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := extractExactStringSliceFromAny(tc.in)
			if ok != tc.wantOK || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("extractExactStringSliceFromAny(%#v) = (%#v, %v), want (%#v, %v)", tc.in, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestExtractGrepManyHitsFromAny(t *testing.T) {
	validGMH := grepManyHit{File: "a.go", Line: 1, Text: "match1"}
	validGH := grepHit{File: "b.go", Line: 2, Text: "match2"}
	validMap := map[string]any{"file": "c.go", "line": 3, "text": "match3"}

	cases := []struct {
		name   string
		in     any
		want   []grepManyHit
		wantOK bool
	}{
		{name: "nil_rejected", in: nil, want: nil, wantOK: false},
		{name: "empty_grepManyHit_slice", in: []grepManyHit{}, want: []grepManyHit{}, wantOK: true},
		{name: "valid_grepManyHit_slice", in: []grepManyHit{validGMH}, want: []grepManyHit{validGMH}, wantOK: true},
		{name: "grepManyHit_slice_newline_rejected", in: []grepManyHit{{File: "a.go", Line: 1, Text: "a\nb"}}, want: nil, wantOK: false},
		{name: "valid_grepHit_slice", in: []grepHit{validGH}, want: []grepManyHit{{File: "b.go", Line: 2, Text: "match2"}}, wantOK: true},
		{name: "grepHit_slice_newline_rejected", in: []grepHit{{File: "b.go", Line: 2, Text: "x\ny"}}, want: nil, wantOK: false},
		{name: "valid_map_slice", in: []map[string]any{validMap}, want: []grepManyHit{{File: "c.go", Line: 3, Text: "match3"}}, wantOK: true},
		{name: "invalid_map_slice_missing_key", in: []map[string]any{{"file": "c.go", "line": 3}}, want: nil, wantOK: false},
		{name: "invalid_map_slice_newline", in: []map[string]any{{"file": "c.go", "line": 3, "text": "a\nb"}}, want: nil, wantOK: false},
		{
			name: "valid_mixed_any_slice",
			in: []any{
				validGMH,
				&grepManyHit{File: "d.go", Line: 4, Text: "match4"},
				validGH,
				&grepHit{File: "e.go", Line: 5, Text: "match5"},
				validMap,
			},
			want: []grepManyHit{
				validGMH,
				{File: "d.go", Line: 4, Text: "match4"},
				{File: "b.go", Line: 2, Text: "match2"},
				{File: "e.go", Line: 5, Text: "match5"},
				{File: "c.go", Line: 3, Text: "match3"},
			},
			wantOK: true,
		},
		{name: "any_slice_grepManyHit_newline", in: []any{grepManyHit{File: "a.go", Line: 1, Text: "a\nb"}}, want: nil, wantOK: false},
		{name: "any_slice_nil_grepManyHit_ptr", in: []any{(*grepManyHit)(nil)}, want: nil, wantOK: false},
		{name: "any_slice_grepManyHit_ptr_newline", in: []any{&grepManyHit{File: "a.go", Line: 1, Text: "a\nb"}}, want: nil, wantOK: false},
		{name: "any_slice_grepHit_newline", in: []any{grepHit{File: "a.go", Line: 1, Text: "a\nb"}}, want: nil, wantOK: false},
		{name: "any_slice_nil_grepHit_ptr", in: []any{(*grepHit)(nil)}, want: nil, wantOK: false},
		{name: "any_slice_grepHit_ptr_newline", in: []any{&grepHit{File: "a.go", Line: 1, Text: "a\nb"}}, want: nil, wantOK: false},
		{name: "any_slice_invalid_map", in: []any{map[string]any{"file": "a.go"}}, want: nil, wantOK: false},
		{name: "any_slice_unsupported_elem", in: []any{"not a hit"}, want: nil, wantOK: false},
		{name: "unsupported_top_level_type", in: []int{1, 2}, want: nil, wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := extractGrepManyHitsFromAny(tc.in)
			if ok != tc.wantOK || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("extractGrepManyHitsFromAny(%#v) = (%#v, %v), want (%#v, %v)", tc.in, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestExtractGrepManyMapItem(t *testing.T) {
	validHits := []grepManyHit{{File: "a.go", Line: 10, Text: "found"}}

	cases := []struct {
		name   string
		in     map[string]any
		want   grepManyResult
		wantOK bool
	}{
		{name: "nil_map", in: nil, wantOK: false},
		{
			name:   "too_few_keys",
			in:     map[string]any{"pattern": "foo", "count": 1},
			wantOK: false,
		},
		{
			name: "too_many_keys",
			in: map[string]any{
				"pattern":           "foo",
				"name":              "p1",
				"count":             1,
				"truncated":         false,
				"skippedLargeFiles": 0,
				"hits":              validHits,
				"extra":             true,
			},
			wantOK: false,
		},
		{
			name: "valid_minimal_required_keys",
			in: map[string]any{
				"pattern": "foo",
				"count":   1,
				"hits":    validHits,
			},
			want: grepManyResult{
				Pattern: "foo",
				Count:   1,
				Hits:    validHits,
			},
			wantOK: true,
		},
		{
			name: "valid_all_six_keys",
			in: map[string]any{
				"pattern":           "foo",
				"name":              "searchFoo",
				"count":             float64(2),
				"truncated":         true,
				"skippedLargeFiles": int64(3),
				"hits":              []map[string]any{{"file": "a.go", "line": 10, "text": "found"}},
			},
			want: grepManyResult{
				Pattern:           "foo",
				Name:              "searchFoo",
				Count:             2,
				Truncated:         true,
				SkippedLargeFiles: 3,
				Hits:              validHits,
			},
			wantOK: true,
		},
		{
			name:   "wrong_type_pattern",
			in:     map[string]any{"pattern": 123, "count": 1, "hits": validHits},
			wantOK: false,
		},
		{
			name:   "wrong_type_name",
			in:     map[string]any{"pattern": "foo", "name": 123, "count": 1, "hits": validHits},
			wantOK: false,
		},
		{
			name:   "wrong_type_count",
			in:     map[string]any{"pattern": "foo", "count": 1.5, "hits": validHits},
			wantOK: false,
		},
		{
			name:   "wrong_type_truncated",
			in:     map[string]any{"pattern": "foo", "count": 1, "truncated": "yes", "hits": validHits},
			wantOK: false,
		},
		{
			name:   "wrong_type_skippedLargeFiles",
			in:     map[string]any{"pattern": "foo", "count": 1, "skippedLargeFiles": "0", "hits": validHits},
			wantOK: false,
		},
		{
			name:   "wrong_type_hits",
			in:     map[string]any{"pattern": "foo", "count": 1, "hits": nil},
			wantOK: false,
		},
		{
			name:   "unknown_key_rejected",
			in:     map[string]any{"pattern": "foo", "count": 1, "hits": validHits, "unknown": 1},
			wantOK: false,
		},
		{
			name:   "missing_required_pattern",
			in:     map[string]any{"name": "n", "count": 1, "hits": validHits},
			wantOK: false,
		},
		{
			name:   "missing_required_count",
			in:     map[string]any{"pattern": "foo", "name": "n", "hits": validHits},
			wantOK: false,
		},
		{
			name:   "missing_required_hits",
			in:     map[string]any{"pattern": "foo", "name": "n", "count": 1},
			wantOK: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := extractGrepManyMapItem(tc.in)
			if ok != tc.wantOK || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("extractGrepManyMapItem(%#v) = (%#v, %v), want (%#v, %v)", tc.in, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestExtractSearchSliceUnchecked(t *testing.T) {
	validGrep := grepHit{File: "a.go", Line: 1, Text: "hello"}
	validGrepMap := map[string]any{"file": "a.go", "line": 1, "text": "hello"}
	badGrepMap := map[string]any{"file": "a.go", "line": "bad", "text": "hello"}

	validGrepMany := grepManyResult{
		Pattern: "foo",
		Count:   1,
		Hits:    []grepManyHit{{File: "a.go", Line: 1, Text: "foo"}},
	}
	badGrepMany := grepManyResult{
		Pattern: "foo",
		Count:   1,
		Hits:    []grepManyHit{{File: "a.go", Line: 1, Text: "foo\nbar"}},
	}
	validGrepManyMap := map[string]any{
		"pattern": "foo",
		"count":   1,
		"hits":    []grepManyHit{{File: "a.go", Line: 1, Text: "foo"}},
	}
	badGrepManyMap := map[string]any{
		"pattern": "foo",
		"count":   "bad",
		"hits":    []grepManyHit{},
	}

	validCaller := callerEntry{
		File:      "a.go",
		Caller:    "Run",
		StartLine: 10,
		EndLine:   20,
		HitLines:  []int{12},
		Snippets:  []string{"foo()"},
	}
	badCaller := validCaller
	badCaller.Text = "non-empty"
	validCallerMap := map[string]any{
		"file":      "a.go",
		"caller":    "Run",
		"startLine": 10,
		"endLine":   20,
		"hitLines":  []int{12},
		"snippets":  []string{"foo()"},
	}
	badCallerMap := map[string]any{
		"file":      "a.go",
		"caller":    "Run",
		"startLine": 10,
		"endLine":   20,
		"hitLines":  []int{12},
		"snippets":  []string{"foo()"},
		"text":      "non-empty",
	}

	validSym := symHit{
		File:    "a.go",
		Name:    "Run",
		Kind:    "func",
		Line:    10,
		EndLine: 20,
	}
	badSym := validSym
	badSym.Text = "non-empty"
	validSymMap := map[string]any{
		"file":    "a.go",
		"name":    "Run",
		"kind":    "func",
		"line":    10,
		"endLine": 20,
	}
	badSymMap := map[string]any{
		"file":    "a.go",
		"name":    "Run",
		"kind":    "func",
		"line":    10,
		"endLine": 20,
		"text":    "non-empty",
	}

	validSymbolItem := searchSymbolItem{
		Name:    "Run",
		Kind:    "func",
		Line:    10,
		EndLine: 20,
	}
	validSymbolMap := map[string]any{
		"name":    "Run",
		"kind":    "func",
		"line":    10,
		"endLine": 20,
	}
	badSymbolMap := map[string]any{
		"name":    "Run",
		"kind":    "func",
		"line":    "bad",
		"endLine": 20,
	}
	validEditFileItem := editFileItem{File: "pkg/foo.go", Occurrences: 3}
	validEditFileMap := map[string]any{
		"file":        "pkg/foo.go",
		"occurrences": 3,
	}
	validEditErrItem := editFileItem{File: "pkg/missing.go", Occurrences: 0, Error: "fs.replaceAll: file not found: pkg/missing.go"}
	validEditErrMap := map[string]any{
		"file":        "pkg/missing.go",
		"occurrences": 0,
		"error":       "fs.replaceAll: file not found: pkg/missing.go",
	}
	badEditFileExtraKeyMap := map[string]any{
		"file":        "pkg/foo.go",
		"occurrences": 3,
		"extra":       true,
	}
	badEditFileTypeMap := map[string]any{
		"file":        "pkg/foo.go",
		"occurrences": 1.5,
	}

	cases := []struct {
		name   string
		in     any
		want   searchSlice
		wantOK bool
	}{
		// nil and unsupported top-level types
		{name: "nil_input", in: nil, wantOK: false},
		{name: "unsupported_top_level", in: []int{1, 2}, wantOK: false},

		// Typed []grepHit and []*grepHit
		{name: "grep_slice_empty", in: []grepHit{}, wantOK: false},
		{name: "grep_slice_valid", in: []grepHit{validGrep}, want: searchSlice{kind: searchSliceGrep, grep: []grepHit{validGrep}}, wantOK: true},
		{name: "grep_slice_newline", in: []grepHit{{File: "a.go", Line: 1, Text: "a\nb"}}, wantOK: false},
		{name: "grep_ptr_slice_empty", in: []*grepHit{}, wantOK: false},
		{name: "grep_ptr_slice_valid", in: []*grepHit{&validGrep}, want: searchSlice{kind: searchSliceGrep, grep: []grepHit{validGrep}}, wantOK: true},
		{name: "grep_ptr_slice_nil_elem", in: []*grepHit{nil}, wantOK: false},
		{name: "grep_ptr_slice_newline", in: []*grepHit{{File: "a.go", Line: 1, Text: "a\nb"}}, wantOK: false},

		// Typed []grepManyResult and []*grepManyResult
		{name: "grepMany_slice_empty", in: []grepManyResult{}, wantOK: false},
		{name: "grepMany_slice_valid", in: []grepManyResult{validGrepMany}, want: searchSlice{kind: searchSliceGrepMany, grepMany: []grepManyResult{validGrepMany}}, wantOK: true},
		{name: "grepMany_slice_newline", in: []grepManyResult{badGrepMany}, wantOK: false},
		{name: "grepMany_ptr_slice_empty", in: []*grepManyResult{}, wantOK: false},
		{name: "grepMany_ptr_slice_valid", in: []*grepManyResult{&validGrepMany}, want: searchSlice{kind: searchSliceGrepMany, grepMany: []grepManyResult{validGrepMany}}, wantOK: true},
		{name: "grepMany_ptr_slice_nil_elem", in: []*grepManyResult{nil}, wantOK: false},
		{name: "grepMany_ptr_slice_newline", in: []*grepManyResult{&badGrepMany}, wantOK: false},

		// Typed []*callerEntry and []callerEntry
		{name: "caller_ptr_slice_empty", in: []*callerEntry{}, wantOK: false},
		{name: "caller_ptr_slice_valid", in: []*callerEntry{&validCaller}, want: searchSlice{kind: searchSliceCallers, callers: []callerEntry{validCaller}}, wantOK: true},
		{name: "caller_ptr_slice_nil_elem", in: []*callerEntry{nil}, wantOK: false},
		{name: "caller_ptr_slice_non_empty_text", in: []*callerEntry{&badCaller}, wantOK: false},
		{name: "caller_slice_empty", in: []callerEntry{}, wantOK: false},
		{name: "caller_slice_valid", in: []callerEntry{validCaller}, want: searchSlice{kind: searchSliceCallers, callers: []callerEntry{validCaller}}, wantOK: true},
		{name: "caller_slice_non_empty_text", in: []callerEntry{badCaller}, wantOK: false},

		// Typed []symHit and []*symHit
		{name: "symHit_slice_empty", in: []symHit{}, wantOK: false},
		{name: "symHit_slice_valid", in: []symHit{validSym}, want: searchSlice{kind: searchSliceFindSymbol, findSymbol: []symHit{validSym}}, wantOK: true},
		{name: "symHit_slice_non_empty_text", in: []symHit{badSym}, wantOK: false},
		{name: "symHit_ptr_slice_empty", in: []*symHit{}, wantOK: false},
		{name: "symHit_ptr_slice_valid", in: []*symHit{&validSym}, want: searchSlice{kind: searchSliceFindSymbol, findSymbol: []symHit{validSym}}, wantOK: true},
		{name: "symHit_ptr_slice_nil_elem", in: []*symHit{nil}, wantOK: false},
		{name: "symHit_ptr_slice_non_empty_text", in: []*symHit{&badSym}, wantOK: false},

		// Typed []map[string]any
		{name: "map_slice_symbols", in: []map[string]any{validSymbolMap}, want: searchSlice{kind: searchSliceSymbols, symbols: []searchSymbolItem{validSymbolItem}}, wantOK: true},
		{name: "map_slice_grep", in: []map[string]any{validGrepMap}, want: searchSlice{kind: searchSliceGrep, grep: []grepHit{validGrep}}, wantOK: true},
		{name: "map_slice_grepMany", in: []map[string]any{validGrepManyMap}, want: searchSlice{kind: searchSliceGrepMany, grepMany: []grepManyResult{validGrepMany}}, wantOK: true},
		{name: "map_slice_callers", in: []map[string]any{validCallerMap}, want: searchSlice{kind: searchSliceCallers, callers: []callerEntry{validCaller}}, wantOK: true},
		{name: "map_slice_findSymbol", in: []map[string]any{validSymMap}, want: searchSlice{kind: searchSliceFindSymbol, findSymbol: []symHit{validSym}}, wantOK: true},
		{name: "map_slice_editFiles", in: []map[string]any{validEditFileMap, validEditErrMap}, want: searchSlice{kind: searchSliceEditFiles, editFiles: []editFileItem{validEditFileItem, validEditErrItem}}, wantOK: true},
		{name: "map_slice_editFiles_extra_key", in: []map[string]any{badEditFileExtraKeyMap}, wantOK: false},
		{name: "map_slice_editFiles_bad_type", in: []map[string]any{badEditFileTypeMap}, wantOK: false},
		{name: "map_slice_empty", in: []map[string]any{}, wantOK: false},

		// []any empty and unsupported first element
		{name: "any_slice_empty", in: []any{}, wantOK: false},
		{name: "any_slice_unsupported_first", in: []any{123}, wantOK: false},

		// []any starting with grepHit / *grepHit
		{
			name:   "any_grep_mixed_valid",
			in:     []any{validGrep, &validGrep, validGrepMap},
			want:   searchSlice{kind: searchSliceGrep, grep: []grepHit{validGrep, validGrep, validGrep}},
			wantOK: true,
		},
		{name: "any_grep_val_newline", in: []any{grepHit{File: "a.go", Line: 1, Text: "a\nb"}}, wantOK: false},
		{name: "any_grep_ptr_nil", in: []any{validGrep, (*grepHit)(nil)}, wantOK: false},
		{name: "any_grep_ptr_newline", in: []any{&grepHit{File: "a.go", Line: 1, Text: "a\nb"}}, wantOK: false},
		{name: "any_grep_bad_map", in: []any{validGrep, badGrepMap}, wantOK: false},
		{name: "any_grep_wrong_elem", in: []any{validGrep, "bad"}, wantOK: false},

		// []any starting with grepManyResult / *grepManyResult
		{
			name:   "any_grepMany_mixed_valid",
			in:     []any{validGrepMany, &validGrepMany, validGrepManyMap},
			want:   searchSlice{kind: searchSliceGrepMany, grepMany: []grepManyResult{validGrepMany, validGrepMany, validGrepMany}},
			wantOK: true,
		},
		{name: "any_grepMany_val_newline", in: []any{badGrepMany}, wantOK: false},
		{name: "any_grepMany_ptr_nil", in: []any{validGrepMany, (*grepManyResult)(nil)}, wantOK: false},
		{name: "any_grepMany_ptr_newline", in: []any{&badGrepMany}, wantOK: false},
		{name: "any_grepMany_bad_map", in: []any{validGrepMany, badGrepManyMap}, wantOK: false},
		{name: "any_grepMany_wrong_elem", in: []any{validGrepMany, "bad"}, wantOK: false},

		// []any starting with *callerEntry / callerEntry
		{
			name:   "any_caller_mixed_valid",
			in:     []any{&validCaller, validCaller, validCallerMap},
			want:   searchSlice{kind: searchSliceCallers, callers: []callerEntry{validCaller, validCaller, validCaller}},
			wantOK: true,
		},
		{name: "any_caller_ptr_nil", in: []any{validCaller, (*callerEntry)(nil)}, wantOK: false},
		{name: "any_caller_ptr_non_empty_text", in: []any{&badCaller}, wantOK: false},
		{name: "any_caller_val_non_empty_text", in: []any{badCaller}, wantOK: false},
		{name: "any_caller_bad_map", in: []any{validCaller, badCallerMap}, wantOK: false},
		{name: "any_caller_wrong_elem", in: []any{validCaller, "bad"}, wantOK: false},

		// []any starting with symHit / *symHit
		{
			name:   "any_symHit_mixed_valid",
			in:     []any{validSym, &validSym, validSymMap},
			want:   searchSlice{kind: searchSliceFindSymbol, findSymbol: []symHit{validSym, validSym, validSym}},
			wantOK: true,
		},
		{name: "any_symHit_val_non_empty_text", in: []any{badSym}, wantOK: false},
		{name: "any_symHit_ptr_nil", in: []any{validSym, (*symHit)(nil)}, wantOK: false},
		{name: "any_symHit_ptr_non_empty_text", in: []any{&badSym}, wantOK: false},
		{name: "any_symHit_bad_map", in: []any{validSym, badSymMap}, wantOK: false},
		{name: "any_symHit_wrong_elem", in: []any{validSym, "bad"}, wantOK: false},

		// []any starting with map[string]any — symbols
		{
			name:   "any_map_symbols_valid",
			in:     []any{validSymbolMap, validSymbolMap},
			want:   searchSlice{kind: searchSliceSymbols, symbols: []searchSymbolItem{validSymbolItem, validSymbolItem}},
			wantOK: true,
		},
		{name: "any_map_symbols_non_map_elem", in: []any{validSymbolMap, "bad"}, wantOK: false},
		{name: "any_map_symbols_invalid_map", in: []any{validSymbolMap, badSymbolMap}, wantOK: false},

		// []any starting with map[string]any — grep
		{
			name:   "any_map_grep_mixed_valid",
			in:     []any{validGrepMap, validGrep, &validGrep},
			want:   searchSlice{kind: searchSliceGrep, grep: []grepHit{validGrep, validGrep, validGrep}},
			wantOK: true,
		},
		{name: "any_map_grep_bad_map", in: []any{validGrepMap, badGrepMap}, wantOK: false},
		{name: "any_map_grep_val_newline", in: []any{validGrepMap, grepHit{File: "a.go", Line: 1, Text: "a\nb"}}, wantOK: false},
		{name: "any_map_grep_ptr_nil", in: []any{validGrepMap, (*grepHit)(nil)}, wantOK: false},
		{name: "any_map_grep_ptr_newline", in: []any{validGrepMap, &grepHit{File: "a.go", Line: 1, Text: "a\nb"}}, wantOK: false},
		{name: "any_map_grep_wrong_elem", in: []any{validGrepMap, 42}, wantOK: false},

		// []any starting with map[string]any — grepMany
		{
			name:   "any_map_grepMany_mixed_valid",
			in:     []any{validGrepManyMap, validGrepMany, &validGrepMany},
			want:   searchSlice{kind: searchSliceGrepMany, grepMany: []grepManyResult{validGrepMany, validGrepMany, validGrepMany}},
			wantOK: true,
		},
		{name: "any_map_grepMany_bad_map", in: []any{validGrepManyMap, badGrepManyMap}, wantOK: false},
		{name: "any_map_grepMany_val_newline", in: []any{validGrepManyMap, badGrepMany}, wantOK: false},
		{name: "any_map_grepMany_ptr_nil", in: []any{validGrepManyMap, (*grepManyResult)(nil)}, wantOK: false},
		{name: "any_map_grepMany_ptr_newline", in: []any{validGrepManyMap, &badGrepMany}, wantOK: false},
		{name: "any_map_grepMany_wrong_elem", in: []any{validGrepManyMap, 42}, wantOK: false},

		// []any starting with map[string]any — callers
		{
			name:   "any_map_callers_mixed_valid",
			in:     []any{validCallerMap, &validCaller, validCaller},
			want:   searchSlice{kind: searchSliceCallers, callers: []callerEntry{validCaller, validCaller, validCaller}},
			wantOK: true,
		},
		{name: "any_map_callers_bad_map", in: []any{validCallerMap, badCallerMap}, wantOK: false},
		{name: "any_map_callers_ptr_nil", in: []any{validCallerMap, (*callerEntry)(nil)}, wantOK: false},
		{name: "any_map_callers_ptr_non_empty_text", in: []any{validCallerMap, &badCaller}, wantOK: false},
		{name: "any_map_callers_val_non_empty_text", in: []any{validCallerMap, badCaller}, wantOK: false},
		{name: "any_map_callers_wrong_elem", in: []any{validCallerMap, 42}, wantOK: false},

		// []any starting with map[string]any — findSymbol
		{
			name:   "any_map_findSymbol_mixed_valid",
			in:     []any{validSymMap, validSym, &validSym},
			want:   searchSlice{kind: searchSliceFindSymbol, findSymbol: []symHit{validSym, validSym, validSym}},
			wantOK: true,
		},
		{name: "any_map_findSymbol_bad_map", in: []any{validSymMap, badSymMap}, wantOK: false},
		{name: "any_map_findSymbol_val_non_empty_text", in: []any{validSymMap, badSym}, wantOK: false},
		{name: "any_map_findSymbol_ptr_nil", in: []any{validSymMap, (*symHit)(nil)}, wantOK: false},
		{name: "any_map_findSymbol_ptr_non_empty_text", in: []any{validSymMap, &badSym}, wantOK: false},
		{name: "any_map_findSymbol_wrong_elem", in: []any{validSymMap, 42}, wantOK: false},

		// []any starting with map[string]any — editFiles
		{
			name:   "any_map_editFiles_valid",
			in:     []any{validEditFileMap, validEditErrMap},
			want:   searchSlice{kind: searchSliceEditFiles, editFiles: []editFileItem{validEditFileItem, validEditErrItem}},
			wantOK: true,
		},
		{name: "any_map_editFiles_extra_key", in: []any{validEditFileMap, badEditFileExtraKeyMap}, wantOK: false},
		{name: "any_map_editFiles_bad_type", in: []any{validEditFileMap, badEditFileTypeMap}, wantOK: false},
		{name: "any_map_editFiles_wrong_elem", in: []any{validEditFileMap, "bad"}, wantOK: false},

		// []any starting with unrecognized map shape
		{name: "any_map_unknown_kind", in: []any{map[string]any{"foo": "bar"}}, wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := extractSearchSliceUnchecked(tc.in)
			if ok != tc.wantOK || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("extractSearchSliceUnchecked(%#v) = (%#v, %v), want (%#v, %v)", tc.in, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestExtractSearchSliceMapElement0MismatchZeroAllocs(t *testing.T) {
	cases := []struct {
		name     string
		wantKind searchSliceKind
		badFirst map[string]any
	}{
		{
			name:     "symbols",
			wantKind: searchSliceSymbols,
			badFirst: map[string]any{"kind": "func", "extra": 1},
		},
		{
			name:     "grep",
			wantKind: searchSliceGrep,
			badFirst: map[string]any{"file": "a.go", "text": "hello"},
		},
		{
			name:     "grepMany",
			wantKind: searchSliceGrepMany,
			badFirst: map[string]any{"pattern": "foo", "extra": 1},
		},
		{
			name:     "callers",
			wantKind: searchSliceCallers,
			badFirst: map[string]any{"caller": "Run", "extra": 1},
		},
		{
			name:     "findSymbol",
			wantKind: searchSliceFindSymbol,
			badFirst: map[string]any{"file": "a.go", "kind": "func", "extra": 1},
		},
		{
			name:     "zipEntries",
			wantKind: searchSliceZipEntries,
			badFirst: map[string]any{"compressedSize": 12, "extra": 1},
		},
		{
			name:     "zipGrep",
			wantKind: searchSliceZipGrep,
			badFirst: map[string]any{"entry": "a.txt", "text": "hello"},
		},
	}

	const sliceLen = 64
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if gotKind := detectMapSearchSliceKind(tc.badFirst); gotKind != tc.wantKind {
				t.Fatalf("detectMapSearchSliceKind(%#v) = %v, want %v", tc.badFirst, gotKind, tc.wantKind)
			}

			maps := make([]map[string]any, sliceLen)
			anySlice := make([]any, sliceLen)
			for i := range sliceLen {
				maps[i] = tc.badFirst
				anySlice[i] = tc.badFirst
			}

			// Box inputs outside AllocsPerRun so we measure only extraction allocations.
			var mapsAny any = maps
			var anyInput any = anySlice

			if ss, ok := extractSearchSliceFromMaps(maps); ok || ss.kind != searchSliceNone {
				t.Fatalf("extractSearchSliceFromMaps() = (%#v, %v), want zero/false", ss, ok)
			}
			if ss, ok := extractSearchSliceUnchecked(mapsAny); ok || ss.kind != searchSliceNone {
				t.Fatalf("extractSearchSliceUnchecked([]map) = (%#v, %v), want zero/false", ss, ok)
			}
			if ss, ok := extractSearchSliceUnchecked(anyInput); ok || ss.kind != searchSliceNone {
				t.Fatalf("extractSearchSliceUnchecked([]any) = (%#v, %v), want zero/false", ss, ok)
			}

			fromMapsAllocs := testing.AllocsPerRun(50, func() {
				_, ok := extractSearchSliceFromMaps(maps)
				if ok {
					t.Fatal("expected mismatch")
				}
			})
			if fromMapsAllocs != 0 {
				t.Fatalf("extractSearchSliceFromMaps(%s) allocs = %v, want 0", tc.name, fromMapsAllocs)
			}

			uncheckedMapsAllocs := testing.AllocsPerRun(50, func() {
				_, ok := extractSearchSliceUnchecked(mapsAny)
				if ok {
					t.Fatal("expected mismatch")
				}
			})
			if uncheckedMapsAllocs != 0 {
				t.Fatalf("extractSearchSliceUnchecked([]map %s) allocs = %v, want 0", tc.name, uncheckedMapsAllocs)
			}

			uncheckedAnyAllocs := testing.AllocsPerRun(50, func() {
				_, ok := extractSearchSliceUnchecked(anyInput)
				if ok {
					t.Fatal("expected mismatch")
				}
			})
			if uncheckedAnyAllocs != 0 {
				t.Fatalf("extractSearchSliceUnchecked([]any %s) allocs = %v, want 0", tc.name, uncheckedAnyAllocs)
			}
		})
	}
}

func TestExtractSearchSliceMapShapesRegression(t *testing.T) {
	validSymbol := searchSymbolItem{Name: "Run", Kind: "func", Line: 10, EndLine: 20}
	validSymbolMap := map[string]any{"name": "Run", "kind": "func", "line": 10, "endLine": 20}
	badSymbolMap := map[string]any{"name": "Run", "kind": "func", "line": "bad", "endLine": 20}

	validGrep := grepHit{File: "a.go", Line: 12, Text: "hello"}
	validGrepMap := map[string]any{"file": "a.go", "line": 12, "text": "hello"}
	badGrepMap := map[string]any{"file": "a.go", "line": 12, "text": "a\nb"}

	validGrepMany := grepManyResult{
		Pattern: "foo",
		Count:   1,
		Hits:    []grepManyHit{{File: "a.go", Line: 1, Text: "foo"}},
	}
	validGrepManyMap := map[string]any{
		"pattern": "foo",
		"count":   1,
		"hits":    []grepManyHit{{File: "a.go", Line: 1, Text: "foo"}},
	}
	badGrepManyMap := map[string]any{"pattern": "foo", "count": "bad", "hits": []grepManyHit{}}

	validCaller := callerEntry{
		File:      "a.go",
		Caller:    "Run",
		StartLine: 10,
		EndLine:   20,
		HitLines:  []int{12},
		Snippets:  []string{"foo()"},
	}
	validCallerMap := map[string]any{
		"file":      "a.go",
		"caller":    "Run",
		"startLine": 10,
		"endLine":   20,
		"hitLines":  []int{12},
		"snippets":  []string{"foo()"},
	}
	badCallerMap := map[string]any{
		"file":      "a.go",
		"caller":    "Run",
		"startLine": 10,
		"endLine":   20,
		"hitLines":  []int{12},
		"snippets":  []string{"foo()"},
		"text":      "non-empty",
	}

	validSym := symHit{File: "a.go", Name: "Run", Kind: "func", Line: 10, EndLine: 20}
	validSymMap := map[string]any{"file": "a.go", "name": "Run", "kind": "func", "line": 10, "endLine": 20}
	badSymMap := map[string]any{"file": "a.go", "name": "Run", "kind": "func", "line": 10, "endLine": 20, "text": "non-empty"}

	validZipEntry := zipEntryInfo{Name: "dir/a.txt", Size: 100, CompressedSize: 40, IsDir: false}
	validZipEntryMap := map[string]any{"name": "dir/a.txt", "size": uint64(100), "compressedSize": uint64(40), "isDir": false}
	badZipEntryMap := map[string]any{"name": "dir/a.txt", "size": "bad", "compressedSize": uint64(40), "isDir": false}

	validZipGrep := zipGrepHit{Entry: "dir/a.txt", Line: 5, Text: "match"}
	validZipGrepHit := grepHit{File: "dir/a.txt", Line: 5, Text: "match"}
	validZipGrepMap := map[string]any{"entry": "dir/a.txt", "line": 5, "text": "match"}
	badZipGrepMap := map[string]any{"entry": "dir/a.txt", "line": 5, "text": "a\nb"}

	cases := []struct {
		name      string
		maps1     []map[string]any
		maps2     []map[string]any
		mapsBad2  []map[string]any
		any1      []any
		anyMixed  []any
		anyBad2   []any
		want1     searchSlice
		want2     searchSlice
		wantMixed searchSlice
	}{
		{
			name:      "symbols",
			maps1:     []map[string]any{validSymbolMap},
			maps2:     []map[string]any{validSymbolMap, validSymbolMap},
			mapsBad2:  []map[string]any{validSymbolMap, badSymbolMap},
			any1:      []any{validSymbolMap},
			anyMixed:  []any{validSymbolMap, validSymbolMap},
			anyBad2:   []any{validSymbolMap, badSymbolMap},
			want1:     searchSlice{kind: searchSliceSymbols, symbols: []searchSymbolItem{validSymbol}},
			want2:     searchSlice{kind: searchSliceSymbols, symbols: []searchSymbolItem{validSymbol, validSymbol}},
			wantMixed: searchSlice{kind: searchSliceSymbols, symbols: []searchSymbolItem{validSymbol, validSymbol}},
		},
		{
			name:      "grep",
			maps1:     []map[string]any{validGrepMap},
			maps2:     []map[string]any{validGrepMap, validGrepMap},
			mapsBad2:  []map[string]any{validGrepMap, badGrepMap},
			any1:      []any{validGrepMap},
			anyMixed:  []any{validGrepMap, validGrep, &validGrep},
			anyBad2:   []any{validGrepMap, badGrepMap},
			want1:     searchSlice{kind: searchSliceGrep, grep: []grepHit{validGrep}},
			want2:     searchSlice{kind: searchSliceGrep, grep: []grepHit{validGrep, validGrep}},
			wantMixed: searchSlice{kind: searchSliceGrep, grep: []grepHit{validGrep, validGrep, validGrep}},
		},
		{
			name:      "grepMany",
			maps1:     []map[string]any{validGrepManyMap},
			maps2:     []map[string]any{validGrepManyMap, validGrepManyMap},
			mapsBad2:  []map[string]any{validGrepManyMap, badGrepManyMap},
			any1:      []any{validGrepManyMap},
			anyMixed:  []any{validGrepManyMap, validGrepMany, &validGrepMany},
			anyBad2:   []any{validGrepManyMap, badGrepManyMap},
			want1:     searchSlice{kind: searchSliceGrepMany, grepMany: []grepManyResult{validGrepMany}},
			want2:     searchSlice{kind: searchSliceGrepMany, grepMany: []grepManyResult{validGrepMany, validGrepMany}},
			wantMixed: searchSlice{kind: searchSliceGrepMany, grepMany: []grepManyResult{validGrepMany, validGrepMany, validGrepMany}},
		},
		{
			name:      "callers",
			maps1:     []map[string]any{validCallerMap},
			maps2:     []map[string]any{validCallerMap, validCallerMap},
			mapsBad2:  []map[string]any{validCallerMap, badCallerMap},
			any1:      []any{validCallerMap},
			anyMixed:  []any{validCallerMap, validCaller, &validCaller},
			anyBad2:   []any{validCallerMap, badCallerMap},
			want1:     searchSlice{kind: searchSliceCallers, callers: []callerEntry{validCaller}},
			want2:     searchSlice{kind: searchSliceCallers, callers: []callerEntry{validCaller, validCaller}},
			wantMixed: searchSlice{kind: searchSliceCallers, callers: []callerEntry{validCaller, validCaller, validCaller}},
		},
		{
			name:      "findSymbol",
			maps1:     []map[string]any{validSymMap},
			maps2:     []map[string]any{validSymMap, validSymMap},
			mapsBad2:  []map[string]any{validSymMap, badSymMap},
			any1:      []any{validSymMap},
			anyMixed:  []any{validSymMap, validSym, &validSym},
			anyBad2:   []any{validSymMap, badSymMap},
			want1:     searchSlice{kind: searchSliceFindSymbol, findSymbol: []symHit{validSym}},
			want2:     searchSlice{kind: searchSliceFindSymbol, findSymbol: []symHit{validSym, validSym}},
			wantMixed: searchSlice{kind: searchSliceFindSymbol, findSymbol: []symHit{validSym, validSym, validSym}},
		},
		{
			name:      "zipEntries",
			maps1:     []map[string]any{validZipEntryMap},
			maps2:     []map[string]any{validZipEntryMap, validZipEntryMap},
			mapsBad2:  []map[string]any{validZipEntryMap, badZipEntryMap},
			any1:      []any{validZipEntryMap},
			anyMixed:  []any{validZipEntryMap, validZipEntry, &validZipEntry},
			anyBad2:   []any{validZipEntryMap, badZipEntryMap},
			want1:     searchSlice{kind: searchSliceZipEntries, zipEntries: []zipEntryInfo{validZipEntry}},
			want2:     searchSlice{kind: searchSliceZipEntries, zipEntries: []zipEntryInfo{validZipEntry, validZipEntry}},
			wantMixed: searchSlice{kind: searchSliceZipEntries, zipEntries: []zipEntryInfo{validZipEntry, validZipEntry, validZipEntry}},
		},
		{
			name:      "zipGrep",
			maps1:     []map[string]any{validZipGrepMap},
			maps2:     []map[string]any{validZipGrepMap, validZipGrepMap},
			mapsBad2:  []map[string]any{validZipGrepMap, badZipGrepMap},
			any1:      []any{validZipGrepMap},
			anyMixed:  []any{validZipGrepMap, validZipGrep, &validZipGrep},
			anyBad2:   []any{validZipGrepMap, badZipGrepMap},
			want1:     searchSlice{kind: searchSliceZipGrep, grep: []grepHit{validZipGrepHit}},
			want2:     searchSlice{kind: searchSliceZipGrep, grep: []grepHit{validZipGrepHit, validZipGrepHit}},
			wantMixed: searchSlice{kind: searchSliceZipGrep, grep: []grepHit{validZipGrepHit, validZipGrepHit, validZipGrepHit}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, ok := extractSearchSliceFromMaps(tc.maps1); !ok || !reflect.DeepEqual(got, tc.want1) {
				t.Fatalf("extractSearchSliceFromMaps(len=1) = (%#v, %v), want (%#v, true)", got, ok, tc.want1)
			}
			if got, ok := extractSearchSliceFromMaps(tc.maps2); !ok || !reflect.DeepEqual(got, tc.want2) {
				t.Fatalf("extractSearchSliceFromMaps(len=2) = (%#v, %v), want (%#v, true)", got, ok, tc.want2)
			}
			if got, ok := extractSearchSliceFromMaps(tc.mapsBad2); ok || got.kind != searchSliceNone {
				t.Fatalf("extractSearchSliceFromMaps(bad elem 1) = (%#v, %v), want zero/false", got, ok)
			}
			if got, ok := extractSearchSliceUnchecked(tc.any1); !ok || !reflect.DeepEqual(got, tc.want1) {
				t.Fatalf("extractSearchSliceUnchecked([]any len=1) = (%#v, %v), want (%#v, true)", got, ok, tc.want1)
			}
			if got, ok := extractSearchSliceUnchecked(tc.anyMixed); !ok || !reflect.DeepEqual(got, tc.wantMixed) {
				t.Fatalf("extractSearchSliceUnchecked([]any mixed) = (%#v, %v), want (%#v, true)", got, ok, tc.wantMixed)
			}
			if got, ok := extractSearchSliceUnchecked(tc.anyBad2); ok || got.kind != searchSliceNone {
				t.Fatalf("extractSearchSliceUnchecked([]any bad elem 1) = (%#v, %v), want zero/false", got, ok)
			}
		})
	}
}

func TestSearchSliceEditResultsExtractRenderAndCompact(t *testing.T) {
	items := []map[string]any{
		{"ok": true, "changed": true, "file": "pkg/a.go", "dryRun": false, "occurrences": int64(2)},
		{"ok": true, "changed": true, "file": "pkg/b.go", "dryRun": false, "occurrences": int64(3), "editsApplied": int64(2)},
		{"ok": true, "changed": true, "file": "pkg/c.go", "dryRun": false, "startLine": int64(10), "endLine": int64(15)},
		{"ok": true, "changed": false, "file": "pkg/d.go", "dryRun": false, "occurrences": int64(0)},
		{"ok": true, "changed": false, "file": "pkg/e.go", "dryRun": false},
		{"ok": false, "changed": false, "file": "pkg/f.go", "dryRun": false, "occurrences": int64(0), "error": "fs.edit: target not found in pkg/f.go"},
		{"ok": false, "changed": false, "file": "pkg/g.go", "dryRun": false, "error": "fs.editLines: invalid line range 99..100 for pkg/g.go"},
		{"ok": true, "changed": true, "file": "pkg/h.go", "dryRun": true, "occurrences": int64(1)},
	}

	ss, ok := extractSearchSlice(items)
	if !ok || ss.kind != searchSliceEditResults || len(ss.editResults) != len(items) {
		t.Fatalf("extractSearchSlice([]map[string]any) = (%#v, %v), want searchSliceEditResults len=%d", ss, ok, len(items))
	}
	wantFull := strings.Join([]string{
		"pkg/a.go (2)",
		"pkg/b.go (3, editsApplied=2)",
		"pkg/c.go (lines 10-15)",
		"pkg/d.go (0, unchanged)",
		"pkg/e.go (unchanged)",
		"pkg/f.go (0, error): fs.edit: target not found in pkg/f.go",
		"pkg/g.go (error): fs.editLines: invalid line range 99..100 for pkg/g.go",
		"pkg/h.go (1, dryRun)",
	}, "\n")
	if got := renderSearchSliceFull(ss); got != wantFull {
		t.Fatalf("renderSearchSliceFull mismatch:\ngot:\n%s\nwant:\n%s", got, wantFull)
	}

	// []any slice starting with unchanged fs.editLines (no occurrences/lineRange) must also match.
	anySlice := []any{items[4], items[0], items[2], items[6]}
	ssAny, ok := extractSearchSlice(anySlice)
	if !ok || ssAny.kind != searchSliceEditResults || len(ssAny.editResults) != 4 {
		t.Fatalf("extractSearchSlice([]any) = (%#v, %v), want searchSliceEditResults len=4", ssAny, ok)
	}

	// Budgeted compaction keeps head + tail and omission marker within budget.
	compacted, shown, itemTrunc, ok := compactSearchSliceForBudget(ss, 140)
	if !ok || len(compacted) > 140 || shown >= len(items) || itemTrunc {
		t.Fatalf("compactSearchSliceForBudget = (%q, shown=%d, trunc=%v, ok=%v)", compacted, shown, itemTrunc, ok)
	}
	if !strings.Contains(compacted, "... (+") || !strings.Contains(compacted, "pkg/a.go (2)") {
		t.Fatalf("unexpected compacted output:\n%s", compacted)
	}

	// Reject maps that still carry "diff" so omitted-diff files never lose their inline diff.
	withDiff := []map[string]any{
		{"ok": true, "changed": true, "file": "pkg/a.go", "dryRun": false, "occurrences": int64(1), "diff": "--- a/pkg/a.go\n+++ b/pkg/a.go\n"},
	}
	if got, ok := extractSearchSlice(withDiff); ok || got.kind != searchSliceNone {
		t.Fatalf("expected map with inline diff to be rejected, got (%#v, %v)", got, ok)
	}

	// Reject changed maps lacking both occurrences and startLine/endLine.
	missingShape := []map[string]any{
		{"ok": true, "changed": true, "file": "pkg/a.go", "dryRun": false},
	}
	if got, ok := extractSearchSlice(missingShape); ok || got.kind != searchSliceNone {
		t.Fatalf("expected changed map without occurrences/lineRange to be rejected, got (%#v, %v)", got, ok)
	}

	// Reject newlines in file or error.
	withNewline := []map[string]any{
		{"ok": false, "changed": false, "file": "pkg/a.go", "dryRun": false, "error": "line1\nline2"},
	}
	if got, ok := extractSearchSlice(withNewline); ok || got.kind != searchSliceNone {
		t.Fatalf("expected map with newline in error to be rejected, got (%#v, %v)", got, ok)
	}
}


func TestCompactShellAndJobSlicesForBudget(t *testing.T) {
	t.Run("shell_slice_omits_excess_items_within_tight_budget", func(t *testing.T) {
		items := make([]shellResultView, 8)
		for i := range items {
			items[i] = shellResultView{
				ok:         true,
				code:       0,
				stdout:     strings.Repeat("line-data-1234567890\n", 8),
				durationMs: 10 + i,
			}
		}
		if _, _, _, ok := compactShellResultSliceForBudget(items, 32); ok {
			t.Fatal("expected budget < 48 to return ok=false")
		}
		out, shown, truncated, ok := compactShellResultSliceForBudget(items, 260)
		if !ok {
			t.Fatal("expected compactShellResultSliceForBudget to succeed at budget=260")
		}
		if len(out) > 260 {
			t.Fatalf("compacted output len %d exceeded budget 260:\n%s", len(out), out)
		}
		if shown <= 0 || shown >= len(items) {
			t.Fatalf("expected partial item selection (0 < shown < %d), got shown=%d (truncated=%v)\n%s", len(items), shown, truncated, out)
		}
		if !strings.Contains(out, "... (+") || !strings.Contains(out, "more items)") {
			t.Fatalf("expected omitted items marker:\n%s", out)
		}
	})

	t.Run("job_slice_omits_excess_items_within_tight_budget", func(t *testing.T) {
		jobs := make([]JobSummary, 8)
		for i := range jobs {
			jobs[i] = JobSummary{
				ID:        i + 1,
				Cmd:       "go test ./pkg/example",
				Running:   i%2 == 0,
				Code:      0,
				ElapsedMs: int64(50 * (i + 1)),
				Bytes:     1024,
				Tail:      strings.Repeat("job-tail-line-1234567890\n", 6),
			}
		}
		if _, _, _, ok := compactJobSummarySliceForBudget(jobs, 32); ok {
			t.Fatal("expected budget < 48 to return ok=false")
		}
		out, shown, truncated, ok := compactJobSummarySliceForBudget(jobs, 280)
		if !ok {
			t.Fatal("expected compactJobSummarySliceForBudget to succeed at budget=280")
		}
		if len(out) > 280 {
			t.Fatalf("compacted output len %d exceeded budget 280:\n%s", len(out), out)
		}
		if shown <= 0 || shown >= len(jobs) {
			t.Fatalf("expected partial item selection (0 < shown < %d), got shown=%d (truncated=%v)\n%s", len(jobs), shown, truncated, out)
		}
		if !strings.Contains(out, "... (+") || !strings.Contains(out, "more items)") {
			t.Fatalf("expected omitted items marker:\n%s", out)
		}
	})

	t.Run("classifyMultilineMap_promotes_shell_and_job_slices", func(t *testing.T) {
		cm, ok := classifyMultilineMap(map[string]any{
			"p": []map[string]any{{
				"ok": true, "code": 0, "stdout": "hi\n", "stderr": "", "timedOut": false, "durationMs": 1,
			}},
			"j": []JobSummary{{ID: 1, Cmd: "true", Running: false, Code: 0, ElapsedMs: 1, Bytes: 0}},
		})
		if !ok || cm == nil {
			t.Fatal("expected classifyMultilineMap to promote map with shell and job slices")
		}
		if len(cm.entries) != 2 || cm.entries[0].kind != multilineMapEntryJobSlice || cm.entries[1].kind != multilineMapEntryShellSlice {
			t.Fatalf("unexpected entry kinds: %#v", cm.entries)
		}
	})
}

