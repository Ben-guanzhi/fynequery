// Package pluginkit is the shared skeleton for fynequery plugin
// executables: connection bookkeeping and the protocol serve loop. A plugin
// main supplies a Dialect (driver-specific SQL) and is otherwise one call.
package pluginkit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"fynequery/internal/sqlkit"
	"fynequery/proto"

	"github.com/Ben-guanzhi/dbcore"
	"github.com/Ben-guanzhi/dbcore/plugindriver"
)

// Dialect supplies the driver-specific behavior of a plugin.
type Dialect interface {
	Code() string        // "postgres", "mssql", "oracle"...
	Name() string        // "PostgreSQL", "SQL Server"...
	Version() string     // plugin version string
	DefaultPort() string // "5432"...
	// Open dials the server, verifies the connection (Ping) and reports a
	// server identification string.
	Open(p proto.ConnectParams) (*sql.DB, string, error)
	// ListTables returns tables and views of the connected database.
	ListTables(db *sql.DB) ([]proto.ObjectInfo, error)
	// ListColumns returns column metadata; Key="PK" marks primary keys.
	ListColumns(db *sql.DB, table string) ([]proto.ColumnInfo, error)
	// BrowseSQL builds a "first N rows of table" statement in the dialect.
	BrowseSQL(table string, limit int) string
	// CreateDatabase creates a new database/schema on the server using the
	// already-opened connection handle. Returns an error for engines that
	// cannot create databases from an ordinary session (e.g. Oracle) so the UI
	// can surface a clear message.
	CreateDatabase(db *sql.DB, name, charset, collation string) error
	// QuoteIdent quotes a single SQL identifier (table or column name) for the
	// dialect, escaping any embedded quote characters. Used by the shared DML
	// builders so UPDATE/INSERT/DELETE are generated in one place.
	QuoteIdent(name string) string
	// Placeholder renders the i-th positional parameter (1-based) for the
	// dialect's driver (?, $1, @p1, :1, ...).
	Placeholder(i int) string
	// Metrics returns a curated set of read-only server metrics for the
	// connected database (connections, uptime, cache hit ratio, ...). Engines
	// that expose little return a short list; the host treats an empty list as
	// "no metrics available".
	Metrics(db *sql.DB) ([]proto.Metric, error)
}

// Main runs the plugin until the host closes stdin. Never returns.
func Main(d Dialect) {
	h := newHandler(d)
	// The banner names the engine in both vocabularies: "code" for the fynequery
	// host, "kind" for a kernel host. One plugin, either client.
	banner := proto.Banner{
		Proto:   proto.ProtocolName,
		Version: proto.ProtocolVersion,
		Code:    d.Code(),
		Name:    d.Name(),
		Kernel:  d.Code(),
	}
	if err := proto.Serve(h, banner); err != nil {
		log.Fatalf("serve: %v", err)
	}
	// stdin closed: host is gone, exit quietly.
	os.Exit(0)
}

// OpenVerify opens a database/sql connection, pings it with a timeout and,
// when versionQuery is not empty, reads one scalar for the server banner.
// It replaces the Open boilerplate shared by every dialect.
func OpenVerify(driverName, dsn, versionQuery string) (*sql.DB, string, error) {
	handle, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := handle.PingContext(ctx); err != nil {
		handle.Close()
		return nil, "", err
	}
	if versionQuery == "" {
		return handle, "", nil
	}
	var v interface{}
	if err := handle.QueryRowContext(ctx, versionQuery).Scan(&v); err != nil {
		// 部分成功（Ping 通过、版本查询失败）也要释放句柄：把半开连接交给调用者
		// 会让它误以为验证已完成。版本串是 best-effort 的信息，但句柄的获取必须
		// 原子地成功或失败——失败即 Close，避免泄漏给调用者。
		handle.Close()
		return nil, "", err
	}
	if s := sqlkit.FormatValue(v); s != nil {
		return handle, *s, nil
	}
	return handle, "", nil
}

