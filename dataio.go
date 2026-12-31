package main

// Data import / export: save the current result set to a CSV/JSON/SQL file, and
// import rows from a CSV/JSON file into the open table. Export reuses the
// grid's existing renderers; import maps the file's columns onto the table's
// columns and inserts through the session's BatchUpdater (one atomic
// transaction) with a Safe Mode gate.

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/storage"
	"fyne.io/fyne/v2/widget"

	"fynequery/db"
)

// exportRows asks for a format, then a destination file, and writes the whole
// fetched result set there.
func (t *dataTable) exportRows(w fyne.Window) {
	if t.window == nil {
		return
	}
	formats := []string{"CSV", "JSON", "SQL INSERT"}
	sel := widget.NewSelect(formats, nil)
	sel.SetSelected("CSV")

	var dlg dialog.Dialog
	cancel := widget.NewButton("Cancel", func() { dlg.Hide() })
	next := widget.NewButton("Save…", func() {
		format := sel.Selected
		dlg.Hide()
		fileName, filter := exportFileMeta(format)
		// 快照网格数据（只 shallow-copy 前 maxCopyRows 行的指针与 dirty 表），
		// 让渲染在 worker 里做，不阻塞 UI 线程，也不与后续编辑竞争。
		snap := t.exportSnapshot()
		save := dialog.NewFileSave(func(wc fyne.URIWriteCloser, err error) {
			if err != nil {
				dialog.NewError(err, w).Show()
				return
			}
			if wc == nil {
				return
			}
			safeGo("export", func() {
				content := snap.exportContent(format)
				_, werr := wc.Write([]byte(content))
				cerr := wc.Close()
				if werr != nil {
					safeDo(func() { dialog.NewError(werr, w).Show() })
					return
				}
				if cerr != nil {
					safeDo(func() { dialog.NewError(cerr, w).Show() })
				}
			})
		}, w)
		save.SetFilter(filter)
		save.SetFileName(fileName)
		save.Show()
	})
	next.Importance = widget.HighImportance

	body := container.NewVBox(
		widget.NewLabel(fmt.Sprintf("Export %d fetched row(s) to a file", min(len(t.data.Rows), maxCopyRows))),
		widget.NewForm(widget.NewFormItem("Format", sel)),
		container.NewHBox(layout.NewSpacer(), cancel, next),
	)
	dlg = dialog.NewCustom("Export", "", body, w)
	dlg.Resize(fyne.NewSize(380, 180))
	dlg.Show()
}

// exportFileMeta returns the default filename and file filter for a format.
func exportFileMeta(format string) (fileName string, filter storage.FileFilter) {
	switch format {
	case "JSON":
		return "export.json", storage.NewExtensionFileFilter([]string{".json"})
	case "SQL INSERT":
		return "export.sql", storage.NewExtensionFileFilter([]string{".sql"})
	default:
		return "export.csv", storage.NewExtensionFileFilter([]string{".csv"})
	}
}

// exportSnapshot shallow-copies the parts of the grid the renderers read
// (rows capped at maxCopyRows, dirty overlay, dialect), so rendering can run
// off the UI thread without racing later edits.
func (t *dataTable) exportSnapshot() *dataTable {
	snap := &dataTable{driver: t.driver, tableName: t.tableName}
	n := len(t.data.Rows)
	if n > maxCopyRows {
		n = maxCopyRows
	}
	rows := make([][]*string, n)
	for i := 0; i < n; i++ {
		rows[i] = append([]*string(nil), t.data.Rows[i]...)
	}
	data := &TableData{Cols: append([]ColumnInfo(nil), t.data.Cols...), Rows: rows}
	if len(t.dirty) > 0 {
		dirty := make(map[int]map[int]*string, len(t.dirty))
		for r, m := range t.dirty {
			cp := make(map[int]*string, len(m))
			for c, v := range m {
				cp[c] = v
			}
			dirty[r] = cp
		}
		snap.dirty = dirty
	}
	snap.data = data
	return snap
}

// exportContent renders the snapshot in the chosen format.
func (t *dataTable) exportContent(format string) string {
	switch format {
	case "JSON":
		return t.allJSON()
	case "SQL INSERT":
		return t.allInserts()
	default:
		return t.allCSV()
	}
}

// importData imports rows from a CSV/JSON file into the currently open table.
func (ws *workspace) importData() {
	sess := ws.liveSession()
	if sess == nil || ws.tableName == "" {
		showInfo(ws.window, "Import Data", "Open a table first.")
		return
	}
	table := ws.tableName
	open := dialog.NewFileOpen(func(rc fyne.URIReadCloser, err error) {
		if err != nil {
			dialog.NewError(err, ws.window).Show()
			return
		}
		if rc == nil {
			return
		}
		name := ""
		if u := rc.URI(); u != nil {
			name = strings.ToLower(u.Name())
		}
		// The read + parse runs on a worker: a large dump (hundreds of MB)
		// read synchronously in the Fyne callback freezes the whole window
		// and doubles the resident memory while parsing.
		safeGo("importRead", func() {
			data, rerr := io.ReadAll(rc)
			rc.Close()
			if rerr != nil {
				safeDo(func() { dialog.NewError(rerr, ws.window).Show() })
				return
			}
			rows, headers, perr := parseImport(data, name)
			if perr != nil {
				safeDo(func() { dialog.NewError(perr, ws.window).Show() })
				return
			}
			if len(rows) == 0 {
				safeDo(func() { showInfo(ws.window, "Import Data", "No data rows found in the file.") })
				return
			}
			safeDo(func() { ws.confirmImport(sess, table, headers, rows) })
		})
	}, ws.window)
	open.SetFilter(storage.NewExtensionFileFilter([]string{".csv", ".json"}))
	open.Show()
}

