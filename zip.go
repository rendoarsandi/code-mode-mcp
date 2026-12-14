package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
)

const (
	defaultZipMaxEntries   = 500
	maxZipMaxEntries       = 5000
	defaultZipMaxReadBytes = 4 * 1024 * 1024
	maxZipReadBytesLimit   = 16 * 1024 * 1024
	maxCachedZipArchives   = 8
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

func openZipReader(abs string) (*zip.Reader, *os.File, os.FileInfo, error) {
	f, info, err := openRegularFileReadOnly(abs)
	if err != nil {
		return nil, nil, nil, err
	}
	zr, err := zip.NewReader(f, info.Size())
	if err != nil {
		_ = f.Close()
		return nil, nil, nil, err
	}
	return zr, f, info, nil
}

type cachedZipArchive struct {
	abs     string
	reader  *zip.Reader
	file    *os.File
	size    int64
	modTime time.Time
	info    os.FileInfo

	indexed bool
	exact   map[string]*zip.File
	norm    map[string]*zip.File
}

func normalizeZipEntryName(name string) string {
	return filepath.ToSlash(strings.TrimPrefix(strings.TrimPrefix(name, "./"), "/"))
}

func (c *cachedZipArchive) ensureIndex() {
	if c.indexed {
		return
	}
	n := len(c.reader.File)
	c.exact = make(map[string]*zip.File, n)
	c.norm = make(map[string]*zip.File, n)
	for _, f := range c.reader.File {
		if _, exists := c.exact[f.Name]; !exists {
			c.exact[f.Name] = f
		}
		fn := normalizeZipEntryName(f.Name)
		if _, exists := c.norm[fn]; !exists {
			c.norm[fn] = f
		}
	}
	c.indexed = true
}

func (c *cachedZipArchive) findEntry(entry string) *zip.File {
	c.ensureIndex()
	if f, ok := c.exact[entry]; ok {
		return f
	}
	return c.norm[normalizeZipEntryName(entry)]
}

type zipArchiveCache struct {
	maxOpen int
	entries []*cachedZipArchive // ordered LRU (index 0) -> MRU (last index)
}

func newZipArchiveCache(maxOpen int) *zipArchiveCache {
	if maxOpen <= 0 {
		maxOpen = maxCachedZipArchives
	}
	return &zipArchiveCache{
		maxOpen: maxOpen,
		entries: make([]*cachedZipArchive, 0, maxOpen),
	}
}

func (c *zipArchiveCache) indexOf(abs string) int {
	for i, e := range c.entries {
		if e.abs == abs {
			return i
		}
	}
	return -1
}

func (c *zipArchiveCache) promoteToMRU(idx int) *cachedZipArchive {
	e := c.entries[idx]
	last := len(c.entries) - 1
	if idx != last {
		copy(c.entries[idx:], c.entries[idx+1:])
		c.entries[last] = e
	}
	return e
}

func (c *zipArchiveCache) removeAt(idx int) {
	e := c.entries[idx]
	if e.file != nil {
		_ = e.file.Close()
		e.file = nil
	}
	copy(c.entries[idx:], c.entries[idx+1:])
	c.entries[len(c.entries)-1] = nil
	c.entries = c.entries[:len(c.entries)-1]
}

func (c *zipArchiveCache) get(abs string, verifyDisk bool) (*cachedZipArchive, error) {
	if idx := c.indexOf(abs); idx >= 0 {
		e := c.entries[idx]
		if verifyDisk {
			info, err := os.Lstat(abs)
			if err != nil || !info.Mode().IsRegular() || !os.SameFile(e.info, info) || info.Size() != e.size || !info.ModTime().Equal(e.modTime) {
				c.removeAt(idx)
			} else {
				return c.promoteToMRU(idx), nil
			}
		} else {
			return c.promoteToMRU(idx), nil
		}
	}

	if len(c.entries) >= c.maxOpen {
		c.removeAt(0)
	}

	zr, f, info, err := openZipReader(abs)
	if err != nil {
		return nil, err
	}
	entry := &cachedZipArchive{
		abs:     abs,
		reader:  zr,
		file:    f,
		size:    info.Size(),
		modTime: info.ModTime(),
		info:    info,
	}
	c.entries = append(c.entries, entry)
	return entry, nil
}

func (c *zipArchiveCache) invalidatePath(abs string) {
	if idx := c.indexOf(abs); idx >= 0 {
		c.removeAt(idx)
	}
}

func (c *zipArchiveCache) closeAll() {
	for i, e := range c.entries {
		if e != nil && e.file != nil {
			_ = e.file.Close()
			e.file = nil
		}
		c.entries[i] = nil
	}
	c.entries = c.entries[:0]
}

func (s *sandbox) getZipArchive(abs string) (*cachedZipArchive, error) {
	if s.zipCache == nil {
		s.zipCache = newZipArchiveCache(maxCachedZipArchives)
	}
	return s.zipCache.get(abs, !s.readOnly)
}

func (s *sandbox) invalidateZipCachePath(abs string) {
	if s.zipCache != nil {
		s.zipCache.invalidatePath(abs)
	}
}

func (s *sandbox) closeZipCache() {
	if s.zipCache != nil {
		s.zipCache.closeAll()
	}
}

var errZipEntryExceedsMaxBytes = errors.New("zip entry exceeds maxBytes")

type zipMaxBytesReader struct {
	r         io.Reader
	remaining int64
	exceeded  bool
}

func (m *zipMaxBytesReader) Read(p []byte) (int, error) {
	if m.exceeded {
		return 0, errZipEntryExceedsMaxBytes
	}
	if int64(len(p)) > m.remaining+1 {
		p = p[:m.remaining+1]
	}
	n, err := m.r.Read(p)
	if int64(n) > m.remaining {
		m.remaining = 0
		m.exceeded = true
		return n, errZipEntryExceedsMaxBytes
	}
	m.remaining -= int64(n)
	return n, err
}

func readZipLineRange(f *zip.File, ctx context.Context, ledger *execLedger, maxBytes, startLine, endLine int, hasEnd bool) ([]string, bool, error) {
	if hasEnd && startLine > endLine {
		return nil, false, nil
	}
	if maxBytes < 0 {
		maxBytes = 0
	}
	rc, err := f.Open()
	if err != nil {
		return nil, false, err
	}
	defer rc.Close()

	limited := &zipMaxBytesReader{r: rc, remaining: int64(maxBytes)}
	lines, err := streamLineRange(limited, ctx, ledger, startLine, endLine, hasEnd)
	if err != nil {
		if errors.Is(err, errZipEntryExceedsMaxBytes) {
			return nil, true, nil
		}
		return nil, false, err
	}
	if limited.exceeded {
		return nil, true, nil
	}
	return lines, false, nil
}

func grepZipArchive(
	ctx context.Context,
	ledger *execLedger,
	zr *zip.Reader,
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

	runParallelWaves(scanCtx, n, target, func(_ int, idx int) int {
		return process(idx)
	})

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

func findZipEntry(zr *zip.Reader, entry string) *zip.File {
	for _, f := range zr.File {
		if f.Name == entry {
			return f
		}
	}
	norm := normalizeZipEntryName(entry)
	for _, f := range zr.File {
		if normalizeZipEntryName(f.Name) == norm {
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

			za, err := sb.getZipArchive(abs)
			if err != nil {
				panic(vm.NewGoError(fmt.Errorf("zip.list: failed to open %s: %w", rel, err)))
			}
			zr := za.reader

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

			za, err := sb.getZipArchive(abs)
			if err != nil {
				panic(vm.NewGoError(fmt.Errorf("zip.read: failed to open %s: %w", rel, err)))
			}

			target := za.findEntry(entryName)
			if target == nil {
				panic(vm.NewGoError(fmt.Errorf("zip.read: entry %q not found in %s", entryName, rel)))
			}
			if target.FileInfo().IsDir() {
				panic(vm.NewGoError(fmt.Errorf("zip.read: entry %q in %s is a directory", entryName, rel)))
			}
			if target.UncompressedSize64 > uint64(maxBytes) {
				panic(vm.NewGoError(fmt.Errorf("zip.read: entry %q in %s is %d bytes, exceeds limit %d (pass { maxBytes } up to %d)", entryName, rel, target.UncompressedSize64, maxBytes, maxZipReadBytesLimit)))
			}

			if hasLineSlice && (encoding == "utf8" || encoding == "utf-8") {
				if startLine < 1 {
					startLine = 1
				}
				hasEnd := endLine > 0
				if hasEnd && startLine > endLine {
					return vm.ToValue("")
				}
				lines, exceeded, err := readZipLineRange(target, sb.ctx, sb.ledger, maxBytes, startLine, endLine, hasEnd)
				if err != nil {
					if strings.Contains(err.Error(), "file read byte quota exceeded") {
						panic(vm.NewGoError(err))
					}
					panic(vm.NewGoError(fmt.Errorf("zip.read: failed to read %q from %s: %w", entryName, rel, err)))
				}
				if exceeded {
					panic(vm.NewGoError(fmt.Errorf("zip.read: entry %q in %s exceeds %d byte limit (pass { maxBytes } up to %d)", entryName, rel, maxBytes, maxZipReadBytesLimit)))
				}
				return vm.ToValue(strings.Join(lines, "\n"))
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

			return vm.ToValue(string(data))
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

			za, err := sb.getZipArchive(abs)
			if err != nil {
				panic(vm.NewGoError(fmt.Errorf("zip.grep: failed to open %s: %w", rel, err)))
			}
			zr := za.reader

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
