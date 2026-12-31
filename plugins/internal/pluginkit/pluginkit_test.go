package pluginkit

import (
	"database/sql"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Ben-guanzhi/dbcore"
	"github.com/Ben-guanzhi/dbcore/sqlite"
	_ "modernc.org/sqlite" // registers the "sqlite" driver for the handler test

	"fynequery/proto"
)

type nilMapDialect struct{}

func (nilMapDialect) Code() string        { return "test" }
func (nilMapDialect) Name() string        { return "Test" }
func (nilMapDialect) Version() string     { return "0" }
func (nilMapDialect) DefaultPort() string { return "0" }

func (nilMapDialect) Open(proto.ConnectParams) (*sql.DB, string, error)       { return nil, "", nil }
func (nilMapDialect) ListTables(*sql.DB) ([]proto.ObjectInfo, error)          { return nil, nil }
func (nilMapDialect) ListColumns(*sql.DB, string) ([]proto.ColumnInfo, error) { return nil, nil }
func (nilMapDialect) BrowseSQL(string, int) string                            { return "" }
func (nilMapDialect) CreateDatabase(*sql.DB, string, string, string) error    { return nil }
func (nilMapDialect) QuoteIdent(name string) string                           { return name }
func (nilMapDialect) Placeholder(int) string                                  { return "?" }
func (nilMapDialect) Metrics(*sql.DB) ([]proto.Metric, error)                 { return nil, nil }

func sp(s string) *string { return &s }

// TestCellStringsDecimalKind guards the decimal drift regression: a decimal
// cell must render as its exact text (the whole point of the kind — never
// reformatted through a float, never dropped to ""), NULL stays nil.
func TestCellStringsDecimalKind(t *testing.T) {
	cells := map[string]proto.CellPayload{
		"amount": {Kind: "decimal", Text: "1234567890.1234567890"},
		"id":     {Kind: "int", Int: 7},
		"note":   {Kind: "null"},
	}
	out := cellStrings(cells)
	if out["amount"] == nil || *out["amount"] != "1234567890.1234567890" {
		t.Fatalf("decimal cell = %v, want exact text \"1234567890.1234567890\"", out["amount"])
	}
	if out["id"] == nil || *out["id"] != "7" {
		t.Fatalf("int cell = %v, want \"7\"", out["id"])
	}
	if out["note"] != nil {
		t.Fatalf("null cell = %v, want nil", out["note"])
	}
}

// TestDMLBuilders exercises the centralized UPDATE/INSERT/DELETE generation so
// a regression in quoting or placeholder numbering is caught without a live
// database. The dialect here is trivial (identity quoting, "?"), which keeps
// the assertions about structure rather than engine specifics.
func TestDMLBuilders(t *testing.T) {
	d := nilMapDialect{}

	// UPDATE with a changed column plus a two-column primary key. Map
	// iteration order is randomised, so the WHERE predicates (and their args)
	// may appear in either order — assert the set, not a fixed string.
	q, args := buildUpdate(d, "t", map[string]*string{"id": sp("1"), "k": sp("2")},
		map[string]*string{"name": sp("x")})
	if !strings.HasPrefix(q, "UPDATE t SET name = ? WHERE ") ||
		!strings.Contains(q, "id = ?") || !strings.Contains(q, "k = ?") ||
		!strings.Contains(q, " AND ") {
		t.Fatalf("update sql = %q", q)
	}
	if len(args) != 3 || args[0].(string) != "x" {
		t.Fatalf("update args = %v", args)
	}
	pkVals := map[string]bool{args[1].(string): true, args[2].(string): true}
	if !pkVals["1"] || !pkVals["2"] {
		t.Fatalf("update pk args = %v", args)
	}

	// A DEFAULT sentinel in changes emits the keyword, not a placeholder.
	q, args = buildUpdate(d, "t", map[string]*string{"id": sp("1")},
		map[string]*string{"v": sp(proto.DefaultMarker)})
	if q != "UPDATE t SET v = DEFAULT WHERE id = ?" {
		t.Fatalf("update default sql = %q", q)
	}
	if len(args) != 1 {
		t.Fatalf("update default args = %v", args)
	}

	// DELETE.
	q, args = buildDelete(d, "t", map[string]*string{"id": sp("9")})
	if q != "DELETE FROM t WHERE id = ?" || len(args) != 1 {
		t.Fatalf("delete = %q %v", q, args)
	}

	// INSERT omits DEFAULT columns so the server applies its own default.
	q, args, err := buildInsert(d, "t", map[string]*string{"a": sp("1"), "b": sp(proto.DefaultMarker)})
	if err != nil {
		t.Fatalf("insert err = %v", err)
	}
	if q != "INSERT INTO t (a) VALUES (?)" || len(args) != 1 {
		t.Fatalf("insert = %q %v", q, args)
	}

	// INSERT with nothing to insert is an error.
	if _, _, err := buildInsert(d, "t", map[string]*string{"b": sp(proto.DefaultMarker)}); err == nil {
		t.Fatal("expected insert error when all values are DEFAULT")
	}
}

