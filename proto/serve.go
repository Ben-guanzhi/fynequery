package proto

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sync"

	"github.com/Ben-guanzhi/dbcore"
)

// Handler implements the plugin side of the protocol. Each method returns a
// JSON-marshalable result or an error; Serve encodes either into a Response.
type Handler interface {
	Meta() MetaResult
	Open(p ConnectParams) (OpenResult, error)
	Close(p CloseParams) error
	Tables(p TablesParams) (TablesResult, error)
	Columns(p ColumnsParams) (ColumnsResult, error)
	Query(p QueryParams) (QueryResult, error)
	Browse(p BrowseParams) (QueryResult, error)
	CreateDatabase(p CreateDBParams) error

	// The four DML methods mirror the editable-grid path of the built-in
	// driver. Update/Insert/Delete apply a single row op; ApplyBatch applies
	// a whole commit atomically. They are additive (see messages.go).
	Update(p DMLSingleParams) (DMLResult, error)
	Insert(p DMLSingleParams) (DMLResult, error)
	Delete(p DMLSingleParams) (DMLResult, error)
	ApplyBatch(p DMLBatchParams) (DMLResult, error)

	// Begin/Commit/Rollback drive a manual transaction on a connection. They
	// are additive (see messages.go).
	Begin(p TxParams) error
	Commit(p TxParams) error
	Rollback(p TxParams) error

	// QueryStream streams a statement's result in batches via emit and returns
	// the aggregate (rows affected / duration) sent as the terminal frame. It
	// is additive (see messages.go).
	QueryStream(p QueryStreamParams, emit func(StreamFrame) error) (QueryResult, error)

	// Metrics returns a curated set of read-only server metrics. Additive (see
	// messages.go).
	Metrics(p MetricsParams) (MetricsResult, error)

	// Cancel stops every statement currently running on one connection: the
	// plugin cancels the context those statements run under, and database/sql
	// aborts them. It is served while a Query/QueryStream on the same
	// connection is still in flight — each request runs in its own goroutine —
	// so the editor's Cancel button reaches a running statement. Returns an
	// error when the connection has nothing in flight or predates the method.
	// Additive (see messages.go).
	Cancel(p CancelParams) error
}

var stdoutMu sync.Mutex

// maxConcurrentFrames bounds how many request frames one plugin process works
// on at a time. The host gates its own sends (callGate, 8), so this is a
// defence-in-depth ceiling for the process rather than the primary limit.
const maxConcurrentFrames = 32

// writeLine marshals v and writes it as one line to w.
func writeLine(w io.Writer, v interface{}) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	stdoutMu.Lock()
	defer stdoutMu.Unlock()
	if _, err := w.Write(append(b, '\n')); err != nil {
		return err
	}
	return nil
}

// Serve writes the startup banner and then serves requests read from stdin
// until EOF (the host closed stdin).
func Serve(h Handler, banner Banner) error {
	return serve(h, banner, os.Stdin, os.Stdout)
}

