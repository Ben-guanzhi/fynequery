package main

// Editable data grid (TablePlus "edit mode"): double-click a cell to change
// its value, mark rows for deletion, then Commit (applies UPDATE/DELETE to the
// database) or Rollback. Only sessions implementing db.Updater (MySQL/MariaDB)
// can commit; the toolbar Edit button toggles the mode and the bottom bar
// shows a transaction strip while there are unsaved changes.

import (
	"fmt"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/widget"

	"fynequery/db"
)

// ---- dataTable editing state ----------------------------------------------

func (t *dataTable) hasPK() bool {
	for _, c := range t.data.Cols {
		if c.Key == "PK" {
			return true
		}
	}
	return false
}

func (t *dataTable) pkIndexes() []int {
	var out []int
	for i, c := range t.data.Cols {
		if c.Key == "PK" {
			out = append(out, i)
		}
	}
	return out
}

// setEditable turns editing on/off; it stays off for tables without a primary
// key (rows could not be identified).
func (t *dataTable) setEditable(e bool) {
	if e && !t.hasPK() {
		e = false
	}
	t.editable = e
	t.pkCols = nil
	if e {
		t.pkCols = t.pkIndexes()
	}
	t.Refresh()
}

func (t *dataTable) changeCount() int {
	n := len(t.deleted) + len(t.inserted)
	for _, m := range t.dirty {
		n += len(m)
	}
	return n
}

func (t *dataTable) clearDirty() {
	// Drop any staged (pending-insert) rows from the view first.
	if len(t.inserted) > 0 {
		var kept [][]*string
		for i, r := range t.data.Rows {
			if !t.inserted[i] {
				kept = append(kept, r)
			}
		}
		t.data.Rows = kept
		t.data.Fetched = len(t.data.Rows)
		if t.status != nil {
			t.status.setRows(t.data.Fetched, t.data.Total, false)
		}
	}
	t.dirty = nil
	t.deleted = nil
	t.inserted = nil
	t.Refresh()
	if t.onDirty != nil {
		t.onDirty()
	}
}

// stageInsert appends a pending new row (Add Row) instead of writing it to the
// database immediately. It rides the same Commit / Rollback / Preview strip as
// cell edits and deletions. Returns the new row index.
func (t *dataTable) stageInsert(values map[string]*string) int {
	row := make([]*string, len(t.data.Cols))
	for i, c := range t.data.Cols {
		if v, ok := values[c.Name]; ok {
			row[i] = v
		}
	}
	t.data.Rows = append(t.data.Rows, row)
	idx := len(t.data.Rows) - 1
	if t.inserted == nil {
		t.inserted = map[int]bool{}
	}
	t.inserted[idx] = true
	t.data.Fetched = len(t.data.Rows)
	if t.data.Fetched > t.data.Total {
		t.data.Total = t.data.Fetched
	}
	if t.status != nil {
		t.status.setRows(t.data.Fetched, t.data.Total, false)
	}
	t.Refresh()
	if t.rows != nil {
		t.rows.ensureVisible(idx)
	}
	if t.onDirty != nil {
		t.onDirty()
	}
	return idx
}

func (t *dataTable) setCell(row, col int, v *string) {
	// Compare against the stored (original) value: setting a cell back to its
	// original value is not a change and must not create a phantom pending edit.
	var orig *string
	if row >= 0 && row < len(t.data.Rows) {
		orig = cellStr(t.data.Rows[row], col)
	}
	if ptrEqual(orig, v) {
		t.revertCell(row, col)
		return
	}
	if t.dirty == nil {
		t.dirty = map[int]map[int]*string{}
	}
	if t.dirty[row] == nil {
		t.dirty[row] = map[int]*string{}
	}
	t.dirty[row][col] = v
	// S-02：记录最近一次改动，供 Ctrl+Z 的单步回退。
	t.undoRow, t.undoCol, t.undoHas = row, col, true
	t.Refresh()
	if t.onDirty != nil {
		t.onDirty()
	}
}

// ptrEqual reports whether two *string values are both nil or hold equal text
// (used to detect no-op cell edits).
func ptrEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func (t *dataTable) revertCell(row, col int) {
	if m := t.dirty[row]; m != nil {
		delete(m, col)
		if len(m) == 0 {
			delete(t.dirty, row)
		}
	}
	// 这一格不再是待提交改动：单步撤销的记录随之失效。
	if t.undoHas && t.undoRow == row && t.undoCol == col {
		t.undoHas = false
	}
	t.Refresh()
	if t.onDirty != nil {
		t.onDirty()
	}
}

// undoLast reverts the most recent pending cell change (S-02
// single-undo-gesture). Only one step: dirty is a map without order, so a
// multi-step undo needs a stack — the contract's next step. Reports whether
// something was reverted, so the caller can leave the key alone when there
// was nothing of ours to undo (the focused editor keeps its own text undo).
func (t *dataTable) undoLast() bool {
	if !t.undoHas {
		return false
	}
	row, col := t.undoRow, t.undoCol
	t.undoHas = false
	if _, dirty := t.dirty[row][col]; !dirty {
		return false
	}
	t.revertCell(row, col)
	return true
}

