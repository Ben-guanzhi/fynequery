package proto

// Round-trip test of the serve loop over in-memory pipes: a client writes
// request lines and reads responses exactly like the host does.

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/Ben-guanzhi/dbcore"
)

type testHandler struct{}

func (testHandler) Meta() MetaResult {
	return MetaResult{Code: "t", Name: "TestDB", Version: "1", DefaultPort: "1"}
}

func (testHandler) Open(p ConnectParams) (OpenResult, error) {
	if p.Host == "fail" {
		return OpenResult{}, errors.New("dial refused")
	}
	return OpenResult{ConnID: "c1", Server: "TestDB 9"}, nil
}

func (testHandler) Close(p CloseParams) error {
	if p.ConnID != "c1" {
		return errors.New("unknown conn")
	}
	return nil
}

func (testHandler) Tables(p TablesParams) (TablesResult, error) {
	if p.ConnID != "c1" {
		return TablesResult{}, errors.New("unknown conn")
	}
	return TablesResult{Objects: []ObjectInfo{{Name: "a", Kind: "table", Rows: 3, ApproxRows: true}}}, nil
}

func (testHandler) Columns(p ColumnsParams) (ColumnsResult, error) {
	return ColumnsResult{Columns: []ColumnInfo{{Name: "id", Type: "int", Key: "PK"}, {Name: "v", Type: "text", Nullable: true}}}, nil
}

func (testHandler) Query(p QueryParams) (QueryResult, error) {
	return QueryResult{
		Columns: []ColumnInfo{{Name: "id"}},
		Rows:    [][]CellPayload{{TextCell("1")}, {NullCell()}, {TextCell("3")}},
	}, nil
}

func (testHandler) Browse(p BrowseParams) (QueryResult, error) {
	return QueryResult{Columns: []ColumnInfo{{Name: "id"}}, Rows: [][]CellPayload{{TextCell("1")}}}, nil
}

func (testHandler) CreateDatabase(p CreateDBParams) error {
	if p.Name == "fail" {
		return errors.New("create refused")
	}
	return nil
}

func (testHandler) Update(p DMLSingleParams) (DMLResult, error) {
	return DMLResult{}, nil
}

func (testHandler) Insert(p DMLSingleParams) (DMLResult, error) {
	return DMLResult{}, nil
}

func (testHandler) Delete(p DMLSingleParams) (DMLResult, error) {
	return DMLResult{}, nil
}

func (testHandler) ApplyBatch(p DMLBatchParams) (DMLResult, error) {
	return DMLResult{}, nil
}

func (testHandler) Begin(p TxParams) error    { return nil }
func (testHandler) Commit(p TxParams) error   { return nil }
func (testHandler) Rollback(p TxParams) error { return nil }

func (testHandler) QueryStream(p QueryStreamParams, emit func(StreamFrame) error) (QueryResult, error) {
	return QueryResult{}, nil
}

func (testHandler) Cancel(p CancelParams) error {
	if p.ConnID == "" {
		return errors.New("no active query on connection \"\"")
	}
	return nil
}

func (testHandler) Metrics(p MetricsParams) (MetricsResult, error) {
	return MetricsResult{Metrics: []Metric{{Label: "Uptime", Value: "1h"}}}, nil
}

// unsupportedHandler returns dbcore.ErrNotSupported from a handler method so
// the serve loop's wire-code encoding can be pinned.
type unsupportedHandler struct{ testHandler }

func (unsupportedHandler) Metrics(MetricsParams) (MetricsResult, error) {
	return MetricsResult{}, fmt.Errorf("metrics disabled: %w", dbcore.ErrNotSupported)
}

// client is the host side of the pipe pair.
type client struct {
	w   io.Writer
	r   *bufio.Reader
	err error
}

func (c *client) call(id int64, method string, params interface{}) (Response, error) {
	raw, _ := json.Marshal(params)
	req, _ := json.Marshal(Request{ID: id, Method: method, Params: raw})
	if _, err := c.w.Write(append(req, '\n')); err != nil {
		return Response{}, err
	}
	line, err := c.r.ReadString('\n')
	if err != nil {
		return Response{}, err
	}
	var resp Response
	return resp, json.Unmarshal([]byte(line), &resp)
}

