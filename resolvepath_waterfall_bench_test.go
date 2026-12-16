package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func setupDepthTree(tb testing.TB, depth, fileCount int) (string, []string) {
	tb.Helper()
	root := tb.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		tb.Fatalf("EvalSymlinks(root): %v", err)
	}
	parts := make([]string, 0, depth+1)
	parts = append(parts, realRoot)
	for i := 1; i <= depth; i++ {
		parts = append(parts, fmt.Sprintf("d%d", i))
	}
	leafDir := filepath.Join(parts...)
	if err := os.MkdirAll(leafDir, 0o755); err != nil {
		tb.Fatalf("MkdirAll(%q): %v", leafDir, err)
	}
	relDir := filepath.Join(parts[1:]...)
	relPaths := make([]string, fileCount)
	for i := 0; i < fileCount; i++ {
		name := fmt.Sprintf("file_%03d.txt", i)
		full := filepath.Join(leafDir, name)
		if err := os.WriteFile(full, []byte("hello\n"), 0o644); err != nil {
			tb.Fatalf("WriteFile(%q): %v", full, err)
		}
		relPaths[i] = filepath.ToSlash(filepath.Join(relDir, name))
	}
	return realRoot, relPaths
}

func benchmarkResolvePathDepth(b *testing.B, depth int) {
	const lookupsPerOp = 100
	realRoot, relPaths := setupDepthTree(b, depth, lookupsPerOp)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sb := &sandbox{
			root:     realRoot,
			realRoot: realRoot,
		}
		for _, rel := range relPaths {
			if _, _, err := sb.resolvePath(rel); err != nil {
				b.Fatalf("resolvePath(%q): %v", rel, err)
			}
		}
	}
}

func BenchmarkResolvePathWaterfall_Depth2(b *testing.B) {
	benchmarkResolvePathDepth(b, 2)
}

func BenchmarkResolvePathWaterfall_Depth8(b *testing.B) {
	benchmarkResolvePathDepth(b, 8)
}

func BenchmarkResolvePathWaterfall_Depth12(b *testing.B) {
	benchmarkResolvePathDepth(b, 12)
}

func BenchmarkNonAtomicWrites_Depth8(b *testing.B) {
	const writesPerOp = 50
	realRoot, relPaths := setupDepthTree(b, 8, writesPerOp)
	payload := []byte("updated content\n")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sb := &sandbox{
			root:            realRoot,
			realRoot:        realRoot,
			configuredRoot:  realRoot,
			atomic:          false,
			allowShell:      false,
			originals:       make(map[string]origFileSnap, writesPerOp),
			absByRel:        make(map[string]string, writesPerOp),
			committedOnDisk: make(map[string]bool, writesPerOp),
			committedData:   make(map[string][]byte, writesPerOp),
			staged:          make(map[string][]byte),
			netDiffCache:    make(map[string]cachedNetDiff),
		}
		for _, rel := range relPaths {
			abs, cleanRel, err := sb.resolvePath(rel)
			if err != nil {
				b.Fatalf("resolvePath(%q): %v", rel, err)
			}
			if err := sb.checkWriteAllowed(abs, cleanRel); err != nil {
				b.Fatalf("checkWriteAllowed(%q): %v", rel, err)
			}
			if err := sb.stageWriteResolved(abs, cleanRel, payload, nil, false); err != nil {
				b.Fatalf("stageWriteResolved(%q): %v", rel, err)
			}
		}
	}
}