// markSelectedDeleted flags the selected row for deletion.
func (t *dataTable) markSelectedDeleted() bool {
	if t.selRow < 0 || t.selRow >= len(t.data.Rows) {
		return false
	}
	if t.deleted == nil {
		t.deleted = map[int]bool{}
	}
	t.deleted[t.selRow] = true
	delete(t.dirty, t.selRow) // an edited-then-deleted row is simply deleted
	t.Refresh()
	if t.onDirty != nil {
		t.onDirty()
	}
	return true
}

// pkOf builds the primary-key column/value map that identifies a row.
func (t *dataTable) pkOf(row int) map[string]*string {
	if row >= len(t.data.Rows) {
		return nil
	}
	pk := map[string]*string{}
	for _, ci := range t.pkCols {
		if ci < len(t.data.Cols) && ci < len(t.data.Rows[row]) {
			pk[t.data.Cols[ci].Name] = t.data.Rows[row][ci]
		}
	}
	return pk
}

type rowUpdate struct {
	pk      map[string]*string
	changes map[string]*string
	// expect is what the row held when the page was read, for exactly the
	// columns `changes` writes. The kernel puts it into the UPDATE's WHERE, so a
	// row another writer edited after this page was loaded stops matching
	// instead of being silently overwritten.
	expect map[string]*string
}

// pending snapshots the unsaved edits and deletions for commit (UI thread).
func (t *dataTable) pending() (updates []rowUpdate, deletes, inserts []map[string]*string) {
	for row, m := range t.dirty {
		if t.deleted[row] || len(m) == 0 || row >= len(t.data.Rows) {
			continue
		}
		pk := t.pkOf(row)
		if len(pk) == 0 {
			continue
		}
		changes := map[string]*string{}
		expect := map[string]*string{}
		for col, v := range m {
			if col >= len(t.data.Cols) {
				continue
			}
			name := t.data.Cols[col].Name
			changes[name] = v
			// The loaded row, not the edited one: a guard built from the new
			// value would always match and detect nothing.
			if col < len(t.data.Rows[row]) {
				expect[name] = t.data.Rows[row][col]
			}
		}
		updates = append(updates, rowUpdate{pk: pk, changes: changes, expect: expect})
	}
	for row := range t.deleted {
		if row >= len(t.data.Rows) {
			continue
		}
		if pk := t.pkOf(row); len(pk) > 0 {
			deletes = append(deletes, pk)
		}
	}
	for row := range t.inserted {
		if row >= len(t.data.Rows) {
			continue
		}
		vals := t.rowValues(row) // effective values (incl. edits to the staged row)
		ins := map[string]*string{}
		for i, c := range t.data.Cols {
			if i < len(vals) && vals[i] != nil {
				ins[c.Name] = vals[i] // nil (unset) columns are omitted -> DB default
			}
		}
		inserts = append(inserts, ins)
	}
	return updates, deletes, inserts
}

// beginEdit opens the cell editor for one cell.
func (t *dataTable) beginEdit(row, col int) {
	if t.window == nil || col >= len(t.data.Cols) {
		return
	}
	colName := t.data.Cols[col].Name
	var cur string
	isNull := true
	if vals := t.rowValues(row); col < len(vals) && vals[col] != nil {
		cur = *vals[col]
		isNull = false
	}

	entry := widget.NewMultiLineEntry()
	entry.SetText(cur)
	nullChk := widget.NewCheck("Set NULL", func(on bool) {
		if on {
			entry.SetText("")
			entry.Disable()
		} else {
			entry.Enable()
		}
	})
	nullChk.SetChecked(isNull)
	if isNull {
		entry.Disable()
	}

	var dlg dialog.Dialog
	setBtn := widget.NewButton("Set", func() {
		dlg.Hide()
		if nullChk.Checked {
			t.setCell(row, col, nil)
		} else {
			v := entry.Text
			t.setCell(row, col, &v)
		}
	})
	setBtn.Importance = widget.HighImportance
	cancelBtn := widget.NewButton("Cancel", func() { dlg.Hide() })
	revertBtn := widget.NewButton("Revert cell", func() {
		dlg.Hide()
		t.revertCell(row, col)
	})
	// Revert only means something when this cell already carries a pending edit;
	// otherwise it would silently no-op, so keep it disabled.
	if _, dirty := t.dirty[row][col]; !dirty {
		revertBtn.Disable()
	}

	title := "Edit " + colName
	if id := t.rowID(row); id != "" {
		title += " — " + id
	}
	body := container.NewPadded(container.NewBorder(
		container.NewPadded(nullChk),
		container.NewHBox(revertBtn, layout.NewSpacer(), cancelBtn, setBtn),
		nil, nil,
		entry,
	))
	dlg = dialog.NewCustom(title, "", body, t.window)
	dlg.Resize(fyne.NewSize(460, 300))
	dlg.Show()
}

// rowID renders a short "pk=value" description of a row for dialog titles.
func (t *dataTable) rowID(row int) string {
	if row >= len(t.data.Rows) || len(t.pkCols) == 0 {
		return ""
	}
	var parts []string
	for _, ci := range t.pkCols {
		if ci >= len(t.data.Cols) || ci >= len(t.data.Rows[row]) {
			continue
		}
		v := "NULL"
		if t.data.Rows[row][ci] != nil {
			v = *t.data.Rows[row][ci]
		}
		parts = append(parts, t.data.Cols[ci].Name+"="+v)
	}
	return strings.Join(parts, ", ")
}

