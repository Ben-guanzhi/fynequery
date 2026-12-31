package db

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/Ben-guanzhi/dbcore"
	_ "modernc.org/sqlite"

	"fynequery/proto"
)

func TestCapabilitiesDetectsSQLAndKV(t *testing.T) {
	empty := Capabilities(nil)
	if empty.SQL || empty.Paging || empty.KV {
		t.Fatalf("nil session caps = %+v", empty)
	}

	// poolFakeSession is a plain Session: SQL=true, Indexes=false.
	if c := Capabilities(&poolFakeSession{}); !c.SQL || !c.Paging || !c.Filter || c.KV || c.Indexes {
		t.Fatalf("plain session caps = %+v", c)
	}

	// fakePlainSession in ssh_test implements nothing extra; poolFakeSession
	// with IndexLister should flip Indexes on via unwrapping.
	s := &wrapIndexSession{Session: &poolFakeSession{}}
	if c := Capabilities(s); !c.Indexes {
		t.Fatalf("wrapped IndexLister session should report Indexes=true: %+v", c)
	}
}

type wrapIndexSession struct {
	Session
}

func (wrapIndexSession) ListIndexes(string, string) ([]dbcore.IndexInfo, error) { return nil, nil }

func TestRemoteSessionCapabilitiesFromPluginFeatures(t *testing.T) {
	// Legacy plugin that never advertised FeatureBrowsePage: it can serve the
	// first page only, so paging/filter must be false or the UI offers buttons
	// whose click is refused with ErrNotSupported.
	legacy := &remoteSession{p: &pluginProc{}}
	c := Capabilities(legacy)
	if !c.SQL || c.Paging || c.Filter || c.BrowsePage || c.Schema {
		t.Fatalf("legacy plugin caps = %+v, want SQL without structured paging/filter/schema", c)
	}
	modern := &remoteSession{p: &pluginProc{features: []string{proto.FeatureBrowsePage}}}
	if c := Capabilities(modern); !c.BrowsePage || !c.Schema || !c.Paging || !c.Filter {
		t.Fatalf("modern plugin caps = %+v", c)
	}
}

func TestIsKVDriverReadsDriverMetadata(t *testing.T) {
	if !IsKVDriver("redis") {
		t.Fatal("builtin redis driver must declare KV in its DriverInfo")
	}
	if IsKVDriver("mysql") {
		t.Fatal("mysql is a SQL driver and must not declare KV")
	}
	if IsKVDriver("no-such-driver") {
		t.Fatal("unknown driver codes must not report KV")
	}
}

func TestMySQLBrowseExecutesParameterizedSQL(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	sqlDB.SetMaxOpenConns(1)
	for _, stmt := range []string{
		`CREATE TABLE t ("id" INTEGER, "name" TEXT)`,
		`INSERT INTO t ("id", "name") VALUES (1, 'a'), (2, 'b'), (3, 'c'), (4, 'd')`,
	} {
		if _, err := sqlDB.Exec(stmt); err != nil {
			t.Fatalf("setup: %v", err)
		}
	}
	s := &mysqlSession{db: sqlDB}

	res, err := s.Browse(BrowseOptions{
		Table:  "t",
		Offset: 1,
		Limit:  2,
		Filter: []Filter{{Column: "name", Op: "not like", Value: "z"}},
		Sort:   []Sort{{Column: "id", Desc: true}},
		Where:  "id >= 1 OR id = 2",
	})
	if err != nil {
		t.Fatalf("Browse: %v", err)
	}
	got := res.StringRows()
	// WHERE (name NOT LIKE 'z') AND (id >= 1 OR id = 2) matches all ids;
	// ORDER BY id DESC gives [4,3,2,1], OFFSET 1 LIMIT 2 → [3, 2].
	if len(got) != 2 || got[0][0] == nil || *got[0][0] != "3" || got[1][0] == nil || *got[1][0] != "2" {
		t.Fatalf("Browse rows = %+v, want ids [3, 2]", got)
	}
}

func TestCapabilitiesExpandedFieldsAndFeatureOverrides(t *testing.T) {
	remote := &remoteSession{p: &pluginProc{features: []string{proto.FeatureCreateDBUnsupported}}}
	c := Capabilities(remote)
	if c.CreateDatabase {
		t.Fatalf("remote session with FeatureCreateDBUnsupported must have CreateDatabase=false: %+v", c)
	}
	if CanCreateDatabase(remote) {
		t.Fatal("CanCreateDatabase must be false when the plugin explicitly opts out of create.db")
	}
	err := remote.CreateDatabase("nope", nil)
	if !errors.Is(err, dbcore.ErrNotSupported) {
		t.Fatalf("CreateDatabase on opted-out plugin must return ErrNotSupported, got %v", err)
	}

	plain := Capabilities(bareSession{&poolFakeSession{}})
	if plain.Transactions || plain.Cancel || plain.Edit || plain.CreateDatabase || plain.Stream {
		t.Fatalf("bare session without optional interfaces must report false capabilities: %+v", plain)
	}

	// A capabilityWrapper unconditionally declares the methods; bare type
	// assertions lie. Capabilities and CanCreateDatabase must unwrap.
	wrapped := &capabilityWrapper{Session: &poolFakeSession{}}
	if CanCreateDatabase(wrapped) {
		t.Fatal("CanCreateDatabase must unwrap capabilityWrapper instead of trusting its forwarding method")
	}
}

func TestMySQLInTransactionClearsDeadTx(t *testing.T) {
	sqlDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	s := &mysqlSession{db: sqlDB}
	if s.InTransaction() {
		t.Fatal("no transaction expected initially")
	}
	tx, err := sqlDB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	s.tx = tx
	if !s.InTransaction() {
		t.Fatal("InTransaction should be true after assigning open tx")
	}
	// External rollback (or server-side rollback) finishes the tx handle.
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	// Query through the dead tx handle: surfaces sql.ErrTxDone and must clear s.tx.
	if _, err := s.queryOnce("SELECT 1", 10); err == nil {
		t.Fatal("query on rolled-back tx must fail")
	}
	if s.InTransaction() {
		t.Fatal("InTransaction must be false once the underlying tx handle is done")
	}
}

type bareSession struct{ Session }

func (b bareSession) Server() string { return b.Session.Server() }
