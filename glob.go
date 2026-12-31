package main

import "code-mode-mcp/internal/globmatch"

const maxGlobBraceExpansion = globmatch.MaxBraceExpansion

type compiledGlob = globmatch.CompiledGlob
type compiledGlobSet = globmatch.CompiledGlobSet

func normalizeGlobPath(p string) string {
	return globmatch.NormalizePath(p)
}

func compileGlob(pattern string) compiledGlob {
	return globmatch.Compile(pattern)
}

func compileGlobSet(patterns []string) compiledGlobSet {
	return globmatch.CompileSet(patterns)
}