// ---- workspace edit-mode wiring -------------------------------------------

// prepGrid attaches the workspace context to a freshly built data grid and
// re-applies the column-visibility and edit-mode state.
func (ws *workspace) prepGrid(g *dataTable) {
	if g == nil {
		return
	}
	g.window = ws.window
	g.tableName = ws.tableName
	g.driver = ws.conn.Driver
	g.onGoto = ws.gotoTable
	g.onDirty = func() {
		ws.refreshTxnBar()
		ws.refreshRowDetails()
		ws.saveEditJournal()
	}
	g.onRowSelect = func(int) { ws.refreshRowDetails() }
	if _, ok := db.AsValueWriter(ws.sess); ok {
		g.kvEdit = func(row, col int) bool { return ws.tryKVEdit(g, row, col) }
	} else {
		g.kvEdit = nil
	}
	// 删除元素: a KV session with ValueDeleter gets a right-click 删除元素
	// item on the value grid (same path as the − Row button), instead of
	// having to select a row and reach for the toolbar.
	if _, ok := db.AsValueDeleter(ws.sess); ok {
		g.onKVDelete = func() { ws.deleteKVRow() }
	}
	ws.applyHidden(g)
	// KV grids never enter SQL edit mode (writes are immediate, see editKVValue),
	// even while a previous table left the mode on.
	if ws.editMode && g.kvEdit == nil {
		g.setEditable(true)
	}
}

// gotoTable opens the target table filtered by column = value — the click
// action behind Query-Magics "__goto__" aliases and TablePlus' FK arrows.
func (ws *workspace) gotoTable(table, column, value string) {
	// Jump to the target table filtered by column = value. Each table keeps its
	// own filter per tab, so the goto filter is applied to that tab directly.
	filter := ""
	if column != "" {
		filter = ws.quoteTable(column) + " = " + ws.quoteSQLString(value)
	}
	ws.openTableFiltered(table, filter)
}

// toggleEditMode flips the edit mode (toolbar button).
func (ws *workspace) toggleEditMode() {
	if ws.tableName == "" || ws.grid == nil {
		showInfo(ws.window, "Edit", "Open a table first.")
		return
	}
	if _, ok := db.AsValueWriter(ws.sess); ok {
		showInfo(ws.window, "编辑",
			"键/值连接不使用编辑模式：双击值单元格，或点击右侧详情里的值，即可直接写入。")
		return
	}
	if sess := ws.liveSession(); sess != nil && !db.Capabilities(sess).Edit {
		return
	}
	if !ws.grid.hasPK() {
		showInfo(ws.window, "Edit",
			"This table has no primary key, so rows cannot be identified for editing.")
		return
	}
	ws.editMode = !ws.editMode
	if ws.editBtn != nil {
		ws.editBtn.setSelected(ws.editMode)
	}
	ws.grid.setEditable(ws.editMode)
	ws.refreshTxnBar()
}

// refreshTxnBar shows/hides the bottom transaction strip from the grid's
// unsaved-change count plus any queued structure DDL.
func (ws *workspace) refreshTxnBar() {
	if ws.commitBtn == nil {
		return
	}
	n := len(ws.pendingDDL)
	if ws.grid != nil {
		n += ws.grid.changeCount()
	}
	// Carried edits (pages flipped away) commit with this tab: count them or
	// a carry-only tab would show a clean banner with its commit unreachable.
	if t := ws.activeData; t != nil {
		n += t.carryCount()
	}
	if n == 0 {
		ws.dirtyLabel.Hide()
		ws.commitBtn.Hide()
		ws.rollbackBtn.Hide()
		if ws.previewBtn != nil {
			ws.previewBtn.Hide()
		}
	} else {
		if d := len(ws.pendingDDL); d > 0 {
			ws.dirtyLabel.SetText(fmt.Sprintf("● %d unsaved change(s) · %d DDL", n-d, d))
		} else {
			ws.dirtyLabel.SetText(fmt.Sprintf("● %d unsaved change(s)", n))
		}
		ws.dirtyLabel.Show()
		ws.commitBtn.Show()
		ws.rollbackBtn.Show()
		if ws.previewBtn != nil {
			ws.previewBtn.Show()
		}
	}
	if ws.txnRow != nil {
		ws.txnRow.Refresh()
	}
}

// ---- right sidebar row details ---------------------------------------------