// parseImport reads CSV or JSON (auto-detected from the filename or a leading
// '[') into rows keyed by column header. Empty CSV fields and JSON nulls become
// SQL NULL (nil). The bytes are decoded first (BOM/UTF-16/GB18030), so a
// Chinese-language export arrives as text rather than mojibake.
func parseImport(data []byte, name string) (rows []map[string]*string, headers []string, err error) {
	data = decodeImportBytes(data)
	trimmed := strings.TrimSpace(string(data))
	isJSON := strings.HasSuffix(name, ".json") || strings.HasPrefix(trimmed, "[")
	if isJSON {
		var raw []map[string]interface{}
		if err := json.Unmarshal(data, &raw); err != nil {
			return nil, nil, fmt.Errorf("parse JSON: %w", err)
		}
		seen := map[string]bool{}
		for _, obj := range raw {
			row := make(map[string]*string, len(obj))
			for k, v := range obj {
				seen[k] = true
				row[k] = jsonValue(v)
			}
			rows = append(rows, row)
		}
		headers = make([]string, 0, len(seen))
		for k := range seen {
			headers = append(headers, k)
		}
		sort.Strings(headers)
		return rows, headers, nil
	}

	r := csv.NewReader(bytes.NewReader(data))
	r.FieldsPerRecord = -1 // tolerate ragged rows
	recs, cerr := r.ReadAll()
	if cerr != nil {
		return nil, nil, fmt.Errorf("parse CSV: %w", cerr)
	}
	if len(recs) == 0 {
		return nil, nil, nil
	}
	headers = recs[0]
	for _, rec := range recs[1:] {
		row := make(map[string]*string, len(headers))
		for i, h := range headers {
			if i >= len(rec) {
				break
			}
			if rec[i] == "" {
				row[h] = nil
			} else {
				s := rec[i]
				row[h] = &s
			}
		}
		rows = append(rows, row)
	}
	return rows, headers, nil
}

// jsonValue converts a decoded JSON value into a *string cell (nil = NULL).
func jsonValue(v interface{}) *string {
	switch t := v.(type) {
	case nil:
		return nil
	case string:
		return &t
	case float64:
		s := strconv.FormatFloat(t, 'f', -1, 64)
		return &s
	case bool:
		s := strconv.FormatBool(t)
		return &s
	default:
		b, _ := json.Marshal(t)
		s := string(b)
		return &s
	}
}

// confirmImport resolves the file's headers against the table's columns, builds
// the insert rows and asks for confirmation before writing.
func (ws *workspace) confirmImport(sess db.Session, table string, headers []string, rows []map[string]*string) {
	safeGo("import.columns", func() {
		cols, err := sess.Columns(table)
		safeDo(func() {
			if err != nil {
				dialog.NewError(err, ws.window).Show()
				return
			}
			byLower := make(map[string]string, len(cols))
			for _, c := range cols {
				byLower[strings.ToLower(c.Name)] = c.Name
			}
			var matched, skipped []string
			for _, h := range headers {
				if _, ok := byLower[strings.ToLower(h)]; ok {
					matched = append(matched, h)
				} else {
					skipped = append(skipped, h)
				}
			}
			if len(matched) == 0 {
				showInfo(ws.window, "Import Data", "None of the file's columns match the table's columns.")
				return
			}
			inserts := make([]map[string]*string, 0, len(rows))
			for _, row := range rows {
				ins := make(map[string]*string, len(matched))
				for _, h := range matched {
					if v, ok := row[h]; ok {
						ins[byLower[strings.ToLower(h)]] = v
					}
				}
				inserts = append(inserts, ins)
			}
			ws.runImport(sess, table, matched, skipped, inserts)
		})
	})
}

// runImport confirms the row/column counts, gates on Safe Mode, then writes the
// rows atomically (BatchUpdater) or one-by-one (Updater).
func (ws *workspace) runImport(sess db.Session, table string, matched, skipped []string, inserts []map[string]*string) {
	msg := fmt.Sprintf("Import %d row(s) into %q?\nColumns: %s", len(inserts), table, strings.Join(matched, ", "))
	if len(skipped) > 0 {
		msg += fmt.Sprintf("\n\nIgnored (no matching column): %s", strings.Join(skipped, ", "))
	}
	msg += "\n\nEmpty fields are imported as NULL."
	dialog.NewConfirm("Import Data", msg, func(ok bool) {
		if !ok {
			return
		}
		gateSafeMode(ws.window, ws.conn, "IMPORT "+table, func() {
			progress := dialog.NewProgressInfinite("Import", "Inserting rows…", ws.window)
			progress.Show()
			safeGo("import", func() {
				derr := ws.applyImports(sess, table, inserts)
				safeDo(func() {
					progress.Hide()
					if derr != nil {
						dialog.NewError(derr, ws.window).Show()
						return
					}
					showInfo(ws.window, "Import", fmt.Sprintf("Imported %d row(s) into %q.", len(inserts), table))
					ws.reloadTable()
				})
			})
		})
	}, ws.window).Show()
}

// applyImports writes the rows through the session: one atomic batch when a
// BatchUpdater is available, otherwise row by row.
func (ws *workspace) applyImports(sess db.Session, table string, inserts []map[string]*string) error {
	if b, ok := db.AsBatchUpdater(sess); ok {
		return b.ApplyChanges(table, nil, nil, inserts, nil)
	}
	up, ok := db.AsUpdater(sess)
	if !ok {
		return fmt.Errorf("this connection does not support editing")
	}
	for _, ins := range inserts {
		if err := up.InsertRow(table, ins); err != nil {
			return err
		}
	}
	return nil
}
