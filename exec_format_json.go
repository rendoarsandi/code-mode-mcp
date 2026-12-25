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
	compactJSONPoolMaxBufCap  = 64 * 1024
	compactJSONPoolMaxKeysCap = 256
	compactJSONPoolMaxActCap  = 64
	compactJSONHex            = "0123456789abcdef"
)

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
	buf    bytes.Buffer
	kvs    []mapKeyVal
	active []activeContainer
	limit  int // 0 means unlimited
}

var compactJSONEncoderPool = sync.Pool{
	New: func() any {
		e := &compactJSONEncoder{}
		e.buf.Grow(4096)
		return e
	},
}

func getCompactJSONEncoder(limit int) *compactJSONEncoder {
	e := compactJSONEncoderPool.Get().(*compactJSONEncoder)
	e.buf.Reset()
	e.kvs = e.kvs[:0]
	e.active = e.active[:0]
	e.limit = limit
	return e
}

func putCompactJSONEncoder(e *compactJSONEncoder) {
	if e.buf.Cap() > compactJSONPoolMaxBufCap {
		return
	}
	e.buf.Reset()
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
	e.limit = 0
	compactJSONEncoderPool.Put(e)
}

func marshalCompactNoEscapeDirect(v any) string {
	e := getCompactJSONEncoder(0)
	defer putCompactJSONEncoder(e)
	if err := e.encodeValue(v); err != nil {
		return fmt.Sprintf("[unserializable %T]", v)
	}
	return e.buf.String()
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
	if e.buf.Len() > limit {
		return "", false
	}
	return e.buf.String(), true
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
	return e.limit > 0 && e.buf.Len() > e.limit
}

func (e *compactJSONEncoder) encodeValue(v any) error {
	switch x := v.(type) {
	case nil:
		e.buf.WriteString("null")
	case bool:
		if x {
			e.buf.WriteString("true")
		} else {
			e.buf.WriteString("false")
		}
	case int:
		var num [24]byte
		e.buf.Write(strconv.AppendInt(num[:0], int64(x), 10))
	case int64:
		var num [24]byte
		e.buf.Write(strconv.AppendInt(num[:0], x, 10))
	case uint64:
		var num [24]byte
		e.buf.Write(strconv.AppendUint(num[:0], x, 10))
	case int32:
		var num [24]byte
		e.buf.Write(strconv.AppendInt(num[:0], int64(x), 10))
	case int16:
		var num [24]byte
		e.buf.Write(strconv.AppendInt(num[:0], int64(x), 10))
	case int8:
		var num [24]byte
		e.buf.Write(strconv.AppendInt(num[:0], int64(x), 10))
	case uint:
		var num [24]byte
		e.buf.Write(strconv.AppendUint(num[:0], uint64(x), 10))
	case uint32:
		var num [24]byte
		e.buf.Write(strconv.AppendUint(num[:0], uint64(x), 10))
	case uint16:
		var num [24]byte
		e.buf.Write(strconv.AppendUint(num[:0], uint64(x), 10))
	case uint8:
		var num [24]byte
		e.buf.Write(strconv.AppendUint(num[:0], uint64(x), 10))
	case uintptr:
		var num [24]byte
		e.buf.Write(strconv.AppendUint(num[:0], uint64(x), 10))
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
	var num [64]byte
	b := strconv.AppendFloat(num[:0], f, fmtByte, -1, bits)
	if fmtByte == 'e' {
		// Match encoding/json: clean up e-09 to e-9.
		n := len(b)
		if n >= 4 && b[n-4] == 'e' && b[n-3] == '-' && b[n-2] == '0' {
			b[n-2] = b[n-1]
			b = b[:n-1]
		}
	}
	e.buf.Write(b)
	return nil
}

func (e *compactJSONEncoder) encodeString(s string) error {
	if e.limit > 0 && e.buf.Len()+len(s)+2 > e.limit {
		return errCompactJSONBudgetExceeded
	}
	e.buf.WriteByte('"')
	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b >= 0x20 && b != '\\' && b != '"' {
				i++
				continue
			}
			if start < i {
				e.buf.WriteString(s[start:i])
			}
			switch b {
			case '\\', '"':
				e.buf.WriteByte('\\')
				e.buf.WriteByte(b)
			case '\b':
				e.buf.WriteString(`\b`)
			case '\f':
				e.buf.WriteString(`\f`)
			case '\n':
				e.buf.WriteString(`\n`)
			case '\r':
				e.buf.WriteString(`\r`)
			case '\t':
				e.buf.WriteString(`\t`)
			default:
				e.buf.WriteString(`\u00`)
				e.buf.WriteByte(compactJSONHex[b>>4])
				e.buf.WriteByte(compactJSONHex[b&0xF])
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
				e.buf.WriteString(s[start:i])
			}
			e.buf.WriteString(compactJSONInvalidUTF8Replacement)
			if e.overLimit() {
				return errCompactJSONBudgetExceeded
			}
			i += size
			start = i
			continue
		}
		if c == '\u2028' || c == '\u2029' {
			if start < i {
				e.buf.WriteString(s[start:i])
			}
			if c == '\u2028' {
				e.buf.WriteString(`\u2028`)
			} else {
				e.buf.WriteString(`\u2029`)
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
		e.buf.WriteString(s[start:])
	}
	e.buf.WriteByte('"')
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
		e.buf.WriteString("null")
		if e.overLimit() {
			return errCompactJSONBudgetExceeded
		}
		return nil
	}
	if len(s) == 0 {
		e.buf.WriteString("[]")
		if e.overLimit() {
			return errCompactJSONBudgetExceeded
		}
		return nil
	}
	if e.limit > 0 && e.buf.Len()+2*len(s)+1 > e.limit {
		return errCompactJSONBudgetExceeded
	}
	ptr := uintptr(unsafe.Pointer(unsafe.SliceData(s)))
	if err := e.pushActive(ptr, false); err != nil {
		return err
	}
	e.buf.WriteByte('[')
	for i, elem := range s {
		if i > 0 {
			e.buf.WriteByte(',')
		}
		if err := e.encodeValue(elem); err != nil {
			e.popActive()
			return err
		}
	}
	e.buf.WriteByte(']')
	e.popActive()
	if e.overLimit() {
		return errCompactJSONBudgetExceeded
	}
	return nil
}