// serve is the testable core of Serve: requests from r, responses to w.
func serve(h Handler, banner Banner, r io.Reader, w io.Writer) error {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	if err := writeLine(w, banner); err != nil {
		return fmt.Errorf("write banner: %w", err)
	}

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024) // SQL can be large
	// Bound the work started per frame. The host already gates what it sends
	// (callGate, 8 in flight), but that bound lives in the caller: a second
	// host, a restarted host that lost its accounting, or a future transport
	// could hand this process an unbounded burst, and every frame would start
	// its own goroutine. The semaphore makes the bound the plugin's own
	// property — the reader blocks instead of spawning, so memory and
	// connection pressure stay flat.
	inflight := make(chan struct{}, maxConcurrentFrames)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var req Request
		if err := json.Unmarshal(line, &req); err != nil {
			// A malformed line cannot be matched to an id; skip it.
			log.Printf("bad request line: %v", err)
			continue
		}
		inflight <- struct{}{}
		go func(req Request) {
			defer func() { <-inflight }()
			res := Response{ID: req.ID}
			if req.Method == MethodQueryStream {
				serveStream(h, req, w)
				return
			}
			result, err := dispatchSafe(h, req)
			if err != nil {
				res.Error = err.Error()
				res.Code = errorCode(err)
			} else {
				b, jerr := json.Marshal(result)
				if jerr != nil {
					res.Error = fmt.Sprintf("marshal result: %v", jerr)
				} else {
					res.Result = b
				}
			}
			if werr := writeLine(w, res); werr != nil {
				log.Printf("write response: %v", werr)
				os.Exit(1)
			}
		}(req)
	}
	// A frame past the scanner's cap ends the read loop: the oversized line is
	// unrecoverable (the scanner has already consumed it). Returning nil makes
	// Serve() exit with code 0 — a clean shutdown, NOT a process that stays
	// up: the already-dispatched goroutines die with it, and the host's lazy
	// ensure() relaunches the plugin on the next call. Naming the cap in the
	// log keeps it from reading like a transport failure (SEC-01).
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			log.Printf("plugin protocol: a request line exceeded the 16MB frame cap; exiting cleanly (the host relaunches on next use)")
			return nil
		}
		return err
	}
	return nil
}

// dispatchSafe isolates handler panics: a panicking method surfaces as an
// error response for that one request instead of killing the plugin process
// (the host would otherwise see a broken pipe on every later call too).
func dispatchSafe(h Handler, req Request) (result interface{}, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("plugin panic: %v", r)
		}
	}()
	return dispatch(h, req)
}

// call unmarshals params into P and invokes fn. The unmarshal-and-call shape
// was duplicated once per method in dispatch's switch; the table below keeps
// each method a single line instead.
func call[P any, R any](h Handler, params json.RawMessage, fn func(P) (R, error)) (any, error) {
	var q P
	if len(params) > 0 {
		if err := json.Unmarshal(params, &q); err != nil {
			return nil, fmt.Errorf("bad params: %w", err)
		}
	}
	return fn(q)
}

// callVoid is call for methods that return only an error.
func callVoid[P any](h Handler, params json.RawMessage, fn func(P) error) (any, error) {
	var q P
	if len(params) > 0 {
		if err := json.Unmarshal(params, &q); err != nil {
			return nil, fmt.Errorf("bad params: %w", err)
		}
	}
	return struct{}{}, fn(q)
}

// dispatchTable maps one protocol method to its handler. Add a row here when
// the Handler interface grows a method.
var dispatchTable = map[string]func(Handler, json.RawMessage) (any, error){
	MethodMeta:       func(h Handler, _ json.RawMessage) (any, error) { return h.Meta(), nil },
	MethodOpen:       func(h Handler, p json.RawMessage) (any, error) { return call(h, p, h.Open) },
	MethodClose:      func(h Handler, p json.RawMessage) (any, error) { return callVoid(h, p, h.Close) },
	MethodTables:     func(h Handler, p json.RawMessage) (any, error) { return call(h, p, h.Tables) },
	MethodColumns:    func(h Handler, p json.RawMessage) (any, error) { return call(h, p, h.Columns) },
	MethodQuery:      func(h Handler, p json.RawMessage) (any, error) { return call(h, p, h.Query) },
	MethodBrowse:     func(h Handler, p json.RawMessage) (any, error) { return call(h, p, h.Browse) },
	MethodBrowsePage: func(h Handler, p json.RawMessage) (any, error) { return call(h, p, h.Browse) },
	MethodCreateDB:   func(h Handler, p json.RawMessage) (any, error) { return callVoid(h, p, h.CreateDatabase) },
	MethodUpdate:     func(h Handler, p json.RawMessage) (any, error) { return call(h, p, h.Update) },
	MethodInsert:     func(h Handler, p json.RawMessage) (any, error) { return call(h, p, h.Insert) },
	MethodDelete:     func(h Handler, p json.RawMessage) (any, error) { return call(h, p, h.Delete) },
	MethodApplyBatch: func(h Handler, p json.RawMessage) (any, error) { return call(h, p, h.ApplyBatch) },
	MethodBegin:      func(h Handler, p json.RawMessage) (any, error) { return callVoid(h, p, h.Begin) },
	MethodCommit:     func(h Handler, p json.RawMessage) (any, error) { return callVoid(h, p, h.Commit) },
	MethodRollback:   func(h Handler, p json.RawMessage) (any, error) { return callVoid(h, p, h.Rollback) },
	MethodMetrics:    func(h Handler, p json.RawMessage) (any, error) { return call(h, p, h.Metrics) },
	MethodCancel:     func(h Handler, p json.RawMessage) (any, error) { return callVoid(h, p, h.Cancel) },
}

