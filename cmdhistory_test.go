package main

// Command-history persistence: JSONL append log, source tagging and migration.

import (
	"errors"
	"os"
	"strconv"
	"testing"
)

func TestCommandHistoryFavoritesRoundTrip(t *testing.T) {
	t.Setenv("FYNEQUERY_CONFIG_DIR", t.TempDir())
	entries := []historyRec{
		{Stmt: "SELECT 1", Conn: "dev", Fav: true},
		{Stmt: "SELECT 2", Conn: "dev", Fav: false},
		{Stmt: "SELECT 3", Fav: true},
	}
	if err := saveCommandHistory(commandHistoryPath(), entries); err != nil {
		t.Fatalf("save: %v", err)
	}
	got := loadCommandHistory()
	if len(got) != len(entries) {
		t.Fatalf("loaded %d entries, want %d", len(got), len(entries))
	}
	for i := range entries {
		if got[i].Fav != entries[i].Fav {
			t.Errorf("entry %d fav = %v, want %v", i, got[i].Fav, entries[i].Fav)
		}
		if got[i].Source != commandHistorySourceUser {
			t.Errorf("entry %d source = %q, want user", i, got[i].Source)
		}
	}
}

func TestCommandHistoryLegacyWithoutFavMigrates(t *testing.T) {
	t.Setenv("FYNEQUERY_CONFIG_DIR", t.TempDir())
	raw := `{"entries":[{"stmt":"SELECT 1","conn":"dev"}]}`
	if err := os.WriteFile(legacyCommandHistoryPath(), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	got := loadCommandHistory()
	if len(got) != 1 || got[0].Fav || got[0].Stmt != "SELECT 1" || got[0].Source != commandHistorySourceUser {
		t.Fatalf("legacy migration = %+v", got)
	}
	// Legacy file must be removed after migration and history.jsonl written.
	if _, err := os.Stat(legacyCommandHistoryPath()); !os.IsNotExist(err) {
		t.Fatalf("legacy command-history.json must be removed after migration: %v", err)
	}
	if _, err := os.Stat(commandHistoryPath()); err != nil {
		t.Fatalf("history.jsonl must exist after migration: %v", err)
	}
}

func TestCommandHistoryRoundTrip(t *testing.T) {
	t.Setenv("FYNEQUERY_CONFIG_DIR", t.TempDir())
	entries := []historyRec{
		{Stmt: "SELECT 1", Conn: "dev"},
		{Stmt: "SET k v", Conn: "dev"},
		{Stmt: "SELECT 'a;b'"},
	}
	if err := saveCommandHistory(commandHistoryPath(), entries); err != nil {
		t.Fatalf("save: %v", err)
	}
	got := loadCommandHistory()
	if len(got) != len(entries) {
		t.Fatalf("loaded %d entries, want %d: %v", len(got), len(entries), got)
	}
	for i := range entries {
		if got[i].Stmt != entries[i].Stmt || got[i].Conn != entries[i].Conn {
			t.Fatalf("entry %d = %+v, want %+v", i, got[i], entries[i])
		}
	}
}

// JSONL tolerates a torn trailing line from a crash mid-append: earlier lines
// still load, and the torn line is skipped. Non-user source lines are filtered.
func TestCommandHistoryTornTailAndSourceFilter(t *testing.T) {
	t.Setenv("FYNEQUERY_CONFIG_DIR", t.TempDir())
	content := "{\"stmt\":\"SELECT 1\",\"conn\":\"dev\",\"source\":\"user\"}\n" +
		"{\"stmt\":\"SELECT * FROM sqlite_master\",\"source\":\"app\"}\n" +
		"{\"stmt\":\"SELECT 2\",\"source\":\"user\"}\n" +
		"{\"stmt\":\"SELECT 3\",\"source\":\"use"
	if err := os.WriteFile(commandHistoryPath(), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	got := loadCommandHistory()
	if len(got) != 2 || got[0].Stmt != "SELECT 1" || got[1].Stmt != "SELECT 2" {
		t.Fatalf("torn-tail load = %+v, want [SELECT 1, SELECT 2]", got)
	}
}

// Missing file: empty history, no error.
func TestCommandHistoryMissingFile(t *testing.T) {
	t.Setenv("FYNEQUERY_CONFIG_DIR", t.TempDir())
	if got := loadCommandHistory(); got != nil {
		t.Fatalf("missing file must load as nil, got %v", got)
	}
}

// App-source statements never enter user history in memory or on disk.
func TestCommandHistorySourceFilterOnAppend(t *testing.T) {
	t.Setenv("FYNEQUERY_CONFIG_DIR", t.TempDir())
	s := newSidebar(nil, nil)
	s.appendHistorySource("SELECT * FROM information_schema.tables", "dev", "app")
	s.appendHistorySource("SHOW GLOBAL STATUS", "dev", "monitor")
	s.appendHistory("SELECT * FROM users", "dev")
	if len(s.history) != 1 || s.history[0].Stmt != "SELECT * FROM users" {
		t.Fatalf("in-memory history must keep only user statements, got %+v", s.history)
	}
	if err := saveCommandHistory(commandHistoryPath(), append(s.history, historyRec{Stmt: "SELECT app", Source: "app"})); err != nil {
		t.Fatal(err)
	}
	if got := loadCommandHistory(); len(got) != 1 || got[0].Stmt != "SELECT * FROM users" {
		t.Fatalf("disk history must exclude app entries, got %+v", got)
	}
}

func TestCommandHistoryAppendWritesJSONL(t *testing.T) {
	t.Setenv("FYNEQUERY_CONFIG_DIR", t.TempDir())
	if err := appendCommandHistory(commandHistoryPath(), historyRec{Stmt: "SELECT 1", Source: "user"}); err != nil {
		t.Fatal(err)
	}
	// Appending must NOT overwrite the first line.
	if err := appendCommandHistory(commandHistoryPath(), historyRec{Stmt: "SELECT 2", Source: "user"}); err != nil {
		t.Fatal(err)
	}
	got := loadCommandHistory()
	if len(got) != 2 || got[0].Stmt != "SELECT 1" || got[1].Stmt != "SELECT 2" {
		t.Fatalf("appended JSONL = %+v", got)
	}
}

// 有界: 追加超过上限后,最老的先丢弃,内存与磁盘都不会无限膨胀。
func TestCommandHistoryCap(t *testing.T) {
	t.Setenv("FYNEQUERY_CONFIG_DIR", t.TempDir())
	s := newSidebar(nil, nil)
	for i := 0; i < maxCommandHistory+50; i++ {
		s.appendHistory("SELECT "+itoa(i), "")
	}
	if len(s.history) != maxCommandHistory {
		t.Fatalf("history must be capped at %d, got %d", maxCommandHistory, len(s.history))
	}
	s.histW.wg.Wait() // let background JSONL appends/compactions land before TempDir cleanup
	// 最老的 50 条被丢弃: 首条应是第 50 次执行的语句。
	if s.history[0].Stmt != "SELECT 50" {
		t.Fatalf("oldest entries must be dropped, got %.50s", s.history[0].Stmt)
	}
	if s.history[len(s.history)-1].Stmt != "SELECT "+itoa(maxCommandHistory+49) {
		t.Fatalf("newest entry wrong, got %.50s", s.history[len(s.history)-1].Stmt)
	}
}

// 侧栏构造时载入持久化的历史: 重启后 Ctrl+Up 仍能翻回上次的语句。
func TestCommandHistorySidebarLoads(t *testing.T) {
	t.Setenv("FYNEQUERY_CONFIG_DIR", t.TempDir())
	saveCommandHistory(commandHistoryPath(), []historyRec{{Stmt: "SELECT 1", Conn: ""}, {Stmt: "SELECT 2", Conn: ""}})
	s := newSidebar(nil, nil)
	if len(s.history) != 2 || s.history[0].Stmt != "SELECT 1" || s.history[1].Stmt != "SELECT 2" {
		t.Fatalf("sidebar must load persisted history, got %v", s.history)
	}
}

func itoa(i int) string { return strconv.Itoa(i) }

func TestCommandHistoryRunMetadataRoundTrip(t *testing.T) {
	t.Setenv("FYNEQUERY_CONFIG_DIR", t.TempDir())
	s := newSidebar(nil, nil)
	s.appendHistoryRun("SELECT ok", "dev", commandHistorySourceUser, 42, nil)
	s.appendHistoryRun("SELECT broken syntax FROM", "dev", commandHistorySourceUser, 17, errors.New("syntax\nerror   near FROM"))
	s.appendHistoryRun("SELECT app", "dev", "app", 5, nil)

	// Drain async JSONL appends via gen barrier: rewrite snapshot atomically and read back.
	s.histW.wg.Wait()
	if err := saveCommandHistory(commandHistoryPath(), s.history); err != nil {
		t.Fatal(err)
	}
	got := loadCommandHistory()
	if len(got) != 2 {
		t.Fatalf("expected 2 user entries (app excluded), got %+v", got)
	}
	if got[0].TS <= 0 || got[0].DurationMS != 42 || got[0].Error != "" {
		t.Fatalf("success metadata = %+v", got[0])
	}
	if got[1].Error != "syntax error near FROM" || got[1].DurationMS != 17 {
		t.Fatalf("failure metadata = %+v", got[1])
	}
}