// refreshRowDetails rebuilds the right sidebar from the grid's selected row,
// falling back to the open table's structure when no row is selected.
func (ws *workspace) refreshRowDetails() {
	if ws.details == nil {
		return
	}
	g := ws.grid
	if g == nil || g.data == nil || g.selRow < 0 || g.selRow >= len(g.data.Rows) {
		if ws.kvMode() {
			// 键视图: while no element row is selected the right pane shows
			// the key's server metadata (type, TTL, fetched element count) —
			// the KV answer to a SQL table's column structure. The TTL card
			// is editable in place when the session can administer keys.
			if t := ws.activeData; t != nil {
				var onRename, onTTL func(string)
				var onDelete func()
				if _, ok := db.AsKeyAdmin(ws.sess); ok {
					key := t.name
					onRename = func(string) {
						if ka, ok := db.AsKeyAdmin(ws.sess); ok {
							ws.renameKey(key, ka)
						}
					}
					onTTL = func(cur string) {
						if ka, ok := db.AsKeyAdmin(ws.sess); ok {
							ws.editKeyTTL(key, cur, ka)
						}
					}
					onDelete = func() {
						if ka2, ok2 := db.AsKeyAdmin(ws.sess); ok2 {
							ws.deleteKey(key, ka2)
						}
					}
				}
				ws.details.setRow(kvDetailsFields(t.name, t.kvMeta, t.gridRowCount(), onRename, onTTL, onDelete))
			} else {
				ws.details.setRowPrompt()
			}
			return
		}
		if len(ws.tableCols) > 0 {
			ws.details.setTable(ws.tableName, ws.tableCols)
		} else {
			ws.details.setRowPrompt()
		}
		return
	}
	vals := g.rowValues(g.selRow)
	fields := make([]detailsField, 0, len(g.data.Cols))
	// A KV element's identity cell names the element, so it is not writable in
	// place; the value cell next to it is (straight to the server, no commit).
	_, kvWrite := db.AsValueWriter(ws.sess)
	for i, col := range g.data.Cols {
		var v *string
		if i < len(vals) {
			v = vals[i]
		}
		fields = append(fields, detailsField{
			Name: col.Name, Type: col.Type, Value: v, Col: i,
			ReadOnly: kvWrite && col.Key == "PK",
		})
	}
	ws.details.setRow(fields)
}

// showQueryRow fills the right 详情 pane from a row of a SQL query result. The
// values are read-only: a query result has no primary key to write back through.
func (ws *workspace) showQueryRow(data *TableData, row int) {
	if ws.details == nil {
		return
	}
	if data == nil || row < 0 || row >= len(data.Rows) {
		ws.details.setRowPrompt()
		return
	}
	r := data.Rows[row]
	fields := make([]detailsField, 0, len(data.Cols))
	for i, col := range data.Cols {
		var v *string
		if i < len(r) {
			v = r[i]
		}
		fields = append(fields, detailsField{
			Name: col.Name, Type: col.Type, Value: v, Col: i, ReadOnly: true,
		})
	}
	ws.details.setRow(fields)
}

// editRowField opens the cell editor for one field in the selected row. When
// the table has no primary key (rows can't be identified for editing) it falls
// back to a read-only value viewer, so a JSON / long-text field can still be
// inspected instead of dead-ending on the "no primary key" notice.
func (ws *workspace) editRowField(col int) {
	g := ws.grid
	if g == nil || g.data == nil || g.selRow < 0 {
		return
	}
	if w, ok := db.AsValueWriter(ws.sess); ok {
		ws.editKVValue(w, g, g.selRow, col)
		return
	}
	if !ws.editMode && !g.hasPK() {
		ws.viewRowField(col)
		return
	}
	if !ws.ensureEditable() {
		return
	}
	g.beginEdit(g.selRow, col)
}

// viewRowField opens the full-value viewer for one field of the selected row
// (read-only), pretty-printing JSON. Used when a cell cannot be edited.
func (ws *workspace) viewRowField(col int) {
	g := ws.grid
	if g == nil || g.data == nil || g.selRow < 0 || col < 0 || col >= len(g.data.Cols) {
		return
	}
	raw := ""
	if vals := g.rowValues(g.selRow); col < len(vals) && vals[col] != nil {
		raw = *vals[col]
	}
	showFullValueDialog(ws.window, g.data.Cols[col].Name, raw)
}

// setRowField applies a quick value (e.g. NULL) to one field of the row.
func (ws *workspace) setRowField(col int, v *string) {
	g := ws.grid
	if g == nil || g.data == nil || g.selRow < 0 {
		return
	}
	if w, ok := db.AsValueWriter(ws.sess); ok {
		// KV stores have no NULL/DEFAULT; EMPTY is just the empty string.
		if v == nil || *v == db.DefaultMarker {
			showInfo(ws.window, "Quick value", "键/值连接不支持 NULL/DEFAULT；EMPTY 会写入空字符串。")
			return
		}
		if edit, ok := kvEditFor(ws.tableName, g, g.selRow, col, *v); ok {
			desc := fmt.Sprintf("写入 %s 的 %s（%s=%s）", edit.Key, edit.Column, edit.Identity, edit.ID)
			gateSafeMode(ws.window, ws.conn, desc, func() {
				ws.writeKVEdit(w, edit)
			})
		}
		return
	}
	if !ws.ensureEditable() {
		return
	}
	g.setCell(g.selRow, col, v)
}

// kvIdentity returns the identity column name and the row's value for it. KV
// sessions mark the element identity as PK; a string key's identity is the key.
func kvIdentity(g *dataTable, row int) (name, value string) {
	if g == nil || g.data == nil || row < 0 || row >= len(g.data.Rows) {
		return "", ""
	}
	for i, c := range g.data.Cols {
		if c.Key != "PK" {
			continue
		}
		if i < len(g.data.Rows[row]) && g.data.Rows[row][i] != nil {
			return c.Name, *g.data.Rows[row][i]
		}
		return c.Name, ""
	}
	return "", ""
}

