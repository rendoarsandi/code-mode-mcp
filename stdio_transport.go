package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

const defaultStdioWorkers = 8

type syncResponseWriter struct {
	mu      sync.Mutex
	w       io.Writer
	errPtr  atomic.Pointer[error]
	onError func()
}

func newSyncResponseWriter(w io.Writer) *syncResponseWriter {
	return &syncResponseWriter{w: w}
}

const maxPooledRPCBufCap = 256 * 1024

var rpcRespBufPool = sync.Pool{
	New: func() any {
		buf := new(bytes.Buffer)
		buf.Grow(4096)
		return buf
	},
}

func (sw *syncResponseWriter) Write(v any) error {
	if err := sw.Err(); err != nil {
		return err
	}
	buf := rpcRespBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		if buf.Cap() <= maxPooledRPCBufCap {
			buf.Reset()
			rpcRespBufPool.Put(buf)
		}
		return sw.recordError(err)
	}
	data := buf.Bytes()

	sw.mu.Lock()
	if existing := sw.Err(); existing != nil {
		sw.mu.Unlock()
		if buf.Cap() <= maxPooledRPCBufCap {
			buf.Reset()
			rpcRespBufPool.Put(buf)
		}
		return existing
	}
	_, writeErr := sw.w.Write(data)
	if writeErr == nil {
		sw.mu.Unlock()
		if buf.Cap() <= maxPooledRPCBufCap {
			buf.Reset()
			rpcRespBufPool.Put(buf)
		}
		return nil
	}
	recorded, first := sw.recordErrorLocked(writeErr)
	onError := sw.onError
	sw.mu.Unlock()
	if buf.Cap() <= maxPooledRPCBufCap {
		buf.Reset()
		rpcRespBufPool.Put(buf)
	}
	if first && onError != nil {
		onError()
	}
	return recorded
}

func (sw *syncResponseWriter) recordError(err error) error {
	sw.mu.Lock()
	recorded, first := sw.recordErrorLocked(err)
	onError := sw.onError
	sw.mu.Unlock()
	if first && onError != nil {
		onError()
	}
	return recorded
}

func (sw *syncResponseWriter) recordErrorLocked(err error) (error, bool) {
	if existing := sw.Err(); existing != nil {
		return existing, false
	}
	e := err
	sw.errPtr.Store(&e)
	return err, true
}

func (sw *syncResponseWriter) Err() error {
	if p := sw.errPtr.Load(); p != nil {
		return *p
	}
	return nil
}

type rpcJobQueue struct {
	mu      sync.Mutex
	cond    *sync.Cond
	buf     []rpcJob
	head    int
	count   int
	closed  bool
	aborted bool
}

func stdioQueueCapacity(workers int) int {
	if workers < 1 {
		workers = defaultStdioWorkers
	}
	return max(64, workers*8)
}

func newRPCJobQueue(capacity int) *rpcJobQueue {
	if capacity < 1 {
		capacity = 64
	}
	q := &rpcJobQueue{
		buf: make([]rpcJob, capacity),
	}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *rpcJobQueue) TryPush(job rpcJob) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.aborted || q.count == len(q.buf) {
		return false
	}
	tail := (q.head + q.count) % len(q.buf)
	q.buf[tail] = job
	q.count++
	q.cond.Signal()
	return true
}

func (q *rpcJobQueue) Pop() (rpcJob, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for q.count == 0 && !q.closed && !q.aborted {
		q.cond.Wait()
	}
	if q.aborted || q.count == 0 {
		return rpcJob{}, false
	}
	job := q.buf[q.head]
	q.buf[q.head] = rpcJob{}
	q.head = (q.head + 1) % len(q.buf)
	q.count--
	return job, true
}

func (q *rpcJobQueue) Close() {
	q.mu.Lock()
	q.closed = true
	q.cond.Broadcast()
	q.mu.Unlock()
}

func (q *rpcJobQueue) Abort() {
	q.mu.Lock()
	if !q.aborted {
		q.aborted = true
		clear(q.buf)
		q.head = 0
		q.count = 0
		q.cond.Broadcast()
	}
	q.mu.Unlock()
}

var handleRPCJobHook func(job rpcJob)

func handleRPCJobSafe(job rpcJob) (resp *rpcResponse) {
	defer func() {
		if r := recover(); r != nil {
			if len(job.req.ID) == 0 {
				resp = nil
				return
			}
			resp = &rpcResponse{
				JSONRPC: "2.0",
				ID:      job.req.ID,
				Error: &rpcError{
					Code:    -32603,
					Message: fmt.Sprintf("internal error: %v", r),
				},
			}
		}
	}()
	if handleRPCJobHook != nil {
		handleRPCJobHook(job)
	}
	return handleRPCJob(job)
}

func serveStdio(r io.Reader, w io.Writer) error {
	return serveStdioWithWorkers(r, w, defaultStdioWorkers)
}

type rpcCancelParams struct {
	RequestID json.RawMessage `json:"requestId"`
	Reason    string          `json:"reason,omitempty"`
}

