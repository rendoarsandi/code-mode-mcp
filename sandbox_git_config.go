package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
)

func parseGitConfigHeader(line string) (section, subsection, rest string, ok bool) {
	if !strings.HasPrefix(line, "[") {
		return "", "", "", false
	}
	inQuote := false
	escaped := false
	closeIdx := -1
	for i := 1; i < len(line); i++ {
		c := line[i]
		if inQuote {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inQuote = false
			}
			continue
		}
		if c == '"' {
			inQuote = true
			continue
		}
		if c == ']' {
			closeIdx = i
			break
		}
	}
	if closeIdx < 0 {
		return "", "", "", false
	}
	inner := strings.TrimSpace(line[1:closeIdx])
	rest = strings.TrimSpace(line[closeIdx+1:])
	if inner == "" || strings.ContainsAny(inner, "\x00\r\n") {
		return "", "", "", false
	}
	if before, after, ok := strings.Cut(inner, `"`); ok {
		section = strings.ToLower(strings.TrimSpace(before))
		subPart := after
		var sb strings.Builder
		esc := false
		for i := range len(subPart) {
			c := subPart[i]
			if esc {
				sb.WriteByte(c)
				esc = false
				continue
			}
			if c == '\\' {
				esc = true
				continue
			}
			if c == '"' {
				break
			}
			sb.WriteByte(c)
		}
		subsection = sb.String()
		return section, subsection, rest, section != ""
	}
	if before, after, ok := strings.Cut(inner, "."); ok {
		section = strings.ToLower(strings.TrimSpace(before))
		subsection = strings.ToLower(strings.TrimSpace(after))
		return section, subsection, rest, section != ""
	}
	section = strings.ToLower(inner)
	return section, "", rest, section != ""
}

func isValidGitConfigKey(key string) bool {
	if key == "" {
		return false
	}
	for i := range len(key) {
		c := key[i]
		isAlpha := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit && c != '-' {
			return false
		}
	}
	return true
}

func parseGitConfigKeyValue(line string) (key, val string, ok bool) {
	line = strings.TrimSpace(line)
	if line == "" || line[0] == '#' || line[0] == ';' {
		return "", "", false
	}
	before, after, ok := strings.Cut(line, "=")
	if !ok {
		// Boolean shorthand key without '=' (implies true in Git config)
		rawKey := line
		if idx := strings.IndexAny(rawKey, "#;"); idx >= 0 {
			rawKey = rawKey[:idx]
		}
		key = strings.ToLower(strings.TrimSpace(rawKey))
		if !isValidGitConfigKey(key) {
			return "", "", false
		}
		return key, "true", true
	}
	key = strings.ToLower(strings.TrimSpace(before))
	if !isValidGitConfigKey(key) {
		return "", "", false
	}
	rawVal := strings.TrimLeft(after, " \t")
	var sb strings.Builder
	var pendingSpace strings.Builder
	inQuote := false
	escaped := false
	for i := range len(rawVal) {
		c := rawVal[i]
		if escaped {
			if pendingSpace.Len() > 0 {
				sb.WriteString(pendingSpace.String())
				pendingSpace.Reset()
			}
			switch c {
			case 'n':
				sb.WriteByte('\n')
			case 't':
				sb.WriteByte('\t')
			case 'b':
				sb.WriteByte('\b')
			default:
				sb.WriteByte(c)
			}
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if c == '"' {
			if !inQuote && pendingSpace.Len() > 0 {
				sb.WriteString(pendingSpace.String())
				pendingSpace.Reset()
			}
			inQuote = !inQuote
			continue
		}
		if !inQuote {
			if c == '#' || c == ';' {
				break
			}
			if c == ' ' || c == '\t' {
				pendingSpace.WriteByte(c)
				continue
			}
		}
		if pendingSpace.Len() > 0 {
			sb.WriteString(pendingSpace.String())
			pendingSpace.Reset()
		}
		sb.WriteByte(c)
	}
	if inQuote || escaped {
		return "", "", false
	}
	return key, sb.String(), true
}

func joinGitConfigContinuationLines(content string) []string {
	rawLines := strings.Split(content, "\n")
	out := make([]string, 0, len(rawLines))
	var acc strings.Builder
	continuing := false
	inQuote := false
	for _, raw := range rawLines {
		line := strings.TrimSuffix(raw, "\r")
		escaped := false
		commented := false
		for i := range len(line) {
			c := line[i]
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inQuote = !inQuote
				continue
			}
			if !inQuote && (c == '#' || c == ';') {
				commented = true
				break
			}
		}
		if !commented && escaped {
			acc.WriteString(line[:len(line)-1])
			continuing = true
			continue
		}
		if continuing {
			acc.WriteString(line)
			out = append(out, acc.String())
			acc.Reset()
			continuing = false
		} else {
			out = append(out, line)
		}
		inQuote = false
	}
	if continuing {
		out = append(out, acc.String())
	}
	return out
}

