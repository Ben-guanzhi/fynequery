package main

import (
	"testing"
	"time"

	"fynequery/db"
	"fynequery/proto"
)

// fakeKVSession implements KeyAdmin so Capabilities classifies it as KV
// (SQL=false, Paging=false, Filter=false).
type fakeKVSession struct {
	*fakeSession
}

func (fakeKVSession) KeyMeta(string) (db.KeyMeta, error)      { return db.KeyMeta{}, nil }
func (fakeKVSession) DeleteKey(string) error                   { return nil }
func (fakeKVSession) RenameKey(string, string) error           { return nil }
func (fakeKVSession) SetKeyTTL(string, time.Duration) error    { return nil }
func (fakeKVSession) Browse(o db.BrowseOptions) (proto.QueryResult, error) {
	return proto.QueryResult{}, nil
}

// A Redis key has no WHERE and no OFFSET: the filter dialog and pager read
// Caps.Filter / Caps.Paging, never the driver's name string.
func TestRedisFilterAndPageNeverLeaveAsSQL(t *testing.T) {
	ws := newTestWorkspace()
	ws.conn = Connection{Driver: "postgres"} // name string says SQL; session caps say KV
	sess := fakeKVSession{&fakeSession{}}
	ws.sess = sess

	if ws.caps().Paging || ws.caps().Filter || ws.caps().SQL {
		t.Fatal("KV session must not report SQL paging or filtering even when conn.Driver is 'postgres'")
	}

	tab := &dataTableTab{name: "mykey", filterSQL: "id = 1"}
	ws.activeData = tab

	ws.gotoOffset(1)
	ws.applyFilter()
	if got := sess.browseCalls(); len(got) != 0 || len(sess.ran) != 0 {
		t.Fatalf("a KV session must never answer a page/filter, browsed: %v ran: %v", got, sess.ran)
	}
}

// A SQL session with an unrecognized driver name still pages through Browse
// because capability detection reads the session, not conn.Driver.
func TestSQLDriverFilteredPageStillQueries(t *testing.T) {
	ws := newTestWorkspace()
	ws.conn = Connection{Driver: "unknown_custom_sql"}
	sess := &fakeSession{}
	ws.sess = sess

	if !ws.caps().Paging || !ws.caps().Filter {
		t.Fatal("a SQL session must report paging and filtering regardless of driver name")
	}

	tab := &dataTableTab{name: "users", filterSQL: "id = 1", offset: -1}
	ws.filterSQL = tab.filterSQL
	ws.activeData = tab

	ws.applyFilter()
	var calls []db.BrowseOptions
	for range 200 {
		if calls = sess.browseCalls(); len(calls) > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(calls) == 0 {
		t.Fatal("expected a Browse call for a SQL session, got none")
	}
	last := calls[len(calls)-1]
	if last.Table != "users" || last.Where != "id = 1" || last.Offset != 0 {
		t.Fatalf("expected parameterized browse with WHERE, got %+v", last)
	}
}