type rpcInflightRequest struct {
	ctx       context.Context
	cancel    context.CancelFunc
	cancelled atomic.Bool
}

type rpcCancelRegistry struct {
	mu       sync.Mutex
	inflight map[string]*rpcInflightRequest
}

func newRPCCancelRegistry() *rpcCancelRegistry {
	return &rpcCancelRegistry{
		inflight: make(map[string]*rpcInflightRequest),
	}
}

func canonicalRPCIDKey(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", false
		}
		return "s:" + s, true
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var num json.Number
	if err := dec.Decode(&num); err != nil || num == "" {
		return "", false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return "", false
	}
	return "n:" + string(num), true
}

func (r *rpcCancelRegistry) Start(parent context.Context, rawID json.RawMessage) (string, *rpcInflightRequest) {
	ctx, cancel := context.WithCancel(parent)
	entry := &rpcInflightRequest{ctx: ctx, cancel: cancel}
	key, ok := canonicalRPCIDKey(rawID)
	if !ok {
		return "", entry
	}
	r.mu.Lock()
	r.inflight[key] = entry
	r.mu.Unlock()
	return key, entry
}

func (r *rpcCancelRegistry) Cancel(rawID json.RawMessage) bool {
	key, ok := canonicalRPCIDKey(rawID)
	if !ok {
		return false
	}
	r.mu.Lock()
	entry := r.inflight[key]
	r.mu.Unlock()
	if entry == nil {
		return false
	}
	entry.cancelled.Store(true)
	entry.cancel()
	return true
}

func (r *rpcCancelRegistry) Finish(key string, entry *rpcInflightRequest) {
	if entry == nil {
		return
	}
	if key != "" {
		r.mu.Lock()
		if r.inflight[key] == entry {
			delete(r.inflight, key)
		}
		r.mu.Unlock()
	}
	entry.cancel()
}

func serveStdioWithWorkers(r io.Reader, w io.Writer, workers int) error {
	if workers < 1 {
		workers = defaultStdioWorkers
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	queue := newRPCJobQueue(stdioQueueCapacity(workers))
	serverCtx, serverCancel := context.WithCancel(context.Background())
	defer serverCancel()
	cancelReg := newRPCCancelRegistry()

	sw := newSyncResponseWriter(w)
	sw.onError = func() {
		serverCancel()
		queue.Abort()
	}

	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				job, ok := queue.Pop()
				if !ok {
					return
				}
				if sw.Err() != nil {
					cancelReg.Finish(job.cancelKey, job.inflight)
					queue.Abort()
					return
				}
				if job.inflight != nil && job.inflight.cancelled.Load() {
					cancelReg.Finish(job.cancelKey, job.inflight)
					continue
				}
				resp := handleRPCJobSafe(job)
				cancelled := job.inflight != nil && job.inflight.cancelled.Load()
				cancelReg.Finish(job.cancelKey, job.inflight)
				if cancelled || resp == nil {
					continue
				}
				if err := sw.Write(resp); err != nil {
					return
				}
			}
		}()
	}

	for sw.Err() == nil && scanner.Scan() {
		if sw.Err() != nil {
			break
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		if line[0] != '{' && json.Valid(line) {
			if writeErr := sw.Write(&rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32600, Message: "invalid request: expected JSON-RPC request object"},
			}); writeErr != nil {
				break
			}
			continue
		}
		job, dispatch, err := decodeRPCJob(line)
		if err != nil {
			if writeErr := sw.Write(&rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32700, Message: "parse error: " + err.Error()},
			}); writeErr != nil {
				break
			}
			continue
		}
		if len(job.req.ID) == 0 && job.req.JSONRPC == "2.0" && job.req.Method == "notifications/cancelled" {
			if len(job.req.Params) > 0 {
				var cp rpcCancelParams
				if json.Unmarshal(job.req.Params, &cp) == nil {
					cancelReg.Cancel(cp.RequestID)
				}
			}
			continue
		}
		if dispatch && len(job.req.ID) > 0 && job.req.JSONRPC == "2.0" && job.req.Method != "" {
			key, entry := cancelReg.Start(serverCtx, job.req.ID)
			job.ctx = entry.ctx
			job.inflight = entry
			job.cancelKey = key
			if !queue.TryPush(job) {
				cancelReg.Finish(key, entry)
				if sw.Err() != nil {
					break
				}
				if writeErr := sw.Write(&rpcResponse{
					JSONRPC: "2.0",
					ID:      job.req.ID,
					Error:   &rpcError{Code: -32000, Message: "server busy: worker queue full"},
				}); writeErr != nil {
					break
				}
			}
			continue
		}
		if resp := handleRPCJobSafe(job); resp != nil {
			if err := sw.Write(resp); err != nil {
				break
			}
		}
	}

	if sw.Err() != nil {
		serverCancel()
		queue.Abort()
	} else {
		queue.Close()
	}
	wg.Wait()
	if err := sw.Err(); err != nil {
		return err
	}
	return scanner.Err()
}
