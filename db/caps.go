package db

// BrowseOptions parameterizes a table browse. SQL sessions push Schema, Limit,
// Offset, Filter, Sort and Where down into dialect SQL; non-SQL sessions (Redis)
// honour Limit only and refuse the SQL-only fields with ErrNotSupported rather
// than ignoring them.
type BrowseOptions struct {
	Table  string
	Schema string
	Limit  int
	Offset int
	Filter []Filter
	Sort   []Sort
	Where  string // raw WHERE body without the leading WHERE keyword
}

// Filter is one structured filter predicate (Column Op Value, or IS [NOT] NULL).
// For Op "in" / "not in", Value is a comma-separated list of values.
type Filter struct {
	Column string
	Op     string
	Value  string
}

// Sort is one ORDER BY key.
type Sort struct {
	Column string
	Desc   bool
}

// Caps aggregates a session's capabilities in one place so UI menus, toolbar
// buttons and panes read a single struct instead of repeating type assertions
// or switching on the driver's name string (the "capability table drives UI"
// principle). Values come from the session's real interfaces or plugin feature
// declarations — never guessed from a driver name string.
type Caps struct {
	// SQL reports whether Browse/Query speak SQL (WHERE, LIMIT/OFFSET).
	SQL bool
	// Paging reports whether Offset/Limit page browsing is supported. It
	// follows the structured-page capability: a session without it can only
	// serve a first page, so the UI must hide paging rather than fail on click.
	Paging bool
	// Filter reports whether Browse can apply WHERE predicates. Like Paging,
	// it requires structured browse pages; legacy plugins report false.
	Filter bool
	// BrowsePage reports support for structured pages (Offset/Schema/Sort).
	// A legacy plugin without the browsePage method reports false; simple
	// first-page browsing still works through plain browse.
	BrowsePage bool
	// Schema reports whether browsing can qualify tables with a schema name.
	Schema bool
	// KV reports a key/value session (Redis) rather than relational tables.
	KV bool
	// Indexes reports support for the Indexes metadata pane.
	Indexes bool
	// Transactions reports support for manual BEGIN/COMMIT/ROLLBACK.
	Transactions bool
	// Cancel reports support for cancelling the running statement (KillQuery).
	Cancel bool
	// Edit reports support for writing staged row edits (BatchUpdater/Updater).
	Edit bool
	// CreateDatabase reports support for CREATE DATABASE from the UI.
	CreateDatabase bool
	// Stream reports support for incremental result streaming.
	Stream bool
}

// Capabilities inspects s (unwrapping decorators via asCapability) and returns
// its capability table. Capability probes never switch on driver name strings:
// each field reflects either an inner capability interface or an explicit
// plugin feature declaration.
func Capabilities(s Session) Caps {
	if s == nil {
		return Caps{}
	}
	if _, ok := AsKeyAdmin(s); ok {
		_, tx := AsTransactional(s)
		return Caps{KV: true, Transactions: tx}
	}
	_, indexed := AsIndexLister(s)
	_, tx := AsTransactional(s)
	_, cancel := AsCanceller(s)
	_, stream := AsStreamer(s)
	_, batch := AsBatchUpdater(s)
	_, single := AsUpdater(s)
	_, create := AsDatabaseCreator(s)
	c := Caps{
		SQL: true, Paging: true, Filter: true, BrowsePage: true, Schema: true,
		Indexes: indexed, Transactions: tx, Cancel: cancel, Stream: stream,
		Edit: batch || single, CreateDatabase: create,
	}
	if pb, ok := asCapability[browseCapabilitySource](s); ok {
		// Structured pages carry Offset/Schema/Filter/Sort. A plugin built
		// without FeatureBrowsePage still serves the first page through the
		// baseline browse call, but cannot honour offsets or predicates:
		// report that honestly so the UI hides paging/filter controls.
		c.BrowsePage = pb.supportsBrowsePage()
		c.Schema = c.BrowsePage
		c.Paging = c.BrowsePage
		c.Filter = c.BrowsePage
	}
	// Feature-aware sessions (remote plugins) refine interfaces that are
	// implemented on the wrapper for all plugin processes.
	if ft, ok := asCapability[txCapabilitySource](s); ok {
		c.Transactions = tx && ft.supportsTransactions()
	}
	if fc, ok := asCapability[createDBCapabilitySource](s); ok {
		c.CreateDatabase = create && fc.supportsCreateDatabase()
	}
	return c
}

type txCapabilitySource interface {
	supportsTransactions() bool
}

type createDBCapabilitySource interface {
	supportsCreateDatabase() bool
}

type browseCapabilitySource interface {
	supportsBrowsePage() bool
}
