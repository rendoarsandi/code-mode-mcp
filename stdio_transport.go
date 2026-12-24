package main

import (
	"bufio"
	"bytes"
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

func (sw *syncResponseWriter) Write(v any) error {
	if err := sw.Err(); err != nil {
		return err
	}
	data, err := json.Marshal(v)
	if err != nil {
		return sw.recordError(err)
	}
	data = append(data, '\n')

	sw.mu.Lock()
	if existing := sw.Err(); existing != nil {
		sw.mu.Unlock()
		return existing
	}
	_, writeErr := sw.w.Write(data)
	if writeErr == nil {
		sw.mu.Unlock()
		return nil
	}
	recorded, first := sw.recordErrorLocked(writeErr)
	onError := sw.onError
	sw.mu.Unlock()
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

func serveStdioWithWorkers(r io.Reader, w io.Writer, workers int) error {
	if workers < 1 {
		workers = defaultStdioWorkers
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	queue := newRPCJobQueue(stdioQueueCapacity(workers))
	sw := newSyncResponseWriter(w)
	sw.onError = queue.Abort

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
					queue.Abort()
					return
				}
				if resp := handleRPCJobSafe(job); resp != nil {
					if err := sw.Write(resp); err != nil {
						return
					}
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
		job, dispatch, err := decodeRPCJob(line)
		if err != nil {
			if writeErr := sw.Write(&rpcResponse{
				JSONRPC: "2.0",
				Error:   &rpcError{Code: -32700, Message: "parse error: " + err.Error()},
			}); writeErr != nil {
				break
			}
			continue
		}
		if dispatch {
			if !queue.TryPush(job) {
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
