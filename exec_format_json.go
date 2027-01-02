package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"sync"
	"unicode/utf8"
	"unsafe"
)

const (
	compactJSONPoolMaxBufCap  = 512 * 1024
	compactJSONPoolMaxKeysCap = 256
	compactJSONPoolMaxActCap  = 64
	compactJSONHex            = "0123456789abcdef"
	maxJSONNestingDepth       = 10000
)

type renderedMapFieldSpan struct {
	key      string
	keyStart int
	keyEnd   int
	valStart int
	valEnd   int
}

type compactJSONBuf []byte

func (b *compactJSONBuf) Len() int { return len(*b) }

func (b *compactJSONBuf) Cap() int { return cap(*b) }

func (b *compactJSONBuf) Reset() { *b = (*b)[:0] }

func (b *compactJSONBuf) Bytes() []byte { return *b }

func (b *compactJSONBuf) String() string { return string(*b) }

func (b *compactJSONBuf) Grow(n int) {
	if n <= cap(*b)-len(*b) {
		return
	}
	newCap := cap(*b)*2 + n
	if newCap < len(*b)+n {
		newCap = len(*b) + n
	}
	next := make([]byte, len(*b), newCap)
	copy(next, *b)
	*b = next
}

func (b *compactJSONBuf) Write(p []byte) (int, error) {
	*b = append(*b, p...)
	return len(p), nil
}

var (
	errCompactJSONBudgetExceeded = errors.New("compact json budget exceeded")
	errCompactJSONUnserializable = errors.New("compact json unserializable")
	// compactJSONInvalidUTF8Replacement matches the host Go version's
	// encoding/json encoder output for invalid UTF-8 bytes with EscapeHTML(false).
	compactJSONInvalidUTF8Replacement = func() string {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode("\xff"); err == nil {
			b := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
			if len(b) >= 2 && b[0] == '"' && b[len(b)-1] == '"' {
				return string(b[1 : len(b)-1])
			}
		}
		return `\ufffd`
	}()
)

type activeContainer struct {
	ptr   uintptr
	isMap bool
}

type mapKeyVal struct {
	k string
	v any
}

type compactJSONEncoder struct {
	buf      compactJSONBuf
	kvs      []mapKeyVal
	active   []activeContainer
	topSpans []renderedMapFieldSpan
	limit    int // 0 means unlimited
}

var compactJSONEncoderPool = sync.Pool{
	New: func() any {
		return &compactJSONEncoder{
			buf: make(compactJSONBuf, 0, 4096),
		}
	},
}

func getCompactJSONEncoder(limit int) *compactJSONEncoder {
	e := compactJSONEncoderPool.Get().(*compactJSONEncoder)
	e.buf = e.buf[:0]
	e.kvs = e.kvs[:0]
	e.active = e.active[:0]
	e.topSpans = e.topSpans[:0]
	e.limit = limit
	return e
}

func putCompactJSONEncoder(e *compactJSONEncoder) {
	if cap(e.buf) > compactJSONPoolMaxBufCap {
		return
	}
	e.buf = e.buf[:0]
	if cap(e.kvs) > compactJSONPoolMaxKeysCap {
		e.kvs = nil
	} else {
		clear(e.kvs[:len(e.kvs)])
		e.kvs = e.kvs[:0]
	}
	if cap(e.active) > compactJSONPoolMaxActCap {
		e.active = nil
	} else {
		e.active = e.active[:0]
	}
	if cap(e.topSpans) > compactJSONPoolMaxKeysCap {
		e.topSpans = nil
	} else {
		clear(e.topSpans[:len(e.topSpans)])
		e.topSpans = e.topSpans[:0]
	}
	e.limit = 0
	compactJSONEncoderPool.Put(e)
}

func marshalCompactNoEscapeDirect(v any) string {
	e := getCompactJSONEncoder(0)
	defer putCompactJSONEncoder(e)
	if err := e.encodeValue(v); err != nil {
		return fmt.Sprintf("[unserializable %T]", v)
	}
	return string(e.buf)
}

func marshalCompactNoEscapeCapped(v any, limit int) string {
	e := getCompactJSONEncoder(limit)
	defer putCompactJSONEncoder(e)
	if err := e.encodeValue(v); err != nil {
		if errors.Is(err, errCompactJSONBudgetExceeded) {
			return string(e.buf)
		}
		return fmt.Sprintf("[unserializable %T]", v)
	}
	return string(e.buf)
}