type handler struct {
	dialect Dialect
	mu      sync.Mutex
	conns   map[string]*sql.DB
	txs     map[string]*sql.Tx // active manual transactions, keyed by ConnID
	server  map[string]string
	next    int

	// metaOwners maps "<primary>:meta" slot IDs to their primary ConnID, and
	// metaVersions records the catalog version each slot was opened with.
	// Guarded by mu.
	metaOwners   map[string]string
	metaVersions map[string]string
	metaParams   map[string]proto.ConnectParams

	// runMu guards inflight: the statements currently running per connection,
	// so a Cancel request can cancel them while their own request is still
	// being served (serve runs each request in its own goroutine).
	runMu    sync.Mutex
	inflight map[string]map[int]context.CancelFunc
	runSeq   int
}

// metaSlotSuffix separates a metadata slot's ConnID from its primary ConnID.
const metaSlotSuffix = ":meta"

// errQueryCancelled is what a cancelled statement reports, matching the host's
// db.ErrQueryCancelled vocabulary so the UI can show "cancelled" instead of a
// driver error.
var errQueryCancelled = errors.New("query cancelled")

// newHandler builds a handler with every map initialized; Open writes to both
// conns and server, so a missing map would panic on the first success.
func newHandler(d Dialect) *handler {
	return &handler{
		dialect:      d,
		conns:        map[string]*sql.DB{},
		txs:          map[string]*sql.Tx{},
		server:       map[string]string{},
		metaOwners:   map[string]string{},
		metaVersions: map[string]string{},
		metaParams:   map[string]proto.ConnectParams{},
		inflight:     map[string]map[int]context.CancelFunc{},
	}
}

// trackRun registers a cancellable context for one statement on connID. The
// returned done func must be deferred: it deregisters the run so a later
// Cancel cannot cancel a statement that has already finished (and so Cancel
// with nothing in flight can report that honestly).
func (h *handler) trackRun(connID string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	h.runMu.Lock()
	runs := h.inflight[connID]
	if runs == nil {
		runs = map[int]context.CancelFunc{}
		h.inflight[connID] = runs
	}
	h.runSeq++
	seq := h.runSeq
	runs[seq] = cancel
	h.runMu.Unlock()
	return ctx, func() {
		cancel()
		h.runMu.Lock()
		delete(runs, seq)
		h.runMu.Unlock()
	}
}

// Cancel cancels every statement running on the connection the params name.
func (h *handler) Cancel(p proto.CancelParams) error {
	h.runMu.Lock()
	runs := h.inflight[p.ConnID]
	cancels := make([]context.CancelFunc, 0, len(runs))
	for _, cancel := range runs {
		cancels = append(cancels, cancel)
	}
	h.runMu.Unlock()
	if len(cancels) == 0 {
		return fmt.Errorf("no active query on connection %q", p.ConnID)
	}
	for _, cancel := range cancels {
		cancel()
	}
	return nil
}

// cancelled reports whether err is the statement's death by Cancel rather than
// a server error: the context the statement ran under is the authority (the
// driver's own error text varies by engine).
func cancelled(ctx context.Context, err error) bool {
	return err != nil && ctx.Err() != nil
}

func (h *handler) Meta() proto.MetaResult {
	m := proto.MetaResult{
		Code:        h.dialect.Code(),
		Name:        h.dialect.Name(),
		Version:     h.dialect.Version(),
		DefaultPort: h.dialect.DefaultPort(),
	}
	if _, ok := h.dialect.(PageDialect); ok {
		m.Features = append(m.Features, proto.FeatureBrowsePage)
	}
	m.Features = append(m.Features, proto.FeatureMetaSlot, proto.FeatureTransactions)
	if cd, ok := h.dialect.(CreateDatabaseCapability); ok && !cd.SupportsCreateDatabase() {
		m.Features = append(m.Features, proto.FeatureCreateDBUnsupported)
	} else {
		m.Features = append(m.Features, proto.FeatureCreateDB)
	}
	return m
}

