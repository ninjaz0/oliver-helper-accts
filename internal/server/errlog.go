package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ninjaz0/oliver-helper-accts/internal/report"
	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

type ErrorRecorder struct {
	st      *store.Store
	queue   chan store.ServerError
	done    chan struct{}
	dropped atomic.Uint64
	mu      sync.RWMutex
	closed  bool
}

func newErrorRecorder(st *store.Store) *ErrorRecorder {
	e := &ErrorRecorder{st: st, queue: make(chan store.ServerError, 256), done: make(chan struct{})}
	go e.run()
	return e
}

func (e *ErrorRecorder) run() {
	defer close(e.done)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	batch := map[string]store.ServerError{}
	flush := func() {
		if len(batch) == 0 {
			return
		}
		rows := make([]store.ServerError, 0, len(batch))
		for _, row := range batch {
			rows = append(rows, row)
		}
		if err := e.st.UpsertServerErrors(rows); err != nil {
			log.Printf("记录服务端错误失败：%s", report.Diagnostic(err.Error()))
		}
		clear(batch)
	}
	for {
		select {
		case row, ok := <-e.queue:
			if !ok {
				flush()
				return
			}
			if prev, ok := batch[row.Fingerprint]; ok {
				row.Count += prev.Count
				row.FirstSeen = prev.FirstSeen
			}
			batch[row.Fingerprint] = row
			if len(batch) >= 256 {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

func (e *ErrorRecorder) Close() {
	e.mu.Lock()
	if !e.closed {
		e.closed = true
		close(e.queue)
	}
	e.mu.Unlock()
	<-e.done
}

func (e *ErrorRecorder) Record(_ context.Context, level, component, msg string, kv map[string]string) {
	e.enqueue(level, component, msg, "", kv)
}

// ReportProblem puts a failure outside of any request on the administrator's
// error list.
func (s *Server) ReportProblem(component, msg string) {
	s.errors.Record(context.Background(), "error", component, msg, nil)
}

func (e *ErrorRecorder) RecordPanic(component string, v any, stack []byte, kv map[string]string) {
	e.enqueue("panic", component, fmt.Sprint(v), string(stack), kv)
}

func (e *ErrorRecorder) RecoverGo(component string) {
	if v := recover(); v != nil {
		e.RecordPanic(component, v, debug.Stack(), nil)
		e.Close()
		panic(v)
	}
}

func (e *ErrorRecorder) enqueue(level, component, msg, stack string, kv map[string]string) {
	if e == nil {
		return
	}
	if level != "panic" {
		level = "error" // the table has no other, and refuses the whole batch
	}
	now := e.st.Now().Unix()
	msg = report.Limit(report.Diagnostic(msg), 2000)
	stack = report.Bytes(report.Diagnostic(stack), 32<<10)
	fields := map[string]string{}
	for _, k := range []string{"path", "method", "status", "accountId", "tenantId", "deviceId"} {
		if v := kv[k]; v != "" {
			fields[k] = report.Limit(report.Diagnostic(v), 512)
		}
	}
	raw, _ := json.Marshal(fields)
	row := store.ServerError{Fingerprint: fingerprint(component+"|"+level, msg, stack), Component: component, Level: level, Message: msg, Stack: stack, Context: string(raw), Count: 1, FirstSeen: now, LastSeen: now}
	e.mu.RLock()
	defer e.mu.RUnlock()
	if !e.closed {
		select {
		case e.queue <- row:
		default:
			e.dropped.Add(1)
		}
	}
}

type responseStatus struct {
	http.ResponseWriter
	code int
	msg  string
}

func (w *responseStatus) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *responseStatus) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *responseStatus) Write(p []byte) (int, error) {
	if w.code == 0 {
		w.code = 200
	}
	return w.ResponseWriter.Write(p)
}

func (s *Server) serveRecorded(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	rw := &responseStatus{ResponseWriter: w}
	defer func() {
		v := recover()
		if v == nil && rw.code < 500 {
			return
		}
		path := r.URL.Path
		if r.Pattern != "" {
			_, p, ok := strings.Cut(r.Pattern, " ")
			if ok {
				path = p
			}
		}
		fields := map[string]string{"method": r.Method, "path": path, "status": strconv.Itoa(rw.code)}
		if v != nil {
			if v == http.ErrAbortHandler {
				panic(v)
			}
			stack := debug.Stack()
			// The recorder queue is lossy, so keep the panic on stderr like net/http did.
			log.Printf("http: panic serving %s %s: %s\n%s", r.Method, report.Diagnostic(path), report.Diagnostic(fmt.Sprint(v)), report.Diagnostic(string(stack)))
			fields["status"] = "500"
			s.errors.RecordPanic("http", v, stack, fields)
			if rw.code != 0 {
				// Part of the response is already out; abort the connection so the
				// client sees a failure instead of a cleanly truncated body.
				panic(http.ErrAbortHandler)
			}
			writeErr(w, 500, "服务器内部错误")
			return
		}
		if rw.msg == "" {
			rw.msg = http.StatusText(rw.code)
		}
		s.errors.Record(r.Context(), "error", "http", rw.msg, fields)
	}()
	next(rw, r)
}
