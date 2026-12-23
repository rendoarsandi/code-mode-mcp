package main

import (
	"slices"
	"time"

	"code-mode-mcp/internal/safepath"
)

func currentClockTime(now func() time.Time) time.Time {
	if now != nil {
		return now()
	}
	return time.Now()
}

func pathsOverlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return a == b || safepath.IsWithinRoot(a, b) || safepath.IsWithinRoot(b, a)
}

type sliceLRUCache[K comparable, V any] struct {
	cap   int
	items map[K]V
	order []K // oldest/LRU at index 0, most-recently-used at end
}

func newSliceLRUCache[K comparable, V any](capacity int) sliceLRUCache[K, V] {
	return sliceLRUCache[K, V]{
		cap:   capacity,
		items: make(map[K]V, capacity),
		order: make([]K, 0, capacity),
	}
}

func (c *sliceLRUCache[K, V]) getLocked(key K) (V, bool) {
	v, ok := c.items[key]
	return v, ok
}

func (c *sliceLRUCache[K, V]) moveToBackLocked(key K) {
	idx := slices.Index(c.order, key)
	if idx < 0 || idx == len(c.order)-1 {
		return
	}
	copy(c.order[idx:], c.order[idx+1:])
	c.order[len(c.order)-1] = key
}

func (c *sliceLRUCache[K, V]) deleteLocked(key K) {
	delete(c.items, key)
	idx := slices.Index(c.order, key)
	if idx < 0 {
		return
	}
	var zero K
	copy(c.order[idx:], c.order[idx+1:])
	c.order[len(c.order)-1] = zero
	c.order = c.order[:len(c.order)-1]
}

func (c *sliceLRUCache[K, V]) putLocked(key K, val V) int64 {
	if _, exists := c.items[key]; exists {
		c.items[key] = val
		c.moveToBackLocked(key)
		return 0
	}
	c.items[key] = val
	c.order = append(c.order, key)
	var evicted int64
	var zero K
	for len(c.order) > c.cap {
		evict := c.order[0]
		copy(c.order, c.order[1:])
		c.order[len(c.order)-1] = zero
		c.order = c.order[:len(c.order)-1]
		delete(c.items, evict)
		evicted++
	}
	return evicted
}

func (c *sliceLRUCache[K, V]) deleteFuncLocked(shouldDelete func(K) bool) {
	if len(c.items) == 0 {
		return
	}
	kept := c.order[:0]
	for _, k := range c.order {
		if shouldDelete(k) {
			delete(c.items, k)
			continue
		}
		kept = append(kept, k)
	}
	clear(c.order[len(kept):])
	c.order = kept
}

func (c *sliceLRUCache[K, V]) deleteEntryFuncLocked(shouldDelete func(K, V) bool) {
	if len(c.items) == 0 {
		return
	}
	kept := c.order[:0]
	for _, k := range c.order {
		if shouldDelete(k, c.items[k]) {
			delete(c.items, k)
			continue
		}
		kept = append(kept, k)
	}
	clear(c.order[len(kept):])
	c.order = kept
}

func (c *sliceLRUCache[K, V]) lenLocked() int {
	return len(c.items)
}

func (c *sliceLRUCache[K, V]) resetLocked() {
	clear(c.items)
	clear(c.order)
	c.order = c.order[:0]
}