// kvEditFor builds the element write for one cell; ok is false for identity
// cells (which name the element and cannot be renamed in place).
func kvEditFor(key string, g *dataTable, row, col int, value string) (db.ValueEdit, bool) {
	if g == nil || g.data == nil || row < 0 || row >= len(g.data.Rows) || col < 0 || col >= len(g.data.Cols) {
		return db.ValueEdit{}, false
	}
	c := g.data.Cols[col]
	if c.Key == "PK" {
		return db.ValueEdit{}, false
	}
	idCol, id := kvIdentity(g, row)
	return db.ValueEdit{Key: key, Identity: idCol, ID: id, Column: c.Name, Value: value}, true
}

// writeKVEdit sends one element write and reloads the page so the grid shows
// what the server now stores.
func (ws *workspace) writeKVEdit(w db.ValueWriter, edit db.ValueEdit) {
	safeGo("kv write", func() {
		err := w.SetValue(edit)
		safeDo(func() {
			if err != nil {
				dialog.NewError(friendlyErr(err), ws.window).Show()
				return
			}
			ws.logf("已写入 %s（%s）", edit.Key, edit.Column)
			ws.reloadTable()
		})
	})
}

// editKVValue opens the one-shot editor for a KV element. There is no edit
// mode, no NULL and no batch: confirming writes to the server immediately,
// behind the connection's Safe Mode gate.
func (ws *workspace) editKVValue(w db.ValueWriter, g *dataTable, row, col int) {
	if g == nil || g.data == nil || row < 0 || row >= len(g.data.Rows) || col < 0 || col >= len(g.data.Cols) {
		return
	}
	cur := ""
	if vals := g.rowValues(row); col < len(vals) && vals[col] != nil {
		cur = *vals[col]
	}
	edit, ok := kvEditFor(ws.tableName, g, row, col, cur)
	if !ok {
		showInfo(ws.window, "Edit", "标识列（行标识）不可直接修改。")
		return
	}
	title := "Edit " + edit.Column + " — " + edit.Key
	if edit.ID != "" && edit.Identity != "key" {
		title += "（" + edit.Identity + "=" + edit.ID + "）"
	}
	desc := fmt.Sprintf("写入 %s 的 %s（%s=%s）", edit.Key, edit.Column, edit.Identity, edit.ID)
	showKVValueDialog(ws.window, title, cur, func(v string) {
		e := edit
		e.Value = v
		gateSafeMode(ws.window, ws.conn, desc, func() {
			ws.writeKVEdit(w, e)
		})
	})
}

// tryKVEdit handles a double-click on a key/value grid. It reports false for
// identity cells so the caller falls back to Quick Look.
func (ws *workspace) tryKVEdit(g *dataTable, row, col int) bool {
	w, ok := db.AsValueWriter(ws.sess)
	if !ok {
		return false
	}
	if _, ok := kvEditFor(ws.tableName, g, row, col, ""); !ok {
		return false
	}
	ws.editKVValue(w, g, row, col)
	return true
}

// showKVValueDialog opens a one-shot element editor (no NULL checkbox: Redis
// values are always text, the empty string is a valid value).
func showKVValueDialog(w fyne.Window, title, raw string, onSet func(string)) {
	entry := widget.NewMultiLineEntry()
	entry.SetText(raw)
	entry.TextStyle.Monospace = true
	var dlg dialog.Dialog
	setBtn := widget.NewButton("Set", func() {
		dlg.Hide()
		onSet(entry.Text)
	})
	setBtn.Importance = widget.HighImportance
	cancelBtn := widget.NewButton("Cancel", func() { dlg.Hide() })
	body := container.NewBorder(nil,
		container.NewHBox(layout.NewSpacer(), cancelBtn, setBtn),
		nil, nil, entry)
	dlg = dialog.NewCustom(title, "", body, w)
	dlg.Resize(fyne.NewSize(480, 320))
	dlg.Show()
}

// ensureEditable turns on edit mode (auto-enabling it when the table has a
// primary key). It reports whether editing is possible.
func (ws *workspace) ensureEditable() bool {
	g := ws.grid
	if g == nil {
		return false
	}
	if ws.editMode {
		return true
	}
	if !g.hasPK() {
		showInfo(ws.window, "Edit",
			"This table has no primary key, so rows cannot be identified for editing.")
		return false
	}
	ws.editMode = true
	if ws.editBtn != nil {
		ws.editBtn.setSelected(true)
	}
	g.setEditable(true)
	ws.refreshTxnBar()
	return true
}

// ---- cross-page edit carry (建议3: paging no longer discards edits) --------

// carryCount reports how many unsaved edits ride the tab's carry-over —
// counted like changeCount (cells), plus carried deletes and staged inserts.
func (t *dataTableTab) carryCount() int {
	n := len(t.carryDeletes) + len(t.carryInserts)
	for _, u := range t.carryUpdates {
		n += len(u.changes)
	}
	return n
}