// marshalCompactMapWithSpans encodes m as compact non-HTML-escaped JSON and,
// when the encoded output exceeds budget (or budget <= 0), returns the sorted
// top-level field byte spans within the returned string so compaction can reuse
// pre-encoded keys and small values without re-serializing.
func marshalCompactMapWithSpans(m map[string]any, budget int) (string, []renderedMapFieldSpan) {
	if len(m) == 0 {
		return marshalCompactNoEscapeDirect(m), nil
	}
	// Cap full serialization to max(budget, maxCacheBytes)+1 so deeply shared
	// DAGs or huge objects cannot spend seconds building multi-megabyte JSON
	// that globalOutputCache.put would truncate at maxCacheBytes anyway.
	limit := max(budget, maxCacheBytes) + 1
	e := getCompactJSONEncoder(limit)
	defer putCompactJSONEncoder(e)
	if err := e.encodeMapRecordingSpans(m); err != nil {
		if errors.Is(err, errCompactJSONBudgetExceeded) {
			return string(e.buf), nil
		}
		return fmt.Sprintf("[unserializable %T]", m), nil
	}
	out := string(e.buf)
	if budget > 0 && len(out) <= budget {
		return out, nil
	}
	spans := make([]renderedMapFieldSpan, len(e.topSpans))
	copy(spans, e.topSpans)
	return out, spans
}

// marshalCompactNoEscapeBounded encodes v as compact non-HTML-escaped JSON,
// aborting early and returning ("", false) as soon as output exceeds limit bytes.
func marshalCompactNoEscapeBounded(v any, limit int) (string, bool) {
	if limit <= 0 {
		return "", false
	}
	if estimateMinJSONSize(v) > limit {
		return "", false
	}
	e := getCompactJSONEncoder(limit)
	defer putCompactJSONEncoder(e)
	if err := e.encodeValue(v); err != nil {
		if errors.Is(err, errCompactJSONBudgetExceeded) {
			return "", false
		}
		msg := fmt.Sprintf("[unserializable %T]", v)
		if len(msg) > limit {
			return "", false
		}
		return msg, true
	}
	if len(e.buf) > limit {
		return "", false
	}
	return string(e.buf), true
}

// estimateMinJSONSize returns an O(1) guaranteed lower bound on the compact JSON
// byte length of v. It never overestimates the actual encoded length.
func estimateMinJSONSize(v any) int {
	switch x := v.(type) {
	case string:
		return len(x) + 2
	case []any:
		if len(x) == 0 {
			return 2
		}
		// "[" + n elements (>=1 byte each) + (n-1) commas + "]"
		return 2*len(x) + 1
	case []map[string]any:
		if len(x) == 0 {
			return 2
		}
		// "[" + n elements ("{}" or "null", >=2 bytes each) + (n-1) commas + "]"
		return 3*len(x) + 1
	case []string:
		if len(x) == 0 {
			return 2
		}
		// "[" + n elements ("", >=2 bytes each) + (n-1) commas + "]"
		return 3*len(x) + 1
	case map[string]any:
		if len(x) == 0 {
			return 2
		}
		// "{" + n entries ("":0, >=4 bytes each) + (n-1) commas + "}"
		return 5*len(x) + 1
	default:
		return 0
	}
}

func (e *compactJSONEncoder) overLimit() bool {
	return e.limit > 0 && len(e.buf) > e.limit
}

