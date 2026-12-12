package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/dop251/goja"
)

const (
	defaultZipMaxEntries   = 500
	maxZipMaxEntries       = 5000
	defaultZipMaxReadBytes = 4 * 1024 * 1024
	maxZipReadBytesLimit   = 16 * 1024 * 1024
)

type zipEntryInfo struct {
	Name           string `json:"name"`
	Size           uint64 `json:"size"`
	CompressedSize uint64 `json:"compressedSize"`
	IsDir          bool   `json:"isDir"`
}

type zipGrepHit struct {
	Entry string `json:"entry"`
	Line  int    `json:"line"`
	Text  string `json:"text"`
}

type zipEntryOutcome uint8

const (
	zipEntryScanned zipEntryOutcome = iota
	zipEntrySkippedLarge
	zipEntrySkippedBinary
)

type zipGrepCandidate struct {
	file                *zip.File
	name                string
	headerSkippedBefore int
}

func zipCtxErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

func grepZipArchive(
	ctx context.Context,
	ledger *execLedger,
	zr *zip.ReadCloser,
	re *regexp.Regexp,
	includeGlob compiledGlob,
	ignoreGlobs compiledGlobSet,
	maxCount int,
	includeBinary bool,
) ([]zipGrepHit, bool, int, int, error) {
	pendingHeaderSkipped := 0
	entryCapTruncated := false
	inspectedEntries := 0
	candidates := make([]zipGrepCandidate, 0, min(len(zr.File), maxZipMaxEntries))
	for _, f := range zr.File {
		if err := zipCtxErr(ctx); err != nil {
			return nil, false, 0, 0, err
		}
		if inspectedEntries >= maxZipMaxEntries {
			entryCapTruncated = true
			break
		}
		inspectedEntries++
		if f.FileInfo().IsDir() {
			continue
		}
		name := filepath.ToSlash(f.Name)
		if ignoreGlobs.match(name) {
			continue
		}
		if !includeGlob.match(name) {
			continue
		}
		if f.UncompressedSize64 > uint64(defaultZipMaxReadBytes) {
			pendingHeaderSkipped++
			continue
		}
		candidates = append(candidates, zipGrepCandidate{
			file:                f,
			name:                name,
			headerSkippedBefore: pendingHeaderSkipped,
		})
		pendingHeaderSkipped = 0
	}
	trailingHeaderSkipped := pendingHeaderSkipped

	n := len(candidates)
	if n == 0 {
		return []zipGrepHit{}, entryCapTruncated, trailingHeaderSkipped, 0, nil
	}

	target := 0
	if maxCount > 0 {
		target = maxCount + 1
	}

	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	scanCtx, cancel := context.WithCancel(baseCtx)
	defer cancel()

	var quotaOnce sync.Once
	var quotaErr error
	recordQuotaErr := func(err error) {
		quotaOnce.Do(func() {
			quotaErr = err
			cancel()
		})
	}

	perEntry := make([][]zipGrepHit, n)
	outcomes := make([]zipEntryOutcome, n)

	process := func(idx int) int {
		if zipCtxErr(scanCtx) != nil {
			return 0
		}
		cand := candidates[idx]
		readLimit := defaultZipMaxReadBytes
		if ledger != nil {
			if rem := ledger.remainingReadBytes(); rem < int64(readLimit) {
				readLimit = int(rem)
			}
		}
		data, bytesRead, exceeded, err := readZipFileLimited(cand.file, readLimit)
		if ledger != nil && bytesRead > 0 {
			if qErr := ledger.recordReadBytes(bytesRead); qErr != nil {
				recordQuotaErr(qErr)
				return 0
			}
		}
		if err != nil {
			return 0
		}
		if exceeded {
			outcomes[idx] = zipEntrySkippedLarge
			return 0
		}
		if !includeBinary && bytes.IndexByte(data, 0) != -1 {
			outcomes[idx] = zipEntrySkippedBinary
			return 0
		}

		var local []zipGrepHit
		lineIdx := 0
		rem := data
		for {
			nl := bytes.IndexByte(rem, '\n')
			var lineBytes []byte
			if nl >= 0 {
				lineBytes = rem[:nl]
			} else {
				lineBytes = rem
			}
			if re.Match(lineBytes) {
				trimmed := strings.TrimSpace(string(lineBytes))
				if len(trimmed) > 200 {
					trimmed = trimmed[:200] + "..."
				}
				local = append(local, zipGrepHit{
					Entry: cand.name,
					Line:  lineIdx + 1,
					Text:  trimmed,
				})
				if target > 0 && len(local) >= target {
					break
				}
			}
			if nl < 0 {
				break
			}
			rem = rem[nl+1:]
			lineIdx++
		}
		perEntry[idx] = local
		return len(local)
	}

	if n <= 4 {
		total := 0
		for i := range n {
			if zipCtxErr(scanCtx) != nil {
				break
			}
			total += process(i)
			if target > 0 && total >= target {
				break
			}
		}
	} else {
		workers := min(max(runtime.NumCPU(), 2), 8, n)
		waveSize := workers
		maxWaveSize := min(workers*32, n)
		counts := make([]int, maxWaveSize)
		total := 0

		for start := 0; start < n && zipCtxErr(scanCtx) == nil; {
			end := min(start+waveSize, n)
			waveLen := end - start
			clear(counts[:waveLen])

			waveWorkers := min(workers, waveLen)

			var next atomic.Int64
			var wg sync.WaitGroup
			wg.Add(waveWorkers)
			for range waveWorkers {
				go func() {
					defer wg.Done()
					for {
						offset := int(next.Add(1) - 1)
						if offset >= waveLen || zipCtxErr(scanCtx) != nil {
							return
						}
						counts[offset] = process(start + offset)
					}
				}()
			}
			wg.Wait()

			for j := range waveLen {
				total += counts[j]
			}
			if target > 0 && total >= target {
				break
			}

			start = end
			if waveSize < maxWaveSize {
				waveSize *= 2
				if waveSize > maxWaveSize {
					waveSize = maxWaveSize
				}
			}
		}
	}

	if quotaErr != nil {
		return nil, false, 0, 0, quotaErr
	}
	if err := zipCtxErr(ctx); err != nil {
		return nil, false, 0, 0, err
	}

	hits, hitTruncated := flattenSearchResults(perEntry, maxCount)
	skippedLarge := 0
	skippedBinary := 0
	seenHits := 0
	for i, cand := range candidates {
		skippedLarge += cand.headerSkippedBefore
		switch outcomes[i] {
		case zipEntrySkippedLarge:
			skippedLarge++
		case zipEntrySkippedBinary:
			skippedBinary++
		}
		if hitTruncated && seenHits+len(perEntry[i]) > maxCount {
			break
		}
		seenHits += len(perEntry[i])
	}
	if !hitTruncated {
		skippedLarge += trailingHeaderSkipped
	}

	return hits, hitTruncated || entryCapTruncated, skippedLarge, skippedBinary, nil
}