// CreateDatabaseCapability is the optional dialect hook declaring whether
// in-app CREATE DATABASE is supported (default true).
type CreateDatabaseCapability interface {
	SupportsCreateDatabase() bool
}

func (h *handler) Open(p proto.ConnectParams) (proto.OpenResult, error) {
	handle, server, err := h.dialect.Open(p)
	if err != nil {
		return proto.OpenResult{}, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.next++
	id := fmt.Sprintf("c%d", h.next)
	h.conns[id] = handle
	h.server[id] = server
	if !strings.HasSuffix(id, metaSlotSuffix) {
		h.metaParams[id] = p
	}
	return proto.OpenResult{ConnID: id, Server: server}, nil
}

func (h *handler) Close(p proto.CloseParams) error {
	h.mu.Lock()
	handle, ok := h.conns[p.ConnID]
	delete(h.conns, p.ConnID)
	delete(h.server, p.ConnID)
	tx := h.txs[p.ConnID]
	delete(h.txs, p.ConnID)
	// A metadata slot belongs to its primary: closing the primary always
	// closes its slot too so no catalog connection survives the session.
	slotID := p.ConnID + metaSlotSuffix
	slot, hasSlot := h.conns[slotID]
	delete(h.conns, slotID)
	delete(h.server, slotID)
	delete(h.metaOwners, slotID)
	delete(h.metaVersions, slotID)
	delete(h.metaParams, p.ConnID)
	delete(h.metaOwners, p.ConnID)
	h.mu.Unlock()

	if tx != nil {
		_ = tx.Rollback()
	}
	if hasSlot && slot != nil {
		_ = slot.Close()
	}
	if !ok {
		return fmt.Errorf("unknown connection %q", p.ConnID)
	}
	return handle.Close()
}

// OpenMetaSlot opens (or reuses) a dedicated metadata connection bound to
// primary ConnID. Catalog reads on this slot never share the primary's server
// session or manual transaction, so opening a long query or a transaction on
// the primary cannot starve the schema tree or leak uncommitted DDL. A
// non-empty catalogVersion that differs from the cached slot's retires the
// stale slot and opens a fresh one.
func (h *handler) OpenMetaSlot(p proto.OpenMetaSlotParams) (proto.OpenResult, error) {
	// Validate the primary exists before dialing anything.
	if _, err := h.conn(p.ConnID); err != nil {
		return proto.OpenResult{}, err
	}
	if strings.HasSuffix(p.ConnID, metaSlotSuffix) {
		return proto.OpenResult{}, fmt.Errorf("cannot open a metadata slot for a metadata slot %q", p.ConnID)
	}
	slotID := p.ConnID + metaSlotSuffix

	h.mu.Lock()
	if slotIDHandle, ok := h.conns[slotID]; ok {
		owner, isMeta := h.metaOwners[slotID]
		if isMeta && owner == p.ConnID {
			if p.CatalogVersion == "" || h.metaVersions[slotID] == p.CatalogVersion {
				server := h.server[slotID]
				h.mu.Unlock()
				return proto.OpenResult{ConnID: slotID, Server: server}, nil
			}
			// Catalog version moved: retire the stale slot before reopening.
			delete(h.conns, slotID)
			delete(h.server, slotID)
			delete(h.metaOwners, slotID)
			delete(h.metaVersions, slotID)
			h.mu.Unlock()
			_ = slotIDHandle.Close()
		} else {
			h.mu.Unlock()
			return proto.OpenResult{}, fmt.Errorf("metadata slot %q collides with an existing connection", slotID)
		}
	} else {
		h.mu.Unlock()
	}

	// Replay the primary's original ConnectParams so the dialect builds the
	// exact same DSN, credentials and scope without any of them riding the wire.
	h.mu.Lock()
	orig, ok := h.metaParams[p.ConnID]
	h.mu.Unlock()
	if !ok {
		return proto.OpenResult{}, fmt.Errorf("no connect params recorded for %q", p.ConnID)
	}
	// An in-memory database exists only on one physical handle: a second
	// connection would see an empty, unrelated database. Report
	// ErrNotSupported so the host uses the primary connID for catalog reads.
	if isEphemeralMemory(h.dialect.Code(), orig) {
		return proto.OpenResult{}, fmt.Errorf("%w: in-memory database shares its primary connection for catalog reads", dbcore.ErrNotSupported)
	}
	handle, server, err := h.dialect.Open(orig)
	if err != nil {
		return proto.OpenResult{}, err
	}
	h.mu.Lock()
	if _, exists := h.conns[p.ConnID]; !exists {
		h.mu.Unlock()
		_ = handle.Close()
		return proto.OpenResult{}, fmt.Errorf("primary connection %q closed while opening metadata slot", p.ConnID)
	}
	if _, race := h.conns[slotID]; race {
		// Another request won the race to open this slot; keep the winner.
		server = h.server[slotID]
		h.mu.Unlock()
		_ = handle.Close()
		return proto.OpenResult{ConnID: slotID, Server: server}, nil
	}
	h.conns[slotID] = handle
	h.server[slotID] = server
	h.metaOwners[slotID] = p.ConnID
	h.metaVersions[slotID] = p.CatalogVersion
	h.mu.Unlock()
	return proto.OpenResult{ConnID: slotID, Server: server}, nil
}

func isEphemeralMemory(code string, p proto.ConnectParams) bool {
	return code == "sqlite" && (strings.Contains(strings.ToLower(p.Database), ":memory:") ||
		strings.Contains(strings.ToLower(p.Host), ":memory:"))
}

// CloseMetaSlot closes a metadata slot by its slot ConnID. Non-slot IDs (in
// particular a primary connection ID) are refused explicitly.
func (h *handler) CloseMetaSlot(p proto.CloseMetaSlotParams) error {
	if !strings.HasSuffix(p.ConnID, metaSlotSuffix) {
		return fmt.Errorf("CloseMetaSlot only accepts a metadata slot ID (got %q)", p.ConnID)
	}
	h.mu.Lock()
	_, isMeta := h.metaOwners[p.ConnID]
	handle, ok := h.conns[p.ConnID]
	delete(h.conns, p.ConnID)
	delete(h.server, p.ConnID)
	delete(h.metaOwners, p.ConnID)
	delete(h.metaVersions, p.ConnID)
	h.mu.Unlock()
	if !isMeta || !ok {
		return nil
	}
	return handle.Close()
}

func (h *handler) conn(id string) (*sql.DB, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	handle, ok := h.conns[id]
	if !ok {
		return nil, fmt.Errorf("unknown connection %q (closed?)", id)
	}
	return handle, nil
}

// querier returns the active transaction for a connection when one is open,
// otherwise its *sql.DB. Both satisfy sqlkit.Querier so callers can run
// statements without caring which is in effect.
func (h *handler) querier(id string) (sqlkit.Querier, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if tx, ok := h.txs[id]; ok {
		return tx, nil
	}
	handle, ok := h.conns[id]
	if !ok {
		return nil, fmt.Errorf("unknown connection %q (closed?)", id)
	}
	return handle, nil
}

func (h *handler) Tables(p proto.TablesParams) (proto.TablesResult, error) {
	handle, err := h.conn(p.ConnID)
	if err != nil {
		return proto.TablesResult{}, err
	}
	objs, err := h.dialect.ListTables(handle)
	return proto.TablesResult{Objects: objs}, err
}

func (h *handler) Columns(p proto.ColumnsParams) (proto.ColumnsResult, error) {
	handle, err := h.conn(p.ConnID)
	if err != nil {
		return proto.ColumnsResult{}, err
	}
	cols, err := h.dialect.ListColumns(handle, p.Table)
	return proto.ColumnsResult{Columns: cols}, err
}

func (h *handler) Query(p proto.QueryParams) (proto.QueryResult, error) {
	q, err := h.querier(p.ConnID)
	if err != nil {
		return proto.QueryResult{}, err
	}
	ctx, done := h.trackRun(p.ConnID)
	defer done()
	res, err := sqlkit.RunCtx(q, ctx, p.SQL, p.MaxRows)
	if cancelled(ctx, err) {
		return proto.QueryResult{}, errQueryCancelled
	}
	return res, err
}

// PageDialect is the optional dialect extension supplying a dbcore.Dialect for
// structured browse queries. Dialects that only implement the base Dialect keep
// first-page browsing and reject Filter/Sort/Offset with ErrNotSupported.
type PageDialect interface {
	PageDialect() dbcore.Dialect
}

func (h *handler) Browse(p proto.BrowseParams) (proto.QueryResult, error) {
	pd, ok := h.dialect.(PageDialect)
	if !ok {
		if len(p.Filter) > 0 || len(p.Sort) > 0 || len(p.After) > 0 || p.Offset != 0 || p.Schema != "" || strings.TrimSpace(p.Where) != "" {
			return proto.QueryResult{}, fmt.Errorf("%w: pluginkit dialect %s does not support browse filtering, sorting or paging", dbcore.ErrNotSupported, h.dialect.Code())
		}
		if p.Limit <= 0 {
			p.Limit = 1000
		}
		q, err := h.querier(p.ConnID)
		if err != nil {
			return proto.QueryResult{}, err
		}
		ctx, done := h.trackRun(p.ConnID)
		defer done()
		res, err := sqlkit.RunCtx(q, ctx, h.dialect.BrowseSQL(p.Table, p.Limit), p.Limit)
		if cancelled(ctx, err) {
			return proto.QueryResult{}, errQueryCancelled
		}
		return res, err
	}
	q, err := h.querier(p.ConnID)
	if err != nil {
		return proto.QueryResult{}, err
	}
	filters := make([]dbcore.FilterExpr, 0, len(p.Filter))
	for _, f := range p.Filter {
		fe, err := sqlkit.BrowseFilterFromProto(f)
		if err != nil {
			return proto.QueryResult{}, err
		}
		filters = append(filters, fe)
	}
	order := make([]dbcore.SortKey, 0, len(p.Sort))
	for _, s := range p.Sort {
		order = append(order, dbcore.SortKey{Column: s.Column, Desc: s.Desc})
	}
	after := make([]dbcore.Value, 0, len(p.After))
	for _, a := range p.After {
		v, err := plugindriver.DecodeValue(a)
		if err != nil {
			return proto.QueryResult{}, err
		}
		after = append(after, v)
	}
	limit := p.Limit
	if limit <= 0 {
		limit = sqlkit.DefaultBrowseLimit
	}
	stmt, args, err := sqlkit.BuildBrowseQuery(pd.PageDialect(), p.Schema, p.Table, limit, p.Offset, filters, order, p.Where, after)
	if err != nil {
		return proto.QueryResult{}, err
	}
	ctx, done := h.trackRun(p.ConnID)
	defer done()
	res, err := sqlkit.RunBrowseQuery(ctx, q, stmt, args, limit)
	if cancelled(ctx, err) {
		return proto.QueryResult{}, errQueryCancelled
	}
	return res, err
}

// CreateDatabase looks up the opened connection and delegates to the dialect.
func (h *handler) CreateDatabase(p proto.CreateDBParams) error {
	handle, err := h.conn(p.ConnID)
	if err != nil {
		return err
	}
	return h.dialect.CreateDatabase(handle, p.Name, p.Charset, p.Collation)
}

// ---- row-level DML (implements proto.Handler for the editable grid) --------
//
// The SQL for UPDATE/INSERT/DELETE is generated centrally here using the
// dialect's QuoteIdent/Placeholder, so every engine shares one correct
// implementation instead of each plugin hand-rolling DML. This is the same
// "single source of truth" idea the reference design uses for its built-in
// drivers.

// Update applies one UPDATE and reports how many rows it touched.
func (h *handler) Update(p proto.DMLSingleParams) (proto.DMLResult, error) {
	q, err := h.querier(p.ConnID)
	if err != nil {
		return proto.DMLResult{}, err
	}
	stmt, args := buildUpdate(h.dialect, p.Table, cellStrings(p.PK), cellStrings(p.Changes))
	return runDML(q, stmt, args)
}

// Insert applies one INSERT and reports how many rows it touched.
func (h *handler) Insert(p proto.DMLSingleParams) (proto.DMLResult, error) {
	q, err := h.querier(p.ConnID)
	if err != nil {
		return proto.DMLResult{}, err
	}
	stmt, args, err := buildInsert(h.dialect, p.Table, cellStrings(p.Values))
	if err != nil {
		return proto.DMLResult{}, err
	}
	return runDML(q, stmt, args)
}

// Delete applies one DELETE and reports how many rows it touched.
func (h *handler) Delete(p proto.DMLSingleParams) (proto.DMLResult, error) {
	q, err := h.querier(p.ConnID)
	if err != nil {
		return proto.DMLResult{}, err
	}
	stmt, args := buildDelete(h.dialect, p.Table, cellStrings(p.PK))
	return runDML(q, stmt, args)
}

// ApplyBatch applies a whole commit. When a manual transaction is active on the
// connection the statements run inside it (no commit/rollback here); otherwise
// they run in a freshly opened, atomically committed transaction. Each DML
// statement must affect exactly one row (RowsAffected == 1); anything else is
// treated as a lost-update / collision and the whole batch rolls back,
// mirroring the reference editor's "safe edit" guarantee. A transient
// "database is locked"/"busy" condition (notably SQLite under concurrent
// writers) is retried a few times before giving up.
func (h *handler) ApplyBatch(p proto.DMLBatchParams) (proto.DMLResult, error) {
	var stmts []batchStmt
	for _, u := range p.Updates {
		q, a := buildUpdate(h.dialect, p.Table, cellStrings(u.PK), cellStrings(u.Changes))
		stmts = append(stmts, batchStmt{q, a, true})
	}
	for _, pk := range p.Deletes {
		q, a := buildDelete(h.dialect, p.Table, cellStrings(pk))
		stmts = append(stmts, batchStmt{q, a, true})
	}
	for _, vals := range p.Inserts {
		q, a, err := buildInsert(h.dialect, p.Table, cellStrings(vals))
		if err != nil {
			return proto.DMLResult{}, err
		}
		stmts = append(stmts, batchStmt{q, a, true})
	}
	for _, ddl := range p.DDL {
		stmts = append(stmts, batchStmt{ddl, nil, false})
	}

	// If a manual transaction is active, run inside it and let the host's
	// Commit/Rollback own the lifecycle.
	h.mu.Lock()
	if tx, ok := h.txs[p.ConnID]; ok {
		h.mu.Unlock()
		total, err := runBatchTx(tx, stmts)
		return proto.DMLResult{RowsAffected: total}, err
	}
	h.mu.Unlock()

	handle, err := h.conn(p.ConnID)
	if err != nil {
		return proto.DMLResult{}, err
	}

	var total int64
	const maxBusyRetries = 5
	for attempt := 0; ; attempt++ {
		total, err = runBatchOpen(handle, stmts)
		if err == nil {
			break
		}
		if errors.Is(err, errBusy) && attempt < maxBusyRetries {
			time.Sleep(time.Duration(attempt+1) * 50 * time.Millisecond)
			continue
		}
		break
	}
	return proto.DMLResult{RowsAffected: total}, err
}

// ---- manual transactions (TablePlus "Begin Transaction" mode) --------------

// Begin starts a transaction on the connection. A second Begin without an
// intervening Commit/Rollback fails.
func (h *handler) Begin(p proto.TxParams) error {
	// Refuse manual transactions on metadata slots: a metadata slot is a
	// read-only catalog lane, never a user's transactional session.
	if strings.HasSuffix(p.ConnID, metaSlotSuffix) {
		return fmt.Errorf("metadata slot %q cannot hold a manual transaction", p.ConnID)
	}
	h.mu.Lock()
	if _, ok := h.txs[p.ConnID]; ok {
		h.mu.Unlock()
		return fmt.Errorf("transaction already active")
	}
	handle, ok := h.conns[p.ConnID]
	if !ok {
		h.mu.Unlock()
		return fmt.Errorf("unknown connection %q (closed?)", p.ConnID)
	}
	h.mu.Unlock()
	tx, err := handle.Begin()
	if err != nil {
		return err
	}
	h.mu.Lock()
	// Re-check under the lock: a concurrent Begin or Close may have landed
	// while handle.Begin() was in flight. Losing or orphaned transactions
	// must be rolled back immediately, never leaked or overwritten.
	if _, exists := h.txs[p.ConnID]; exists {
		h.mu.Unlock()
		_ = tx.Rollback()
		return fmt.Errorf("transaction already active")
	}
	if _, alive := h.conns[p.ConnID]; !alive {
		h.mu.Unlock()
		_ = tx.Rollback()
		return fmt.Errorf("connection %q closed during Begin", p.ConnID)
	}
	h.txs[p.ConnID] = tx
	h.mu.Unlock()
	return nil
}

// txSettleTimeout bounds one Commit/Rollback: a commit wedged on a lost
// network path used to block the plugin's goroutine forever (the host's own
// one-minute deadline gave up, but the plugin-side tx handle stayed locked in
// the wedged call). When the deadline fires the watchdog rolls back as a
// fallback — a Rollback racing a wedged Commit is race-safe by
// database/sql (the loser gets ErrTxDone), so exactly one of the two wins and
// the connection's transactional state is left defined either way. A var so
// the watchdog test can shorten it; production keeps 30s.
var txSettleTimeout = 30 * time.Second

// settleTx runs one terminal transaction operation with a watchdog: fn is the
// Commit (or Rollback) itself, fallback the opposite arm that runs when the
// deadline fires first. The returned error is fn's outcome when it settles in
// time, or an explicit timeout wrapping the fallback's outcome otherwise. name
// labels the arm in the timeout message; fn and fallback are each run exactly
// once (a database/sql tx arm must never be invoked twice).
func settleTx(tx *sql.Tx, name string, fn, fallback func() error) error {
	done := make(chan error, 1)
	go func() {
		defer func() {
			// 兜底：fn 抛 panic 时不能让 goroutine 崩溃带走进程，也不能让
			// done 永远等不到值——用同一个通道把 panic 转成错误送回。
			if r := recover(); r != nil {
				done <- fmt.Errorf("transaction %s panicked: %v", name, r)
			}
		}()
		done <- fn()
	}()
	timer := time.NewTimer(txSettleTimeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		// The watchdog races the wedged call; database/sql arbitrates.
		fallbackErr := fallback()
		if fallbackErr == nil {
			return fmt.Errorf("transaction %s timed out after %s (rolled back by watchdog)", name, txSettleTimeout)
		}
		return fmt.Errorf("transaction %s timed out after %s (watchdog rollback also failed: %v)", name, txSettleTimeout, fallbackErr)
	}
}

// Commit commits the active transaction, if any.
//
// The tx entry is removed on success and when the handle is already terminal
// (sql.ErrTxDone): a terminal handle left registered would wedge every later
// Begin on this connection ("transaction already active") with no way out but
// Close. Any other failure keeps the handle registered for a retry — in
// practice only the watchdog-timeout outcome lands here (database/sql
// finalizes the *sql.Tx wrapper on any attempted Commit, so a returned commit
// error IS ErrTxDone); a retry that finds the handle terminal lands in the
// ErrTxDone arm above and cleans up.
func (h *handler) Commit(p proto.TxParams) error {
	h.mu.Lock()
	tx, ok := h.txs[p.ConnID]
	h.mu.Unlock()
	if !ok {
		return fmt.Errorf("no active transaction")
	}
	err := settleTx(tx, "commit", tx.Commit, tx.Rollback)
	if err == nil || errors.Is(err, sql.ErrTxDone) {
		h.mu.Lock()
		// Another arm may have settled the tx meanwhile (the watchdog fallback
		// of an earlier timed-out op); delete only when this handle is still
		// the registered one.
		if h.txs[p.ConnID] == tx {
			delete(h.txs, p.ConnID)
		}
		h.mu.Unlock()
	}
	return err
}

// Rollback rolls back the active transaction, if any. As with Commit, the
// entry is removed on success or when the handle is already terminal, and the
// watchdog bounds the call. fn and fallback are both tx.Rollback here, so the
// watchdog arm and a late-settling arm may each invoke it once — the second
// call lands on an already-finalized handle and database/sql answers it with
// sql.ErrTxDone, which is harmless.
func (h *handler) Rollback(p proto.TxParams) error {
	h.mu.Lock()
	tx, ok := h.txs[p.ConnID]
	h.mu.Unlock()
	if !ok {
		return fmt.Errorf("no active transaction")
	}
	err := settleTx(tx, "rollback", tx.Rollback, tx.Rollback)
	if err == nil || errors.Is(err, sql.ErrTxDone) {
		h.mu.Lock()
		if h.txs[p.ConnID] == tx {
			delete(h.txs, p.ConnID)
		}
		h.mu.Unlock()
	}
	return err
}

// ---- streaming results -----------------------------------------------------

// QueryStream runs a statement and emits its result in batches as rows are read
// from the cursor, so a large result is fetched incrementally with bounded
// memory. It runs inside an active transaction when one is open, and is
// cancellable like Query (the tracked context aborts both the query and the
// cursor walk).
func (h *handler) QueryStream(p proto.QueryStreamParams, emit func(proto.StreamFrame) error) (proto.QueryResult, error) {
	q, err := h.querier(p.ConnID)
	if err != nil {
		return proto.QueryResult{}, err
	}
	ctx, done := h.trackRun(p.ConnID)
	defer done()
	res, err := sqlkit.StreamRunCtx(q, ctx, p.SQL, p.Batch, func(cols []proto.ColumnInfo, rows [][]proto.CellPayload) error {
		return emit(proto.StreamFrame{Columns: cols, Rows: rows})
	})
	if cancelled(ctx, err) {
		return proto.QueryResult{}, errQueryCancelled
	}
	if err != nil {
		return proto.QueryResult{}, err
	}
	return proto.QueryResult{RowsAffected: res.RowsAffected, DurationMS: res.DurationMS}, nil
}

// ---- server metrics --------------------------------------------------------

// Metrics returns the dialect's curated server metrics for a connection.
func (h *handler) Metrics(p proto.MetricsParams) (proto.MetricsResult, error) {
	handle, err := h.conn(p.ConnID)
	if err != nil {
		return proto.MetricsResult{}, err
	}
	ms, err := h.dialect.Metrics(handle)
	if err != nil {
		return proto.MetricsResult{}, err
	}
	return proto.MetricsResult{Metrics: ms}, nil
}

// KVMetrics runs a two-column (label, value) query and formats the rows as
// metrics under group. Engines format the value in SQL (so this stays generic);
// an empty result yields no metrics.
func KVMetrics(db *sql.DB, group, query string) ([]proto.Metric, error) {
	rows, err := db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []proto.Metric
	for rows.Next() {
		var label, value sql.NullString
		if err := rows.Scan(&label, &value); err != nil {
			return nil, err
		}
		out = append(out, proto.Metric{Label: label.String, Value: value.String, Group: group})
	}
	return out, rows.Err()
}