func (e *compactJSONEncoder) encodeValue(v any) error {
	switch x := v.(type) {
	case nil:
		e.buf = append(e.buf, "null"...)
	case bool:
		if x {
			e.buf = append(e.buf, "true"...)
		} else {
			e.buf = append(e.buf, "false"...)
		}
	case int:
		e.buf = strconv.AppendInt(e.buf, int64(x), 10)
	case int64:
		e.buf = strconv.AppendInt(e.buf, x, 10)
	case uint64:
		e.buf = strconv.AppendUint(e.buf, x, 10)
	case int32:
		e.buf = strconv.AppendInt(e.buf, int64(x), 10)
	case int16:
		e.buf = strconv.AppendInt(e.buf, int64(x), 10)
	case int8:
		e.buf = strconv.AppendInt(e.buf, int64(x), 10)
	case uint:
		e.buf = strconv.AppendUint(e.buf, uint64(x), 10)
	case uint32:
		e.buf = strconv.AppendUint(e.buf, uint64(x), 10)
	case uint16:
		e.buf = strconv.AppendUint(e.buf, uint64(x), 10)
	case uint8:
		e.buf = strconv.AppendUint(e.buf, uint64(x), 10)
	case uintptr:
		e.buf = strconv.AppendUint(e.buf, uint64(x), 10)
	case float64:
		if err := e.encodeFloat(x, 64); err != nil {
			return err
		}
	case float32:
		if err := e.encodeFloat(float64(x), 32); err != nil {
			return err
		}
	case string:
		if err := e.encodeString(x); err != nil {
			return err
		}
	case []any:
		return e.encodeAnySlice(x)
	case []map[string]any:
		return e.encodeMapSlice(x)
	case []string:
		return e.encodeStringSlice(x)
	case map[string]any:
		return e.encodeMap(x)
	default:
		return e.encodeFallback(v)
	}
	if e.overLimit() {
		return errCompactJSONBudgetExceeded
	}
	return nil
}

func (e *compactJSONEncoder) encodeFloat(f float64, bits int) error {
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return errCompactJSONUnserializable
	}
	abs := math.Abs(f)
	fmtByte := byte('f')
	if abs != 0 {
		if bits == 64 && (abs < 1e-6 || abs >= 1e21) || bits == 32 && (float32(abs) < 1e-6 || float32(abs) >= 1e21) {
			fmtByte = 'e'
		}
	}
	start := len(e.buf)
	e.buf = strconv.AppendFloat(e.buf, f, fmtByte, -1, bits)
	if fmtByte == 'e' {
		// Match encoding/json: clean up e-09 to e-9.
		n := len(e.buf)
		if n-start >= 4 && e.buf[n-4] == 'e' && e.buf[n-3] == '-' && e.buf[n-2] == '0' {
			e.buf[n-2] = e.buf[n-1]
			e.buf = e.buf[:n-1]
		}
	}
	return nil
}

func (e *compactJSONEncoder) encodeString(s string) error {
	if e.limit > 0 && len(e.buf)+len(s)+2 > e.limit {
		return errCompactJSONBudgetExceeded
	}
	if cap(e.buf)-len(e.buf) < len(s)+2 {
		e.buf.Grow(len(s) + 2)
	}
	e.buf = append(e.buf, '"')
	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b >= 0x20 && b != '\\' && b != '"' {
				i++
				continue
			}
			if start < i {
				e.buf = append(e.buf, s[start:i]...)
			}
			switch b {
			case '\\', '"':
				e.buf = append(e.buf, '\\', b)
			case '\b':
				e.buf = append(e.buf, '\\', 'b')
			case '\f':
				e.buf = append(e.buf, '\\', 'f')
			case '\n':
				e.buf = append(e.buf, '\\', 'n')
			case '\r':
				e.buf = append(e.buf, '\\', 'r')
			case '\t':
				e.buf = append(e.buf, '\\', 't')
			default:
				e.buf = append(e.buf, '\\', 'u', '0', '0', compactJSONHex[b>>4], compactJSONHex[b&0xF])
			}
			if e.overLimit() {
				return errCompactJSONBudgetExceeded
			}
			i++
			start = i
			continue
		}
		c, size := utf8.DecodeRuneInString(s[i:])
		if c == utf8.RuneError && size == 1 {
			if start < i {
				e.buf = append(e.buf, s[start:i]...)
			}
			e.buf = append(e.buf, compactJSONInvalidUTF8Replacement...)
			if e.overLimit() {
				return errCompactJSONBudgetExceeded
			}
			i += size
			start = i
			continue
		}
		if c == '\u2028' || c == '\u2029' {
			if start < i {
				e.buf = append(e.buf, s[start:i]...)
			}
			if c == '\u2028' {
				e.buf = append(e.buf, `\u2028`...)
			} else {
				e.buf = append(e.buf, `\u2029`...)
			}
			if e.overLimit() {
				return errCompactJSONBudgetExceeded
			}
			i += size
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		e.buf = append(e.buf, s[start:]...)
	}
	e.buf = append(e.buf, '"')
	if e.overLimit() {
		return errCompactJSONBudgetExceeded
	}
	return nil
}