func readZipFileLimited(f *zip.File, maxBytes int) ([]byte, int64, bool, error) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	rc, err := f.Open()
	if err != nil {
		return nil, 0, false, err
	}
	defer rc.Close()

	limit := int64(maxBytes) + 1
	var buf bytes.Buffer
	if f.UncompressedSize64 > 0 && maxBytes > 0 {
		const maxHint = 64 * 1024
		hint := min(f.UncompressedSize64, uint64(maxBytes), uint64(maxHint)) + bytes.MinRead
		buf.Grow(int(hint))
	}
	bytesRead, err := buf.ReadFrom(io.LimitReader(rc, limit))
	if err != nil {
		return nil, bytesRead, false, err
	}
	data := buf.Bytes()
	if len(data) > maxBytes {
		return nil, bytesRead, true, nil
	}
	return data, bytesRead, false, nil
}

func findZipEntry(zr *zip.ReadCloser, entry string) *zip.File {
	for _, f := range zr.File {
		if f.Name == entry {
			return f
		}
	}
	norm := filepath.ToSlash(strings.TrimPrefix(strings.TrimPrefix(entry, "./"), "/"))
	for _, f := range zr.File {
		fNorm := filepath.ToSlash(strings.TrimPrefix(strings.TrimPrefix(f.Name, "./"), "/"))
		if fNorm == norm {
			return f
		}
	}
	return nil
}

