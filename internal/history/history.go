// Package history persists the executed-statement log (config dir's
// history.jsonl) and v1 migration code. No Fyne imports: the persistence is
// testable on its own.
//
// Design (following the JSONL append-log pattern studied in architecture-studies):
//   - Appends are O_APPEND single-line writes, never whole-file rewrites per
//     statement. Whole-file atomic rewrites (tmp + rename) happen only when the
//     in-memory cap trims old entries or when a favorite flag changes.
//   - Entries carry Source: only source=user (interactive editor/query runs)
//     enters the history log; app-initiated work passes Source=app (or any
//     non-user source), which is a no-op for the user history.
//   - Legacy persistence in command-history.json (or a bare string list) is
//     migrated to history.jsonl on first load and the old file removed.
//   - A torn last line from a crash mid-append is skipped on load; every
//     earlier line still loads.
package history

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// MaxEntries caps the on-disk (and in-memory) history so the file cannot grow
// without bound over months of use. Oldest entries are dropped first.
const MaxEntries = 1000

// SourceUser is the only source admitted into the user query history.
// Statements recorded with any other source are app work and never pollute
// Ctrl+Up recall or the History pane.
const SourceUser = "user"

// Record is one executed statement plus the connection it ran on.
//
// Fav 是「收藏」标记：历史记下**所有**跑过的用户语句，收藏是标出来要反复用的。
// Source 区分执行发起方：仅 "user" 进入历史（空 Source 的旧数据迁移时也视为
// user，兼容升级前写入的收藏与手动执行记录）。
type Record struct {
	Stmt   string `json:"stmt"`
	Conn   string `json:"conn,omitempty"`
	Fav    bool   `json:"fav,omitempty"`
	Source string `json:"source,omitempty"`
	// TS is the Unix-millisecond timestamp when execution finished (0 on
	// legacy records written before timestamps were recorded).
	TS int64 `json:"ts,omitempty"`
	// DurationMS is the wall-clock duration of the run in milliseconds.
	DurationMS int64 `json:"durationMs,omitempty"`
	// Error is the failure reason ("" means the statement succeeded).
	// Failed user runs are still history: keeping them lets the user recall
	// and fix a statement that errored on first try.
	Error string `json:"error,omitempty"`
}

// legacyFile is the pre-JSONL on-disk shape: one JSON list of records.
type legacyFile struct {
	Entries []Record `json:"entries"`
}

// IsUserSource reports whether a source label belongs in user history.
// An empty source is accepted for backward compatibility with pre-source
// call sites (legacy entries and tests), and normalized to "user" on write.
func IsUserSource(source string) bool {
	return source == "" || source == SourceUser
}

// Load reads path (history.jsonl). If only the legacy file exists (or
// history.jsonl is absent and the legacy file has data), it migrates the
// legacy entries into path atomically and removes the legacy file. A torn
// trailing line is skipped, not fatal.
func Load(path, legacyPath string) []Record {
	entries := readJSONL(path)
	if len(entries) > MaxEntries {
		entries = entries[len(entries)-MaxEntries:]
	}
	if entries == nil {
		legacy := readLegacy(legacyPath)
		if len(legacy) > 0 {
			_ = Save(path, legacy)
			_ = os.Remove(legacyPath)
			entries = legacy
		}
	}
	for i := range entries {
		if entries[i].Source == "" {
			entries[i].Source = SourceUser
		}
	}
	return entries
}

func readJSONL(path string) []Record {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []Record
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil || rec.Stmt == "" {
			// Torn tail (crash mid-append) or garbage line: skip it.
			continue
		}
		if !IsUserSource(rec.Source) {
			continue
		}
		out = append(out, rec)
	}
	return out
}

func readLegacy(path string) []Record {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var f legacyFile
	if err := json.Unmarshal(raw, &f); err == nil {
		return f.Entries
	}
	var legacy []string
	if err := json.Unmarshal(raw, &legacy); err == nil {
		out := make([]Record, 0, len(legacy))
		for _, s := range legacy {
			out = append(out, Record{Stmt: s, Source: SourceUser})
		}
		return out
	}
	return nil
}

// Append appends one record to path as a single JSONL line using O_APPEND.
// The caller must have already filtered by source and resolved path on the
// caller's goroutine.
func Append(path string, rec Record) error {
	if rec.Source == "" {
		rec.Source = SourceUser
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}

// Save writes the full snapshot atomically (tmp + rename) to path as JSONL.
// Used for cap compaction, favorite toggles, and migration. The path is
// resolved by the caller and passed in: the write runs on a background
// goroutine, so it must not re-read the config dir (an env override set for
// a test may already have been restored by the time it lands).
func Save(path string, entries []Record) error {
	var sb strings.Builder
	for _, rec := range entries {
		if !IsUserSource(rec.Source) {
			continue
		}
		if rec.Source == "" {
			rec.Source = SourceUser
		}
		line, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		sb.Write(line)
		sb.WriteByte('\n')
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(sb.String()), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
