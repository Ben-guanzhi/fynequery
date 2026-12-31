package db

import "github.com/Ben-guanzhi/dbcore"

// IndexLister is optionally implemented by Session types whose engine is served
// by a dbcore.SQLDriver. The Indexes pane then renders structured kernel
// metadata instead of parsing engine-specific catalog rows (information_schema,
// PRAGMA, …) in the UI layer.
//
// schema follows the kernel convention: MySQL passes the database name,
// PostgreSQL the schema, SQLite ignores it.
type IndexLister interface {
	ListIndexes(schema, table string) ([]dbcore.IndexInfo, error)
}

// AsIndexLister reports whether s can list indexes, unwrapping decorators
// (pool / SSH tunnel) so a wrapper's forwarding method is not mistaken for
// real support.
func AsIndexLister(s Session) (IndexLister, bool) { return asCapability[IndexLister](s) }
