package main

// Command-history glue: the persistence itself lives in internal/history (no
// Fyne imports). This file keeps the path helpers and the disk-write
// serializer the sidebar holds.

import (
	"path/filepath"
	"sync"

	"fynequery/internal/history"
)

const maxCommandHistory = history.MaxEntries

// commandHistorySourceUser is the only source admitted into the user query
// history. Statements recorded with any other source are app work and never
// pollute Ctrl+Up recall or the History pane.
const commandHistorySourceUser = history.SourceUser

// commandHistoryPath is where the JSONL executed-statement history lives.
func commandHistoryPath() string {
	return filepath.Join(configDir(), "history.jsonl")
}

// legacyCommandHistoryPath is the pre-JSONL single-JSON-object file.
func legacyCommandHistoryPath() string {
	return filepath.Join(configDir(), "command-history.json")
}

type historyRec = history.Record

func isUserHistorySource(source string) bool { return history.IsUserSource(source) }

func loadCommandHistory() []historyRec {
	return history.Load(commandHistoryPath(), legacyCommandHistoryPath())
}

func appendCommandHistory(path string, rec historyRec) error {
	return history.Append(path, rec)
}

// saveCommandHistory writes the full snapshot atomically (tmp + rename) to
// path as JSONL. Used for cap compaction, favorite toggles, and migration.
// The path is resolved by the caller and passed in: the write runs on a
// background goroutine, so it must not re-read configDir() (an env override
// set for a test may already have been restored by the time it lands).
func saveCommandHistory(path string, entries []historyRec) error {
	return history.Save(path, entries)
}

// historyWriter serializes the history's disk writes and drops superseded
// snapshots. Append-only writes never drop: they run under mu in submission
// order. Snapshot rewrites (cap trim / favorite toggle) use gen so a stale
// rewrite never overwrites newer state.
type historyWriter struct {
	mu  sync.Mutex
	wg  sync.WaitGroup
	gen uint64
}