func (e *compactJSONEncoder) pushActive(ptr uintptr, isMap bool) error {
	ac := activeContainer{ptr: ptr, isMap: isMap}
	for _, existing := range e.active {
		if existing == ac {
			return errCompactJSONUnserializable
		}
	}
	e.active = append(e.active, ac)
	return nil
}

func (e *compactJSONEncoder) popActive() {
	e.active = e.active[:len(e.active)-1]
}

func (e *compactJSONEncoder) encodeAnySlice(s []any) error {
	if s == nil {
		e.buf = append(e.buf, "null"...)
		if e.overLimit() {
			return errCompactJSONBudgetExceeded
		}
		return nil
	}
	if len(s) == 0 {
		e.buf = append(e.buf, '[', ']')
		if e.overLimit() {
			return errCompactJSONBudgetExceeded
		}
		return nil
	}
	if e.limit > 0 && len(e.buf)+2*len(s)+1 > e.limit {
		return errCompactJSONBudgetExceeded
	}
	ptr := uintptr(unsafe.Pointer(unsafe.SliceData(s)))
	if err := e.pushActive(ptr, false); err != nil {
		return err
	}
	e.buf = append(e.buf, '[')
	for i, elem := range s {
		if i > 0 {
			e.buf = append(e.buf, ',')
		}
		if err := e.encodeValue(elem); err != nil {
			e.popActive()
			return err
		}
	}
	e.buf = append(e.buf, ']')
	e.popActive()
	if e.overLimit() {
		return errCompactJSONBudgetExceeded
	}
	return nil
}

func (e *compactJSONEncoder) encodeMapSlice(s []map[string]any) error {
	if s == nil {
		e.buf = append(e.buf, "null"...)
		if e.overLimit() {
			return errCompactJSONBudgetExceeded
		}
		return nil
	}
	if len(s) == 0 {
		e.buf = append(e.buf, '[', ']')
		if e.overLimit() {
			return errCompactJSONBudgetExceeded
		}
		return nil
	}
	if e.limit > 0 && len(e.buf)+3*len(s)+1 > e.limit {
		return errCompactJSONBudgetExceeded
	}
	e.buf = append(e.buf, '[')
	for i, elem := range s {
		if i > 0 {
			e.buf = append(e.buf, ',')
		}
		if err := e.encodeMap(elem); err != nil {
			return err
		}
	}
	e.buf = append(e.buf, ']')
	if e.overLimit() {
		return errCompactJSONBudgetExceeded
	}
	return nil
}

func (e *compactJSONEncoder) encodeStringSlice(s []string) error {
	if s == nil {
		e.buf = append(e.buf, "null"...)
		if e.overLimit() {
			return errCompactJSONBudgetExceeded
		}
		return nil
	}
	if len(s) == 0 {
		e.buf = append(e.buf, '[', ']')
		if e.overLimit() {
			return errCompactJSONBudgetExceeded
		}
		return nil
	}
	if e.limit > 0 && len(e.buf)+3*len(s)+1 > e.limit {
		return errCompactJSONBudgetExceeded
	}
	e.buf = append(e.buf, '[')
	for i, elem := range s {
		if i > 0 {
			e.buf = append(e.buf, ',')
		}
		if err := e.encodeString(elem); err != nil {
			return err
		}
	}
	e.buf = append(e.buf, ']')
	if e.overLimit() {
		return errCompactJSONBudgetExceeded
	}
	return nil
}

func (e *compactJSONEncoder) encodeMap(m map[string]any) error {
	return e.encodeMapImpl(m, false)
}

func (e *compactJSONEncoder) encodeMapRecordingSpans(m map[string]any) error {
	return e.encodeMapImpl(m, true)
}