// carryPageEdits moves unsaved edits across a page flip. The outgoing page's
// pending snapshot joins the tab's carry-over; then whatever the INCOMING
// page can host is re-applied in place (visible again, committed exactly
// once — the carry entry is consumed) and the rest stays carried until a
// page shows the row, or commit consumes it, or rollback drops it. Staged
// inserts always stay carried: a staged row exists on no server page. from
// may be nil (fresh load). By construction a PK never lives in both the
// grid's dirty maps and the carry at once, so commit can simply concatenate.
func (ws *workspace) carryPageEdits(t *dataTableTab, from, to *dataTable) {
	if t == nil || to == nil {
		return
	}
	if from != nil && from.changeCount() > 0 {
		u, d, i := from.pending()
		t.carryUpdates = append(t.carryUpdates, u...)
		t.carryDeletes = append(t.carryDeletes, d...)
		t.carryInserts = append(t.carryInserts, i...)
	}
	if t.carryCount() == 0 {
		return
	}
	// pkCols must be set for the PK re-match; the flip rebuilt the grid and
	// edit mode may have been off, so force it like restorePending does.
	to.setEditable(true)
	colIdx := func(name string) int {
		for i, c := range to.data.Cols {
			if c.Name == name {
				return i
			}
		}
		return -1
	}
	keepU := make([]rowUpdate, 0, len(t.carryUpdates))
	for _, u := range t.carryUpdates {
		if row := to.findRowByPK(u.pk); row >= 0 && !to.deleted[row] {
			for name, v := range u.changes {
				if ci := colIdx(name); ci >= 0 {
					to.setCell(row, ci, v) // setCell skips no-op restores itself
				}
			}
		} else {
			keepU = append(keepU, u)
		}
	}
	t.carryUpdates = keepU
	keepD := make([]map[string]*string, 0, len(t.carryDeletes))
	for _, pk := range t.carryDeletes {
		if row := to.findRowByPK(pk); row >= 0 && !to.deleted[row] {
			if to.deleted == nil {
				to.deleted = map[int]bool{}
			}
			to.deleted[row] = true
			delete(to.dirty, row) // an edited-then-deleted row is simply deleted
			to.Refresh()
		} else {
			keepD = append(keepD, pk)
		}
	}
	t.carryDeletes = keepD
}

// carriedEditsOf returns the active tab's carry-over for merging into commit,
// preview and the banner count. A nil tab (no data view) carries nothing.
func (ws *workspace) carriedEditsOf() (t *dataTableTab, updates []rowUpdate, deletes, inserts []map[string]*string) {
	t = ws.activeData
	if t == nil {
		return nil, nil, nil, nil
	}
	return t, t.carryUpdates, t.carryDeletes, t.carryInserts
}

// commitEdits applies the pending UPDATE/DELETE operations plus any queued
// structure DDL, then reloads the page.
func (ws *workspace) commitEdits() {
	g := ws.grid
	tab, cU, cD, cI := ws.carriedEditsOf()
	carry := 0
	if tab != nil {
		carry = tab.carryCount()
	}
	if g == nil || (g.changeCount() == 0 && len(ws.pendingDDL) == 0 && carry == 0) {
		return
	}
	up, ok := db.AsUpdater(ws.sess)
	updates, deletes, inserts := g.pending()
	// The carry-over joins the batch (disjoint from the grid's edits by
	// construction — carryPageEdits re-applies any carried edit its page can
	// host, so a PK never lives in both places).
	updates = append(updates, cU...)
	deletes = append(deletes, cD...)
	inserts = append(inserts, cI...)
	if !ok && len(updates)+len(deletes)+len(inserts) > 0 {
		showInfo(ws.window, "Commit", "This connection does not support editing.")
		return
	}
	table := ws.tableName
	ddl := append([]string(nil), ws.pendingDDL...) // snapshot; cleared below on success
	// Safe Mode gate: committing pending edits is a write, so prompt per
	// the connection's level before the batch reaches the server.
	desc := fmt.Sprintf("commit %d row change(s)", g.changeCount()+carry)
	if len(inserts) > 0 {
		desc += fmt.Sprintf(", %d new row(s)", len(inserts))
	}
	if len(ddl) > 0 {
		desc += fmt.Sprintf(" and %d DDL statement(s)", len(ddl))
	}
	gateSafeMode(ws.window, ws.conn, "COMMIT — "+desc, func() {
		ws.commitGated(up, ok, table, tab, updates, deletes, inserts, ddl)
	})
}