func TestServeRoundTrip(t *testing.T) {
	// host -> plugin (requests) and plugin -> host (responses)
	reqR, reqW := io.Pipe()
	respR, respW := io.Pipe()

	go func() { _ = serve(testHandler{}, Banner{Proto: ProtocolName, Version: 1}, reqR, respW) }()

	c := &client{w: reqW, r: bufio.NewReader(respR)}

	// banner
	c.r.ReadString('\n') // consume banner line
	resp, err := c.call(1, MethodMeta, nil)
	if err != nil || resp.ID != 1 || resp.Error != "" {
		t.Fatalf("meta: resp=%+v err=%v", resp, err)
	}
	var meta MetaResult
	if err := json.Unmarshal(resp.Result, &meta); err != nil || meta.Code != "t" {
		t.Fatalf("meta result: %+v err=%v", meta, err)
	}

	resp, err = c.call(2, MethodOpen, ConnectParams{Host: "fail"})
	if err != nil || resp.Error == "" || !strings.Contains(resp.Error, "dial refused") {
		t.Fatalf("open failure: resp=%+v err=%v", resp, err)
	}

	resp, err = c.call(3, MethodOpen, ConnectParams{Host: "ok"})
	if err != nil || resp.Error != "" {
		t.Fatalf("open: resp=%+v err=%v", resp, err)
	}
	var open OpenResult
	_ = json.Unmarshal(resp.Result, &open)

	resp, err = c.call(4, MethodTables, TablesParams{ConnID: open.ConnID})
	if err != nil || resp.Error != "" {
		t.Fatalf("tables: resp=%+v err=%v", resp, err)
	}
	var tables TablesResult
	_ = json.Unmarshal(resp.Result, &tables)
	if len(tables.Objects) != 1 || tables.Objects[0].Name != "a" {
		t.Fatalf("tables result: %+v", tables)
	}

	resp, err = c.call(5, MethodQuery, QueryParams{ConnID: open.ConnID, SQL: "SELECT 1"})
	if err != nil || resp.Error != "" {
		t.Fatalf("query: resp=%+v err=%v", resp, err)
	}
	var qr QueryResult
	_ = json.Unmarshal(resp.Result, &qr)
	// The NULL cell must survive the round trip as a NULL, not as an empty
	// string: the two are different values.
	if len(qr.Rows) != 3 || qr.Rows[1][0].Kind != "null" {
		t.Fatalf("query result rows (NULL round trip): %+v", qr.Rows)
	}

	resp, err = c.call(6, MethodClose, CloseParams{ConnID: "bogus"})
	if err != nil || resp.Error == "" {
		t.Fatalf("close bogus: resp=%+v err=%v", resp, err)
	}
}

// streamTestHandler emits a fixed set of frames for MethodQueryStream.
type streamTestHandler struct{}

func (streamTestHandler) Meta() MetaResult { return MetaResult{Code: "s"} }
func (streamTestHandler) Open(ConnectParams) (OpenResult, error) {
	return OpenResult{ConnID: "c1"}, nil
}
func (streamTestHandler) Close(CloseParams) error                      { return nil }
func (streamTestHandler) Tables(TablesParams) (TablesResult, error)    { return TablesResult{}, nil }
func (streamTestHandler) Columns(ColumnsParams) (ColumnsResult, error) { return ColumnsResult{}, nil }
func (streamTestHandler) Query(QueryParams) (QueryResult, error)       { return QueryResult{}, nil }
func (streamTestHandler) Browse(BrowseParams) (QueryResult, error)     { return QueryResult{}, nil }
func (streamTestHandler) CreateDatabase(CreateDBParams) error          { return nil }
func (streamTestHandler) Update(DMLSingleParams) (DMLResult, error)    { return DMLResult{}, nil }
func (streamTestHandler) Insert(DMLSingleParams) (DMLResult, error)    { return DMLResult{}, nil }
func (streamTestHandler) Delete(DMLSingleParams) (DMLResult, error)    { return DMLResult{}, nil }
func (streamTestHandler) ApplyBatch(DMLBatchParams) (DMLResult, error) { return DMLResult{}, nil }
func (streamTestHandler) Begin(TxParams) error                         { return nil }
func (streamTestHandler) Commit(TxParams) error                        { return nil }
func (streamTestHandler) Rollback(TxParams) error                      { return nil }
func (streamTestHandler) Metrics(MetricsParams) (MetricsResult, error) { return MetricsResult{}, nil }
func (streamTestHandler) Cancel(CancelParams) error                    { return nil }