func (e *compactJSONEncoder) encodeMapImpl(m map[string]any, recordSpans bool) error {
	if m == nil {
		e.buf = append(e.buf, "null"...)
		if e.overLimit() {
			return errCompactJSONBudgetExceeded
		}
		return nil
	}
	if len(m) == 0 {
		e.buf = append(e.buf, '{', '}')
		if e.overLimit() {
			return errCompactJSONBudgetExceeded
		}
		return nil
	}
	if e.limit > 0 && len(e.buf)+5*len(m)+1 > e.limit {
		return errCompactJSONBudgetExceeded
	}
	ptr := *(*uintptr)(unsafe.Pointer(&m))
	if err := e.pushActive(ptr, true); err != nil {
		return err
	}
	base := len(e.kvs)
	for k, v := range m {
		e.kvs = append(e.kvs, mapKeyVal{k: k, v: v})
	}
	kvs := e.kvs[base:]
	if len(kvs) <= 16 {
		for i := 1; i < len(kvs); i++ {
			cur := kvs[i]
			j := i - 1
			for j >= 0 && kvs[j].k > cur.k {
				kvs[j+1] = kvs[j]
				j--
			}
			kvs[j+1] = cur
		}
	} else {
		slices.SortFunc(kvs, func(a, b mapKeyVal) int {
			if a.k < b.k {
				return -1
			}
			if a.k > b.k {
				return 1
			}
			return 0
		})
	}

	e.buf = append(e.buf, '{')
	for i := range kvs {
		if i > 0 {
			e.buf = append(e.buf, ',')
		}
		keyStart := len(e.buf)
		if err := e.encodeString(kvs[i].k); err != nil {
			clear(kvs)
			e.kvs = e.kvs[:base]
			e.popActive()
			return err
		}
		e.buf = append(e.buf, ':')
		keyEnd := len(e.buf)
		valStart := keyEnd
		if err := e.encodeValue(kvs[i].v); err != nil {
			clear(kvs)
			e.kvs = e.kvs[:base]
			e.popActive()
			return err
		}
		if recordSpans {
			e.topSpans = append(e.topSpans, renderedMapFieldSpan{
				key:      kvs[i].k,
				keyStart: keyStart,
				keyEnd:   keyEnd,
				valStart: valStart,
				valEnd:   len(e.buf),
			})
		}
	}
	e.buf = append(e.buf, '}')

	clear(kvs)
	e.kvs = e.kvs[:base]
	e.popActive()
	if e.overLimit() {
		return errCompactJSONBudgetExceeded
	}
	return nil
}

func (e *compactJSONEncoder) encodeFallback(v any) error {
	enc := json.NewEncoder(&e.buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	if n := len(e.buf); n > 0 && e.buf[n-1] == '\n' {
		e.buf = e.buf[:n-1]
	}
	if e.overLimit() {
		return errCompactJSONBudgetExceeded
	}
	return nil
}

var compactJSONScannerBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 4096)
		return &b
	},
}

func getCompactJSONScannerBuf(hint int) *[]byte {
	bp := compactJSONScannerBufPool.Get().(*[]byte)
	prealloc := min(hint, 64*1024)
	if prealloc > cap(*bp) {
		*bp = make([]byte, 0, prealloc)
	} else {
		*bp = (*bp)[:0]
	}
	return bp
}

func putCompactJSONScannerBuf(bp *[]byte) {
	if cap(*bp) > compactJSONPoolMaxBufCap {
		return
	}
	*bp = (*bp)[:0]
	compactJSONScannerBufPool.Put(bp)
}

func isJSONHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// appendCompactJSON validates src matching encoding/json.Compact (including nesting depth <= 10000) and appends its
// whitespace-compacted byte representation to dst in a single pass.
func appendCompactJSON(dst []byte, src string) ([]byte, bool) {
	const (
		stateValue byte = iota
		stateObjKeyOrEnd
		stateObjKey
		stateObjColon
		stateArrValOrEnd
		stateAfterValue
	)
	const (
		containerObject byte = '{'
		containerArray  byte = '['
	)

	n := len(src)
	i := 0
	state := stateValue
	var stackBuf [64]byte
	stack := stackBuf[:0]

	for {
		for i < n {
			c := src[i]
			if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
				i++
				continue
			}
			break
		}
		if i >= n {
			return dst, state == stateAfterValue && len(stack) == 0
		}

		c := src[i]
		switch state {
		case stateObjKeyOrEnd:
			if c == '}' {
				dst = append(dst, '}')
				i++
				stack = stack[:len(stack)-1]
				state = stateAfterValue
				continue
			}
			if c != '"' {
				return nil, false
			}
			var ok bool
			dst, i, ok = scanCompactJSONString(dst, src, i)
			if !ok {
				return nil, false
			}
			state = stateObjColon

		case stateObjKey:
			if c != '"' {
				return nil, false
			}
			var ok bool
			dst, i, ok = scanCompactJSONString(dst, src, i)
			if !ok {
				return nil, false
			}
			state = stateObjColon

		case stateObjColon:
			if c != ':' {
				return nil, false
			}
			dst = append(dst, ':')
			i++
			state = stateValue

		case stateArrValOrEnd:
			if c == ']' {
				dst = append(dst, ']')
				i++
				stack = stack[:len(stack)-1]
				state = stateAfterValue
				continue
			}
			fallthrough

		case stateValue:
			switch c {
			case '{':
				if len(stack) >= maxJSONNestingDepth {
					return nil, false
				}
				stack = append(stack, containerObject)
				dst = append(dst, '{')
				i++
				state = stateObjKeyOrEnd
			case '[':
				if len(stack) >= maxJSONNestingDepth {
					return nil, false
				}
				stack = append(stack, containerArray)
				dst = append(dst, '[')
				i++
				state = stateArrValOrEnd
			case '"':
				var ok bool
				dst, i, ok = scanCompactJSONString(dst, src, i)
				if !ok {
					return nil, false
				}
				state = stateAfterValue
			case 't':
				if i+4 > n || src[i:i+4] != "true" {
					return nil, false
				}
				dst = append(dst, "true"...)
				i += 4
				state = stateAfterValue
			case 'f':
				if i+5 > n || src[i:i+5] != "false" {
					return nil, false
				}
				dst = append(dst, "false"...)
				i += 5
				state = stateAfterValue
			case 'n':
				if i+4 > n || src[i:i+4] != "null" {
					return nil, false
				}
				dst = append(dst, "null"...)
				i += 4
				state = stateAfterValue
			case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
				var ok bool
				dst, i, ok = scanCompactJSONNumber(dst, src, i)
				if !ok {
					return nil, false
				}
				state = stateAfterValue
			default:
				return nil, false
			}

		case stateAfterValue:
			if len(stack) == 0 {
				return nil, false
			}
			top := stack[len(stack)-1]
			if c == ',' {
				dst = append(dst, ',')
				i++
				if top == containerObject {
					state = stateObjKey
				} else {
					state = stateValue
				}
			} else if c == '}' && top == containerObject {
				dst = append(dst, '}')
				i++
				stack = stack[:len(stack)-1]
			} else if c == ']' && top == containerArray {
				dst = append(dst, ']')
				i++
				stack = stack[:len(stack)-1]
			} else {
				return nil, false
			}
		}
	}
}

func scanCompactJSONString(dst []byte, src string, start int) ([]byte, int, bool) {
	n := len(src)
	i := start + 1 // skip opening '"'
	for i < n {
		c := src[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			i++
			continue
		}
		if c == '"' {
			i++
			return append(dst, src[start:i]...), i, true
		}
		if c < 0x20 {
			return nil, 0, false
		}
		// c == '\\'
		i++
		if i >= n {
			return nil, 0, false
		}
		switch src[i] {
		case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			i++
		case 'u':
			if i+4 >= n ||
				!isJSONHexDigit(src[i+1]) ||
				!isJSONHexDigit(src[i+2]) ||
				!isJSONHexDigit(src[i+3]) ||
				!isJSONHexDigit(src[i+4]) {
				return nil, 0, false
			}
			i += 5
		default:
			return nil, 0, false
		}
	}
	return nil, 0, false
}

func scanCompactJSONNumber(dst []byte, src string, start int) ([]byte, int, bool) {
	n := len(src)
	i := start
	if src[i] == '-' {
		i++
		if i >= n {
			return nil, 0, false
		}
	}
	if src[i] == '0' {
		i++
	} else if src[i] >= '1' && src[i] <= '9' {
		i++
		for i < n && src[i] >= '0' && src[i] <= '9' {
			i++
		}
	} else {
		return nil, 0, false
	}
	if i < n && src[i] == '.' {
		i++
		if i >= n || src[i] < '0' || src[i] > '9' {
			return nil, 0, false
		}
		i++
		for i < n && src[i] >= '0' && src[i] <= '9' {
			i++
		}
	}
	if i < n && (src[i] == 'e' || src[i] == 'E') {
		i++
		if i < n && (src[i] == '+' || src[i] == '-') {
			i++
		}
		if i >= n || src[i] < '0' || src[i] > '9' {
			return nil, 0, false
		}
		i++
		for i < n && src[i] >= '0' && src[i] <= '9' {
			i++
		}
	}
	return append(dst, src[start:i]...), i, true
}