func buildZipAPI(vm *goja.Runtime, getSB func() *sandbox) map[string]any {
	return map[string]any{
		"list": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			const sig = "zip.list(path, globOrOpts?)"
			if len(call.Arguments) < 1 {
				panic(vm.NewTypeError(sig + " requires archive path"))
			}
			abs, rel, err := sb.resolvePath(call.Arguments[0].String())
			if err != nil {
				panic(vm.NewGoError(err))
			}

			globPat := "**/*"
			maxEntries := defaultZipMaxEntries
			var ignore []string
			if len(call.Arguments) >= 2 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
				arg1 := call.Arguments[1]
				if obj, ok := arg1.(*goja.Object); ok {
					if obj.ClassName() != "RegExp" {
						if gv := obj.Get("glob"); gv != nil && !goja.IsUndefined(gv) && !goja.IsNull(gv) {
							if _, isObj := gv.(*goja.Object); !isObj {
								if s, ok := gv.Export().(string); ok && s != "" {
									globPat = s
								}
							}
						} else if pv := obj.Get("pattern"); pv != nil && !goja.IsUndefined(pv) && !goja.IsNull(pv) {
							if _, isObj := pv.(*goja.Object); !isObj {
								if s, ok := pv.Export().(string); ok && s != "" {
									globPat = s
								}
							}
						}
						if mv := obj.Get("maxEntries"); mv != nil && !goja.IsUndefined(mv) && !goja.IsNull(mv) {
							if n := int(mv.ToInteger()); n > 0 {
								maxEntries = n
							}
						} else if mv := obj.Get("max"); mv != nil && !goja.IsUndefined(mv) && !goja.IsNull(mv) {
							if n := int(mv.ToInteger()); n > 0 {
								maxEntries = n
							}
						}
						if ig := obj.Get("ignore"); ig != nil && !goja.IsUndefined(ig) && !goja.IsNull(ig) {
							ignore = extractStringSlice(vm, sb.ctx, ig, "zip.list")
						}
					} else {
						panic(vm.NewTypeError(sig + ": second argument must be a glob string, options object, or maxEntries"))
					}
				} else {
					switch exp := arg1.Export().(type) {
					case string:
						if exp != "" {
							globPat = exp
						}
					case int64, float64, int:
						if n := int(arg1.ToInteger()); n > 0 {
							maxEntries = n
						}
					default:
						panic(vm.NewTypeError(sig + ": second argument must be a glob string, options object, or maxEntries"))
					}
				}
			}
			if maxEntries > maxZipMaxEntries {
				maxEntries = maxZipMaxEntries
			}

			zr, err := zip.OpenReader(abs)
			if err != nil {
				panic(vm.NewGoError(fmt.Errorf("zip.list: failed to open %s: %w", rel, err)))
			}
			defer zr.Close()

			includeGlob := compileGlob(globPat)
			ignoreGlobs := compileGlobSet(ignore)
			entries := make([]zipEntryInfo, 0, min(len(zr.File), maxEntries))
			truncated := false
			for _, f := range zr.File {
				if sb.ctx.Err() != nil {
					panic(vm.NewGoError(sb.ctx.Err()))
				}
				name := filepath.ToSlash(f.Name)
				if ignoreGlobs.match(name) {
					continue
				}
				if !includeGlob.match(name) {
					continue
				}
				if len(entries) >= maxEntries {
					truncated = true
					break
				}
				entries = append(entries, zipEntryInfo{
					Name:           name,
					Size:           f.UncompressedSize64,
					CompressedSize: f.CompressedSize64,
					IsDir:          f.FileInfo().IsDir(),
				})
			}
			return toJSArrayWithProps(vm, entries, map[string]any{
				"truncated":    truncated,
				"totalEntries": len(zr.File),
			})
		},
		"read": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			const sig = "zip.read(path, entry, startLineOrOpts?, endLine?)"
			if len(call.Arguments) < 2 {
				panic(vm.NewTypeError(sig + " requires archive path and entry name"))
			}
			abs, rel, err := sb.resolvePath(call.Arguments[0].String())
			if err != nil {
				panic(vm.NewGoError(err))
			}
			entryName := strings.TrimSpace(call.Arguments[1].String())
			if entryName == "" {
				panic(vm.NewTypeError(sig + ": entry name cannot be empty"))
			}

			startLine := 0
			endLine := 0
			hasLineSlice := false
			maxBytes := defaultZipMaxReadBytes
			encoding := "utf8"

			if len(call.Arguments) >= 3 && !goja.IsUndefined(call.Arguments[2]) && !goja.IsNull(call.Arguments[2]) {
				arg2 := call.Arguments[2]
				if obj, ok := arg2.(*goja.Object); ok && obj.ClassName() != "RegExp" {
					if sv := obj.Get("startLine"); sv != nil && !goja.IsUndefined(sv) && !goja.IsNull(sv) {
						startLine = int(sv.ToInteger())
						hasLineSlice = true
					}
					if ev := obj.Get("endLine"); ev != nil && !goja.IsUndefined(ev) && !goja.IsNull(ev) {
						endLine = int(ev.ToInteger())
						hasLineSlice = true
					}
					if mv := obj.Get("maxBytes"); mv != nil && !goja.IsUndefined(mv) && !goja.IsNull(mv) {
						if n := int(mv.ToInteger()); n > 0 {
							maxBytes = n
						}
					}
					if env := obj.Get("encoding"); env != nil && !goja.IsUndefined(env) && !goja.IsNull(env) {
						enc := strings.ToLower(strings.TrimSpace(env.String()))
						if enc == "base64" || enc == "hex" || enc == "utf8" || enc == "utf-8" {
							encoding = enc
						} else {
							panic(vm.NewTypeError(fmt.Sprintf("%s: unsupported encoding %q (use utf8, base64, or hex)", sig, enc)))
						}
					}
				} else {
					startLine = int(arg2.ToInteger())
					hasLineSlice = true
				}
			}
			if len(call.Arguments) >= 4 && !goja.IsUndefined(call.Arguments[3]) && !goja.IsNull(call.Arguments[3]) {
				endLine = int(call.Arguments[3].ToInteger())
				hasLineSlice = true
			}
			if maxBytes > maxZipReadBytesLimit {
				maxBytes = maxZipReadBytesLimit
			}

			zr, err := zip.OpenReader(abs)
			if err != nil {
				panic(vm.NewGoError(fmt.Errorf("zip.read: failed to open %s: %w", rel, err)))
			}
			defer zr.Close()

			target := findZipEntry(zr, entryName)
			if target == nil {
				panic(vm.NewGoError(fmt.Errorf("zip.read: entry %q not found in %s", entryName, rel)))
			}
			if target.FileInfo().IsDir() {
				panic(vm.NewGoError(fmt.Errorf("zip.read: entry %q in %s is a directory", entryName, rel)))
			}
			if target.UncompressedSize64 > uint64(maxBytes) {
				panic(vm.NewGoError(fmt.Errorf("zip.read: entry %q in %s is %d bytes, exceeds limit %d (pass { maxBytes } up to %d)", entryName, rel, target.UncompressedSize64, maxBytes, maxZipReadBytesLimit)))
			}

			readLimit := maxBytes
			if sb.ledger != nil {
				if rem := sb.ledger.remainingReadBytes(); rem < int64(readLimit) {
					readLimit = int(rem)
				}
			}

			data, bytesRead, exceeded, err := readZipFileLimited(target, readLimit)
			if sb.ledger != nil && bytesRead > 0 {
				if qErr := sb.ledger.recordReadBytes(bytesRead); qErr != nil {
					panic(vm.NewGoError(qErr))
				}
			}
			if err != nil {
				panic(vm.NewGoError(fmt.Errorf("zip.read: failed to read %q from %s: %w", entryName, rel, err)))
			}
			if exceeded {
				panic(vm.NewGoError(fmt.Errorf("zip.read: entry %q in %s exceeds %d byte limit (pass { maxBytes } up to %d)", entryName, rel, maxBytes, maxZipReadBytesLimit)))
			}

			switch encoding {
			case "base64":
				return vm.ToValue(base64.StdEncoding.EncodeToString(data))
			case "hex":
				return vm.ToValue(hex.EncodeToString(data))
			}

			text := string(data)
			if !hasLineSlice {
				return vm.ToValue(text)
			}
			lines := strings.Split(text, "\n")
			if startLine < 1 {
				startLine = 1
			}
			if endLine <= 0 || endLine > len(lines) {
				endLine = len(lines)
			}
			if startLine > endLine {
				return vm.ToValue("")
			}
			return vm.ToValue(strings.Join(lines[startLine-1:endLine], "\n"))
		},
		"grep": func(call goja.FunctionCall) goja.Value {
			sb := getSB()
			const sig = "zip.grep(path, pattern, globOrOpts?, optsOrMaxHits?)"
			if len(call.Arguments) < 2 {
				panic(vm.NewTypeError(sig + " requires archive path and regex/string pattern"))
			}
			abs, rel, err := sb.resolvePath(call.Arguments[0].String())
			if err != nil {
				panic(vm.NewGoError(err))
			}
			_, re := parseRegexArg(vm, call.Arguments[1], sig)

			// Shift arguments by 1 so parseSearchCallOpts parses globOrOpts and optsOrMaxHits cleanly.
			opts := parseSearchCallOpts(vm, sb.ctx, call.Arguments[1:], sig, 200, "maxHits", "max")
			includeBinary := false
			for _, argIdx := range []int{2, 3} {
				if len(call.Arguments) > argIdx && !goja.IsUndefined(call.Arguments[argIdx]) && !goja.IsNull(call.Arguments[argIdx]) {
					if obj, ok := call.Arguments[argIdx].(*goja.Object); ok && obj.ClassName() != "RegExp" {
						if bv := obj.Get("includeBinary"); bv != nil && !goja.IsUndefined(bv) && !goja.IsNull(bv) {
							includeBinary = bv.ToBoolean()
						}
					}
				}
			}

			zr, err := zip.OpenReader(abs)
			if err != nil {
				panic(vm.NewGoError(fmt.Errorf("zip.grep: failed to open %s: %w", rel, err)))
			}
			defer zr.Close()

			includeGlob := compileGlob(opts.globPat)
			ignoreGlobs := compileGlobSet(opts.ignore)
			hits, truncated, skippedLarge, skippedBinary, err := grepZipArchive(sb.ctx, sb.ledger, zr, re, includeGlob, ignoreGlobs, opts.maxCount, includeBinary)
			if err != nil {
				panic(vm.NewGoError(err))
			}

			props := map[string]any{"truncated": truncated}
			if skippedLarge > 0 {
				props["skippedLargeEntries"] = skippedLarge
			}
			if skippedBinary > 0 {
				props["skippedBinaryEntries"] = skippedBinary
			}
			return toJSArrayWithProps(vm, hits, props)
		},
	}
}
