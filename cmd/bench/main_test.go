package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestWriteJSONReport(t *testing.T) {
	t.Run("writes valid indented json", func(t *testing.T) {
		outPath := filepath.Join(t.TempDir(), "report.json")
		payload := struct {
			Name   string   `json:"name"`
			Passed int      `json:"passed"`
			Arms   []string `json:"arms"`
		}{
			Name:   "offline",
			Passed: 3,
			Arms:   []string{"native", "hybrid"},
		}

		if err := writeJSONReport(outPath, payload); err != nil {
			t.Fatalf("writeJSONReport() unexpected error: %v", err)
		}

		got, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("os.ReadFile() unexpected error: %v", err)
		}

		want := "{\n  \"name\": \"offline\",\n  \"passed\": 3,\n  \"arms\": [\n    \"native\",\n    \"hybrid\"\n  ]\n}"
		if string(got) != want {
			t.Errorf("written JSON mismatch:\ngot:\n%s\nwant:\n%s", string(got), want)
		}
	})

	t.Run("returns error on missing directory", func(t *testing.T) {
		outPath := filepath.Join(t.TempDir(), "nonexistent", "report.json")
		err := writeJSONReport(outPath, map[string]int{"ok": 1})
		if err == nil {
			t.Fatal("writeJSONReport() expected error for missing directory, got nil")
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("writeJSONReport() error = %v, want errors.Is(err, os.ErrNotExist)", err)
		}
	})

	t.Run("returns error on unmarshalable value without creating file", func(t *testing.T) {
		outPath := filepath.Join(t.TempDir(), "bad.json")
		err := writeJSONReport(outPath, make(chan int))
		if err == nil {
			t.Fatal("writeJSONReport() expected marshal error, got nil")
		}
		if _, statErr := os.Stat(outPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("expected no file to be created on marshal error, stat err = %v", statErr)
		}
	})
}

func TestParseDelimitedFlag(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		sep  string
		want []string
	}{
		{
			name: "empty string",
			raw:  "",
			sep:  ",",
			want: nil,
		},
		{
			name: "whitespace only",
			raw:  "   \t\n  ",
			sep:  ",",
			want: nil,
		},
		{
			name: "comma delimiters and blanks only",
			raw:  " , , \t , ",
			sep:  ",",
			want: nil,
		},
		{
			name: "comma list with spaces and blanks",
			raw:  " native, , hybrid ,  codemode , ",
			sep:  ",",
			want: []string{"native", "hybrid", "codemode"},
		},
		{
			name: "pipe-delimited list with spaces and blanks",
			raw:  " first match ||  second match  || || third ",
			sep:  "||",
			want: []string{"first match", "second match", "third"},
		},
		{
			name: "pipe delimiters only",
			raw:  " ||  || ",
			sep:  "||",
			want: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseDelimitedFlag(tc.raw, tc.sep)
			if tc.want == nil {
				if got != nil {
					t.Fatalf("parseDelimitedFlag(%q, %q) = %#v, want nil", tc.raw, tc.sep, got)
				}
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("parseDelimitedFlag(%q, %q) = %#v, want %#v", tc.raw, tc.sep, got, tc.want)
			}
		})
	}
}
