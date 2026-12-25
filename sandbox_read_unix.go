//go:build unix

package main

import "code-mode-mcp/internal/safepath"

func (s *sandbox) openDirRaw(abs string) (int, error) {
	if s.pinnedRoot != nil {
		return s.pinnedRoot.OpenDirRaw(abs)
	}
	realRoot, err := s.canonicalRoot()
	if err != nil {
		return -1, err
	}
	return safepath.OpenDirRawContained(realRoot, abs)
}