func (e *compactJSONEncoder) encodeMapSlice(s []map[string]any) error {
	if s == nil {
		e.buf.WriteString("null")
		if e.overLimit() {
			return errCompactJSONBudgetExceeded
		}
		return nil
	}
	if len(s) == 0 {
		e.buf.WriteString("[]")
		if e.overLimit() {
			return errCompactJSONBudgetExceeded
		}
		return nil
	}
	if e.limit > 0 && e.buf.Len()+3*len(s)+1 > e.limit {
		return errCompactJSONBudgetExceeded
	}
	e.buf.WriteByte('[')
	for i, elem := range s {
		if i > 0 {
			e.buf.WriteByte(',')
		}
		if err := e.encodeMap(elem); err != nil {
			return err
		}
	}
	e.buf.WriteByte(']')
	if e.overLimit() {
		return errCompactJSONBudgetExceeded
	}
	return nil
}

func (e *compactJSONEncoder) encodeStringSlice(s []string) error {
	if s == nil {
		e.buf.WriteString("null")
		if e.overLimit() {
			return errCompactJSONBudgetExceeded
		}
		return nil
	}
	if len(s) == 0 {
		e.buf.WriteString("[]")
		if e.overLimit() {
			return errCompactJSONBudgetExceeded
		}
		return nil
	}
	if e.limit > 0 && e.buf.Len()+3*len(s)+1 > e.limit {
		return errCompactJSONBudgetExceeded
	}
	e.buf.WriteByte('[')
	for i, elem := range s {
		if i > 0 {
			e.buf.WriteByte(',')
		}
		if err := e.encodeString(elem); err != nil {
			return err
		}
	}
	e.buf.WriteByte(']')
	if e.overLimit() {
		return errCompactJSONBudgetExceeded
	}
	return nil
}

func (e *compactJSONEncoder) encodeMap(m map[string]any) error {
	if m == nil {
		e.buf.WriteString("null")
		if e.overLimit() {
			return errCompactJSONBudgetExceeded
		}
		return nil
	}
	if len(m) == 0 {
		e.buf.WriteString("{}")
		if e.overLimit() {
			return errCompactJSONBudgetExceeded
		}
		return nil
	}
	if e.limit > 0 && e.buf.Len()+5*len(m)+1 > e.limit {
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

	e.buf.WriteByte('{')
	for i := range kvs {
		if i > 0 {
			e.buf.WriteByte(',')
		}
		if err := e.encodeString(kvs[i].k); err != nil {
			clear(kvs)
			e.kvs = e.kvs[:base]
			e.popActive()
			return err
		}
		e.buf.WriteByte(':')
		if err := e.encodeValue(kvs[i].v); err != nil {
			clear(kvs)
			e.kvs = e.kvs[:base]
			e.popActive()
			return err
		}
	}
	e.buf.WriteByte('}')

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
	b := e.buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		e.buf.Truncate(len(b) - 1)
	}
	if e.overLimit() {
		return errCompactJSONBudgetExceeded
	}
	return nil
}