// commitGated applies one already-gated commit batch and reloads the page.
// carryTab is the tab whose carried edits joined this batch (nil = none); the
// success path consumes them on THIS pointer, not on whatever tab is active
// when the background commit lands.
func (ws *workspace) commitGated(up db.Updater, ok bool, table string, carryTab *dataTableTab, updates []rowUpdate, deletes, inserts []map[string]*string, ddl []string) {
	// Session snapshot, taken on the UI thread like `up` was: the workers' rule
	// is "never read ws.sess" — a database switch or a close replaces it while
	// this background commit runs, and the batch must land on the session its
	// edits were queued against, not on whatever the workspace points at now.
	sess := ws.sess
	// A nil session (connection closed between the gate and the commit) would
	// panic inside the worker at sess.Query — and a recovered panic never
	// reaches the safeDo that hides the progress dialog, so it would spin
	// forever. Check here, on the UI thread, where the error can be shown.
	if sess == nil {
		showInfo(ws.window, "Commit", "The connection is gone; the queued changes were not applied.")
		return
	}
	progress := dialog.NewProgressInfinite("Commit", "Saving changes…", ws.window)
	progress.Show()
	safeGo("commit", func() {
		var ferr error
		if batcher, batched := db.AsBatchUpdater(sess); batched && ok {
			// Atomic path: all row edits + DDL run in one transaction, so a
			// mid-batch error rolls back everything instead of leaving a partial
			// commit.
			rowEdits := make([]db.RowEdit, 0, len(updates))
			for _, u := range updates {
				rowEdits = append(rowEdits, db.RowEdit{PK: u.pk, Changes: u.changes, Expect: u.expect})
			}
			ferr = batcher.ApplyChanges(table, rowEdits, deletes, inserts, ddl)
		} else {
			// Fallback for sessions without transaction support: one statement at
			// a time (each autocommit).
			if ok {
				for _, u := range updates {
					if err := up.UpdateRow(table, u.pk, u.changes); err != nil {
						ferr = err
						break
					}
				}
			}
			if ferr == nil && ok {
				for _, pk := range deletes {
					if err := up.DeleteRow(table, pk); err != nil {
						ferr = err
						break
					}
				}
			}
			// Then the staged new rows (INSERTs).
			if ferr == nil && ok {
				for _, ins := range inserts {
					if err := up.InsertRow(table, ins); err != nil {
						ferr = err
						break
					}
				}
			}
			// Then the queued structural DDL (ALTER statements).
			if ferr == nil && len(ddl) > 0 {
				for _, stmt := range ddl {
					if _, err := sess.Query(stmt, 1); err != nil {
						ferr = fmt.Errorf("DDL: %w", err)
						break
					}
				}
			}
		}
		safeDo(func() {
			progress.Hide()
			if ferr != nil {
				if len(ddl) > 0 {
					ferr = fmt.Errorf("%w（排队的 %d 条 DDL 已丢弃，请手动重新排队）", ferr, len(ddl))
				}
				ws.pendingDDL = nil  // failed commit: drop the queue, re-queue manually
				ws.saveEditJournal() // the queue left the journal with it
				dialog.NewError(friendlyErr(ferr), ws.window).Show()
				return
			}
			ws.pendingDDL = nil
			// The carried edits went out with this batch: consume them
			// (entry-captured tab — valid even if the user switched tabs
			// while the commit ran).
			if carryTab != nil {
				carryTab.carryUpdates, carryTab.carryDeletes, carryTab.carryInserts = nil, nil, nil
			}
			// The journal's entry for this tab dies with the commit: clear
			// the edit state (which rewrites the journal) before the reload
			// replaces the grid.
			if ws.grid != nil {
				ws.grid.clearDirty()
			}
			ws.reloadTable()
		})
	})
}

// rollbackEdits discards all unsaved changes and any queued DDL.
func (ws *workspace) rollbackEdits() {
	pending := 0
	if ws.grid != nil {
		pending = ws.grid.changeCount()
	}
	if t := ws.activeData; t != nil {
		pending += t.carryCount() // carried edits die with the rollback too
	}
	if pending == 0 && len(ws.pendingDDL) == 0 {
		return // nothing to discard
	}
	dialog.NewConfirm("Rollback",
		fmt.Sprintf("Discard %d unsaved change(s) and %d queued DDL statement(s)?", pending, len(ws.pendingDDL)),
		func(ok bool) {
			if !ok {
				return
			}
			if ws.grid != nil {
				ws.grid.clearDirty()
			}
			if t := ws.activeData; t != nil {
				t.carryUpdates, t.carryDeletes, t.carryInserts = nil, nil, nil
			}
			ws.pendingDDL = nil
			ws.refreshTxnBar()
			ws.saveEditJournal() // clearDirty fired while the DDL was still queued
		}, ws.window).Show()
}

// markRowDeleted flags the selected row for deletion (bottom-bar "− Row"). KV
// sessions have no delete mode: the element is removed on the server at once.
func (ws *workspace) markRowDeleted() {
	if _, ok := db.AsValueDeleter(ws.sess); ok {
		ws.deleteKVRow()
		return
	}
	if _, ok := db.AsValueWriter(ws.sess); ok {
		showInfo(ws.window, "Delete Row", "键/值连接不支持行删除：请在查询编辑器中执行 DEL/HDEL 等命令。")
		return
	}
	if !ws.editMode || ws.grid == nil {
		showInfo(ws.window, "Delete Row", "Enable edit mode first.")
		return
	}
	if !ws.grid.markSelectedDeleted() {
		showInfo(ws.window, "Delete Row", "Select a row first.")
	}
	ws.refreshTxnBar()
}