// TestNewHandlerInitializesMaps guards against the crash where Open wrote to
// handler.server/conns before they were allocated ("assignment to entry in nil
// map"), which killed the plugin process on the first successful connection.
func TestNewHandlerInitializesMaps(t *testing.T) {
	h := newHandler(nilMapDialect{})
	if h.conns == nil {
		t.Fatal("conns map is nil")
	}
	if h.server == nil {
		t.Fatal("server map is nil")
	}
	// Writing must not panic.
	h.mu.Lock()
	h.conns["c1"] = nil
	h.server["c1"] = "x"
	h.mu.Unlock()
}

// sqliteTxDialect opens a single-connection in-memory SQLite database with a
// test table, so transaction routing can be exercised against a real engine.
type sqliteTxDialect struct{}

func (sqliteTxDialect) Code() string        { return "sqlitetest" }
func (sqliteTxDialect) Name() string        { return "SQLite Test" }
func (sqliteTxDialect) Version() string     { return "0" }
func (sqliteTxDialect) DefaultPort() string { return "0" }

func (sqliteTxDialect) Open(proto.ConnectParams) (*sql.DB, string, error) {
	h, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, "", err
	}
	// One connection keeps the in-memory database (and any transaction on it)
	// shared across every call the handler makes.
	h.SetMaxOpenConns(1)
	if _, err := h.Exec("CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)"); err != nil {
		h.Close()
		return nil, "", err
	}
	return h, "sqlite-test", nil
}
func (sqliteTxDialect) ListTables(*sql.DB) ([]proto.ObjectInfo, error) { return nil, nil }
func (sqliteTxDialect) ListColumns(*sql.DB, string) ([]proto.ColumnInfo, error) {
	return nil, nil
}
func (sqliteTxDialect) BrowseSQL(string, int) string                         { return "" }
func (sqliteTxDialect) CreateDatabase(*sql.DB, string, string, string) error { return nil }
func (sqliteTxDialect) QuoteIdent(name string) string                        { return `"` + name + `"` }
func (sqliteTxDialect) Placeholder(int) string                               { return "?" }
func (sqliteTxDialect) Metrics(*sql.DB) ([]proto.Metric, error)              { return nil, nil }

// countRows runs a COUNT(*) through the handler and returns it as a string.
func countRows(t *testing.T, h *handler, connID string) string {
	t.Helper()
	res, err := h.Query(proto.QueryParams{ConnID: connID, SQL: "SELECT COUNT(*) FROM t", MaxRows: 1})
	if err != nil {
		t.Fatalf("count query: %v", err)
	}
	if len(res.Rows) != 1 || len(res.Rows[0]) != 1 || res.Rows[0][0].Kind == "null" {
		t.Fatalf("count rows = %+v", res.Rows)
	}
	return proto.CellText(res.Rows[0][0])
}