// maxGitConfigIncludeDepth is strictly greater than Git's MAX_INCLUDE_DEPTH (10)
// so that all include chains Git can follow are scanned, while deeper chains fail closed.
const maxGitConfigIncludeDepth = 16

func collectDangerousGitConfigOverrides(ctx context.Context, startDir, boundaryRoot string) ([]gitConfigOverride, error) {
	overrides, _, err := collectDangerousGitConfigOverridesWithFingerprint(ctx, startDir, boundaryRoot, 0)
	return overrides, err
}

func collectDangerousGitConfigOverridesWithFingerprint(ctx context.Context, startDir, boundaryRoot string, maxFingerprintPaths int) ([]gitConfigOverride, *gitValidationFingerprint, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
	}
	canonicalBoundary, err := canonicalizeGitBoundary(boundaryRoot)
	if err != nil {
		return nil, nil, err
	}
	var fp *gitValidationFingerprint
	if maxFingerprintPaths > 0 {
		fp = newGitValidationFingerprint(maxFingerprintPaths)
	}
	remainingTotal := int64(maxGitConfigTotalBytes)
	dirs, err := resolveContainedGitDirsWithFingerprint(ctx, startDir, canonicalBoundary, &remainingTotal, fp)
	if err != nil {
		return nil, nil, err
	}
	if len(dirs) == 0 {
		if fp != nil {
			fp.finalize()
		}
		return nil, fp, nil
	}
	overrides, err := scanDangerousGitConfigSourcesWithFingerprint(ctx, gitDirsConfigSourcesWithFingerprint(dirs, fp), canonicalBoundary, &remainingTotal, fp)
	if err != nil {
		return nil, nil, err
	}
	if fp != nil {
		fp.finalize()
	}
	return overrides, fp, nil
}

type gitConfigScanner struct {
	ctx               context.Context
	canonicalBoundary string
	remainingTotal    *int64
	fp                *gitValidationFingerprint
	visited           map[string]bool
	seenOverride      map[string]bool
	overrides         []gitConfigOverride
}

func (sc *gitConfigScanner) addOverride(key, val string) error {
	if strings.ContainsAny(key, "\x00\n\r") || strings.ContainsAny(val, "\x00\n\r") {
		return fmt.Errorf("git config override contains invalid control byte in key %q", key)
	}
	dedupKey := key + "\x00" + val
	if !sc.seenOverride[dedupKey] {
		sc.seenOverride[dedupKey] = true
		sc.overrides = append(sc.overrides, gitConfigOverride{key: key, value: val})
	}
	return nil
}

func resolveGitConfigIncludePath(section, val, absCfg string) (string, error) {
	incPath, expanded, err := expandGitConfigTildePath(val, "git config "+section+".path")
	if err != nil {
		return "", err
	}
	if !expanded && !filepath.IsAbs(incPath) {
		incPath = filepath.Join(filepath.Dir(absCfg), incPath)
	}
	return incPath, nil
}