// optionalDispatchTable holds methods not on the base Handler interface so
// older custom handlers (and fake handlers in tests) compile unchanged and
// answer ERR_NOT_SUPPORTED when they do not implement the optional interface.
type MetaSlotHandler interface {
	OpenMetaSlot(p OpenMetaSlotParams) (OpenResult, error)
	CloseMetaSlot(p CloseMetaSlotParams) error
}

func init() {
	dispatchTable[MethodOpenMetaSlot] = func(h Handler, p json.RawMessage) (any, error) {
		ms, ok := h.(MetaSlotHandler)
		if !ok {
			return nil, fmt.Errorf("%w: %s (openMetaSlot unsupported by handler)", dbcore.ErrNotSupported, errUnknownMethod)
		}
		return call(h, p, ms.OpenMetaSlot)
	}
	dispatchTable[MethodCloseMetaSlot] = func(h Handler, p json.RawMessage) (any, error) {
		ms, ok := h.(MetaSlotHandler)
		if !ok {
			return nil, fmt.Errorf("%w: %s (closeMetaSlot unsupported by handler)", dbcore.ErrNotSupported, errUnknownMethod)
		}
		return callVoid(h, p, ms.CloseMetaSlot)
	}
}

// errUnknownMethod marks a method name this binary does not serve, so
// errorCode can tag it ERR_NOT_SUPPORTED on the wire while the message keeps
// the "unknown method" wording older hosts and fallback loops look for.
var errUnknownMethod = errors.New("unknown method")

func dispatch(h Handler, req Request) (interface{}, error) {
	if fn, ok := dispatchTable[req.Method]; ok {
		return fn(h, req.Params)
	}
	return nil, fmt.Errorf("%w %q", errUnknownMethod, req.Method)
}

// errorCode maps handler and dispatch errors onto dbcore's stable wire codes.
func errorCode(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, dbcore.ErrNotSupported) || errors.Is(err, errUnknownMethod) {
		return dbcore.ErrCodeNotSupported
	}
	return ""
}

// serveStream runs a MethodQueryStream request: it writes one Response frame
// per batch the handler emits, then a terminal frame (Response.Done) carrying
// the aggregate result or the error.
func serveStream(h Handler, req Request, w io.Writer) {
	var p QueryStreamParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		_ = writeLine(w, Response{ID: req.ID, Error: fmt.Sprintf("bad params: %v", err), Done: true})
		return
	}
	emit := func(f StreamFrame) error {
		b, err := json.Marshal(f)
		if err != nil {
			return err
		}
		return writeLine(w, Response{ID: req.ID, Result: b})
	}
	final, err := queryStreamSafe(h, p, emit)
	if err != nil {
		_ = writeLine(w, Response{ID: req.ID, Error: err.Error(), Code: errorCode(err), Done: true})
		return
	}
	b, err := json.Marshal(final)
	if err != nil {
		_ = writeLine(w, Response{ID: req.ID, Error: fmt.Sprintf("marshal result: %v", err), Done: true})
		return
	}
	_ = writeLine(w, Response{ID: req.ID, Result: b, Done: true})
}

// queryStreamSafe runs a streaming handler with the same panic isolation as
// dispatchSafe: the panic becomes the terminal error frame, the process lives.
func queryStreamSafe(h Handler, p QueryStreamParams, emit func(StreamFrame) error) (final QueryResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("plugin panic: %v", r)
		}
	}()
	return h.QueryStream(p, emit)
}
