// Package db is the data layer of fynequery: a registry of drivers where
// MySQL is built in and every other database type is served by an external
// plugin process (see pluginhost.go). The UI talks to Sessions only and
// never to a concrete driver.
package db

import (
	"errors"
	"github.com/Ben-guanzhi/dbcore"
	"sort"
	"sync"
	"time"

	"fynequery/proto"
)

// ConnectParams is the dial parameter set shared with plugins.
type ConnectParams = proto.ConnectParams

// DriverInfo describes one registered driver.
type DriverInfo struct {
	Code        string `json:"code"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	DefaultPort string `json:"defaultPort"`
	Plugin      bool   `json:"plugin"` // served by an external plugin process
	// KV marks a key/value store (keys, not relational tables). The workspace
	// reads it only before a live session exists; once connected, the
	// session's own capability table (db.Capabilities) is authoritative.
	KV bool `json:"kv,omitempty"`
}

// Dialer opens sessions for one database type.
type Dialer interface {
	Info() DriverInfo
	Connect(p proto.ConnectParams) (Session, error)
}

// Session is one live connection to a database.
type Session interface {
	// Server returns a server identification string (shown in the status
	// area), empty when unknown.
	Server() string
	Tables() ([]proto.ObjectInfo, error)
	Columns(table string) ([]proto.ColumnInfo, error)
	Query(sqlText string, maxRows int) (proto.QueryResult, error)
	// Browse returns the first rows of a table (dialect-specific paging).
	Browse(opts BrowseOptions) (proto.QueryResult, error)
	Close()
}

// TransferSession is optionally implemented by sessions that can hand the
// kernel a SQLDriver view for TransferTable (data transfer between two
// connections). Both the built-in MySQL session and the plugin remote
// session (via the wide Conn) can serve one; sessions that cannot simply
// do not advertise it and the transfer dialog never offers them.
type TransferSession interface {
	TransferDriver() (dbcore.SQLDriver, error)
}

// MultiQuerySession is optionally implemented by sessions whose driver can
// answer one statement with several result sets (SQL Server batches and
// stored procedures, MySQL CALL). The host asks for the extra grids only when
// the session advertises the capability; engines that carry one set per
// statement keep the ordinary Query path — that single grid is the truth.
type MultiQuerySession interface {
	QueryMulti(sqlText string, maxRows int) ([]proto.QueryResult, error)
}

// Updater is optionally implemented by Session types that support row-level
// DML, enabling the editable data grid. Values are passed as *string (nil =
// SQL NULL); pk carries the primary-key columns that identify the target row
// and must be non-empty. Sessions that do not implement Updater leave the
// grid read-only.
//
// Sessions that also implement BatchUpdater apply a whole commit atomically
// (single transaction with rollback); otherwise the UI falls back to calling
// UpdateRow/DeleteRow one statement at a time.
type Updater interface {
	UpdateRow(table string, pk, changes map[string]*string) error
	DeleteRow(table string, pk map[string]*string) error
	InsertRow(table string, values map[string]*string) error
}

// RowEdit pairs a primary key with the changed columns for a row update.
type RowEdit struct {
	PK      map[string]*string
	Changes map[string]*string
	// Expect is what the row held when it was read, for the columns Changes
	// writes. A session backed by the kernel turns it into the UPDATE's
	// optimistic predicate; a session that ignores it keeps the old behaviour.
	Expect map[string]*string
}

// BatchUpdater is optionally implemented by Updater sessions that can apply a
// whole commit inside one transaction. ddl is run as part of the same
// transaction (MySQL's implicit-commit statements like DDL/DCL still force
// the transaction to commit server-side, so they are best-effort but kept in
// order). Returns on the first error and rolls back so no partial change is
// persisted.
type BatchUpdater interface {
	ApplyChanges(table string, updates []RowEdit, deletes []map[string]*string, inserts []map[string]*string, ddl []string) error
}

// DatabaseCreator is optionally implemented by Session types that can create a
// new database on the server. It backs the in-app "new database" flow (the
// sidebar "+" and the open-database sheet's "新建..." button). charset/collation
// are passed as opts (e.g. {"charset":"utf8mb4"}); implementors must validate
// and quote them to avoid injection.
type DatabaseCreator interface {
	CreateDatabase(name string, opts map[string]string) error
}

// CanCreateDatabase reports whether a session can create databases. It goes
// through AsDatabaseCreator so decorators (pool / SSH capabilityWrapper, which
// always declare the forwarding method) and feature-aware sessions report the
// inner session's real capability.
func CanCreateDatabase(s Session) bool {
	_, ok := AsDatabaseCreator(s)
	return ok
}

// Canceller is optionally implemented by Session types that can terminate
// the statement currently running on the session (the editor's Cancel
// button, TablePlus process-list "Kill QUERY"). The builtin MySQL driver
// implements it via KILL QUERY on a separate connection.
type Canceller interface {
	KillQuery() error
}

// RebuildObserver is optionally implemented by Session types whose backing
// process or connection may be transparently rebuilt after a death (plugin
// sessions): the rebuild re-opens the server connection, so any server-side
// session state — manual transactions, temp tables, session variables,
// prepared statements — is irreversibly gone. The UI checks it where the user
// is about to rely on continuity and says so once.
type RebuildObserver interface {
	// TakeRebuilt reports whether the backing connection was rebuilt since
	// the last call (or session creation) and clears the flag — the
	// acknowledge-on-read shape, so a notice fires exactly once per rebuild.
	TakeRebuilt() bool
}

// Transactional is optionally implemented by Session types that support a
// manual transaction (TablePlus "Begin Transaction" mode). Begin starts a
// transaction; subsequent Query/Browse/DML run inside it until Commit or
// Rollback. InTransaction reports the current state so the UI can show the
// right controls and auto-rollback a transaction left open on disconnect.
type Transactional interface {
	Begin() error
	Commit() error
	Rollback() error
	InTransaction() bool
}

// Streamer is optionally implemented by Session types that can fetch a
// statement's result incrementally, emitting batches of up to `batch` rows as
// they are read from the server. This keeps memory bounded and lets the grid
// paint a large result progressively instead of blocking on one giant result
// set. The built-in MySQL driver streams from the cursor; plugin connections
// stream over a multi-frame protocol extension. emit receives the column
// metadata on the first call only (cols is nil afterwards); returning
// (false, err) stops the stream early. The returned QueryResult carries the
// aggregate rows affected (non-SELECT) and duration.
type Streamer interface {
	QueryStream(sqlText string, batch int, emit func(cols []proto.ColumnInfo, rows [][]*string) (bool, error)) (proto.QueryResult, error)
}

// Metricser is optionally implemented by Session types that can report a
// curated set of read-only server metrics (connections, uptime, cache hit
// ratio, ...). It backs the in-app server-metrics panel; sessions without it
// simply report no metrics.
type Metricser interface {
	Metrics() ([]proto.Metric, error)
}

// Pinger is optionally implemented by sessions that can check liveness with a
// native ping. The keepalive uses it instead of the SQL-only "SELECT 1", which
// would be an invalid (or worse, state-changing) command on a KV session.
type Pinger interface {
	Ping() error
}

// KeyFilter is optionally implemented by KV sessions that can narrow the key
// inventory on the server. SetKeyFilter("") clears the filter. The filter
// syntax is driver-specific: Redis treats glob metacharacters as a MATCH
// pattern and plain text as a substring.
type KeyFilter interface {
	SetKeyFilter(filter string)
}

// ValueEdit identifies one element-level write in a key/value store. Identity
// is the element's identity column as reported by Columns ("key" for a string's
// single row, otherwise "field", "index" or "member"), ID is that cell's value,
// Column is the writable value column ("value" or "score") and Value the new
// text.
type ValueEdit struct {
	Key      string
	Identity string
	ID       string
	Column   string
	Value    string
}

// ValueWriter is optionally implemented by KV sessions whose elements can be
// overwritten in place (Redis SET/HSET/LSET/ZADD). Unlike Updater there is no
// transaction, no NULL and no batch commit: the write reaches the server as
// soon as it is issued, and identity columns are never writable.
type ValueWriter interface {
	SetValue(edit ValueEdit) error
}

// KeyMeta describes a KV key's type and, when it expires, the remaining
// lifetime. Kind is the driver's key-type name (e.g. "string", "hash").
type KeyMeta struct {
	Kind   string
	TTL    time.Duration // meaningful only when HasTTL
	HasTTL bool
}

// ValuePager is the optional ability to read a collection key's value in
// windows: cursor "" starts the walk, the returned next continues it ("" =
// exhausted). Backed by the kernel's KeyPageReader; the value grid uses it
// for its 加载更多值 button instead of stopping at the first window forever.
// rows rides along the rendered result so the grid can append without
// re-reading.
type ValuePager interface {
	BrowseValuePage(key string, cursor string, limit int) (proto.QueryResult, [][]*string, string, bool, error)
}

// KeyAdmin is optionally implemented by KV sessions that can inspect and
// delete/rename keys, and change their expiry. RenameKey must refuse to
// overwrite an existing target, so a typo cannot destroy another key's value;
// SetKeyTTL with ttl <= 0 removes the expiry.
type KeyAdmin interface {
	KeyMeta(key string) (KeyMeta, error)
	DeleteKey(key string) error
	RenameKey(oldKey, newKey string) error
	SetKeyTTL(key string, ttl time.Duration) error
}

// ValueDeleter is optionally implemented by KV sessions that can remove one
// element in place (Redis HDEL/SREM/ZREM/XDEL). Identity "index" (lists are
// index-addressed) and "key" (a string's element is the key itself) are not
// deletable this way; use KeyAdmin.DeleteKey for the latter. Column and Value
// in the edit are unused: the element is identified by Key/Identity/ID.
type ValueDeleter interface {
	DeleteValue(edit ValueEdit) error
}

// KeyPager is optionally implemented by KV sessions whose key inventory is
// loaded a page at a time. The first page comes from Tables(); LoadMoreKeys
// appends the next page to that cached inventory and reports how many keys
// were added and whether another page remains. MoreKeys reports the latter
// without scanning, so the sidebar can show or hide a "load more" row.
type KeyPager interface {
	MoreKeys() bool
	LoadMoreKeys() (added int, more bool, err error)
}

// ErrQueryCancelled is returned by Query implementations whose in-flight
// statement was terminated by KillQuery (as opposed to a server error).
var ErrQueryCancelled = errors.New("query cancelled")

var (
	regMu   sync.RWMutex
	drivers = map[string]Dialer{}
)

// Register adds (or replaces) a driver. Called at startup for the built-in
// MySQL driver and for every discovered plugin.
//
// **内置驱动不可被插件遮蔽**：已注册的非插件（Plugin=false）驱动是编译进
// 二进制的实现，一个恰同名（fq-plugin-mysql.exe → code "mysql"）的插件进程
// 覆盖它 = 用户实际用的驱动悄悄换成了外部进程——不受信任、无审计、行为可能
// 不同。拒绝并保留内置；同名插件之间仍是先到先得（pluginhost 的 seen 去重）。
func Register(d Dialer) bool {
	regMu.Lock()
	defer regMu.Unlock()
	code := d.Info().Code
	if old, ok := drivers[code]; ok && !old.Info().Plugin {
		return false
	}
	drivers[code] = d
	return true
}

// Unregister removes a driver by its code. It is the inverse of Register and
// is used when a plugin is withdrawn, so the registry can return to the state
// it had before that plugin existed (a hot update / re-scan must be able to
// undo a registration, not merely overwrite it).
func Unregister(code string) {
	regMu.Lock()
	defer regMu.Unlock()
	delete(drivers, code)
}

// Driver looks a driver up by code ("mysql", "postgres", ...).
func Driver(code string) (Dialer, bool) {
	regMu.RLock()
	defer regMu.RUnlock()
	d, ok := drivers[code]
	return d, ok
}

// Drivers lists all registered drivers sorted by display name.
func Drivers() []DriverInfo {
	regMu.RLock()
	defer regMu.RUnlock()
	out := make([]DriverInfo, 0, len(drivers))
	for _, d := range drivers {
		out = append(out, d.Info())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Code < out[j].Code
	})
	return out
}

// DefaultPort reports the conventional port for a driver code ("" unknown).
func DefaultPort(code string) string {
	if d, ok := Driver(code); ok {
		return d.Info().DefaultPort
	}
	return ""
}

// IsKVDriver reports whether the registered driver metadata declares a
// key/value store. It answers only the pre-session chrome question; a live
// session's capabilities come from Capabilities instead.
func IsKVDriver(code string) bool {
	d, ok := Driver(code)
	return ok && d.Info().KV
}