func (sc *gitConfigScanner) handleKeyValue(section, subsection, key, val, absCfg, cfgGitDir string, depth int) error {
	switch section {
	case "core":
		if subsection == "" && key == "worktree" {
			return validateGitCoreWorktree(val, cfgGitDir, sc.canonicalBoundary, sc.fp)
		}
	case "filter":
		if subsection != "" && (key == "clean" || key == "smudge" || key == "process") {
			if err := sc.addOverride("filter."+subsection+"."+key, ""); err != nil {
				return err
			}
			if err := sc.addOverride("filter."+subsection+".required", "false"); err != nil {
				return err
			}
		}
	case "diff":
		if subsection != "" && (key == "command" || key == "textconv") {
			if err := sc.addOverride("diff."+subsection+"."+key, ""); err != nil {
				return err
			}
		}
	case "gpg":
		if subsection != "" && key == "program" {
			if err := sc.addOverride("gpg."+subsection+".program", "false"); err != nil {
				return err
			}
		}
	case "remote":
		if subsection != "" {
			switch key {
			case "uploadpack", "receivepack":
				if err := sc.addOverride("remote."+subsection+"."+key, "false"); err != nil {
					return err
				}
			case "proxy":
				if err := sc.addOverride("remote."+subsection+".proxy", ""); err != nil {
					return err
				}
			case "promisor":
				if err := sc.addOverride("remote."+subsection+".promisor", "false"); err != nil {
					return err
				}
			}
		}
	case "include", "includeif":
		if key == "path" && val != "" {
			incPath, err := resolveGitConfigIncludePath(section, val, absCfg)
			if err != nil {
				return err
			}
			return sc.scanFile(incPath, cfgGitDir, depth+1)
		}
	}
	return nil
}

func (sc *gitConfigScanner) scanFile(cfgPath, cfgGitDir string, depth int) error {
	if sc.ctx != nil {
		if err := sc.ctx.Err(); err != nil {
			return err
		}
	}
	absCfg := filepath.Clean(cfgPath)
	visitKey := absCfg + "\x00" + cfgGitDir
	if sc.visited[visitKey] {
		return nil
	}
	if depth > maxGitConfigIncludeDepth {
		return fmt.Errorf("git config include depth exceeds limit (%d) at %s", maxGitConfigIncludeDepth, absCfg)
	}
	sc.visited[visitKey] = true

	data, err := readBoundedGitConfigFileWithFingerprint(sc.ctx, absCfg, sc.canonicalBoundary, maxGitConfigFileBytes, sc.remainingTotal, sc.fp)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return fmt.Errorf("git config contains NUL byte in %s", absCfg)
	}

	section := ""
	subsection := ""
	content := strings.TrimPrefix(string(data), "\xef\xbb\xbf")
	for _, rawLine := range joinGitConfigContinuationLines(content) {
		rest := strings.TrimSpace(rawLine)
		if rest == "" || rest[0] == '#' || rest[0] == ';' {
			continue
		}
		for rest != "" && rest[0] == '[' {
			sec, sub, nextRest, ok := parseGitConfigHeader(rest)
			if !ok {
				return fmt.Errorf("malformed git config header in %s", absCfg)
			}
			section = sec
			subsection = sub
			rest = strings.TrimSpace(nextRest)
			if rest == "" || rest[0] == '#' || rest[0] == ';' {
				rest = ""
				break
			}
		}
		if rest == "" {
			continue
		}
		k, v, ok := parseGitConfigKeyValue(rest)
		if !ok {
			return fmt.Errorf("malformed git config entry in %s", absCfg)
		}
		if err := sc.handleKeyValue(section, subsection, k, v, absCfg, cfgGitDir, depth); err != nil {
			return err
		}
	}
	return nil
}

func scanDangerousGitConfigSourcesWithFingerprint(ctx context.Context, cfgSources []gitConfigSource, canonicalBoundary string, remainingTotal *int64, fp *gitValidationFingerprint) ([]gitConfigOverride, error) {
	if len(cfgSources) == 0 {
		return nil, nil
	}

	sc := &gitConfigScanner{
		ctx:               ctx,
		canonicalBoundary: canonicalBoundary,
		remainingTotal:    remainingTotal,
		fp:                fp,
		visited:           make(map[string]bool),
		seenOverride:      make(map[string]bool),
	}
	for _, src := range cfgSources {
		if err := sc.scanFile(src.path, src.gitDir, 0); err != nil {
			return nil, err
		}
	}
	return sc.overrides, nil
}

var (
	collectGitConfigOverridesFn       = collectDangerousGitConfigOverrides
	defaultCollectGitConfigOverridesP = reflect.ValueOf(collectDangerousGitConfigOverrides).Pointer()
)

func isDefaultCollectGitConfigOverridesFn() bool {
	if collectGitConfigOverridesFn == nil {
		return false
	}
	return reflect.ValueOf(collectGitConfigOverridesFn).Pointer() == defaultCollectGitConfigOverridesP
}