func (streamTestHandler) QueryStream(p QueryStreamParams, emit func(StreamFrame) error) (QueryResult, error) {
	if p.SQL == "boom" {
		// Emit one frame, then fail: the host must see the error as terminal.
		_ = emit(StreamFrame{Columns: []ColumnInfo{{Name: "n"}}, Rows: [][]CellPayload{{TextCell("1")}}})
		return QueryResult{}, errors.New("stream blew up")
	}
	if err := emit(StreamFrame{Columns: []ColumnInfo{{Name: "n"}}, Rows: [][]CellPayload{{TextCell("1")}, {TextCell("2")}}}); err != nil {
		return QueryResult{}, err
	}
	if err := emit(StreamFrame{Rows: [][]CellPayload{{TextCell("3")}}}); err != nil {
		return QueryResult{}, err
	}
	return QueryResult{RowsAffected: 0, DurationMS: 7}, nil
}

func TestServeStreamRoundTrip(t *testing.T) {
	reqR, reqW := io.Pipe()
	respR, respW := io.Pipe()
	go func() { _ = serve(streamTestHandler{}, Banner{Proto: ProtocolName, Version: 1}, reqR, respW) }()

	c := &client{w: reqW, r: bufio.NewReader(respR)}
	c.r.ReadString('\n') // banner

	// Send the streaming request, then read frames until the terminal one.
	raw, _ := json.Marshal(QueryStreamParams{ConnID: "c1", SQL: "SELECT n", Batch: 2})
	req, _ := json.Marshal(Request{ID: 42, Method: MethodQueryStream, Params: raw})
	if _, err := c.w.Write(append(req, '\n')); err != nil {
		t.Fatal(err)
	}

	var gotRows []string
	var cols []ColumnInfo
	var final QueryResult
	frames := 0
	for {
		line, err := c.r.ReadString('\n')
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		var resp Response
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("unmarshal frame: %v", err)
		}
		if resp.ID != 42 {
			t.Fatalf("frame id = %d, want 42", resp.ID)
		}
		var f StreamFrame
		_ = json.Unmarshal(resp.Result, &f)
		if len(f.Columns) > 0 {
			cols = f.Columns
		}
		for _, r := range f.Rows {
			gotRows = append(gotRows, r[0].Text)
		}
		frames++
		if resp.Done {
			final = QueryResult{RowsAffected: f.RowsAffected, DurationMS: f.DurationMS}
			if resp.Error != "" {
				t.Fatalf("terminal frame carried error: %s", resp.Error)
			}
			break
		}
	}
	if frames != 3 {
		t.Fatalf("got %d frames, want 3", frames)
	}
	if len(cols) != 1 || cols[0].Name != "n" {
		t.Fatalf("columns = %+v", cols)
	}
	if strings.Join(gotRows, ",") != "1,2,3" {
		t.Fatalf("rows = %v", gotRows)
	}
	if final.DurationMS != 7 {
		t.Fatalf("terminal duration = %d, want 7", final.DurationMS)
	}

	// An error mid-stream surfaces on the terminal frame.
	raw, _ = json.Marshal(QueryStreamParams{ConnID: "c1", SQL: "boom", Batch: 2})
	req, _ = json.Marshal(Request{ID: 43, Method: MethodQueryStream, Params: raw})
	if _, err := c.w.Write(append(req, '\n')); err != nil {
		t.Fatal(err)
	}
	sawErr := false
	for {
		line, err := c.r.ReadString('\n')
		if err != nil {
			t.Fatalf("read err frame: %v", err)
		}
		var resp Response
		_ = json.Unmarshal([]byte(line), &resp)
		if resp.Done {
			sawErr = strings.Contains(resp.Error, "stream blew up")
			break
		}
	}
	if !sawErr {
		t.Fatal("expected the mid-stream error on the terminal frame")
	}
}

// panicHandler blows up on Query and mid-stream on QueryStream: the host must
// see "plugin panic" error responses and the serve loop must keep serving
// afterwards (a panicking handler must not kill the plugin process).
type panicHandler struct{ testHandler }

func (panicHandler) Query(QueryParams) (QueryResult, error) {
	panic("query exploded")
}

func (panicHandler) QueryStream(p QueryStreamParams, emit func(StreamFrame) error) (QueryResult, error) {
	_ = emit(StreamFrame{Columns: []ColumnInfo{{Name: "n"}}, Rows: [][]CellPayload{{TextCell("1")}}})
	panic("stream exploded")
}