// deleteKVRow removes the selected element (HDEL/SREM/ZREM/XDEL) after
// confirmation, behind Safe Mode. Lists are index-addressed and a string's
// element is the key itself, so both point at the key-level delete instead.
func (ws *workspace) deleteKVRow() {
	d, ok := db.AsValueDeleter(ws.sess)
	if !ok {
		showInfo(ws.window, "Delete Element", "此连接不支持删除元素。")
		return
	}
	g := ws.grid
	if g == nil || g.data == nil || g.selRow < 0 || g.selRow >= len(g.data.Rows) {
		showInfo(ws.window, "Delete Element", "Select a row first.")
		return
	}
	edit, ok := kvDeleteFor(ws.tableName, g, g.selRow)
	if !ok {
		if idCol, _ := kvIdentity(g, g.selRow); idCol == "index" {
			showInfo(ws.window, "Delete Element",
				"列表元素按索引定位，无法按标识删除；请在查询编辑器中用 LREM 按值删除。")
		} else {
			showInfo(ws.window, "Delete Element", "字符串键的元素就是键本身，请使用「删除键…」。")
		}
		return
	}
	desc := fmt.Sprintf("删除 %s 的 %s=%s", edit.Key, edit.Identity, edit.ID)
	dialog.NewConfirm("删除元素 — "+edit.Key,
		fmt.Sprintf("删除 %s 的 %s=%s？此操作不可撤销。", edit.Key, edit.Identity, edit.ID),
		func(ok bool) {
			if !ok {
				return
			}
			gateSafeMode(ws.window, ws.conn, desc, func() {
				ws.writeKVDelete(d, edit)
			})
		}, ws.window).Show()
}

// kvDeleteFor builds the element delete for one grid row; ok is false for
// identities the driver cannot address (list index, string key).
func kvDeleteFor(key string, g *dataTable, row int) (db.ValueEdit, bool) {
	if g == nil || g.data == nil || row < 0 || row >= len(g.data.Rows) {
		return db.ValueEdit{}, false
	}
	idCol, id := kvIdentity(g, row)
	switch idCol {
	case "field", "member", "entry":
		return db.ValueEdit{Key: key, Identity: idCol, ID: id}, true
	default:
		return db.ValueEdit{}, false
	}
}

// writeKVDelete removes one element and reloads the grid. Redis drops a key
// when its last element goes, so a vanished key closes its tab and refreshes
// the sidebar instead of reloading an empty grid.
func (ws *workspace) writeKVDelete(d db.ValueDeleter, edit db.ValueEdit) {
	// Snapshot before the worker: the probe below is a Redis round-trip and the
	// commitGated rule forbids reading ws.sess inside the goroutine.
	sess := ws.liveSession()
	safeGo("kv delete", func() {
		err := d.DeleteValue(edit)
		// The "did the key vanish?" probe is a Redis round-trip: it stays in
		// this background goroutine — issuing it from the safeDo block below
		// froze the UI for the length of the call.
		gone := false
		if err == nil && sess != nil {
			if _, cerr := sess.Columns(edit.Key); cerr != nil {
				gone = true
			}
		}
		safeDo(func() {
			if err != nil {
				dialog.NewError(friendlyErr(err), ws.window).Show()
				return
			}
			ws.logf("已删除 %s 的 %s=%s", edit.Key, edit.Identity, edit.ID)
			if gone {
				ws.invalidateCatalogObject(edit.Key)
				ws.closeDataTabNamed(edit.Key)
				ws.loadInventory()
				return
			}
			ws.reloadTable()
		})
	})
}

// showInsertRowDialog builds a form of column entries and inserts a row with
// the provided (non-empty) values.
func (ws *workspace) showInsertRowDialog() {
	if !ws.editMode || ws.grid == nil {
		showInfo(ws.window, "Add Row", "Enable edit mode first.")
		return
	}
	if _, ok := db.AsUpdater(ws.sess); !ok {
		showInfo(ws.window, "Add Row", "This connection does not support editing.")
		return
	}
	cols := ws.columnNames()
	if len(cols) == 0 {
		showInfo(ws.window, "Add Row", "Column list is not available yet.")
		return
	}

	entries := make([]*widget.Entry, len(cols))
	form := container.NewVBox()
	for i, name := range cols {
		e := widget.NewEntry()
		entries[i] = e
		form.Objects = append(form.Objects, container.NewBorder(nil, nil,
			widget.NewLabel(name), nil, e))
	}

	table := ws.tableName
	var dlg dialog.Dialog
	cancelBtn := widget.NewButton("Cancel", func() { dlg.Hide() })
	insertBtn := widget.NewButton("Add", func() {
		values := map[string]*string{}
		for i, e := range entries {
			if e.Text != "" {
				v := e.Text
				values[cols[i]] = &v
			}
		}
		if len(values) == 0 {
			showInfo(ws.window, "Add Row", "Fill in at least one column.")
			return
		}
		dlg.Hide()
		// Stage the row (pending insert) like any other edit; Commit writes it.
		idx := ws.grid.stageInsert(values)
		ws.grid.selectRow(idx)
		ws.refreshTxnBar()
	})
	insertBtn.Importance = widget.HighImportance

	body := container.NewBorder(
		widget.NewLabel("Empty columns use the database default. The row is staged until you Commit."),
		container.NewHBox(layout.NewSpacer(), cancelBtn, insertBtn),
		nil, nil,
		container.NewScroll(form),
	)
	dlg = dialog.NewCustom("Add Row — "+table, "", body, ws.window)
	dlg.Resize(fyne.NewSize(480, 460))
	dlg.Show()
}