// TestHandlerTransactionRouting verifies that while a manual transaction is
// open, statements run inside it: a rollback discards the change and a commit
// persists it.
func TestHandlerTransactionRouting(t *testing.T) {
	h := newHandler(sqliteTxDialect{})
	open, err := h.Open(proto.ConnectParams{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	id := open.ConnID
	tx := proto.TxParams{ConnID: id}

	if got := countRows(t, h, id); got != "0" {
		t.Fatalf("initial count = %q, want 0", got)
	}

	// A second Begin without an intervening end fails.
	if err := h.Begin(tx); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := h.Begin(tx); err == nil {
		t.Fatal("second Begin should fail")
	}

	// Insert inside the transaction, then roll it back: the row must vanish.
	if _, err := h.Insert(proto.DMLSingleParams{ConnID: id, Table: "t", Values: map[string]proto.CellPayload{"v": {Kind: "text", Text: "a"}}}); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if got := countRows(t, h, id); got != "1" {
		t.Fatalf("count inside tx = %q, want 1", got)
	}
	if err := h.Rollback(tx); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if got := countRows(t, h, id); got != "0" {
		t.Fatalf("count after rollback = %q, want 0", got)
	}

	// Commit persists the change.
	if err := h.Begin(tx); err != nil {
		t.Fatalf("Begin (2): %v", err)
	}
	if _, err := h.Insert(proto.DMLSingleParams{ConnID: id, Table: "t", Values: map[string]proto.CellPayload{"v": {Kind: "text", Text: "b"}}}); err != nil {
		t.Fatalf("Insert (2): %v", err)
	}
	if err := h.Commit(tx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if got := countRows(t, h, id); got != "1" {
		t.Fatalf("count after commit = %q, want 1", got)
	}

	// Commit/Rollback with no open transaction error.
	if err := h.Commit(tx); err == nil {
		t.Fatal("Commit with no tx should fail")
	}
	if err := h.Rollback(tx); err == nil {
		t.Fatal("Rollback with no tx should fail")
	}
}

// A commit/rollback on an already-finalized *sql.Tx fails with ErrTxDone: the
// handle is terminal — nothing can settle it again. Dropping the entry is the
// only escape; keeping it wedged every later Begin on the connection
// ("transaction already active") until Close. Regression: the keep-handle rule
// once extended to this shape and permanently bricked the connection.
//
// (database/sql finalizes the *sql.Tx wrapper on ANY attempted Commit or
// Rollback — driver errors included — so at handler level every commit/rollback
// failure is ErrTxDone-shaped. The keep-handle branch of Commit/Rollback serves
// only settleTx's watchdog-timeout outcome, where the wedged arm has not
// attempted the settle yet; a retry against a handle that turned terminal in
// the meantime lands here and cleans up.)
func TestErrTxDoneReleasesHandle(t *testing.T) {
	h := newHandler(sqliteTxDialect{})
	open, err := h.Open(proto.ConnectParams{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	id := open.ConnID
	tx := proto.TxParams{ConnID: id}

	if err := h.Begin(tx); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	// Finalize the tx behind the handler's back: the handler still believes
	// it holds an active transaction.
	h.mu.Lock()
	registered := h.txs[id]
	h.mu.Unlock()
	if err := registered.Commit(); err != nil {
		t.Fatalf("pre-finalize commit: %v", err)
	}

	// The commit arm must fail with ErrTxDone — and must release the handle.
	if err := h.Commit(tx); !errors.Is(err, sql.ErrTxDone) {
		t.Fatalf("Commit on a finalized tx = %v, want ErrTxDone", err)
	}
	h.mu.Lock()
	_, stillThere := h.txs[id]
	h.mu.Unlock()
	if stillThere {
		t.Fatal("an ErrTxDone commit kept the handle registered; Begin is wedged forever")
	}
	// 连接必须复活:重新开事务并正常回滚收尾(handler 层回滚同时摘除句柄)。
	if err := h.Begin(tx); err != nil {
		t.Fatalf("Begin after ErrTxDone cleanup: %v", err)
	}
	if err := h.Rollback(tx); err != nil {
		t.Fatalf("teardown rollback: %v", err)
	}
	h.mu.Lock()
	_, stillThere = h.txs[id]
	h.mu.Unlock()
	if stillThere {
		t.Fatal("a successful teardown rollback left the handle registered")
	}

	// Rollback 路径同规则。
	if err := h.Begin(tx); err != nil {
		t.Fatalf("Begin (2): %v", err)
	}
	h.mu.Lock()
	registered = h.txs[id]
	h.mu.Unlock()
	if err := registered.Commit(); err != nil {
		t.Fatalf("pre-finalize commit (2): %v", err)
	}
	if err := h.Rollback(tx); !errors.Is(err, sql.ErrTxDone) {
		t.Fatalf("Rollback on a finalized tx = %v, want ErrTxDone", err)
	}
	h.mu.Lock()
	_, stillThere = h.txs[id]
	h.mu.Unlock()
	if stillThere {
		t.Fatal("an ErrTxDone rollback kept the handle registered")
	}
	if err := h.Begin(tx); err != nil {
		t.Fatalf("Begin (3) after rollback cleanup: %v", err)
	}
	if err := h.Rollback(tx); err != nil {
		t.Fatalf("teardown rollback (2): %v", err)
	}
}

// settleTx's watchdog bounds a wedged Commit: the deadline fires, the watchdog
// rollback races the wedged arm (database/sql arbitrates — the loser gets
// ErrTxDone), and the caller gets an explicit timeout error instead of hanging.
// txSettleTimeout is patched down for the test.
func TestSettleTxWatchdogBoundsWedgedCommit(t *testing.T) {
	original := txSettleTimeout
	txSettleTimeout = 150 * time.Millisecond
	t.Cleanup(func() { txSettleTimeout = original })

	var calls int32
	tx := &sql.Tx{} // zero value: Commit() returns ErrTxDone immediately
	// A wedged arm: blocks well past the watchdog deadline.
	wedged := func() error {
		atomic.AddInt32(&calls, 1)
		time.Sleep(2 * time.Second)
		return nil
	}
	start := time.Now()
	err := settleTx(tx, "commit", wedged, func() error { return nil })
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("the wedged commit must surface a timeout error")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v, want a timeout error", err)
	}
	if elapsed >= time.Second {
		t.Fatalf("settleTx took %s; the watchdog did not bound it", elapsed)
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("wedged arm ran %d times, want exactly 1", calls)
	}
}

// TestHandlerQueryStream verifies the plugin streams rows in batches (bounded
// memory) and that streaming inside a manual transaction sees uncommitted data.
func TestHandlerQueryStream(t *testing.T) {
	h := newHandler(sqliteTxDialect{})
	open, err := h.Open(proto.ConnectParams{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	id := open.ConnID

	// Seed 5 rows (autocommit).
	for i := 0; i < 5; i++ {
		if _, err := h.Insert(proto.DMLSingleParams{ConnID: id, Table: "t", Values: map[string]proto.CellPayload{"v": {Kind: "text", Text: "x"}}}); err != nil {
			t.Fatalf("Insert: %v", err)
		}
	}

	// Stream with batch=2: expect 3 frames (2+2+1) and 5 rows total.
	var total int64
	var frames int
	var cols []proto.ColumnInfo
	res, err := h.QueryStream(proto.QueryStreamParams{ConnID: id, SQL: "SELECT id, v FROM t", Batch: 2},
		func(f proto.StreamFrame) error {
			frames++
			if len(f.Columns) > 0 {
				cols = f.Columns
			}
			total += int64(len(f.Rows))
			return nil
		})
	if err != nil {
		t.Fatalf("QueryStream: %v", err)
	}
	if total != 5 {
		t.Fatalf("streamed %d rows, want 5", total)
	}
	if frames != 3 {
		t.Fatalf("got %d frames, want 3 (batch=2 over 5 rows)", frames)
	}
	if len(cols) != 2 || cols[0].Name != "id" {
		t.Fatalf("columns = %+v", cols)
	}
	if res.RowsAffected != 0 {
		t.Fatalf("terminal RowsAffected = %d, want 0 for a SELECT", res.RowsAffected)
	}

	// Streaming inside a transaction sees the uncommitted insert.
	if err := h.Begin(proto.TxParams{ConnID: id}); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := h.Insert(proto.DMLSingleParams{ConnID: id, Table: "t", Values: map[string]proto.CellPayload{"v": {Kind: "text", Text: "y"}}}); err != nil {
		t.Fatalf("Insert in tx: %v", err)
	}
	var inTx int64
	if _, err := h.QueryStream(proto.QueryStreamParams{ConnID: id, SQL: "SELECT id FROM t", Batch: 100},
		func(f proto.StreamFrame) error {
			inTx += int64(len(f.Rows))
			return nil
		}); err != nil {
		t.Fatalf("QueryStream in tx: %v", err)
	}
	if inTx != 6 {
		t.Fatalf("in-tx stream saw %d rows, want 6", inTx)
	}
	_ = h.Rollback(proto.TxParams{ConnID: id})

	// After rollback the streamed count is back to 5.
	var after int64
	if _, err := h.QueryStream(proto.QueryStreamParams{ConnID: id, SQL: "SELECT id FROM t", Batch: 100},
		func(f proto.StreamFrame) error {
			after += int64(len(f.Rows))
			return nil
		}); err != nil {
		t.Fatalf("QueryStream after rollback: %v", err)
	}
	if after != 5 {
		t.Fatalf("post-rollback stream saw %d rows, want 5", after)
	}
}

// TestHandlerMetrics verifies the plugin returns its dialect metrics.
func TestHandlerMetrics(t *testing.T) {
	h := newHandler(sqliteTxDialect{})
	open, err := h.Open(proto.ConnectParams{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	res, err := h.Metrics(proto.MetricsParams{ConnID: open.ConnID})
	if err != nil {
		t.Fatalf("Metrics: %v", err)
	}
	// sqliteTxDialect.Metrics returns nil (no metrics) — just ensure the
	// handler routes the call without error and yields an empty list.
	if len(res.Metrics) != 0 {
		t.Fatalf("metrics = %+v, want empty", res.Metrics)
	}

	// Unknown connection surfaces an error.
	if _, err := h.Metrics(proto.MetricsParams{ConnID: "nope"}); err == nil {
		t.Fatal("expected error for unknown connection")
	}
}

// TestKVMetricsSQLitePragma validates the exact query the sqlite plugin uses
// against a real in-memory database (pragma table-valued functions).
func TestKVMetricsSQLitePragma(t *testing.T) {
	h, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	const q = `
		SELECT 'Page count', CAST(page_count AS TEXT) FROM pragma_page_count()
		UNION ALL SELECT 'Page size', CAST(page_size AS TEXT) FROM pragma_page_size()
		UNION ALL SELECT 'Freelist pages', CAST(freelist_count AS TEXT) FROM pragma_freelist_count()`
	ms, err := KVMetrics(h, "SQLite", q)
	if err != nil {
		t.Fatalf("KVMetrics: %v", err)
	}
	if len(ms) != 3 {
		t.Fatalf("got %d metrics, want 3: %+v", len(ms), ms)
	}
	for _, m := range ms {
		if m.Value == "" {
			t.Fatalf("metric %q has empty value", m.Label)
		}
	}
}

// TestHandlerCancelAbortsRunningQuery guards the protocol cancel path: the
// statement in flight on one connection is aborted by Cancel with the clean
// "query cancelled" error, the connection keeps working afterwards, and a
// cancel with nothing running says so instead of pretending.
func TestHandlerCancelAbortsRunningQuery(t *testing.T) {
	h := newHandler(sqliteTxDialect{})
	open, err := h.Open(proto.ConnectParams{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	id := open.ConnID

	// A recursive CTE counting to 100 million: seconds of work answering one
	// row, so the cancel below always lands mid-flight.
	slow := "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 100000000) SELECT COUNT(*) FROM c"
	type qres struct {
		res proto.QueryResult
		err error
	}
	done := make(chan qres, 1)
	go func() {
		res, err := h.Query(proto.QueryParams{ConnID: id, SQL: slow, MaxRows: 10})
		done <- qres{res, err}
	}()

	// Wait until the query is registered as in-flight, then cancel it.
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.runMu.Lock()
		n := len(h.inflight[id])
		h.runMu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("query never registered as in-flight")
		}
		time.Sleep(2 * time.Millisecond)
	}

	if err := h.Cancel(proto.CancelParams{ConnID: id}); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	select {
	case qr := <-done:
		if qr.err == nil || qr.err.Error() != "query cancelled" {
			t.Fatalf("cancelled query err = %v, want %q", qr.err, "query cancelled")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("cancelled query did not return")
	}

	// Nothing in flight: cancel says so, and the connection still works.
	if err := h.Cancel(proto.CancelParams{ConnID: id}); err == nil {
		t.Fatal("cancel with nothing in flight should fail")
	}
	if got := countRows(t, h, id); got != "0" {
		t.Fatalf("count after cancel = %q, want 0 (connection must survive)", got)
	}

	// Cancelling an unknown connection fails without touching anything.
	if err := h.Cancel(proto.CancelParams{ConnID: "nope"}); err == nil {
		t.Fatal("cancel on unknown connection should fail")
	}
}

// P1-1 回归:Browse 带 Filter/Sort/After 必须显式报错——旧写法只用 Table/Limit
// 拼 SQL,过滤条件被静默丢弃,调用方看到自己没要求的数据。
func TestBrowseRejectsFilterSortAfter(t *testing.T) {
	h := newHandler(sqliteTxDialect{})
	open, err := h.Open(proto.ConnectParams{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	id := open.ConnID

	if _, err := h.Browse(proto.BrowseParams{ConnID: id, Table: "t",
		Filter: []proto.FilterArg{{Column: "v", Op: "=", Value: proto.CellPayload{Kind: "text", Text: "a"}}}}); err == nil {
		t.Fatal("Browse with filter must fail, not silently drop it")
	}
	if _, err := h.Browse(proto.BrowseParams{ConnID: id, Table: "t",
		Sort: []proto.SortArg{{Column: "v"}}}); err == nil {
		t.Fatal("Browse with sort must fail, not silently drop it")
	}
	if _, err := h.Browse(proto.BrowseParams{ConnID: id, Table: "t",
		After: []proto.CellPayload{{Kind: "text", Text: "1"}}}); err == nil {
		t.Fatal("Browse with after must fail, not silently drop it")
	}
}

type sqlitePageDialect struct{ sqliteTxDialect }

func (sqlitePageDialect) PageDialect() dbcore.Dialect { return sqlite.SQLiteDialect{} }

func TestPageDialectAdvertisesFeatureAndExecutesPage(t *testing.T) {
	h := newHandler(sqlitePageDialect{})
	defer h.Close(proto.CloseParams{})
	m := h.Meta()
	if len(m.Features) != 4 || m.Features[0] != proto.FeatureBrowsePage || m.Features[1] != proto.FeatureMetaSlot || m.Features[2] != proto.FeatureTransactions || m.Features[3] != proto.FeatureCreateDB {
		t.Fatalf("Meta.Features = %v, want [browse.page meta.slot tx create.db]", m.Features)
	}
	open, err := h.Open(proto.ConnectParams{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	id := open.ConnID
	handle, err := h.conn(id)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	for _, v := range []string{"a", "b", "c", "d"} {
		if _, err := handle.Exec("INSERT INTO t (v) VALUES (?)", v); err != nil {
			t.Fatalf("insert %s: %v", v, err)
		}
	}
	// Limit/Offset/Where/Sort reach SQL as bound parameters, not string concat.
	res, err := h.Browse(proto.BrowseParams{
		ConnID: id, Table: "t", Limit: 2, Offset: 1, Where: "id > 0 AND v <> 'x'",
		Sort: []proto.SortArg{{Column: "id", Desc: true}},
	})
	if err != nil {
		t.Fatalf("Browse: %v", err)
	}
	// Sorted desc ids = 4,3,2,1; offset 1, limit 2 -> 3, 2.
	if len(res.Rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(res.Rows))
	}
	v0 := proto.CellText(res.Rows[0][1])
	v1 := proto.CellText(res.Rows[1][1])
	if v0 != "c" || v1 != "b" {
		t.Fatalf("page values = [%s %s], want [c b] (ids 3,2)", v0, v1)
	}
}

// metaSlotFileDialect opens a file-backed SQLite DB with MaxOpenConns(1), so a
// manual transaction on the primary genuinely holds its ONLY connection. If
// catalog reads wrongly reused the primary pool they would block or fail.
type metaSlotFileDialect struct{ sqliteTxDialect }

func (metaSlotFileDialect) Code() string { return "sqlite" }

func (metaSlotFileDialect) Open(p proto.ConnectParams) (*sql.DB, string, error) {
	h, err := sql.Open("sqlite", p.Database)
	if err != nil {
		return nil, "", err
	}
	h.SetMaxOpenConns(1)
	return h, "sqlite-file", nil
}

func TestMetaSlotIsolationAndLifecycle(t *testing.T) {
	path := t.TempDir() + "/cat.db"
	h := newHandler(metaSlotFileDialect{})
	defer h.Close(proto.CloseParams{})
	open, err := h.Open(proto.ConnectParams{Database: path})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	id := open.ConnID
	if _, err := h.Query(proto.QueryParams{ConnID: id, SQL: "CREATE TABLE t1 (id INTEGER)"}); err != nil {
		t.Fatalf("create t1: %v", err)
	}

	// Metadata slot opens on its own physical connection and lists committed DDL.
	slot, err := h.OpenMetaSlot(proto.OpenMetaSlotParams{ConnID: id, CatalogVersion: "1"})
	if err != nil {
		t.Fatalf("OpenMetaSlot: %v", err)
	}
	if slot.ConnID == id {
		t.Fatal("metadata slot must not reuse the primary connID")
	}

	// Hold a transaction open on the primary with an uncommitted table.
	if err := h.Begin(proto.TxParams{ConnID: id}); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := h.Query(proto.QueryParams{ConnID: id, SQL: "CREATE TABLE tx_only (id INTEGER)"}); err != nil {
		t.Fatalf("create tx_only in tx: %v", err)
	}
	dbHandle, err := h.conn(slot.ConnID)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := dbHandle.QueryContext(t.Context(), "SELECT name FROM sqlite_master WHERE type='table' ORDER BY name")
	if err != nil {
		t.Fatalf("query slot while primary tx open: %v", err)
	}
	var names []string
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		names = append(names, n)
	}
	rows.Close()
	if len(names) != 1 || names[0] != "t1" {
		t.Fatalf("slot must see committed t1 and NOT uncommitted tx_only, got %v", names)
	}
	if err := h.Rollback(proto.TxParams{ConnID: id}); err != nil {
		t.Fatal(err)
	}

	// Slot refuses manual transactions and refuses CloseMetaSlot on a primary.
	if err := h.Begin(proto.TxParams{ConnID: slot.ConnID}); err == nil {
		t.Fatal("Begin on a metadata slot must be rejected")
	}
	if err := h.CloseMetaSlot(proto.CloseMetaSlotParams{ConnID: id}); err == nil {
		t.Fatal("CloseMetaSlot on a primary connID must be rejected")
	}

	// Same CatalogVersion reuses the slot; a bumped CatalogVersion replaces it.
	again, err := h.OpenMetaSlot(proto.OpenMetaSlotParams{ConnID: id, CatalogVersion: "1"})
	if err != nil || again.ConnID != slot.ConnID {
		t.Fatalf("same catalog version must reuse slot: %+v %v", again, err)
	}
	oldHandle := dbHandle
	if _, err := h.OpenMetaSlot(proto.OpenMetaSlotParams{ConnID: id, CatalogVersion: "2"}); err != nil {
		t.Fatalf("bumped catalog version: %v", err)
	}
	if _, err := h.conn(slot.ConnID); err != nil {
		t.Fatal("replaced slot ID remains registered for the primary")
	}
	if err := oldHandle.PingContext(t.Context()); err == nil {
		t.Fatal("old metadata handle must be closed when catalog version changes")
	}

	// Closing the primary cascades to the metadata slot.
	if err := h.Close(proto.CloseParams{ConnID: id}); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := h.conn(slot.ConnID); err == nil {
		t.Fatal("metadata slot must be closed together with its primary")
	}
}