func TestServeSurvivesHandlerPanic(t *testing.T) {
	reqR, reqW := io.Pipe()
	respR, respW := io.Pipe()
	go func() { _ = serve(panicHandler{}, Banner{Proto: ProtocolName, Version: 1}, reqR, respW) }()

	c := &client{w: reqW, r: bufio.NewReader(respR)}
	c.r.ReadString('\n') // banner

	resp, err := c.call(1, MethodQuery, QueryParams{ConnID: "c1", SQL: "SELECT 1"})
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if !strings.Contains(resp.Error, "plugin panic") || !strings.Contains(resp.Error, "query exploded") {
		t.Fatalf("expected the panic surfaced as an error response, got %+v", resp)
	}

	// The stream variant surfaces the panic on the terminal frame, after any
	// frames already emitted.
	raw, _ := json.Marshal(QueryStreamParams{ConnID: "c1", SQL: "SELECT n", Batch: 2})
	req, _ := json.Marshal(Request{ID: 2, Method: MethodQueryStream, Params: raw})
	if _, err := c.w.Write(append(req, '\n')); err != nil {
		t.Fatal(err)
	}
	sawFrame, sawPanic := false, false
	for {
		line, err := c.r.ReadString('\n')
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		var resp Response
		_ = json.Unmarshal([]byte(line), &resp)
		if resp.ID != 2 {
			continue
		}
		if !resp.Done {
			sawFrame = true
			continue
		}
		sawPanic = strings.Contains(resp.Error, "plugin panic")
		break
	}
	if !sawFrame || !sawPanic {
		t.Fatalf("stream panic not surfaced: frameSeen=%v panicSeen=%v", sawFrame, sawPanic)
	}

	// The process lives: a later request still answers.
	resp, err = c.call(3, MethodMeta, nil)
	if err != nil || resp.Error != "" {
		t.Fatalf("meta after panic: resp=%+v err=%v", resp, err)
	}
}

// TestServeCancelRoundTrip pins the cancel method's wire contract: it is
// dispatched like any other call, the handler's error comes back as the
// response error, and success carries no error.
func TestServeCancelRoundTrip(t *testing.T) {
	reqR, reqW := io.Pipe()
	respR, respW := io.Pipe()
	go func() { _ = serve(testHandler{}, Banner{Proto: ProtocolName, Version: 1}, reqR, respW) }()

	c := &client{w: reqW, r: bufio.NewReader(respR)}
	c.r.ReadString('\n') // banner

	raw, _ := json.Marshal(CancelParams{ConnID: "c1"})
	resp, err := c.call(11, MethodCancel, json.RawMessage(raw))
	if err != nil || resp.Error != "" {
		t.Fatalf("cancel c1: resp=%+v err=%v", resp, err)
	}

	raw, _ = json.Marshal(CancelParams{ConnID: ""})
	resp, err = c.call(12, MethodCancel, json.RawMessage(raw))
	if err != nil || !strings.Contains(resp.Error, "no active query") {
		t.Fatalf("cancel empty: resp=%+v err=%v", resp, err)
	}
}

// TestServeEncodesNotSupportedCodes pins both halves of errorCode on the wire:
// an unknown method name and a handler returning dbcore.ErrNotSupported both
// set Code = ERR_NOT_SUPPORTED, and the unknown-method message keeps the
// "unknown method" substring legacy hosts match for method fallback.
func TestServeEncodesNotSupportedCodes(t *testing.T) {
	reqR, reqW := io.Pipe()
	respR, respW := io.Pipe()
	go func() {
		_ = serve(unsupportedHandler{}, Banner{Proto: ProtocolName, Version: ProtocolVersion}, reqR, respW)
	}()

	c := &client{w: reqW, r: bufio.NewReader(respR)}
	c.r.ReadString('\n') // banner

	resp, err := c.call(1, "nope", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Code != dbcore.ErrCodeNotSupported || !strings.Contains(resp.Error, "unknown method") {
		t.Fatalf("unknown method response = %+v, want Code ERR_NOT_SUPPORTED and 'unknown method' text", resp)
	}

	resp, err = c.call(2, MethodMetrics, MetricsParams{ConnID: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Code != dbcore.ErrCodeNotSupported || !strings.Contains(resp.Error, "metrics disabled") {
		t.Fatalf("ErrNotSupported handler response = %+v, want Code ERR_NOT_SUPPORTED", resp)
	}
}
