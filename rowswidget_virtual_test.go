package main

import (
	"testing"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
)

func TestVisibleWindowEmpty(t *testing.T) {
	if f, l := visibleWindow(0, 400, 20, 0, 6); f != 0 || l != -1 {
		t.Fatalf("empty: got (%d,%d) want (0,-1)", f, l)
	}
	if f, l := visibleWindow(0, 400, 0, 100, 6); f != 0 || l != -1 {
		t.Fatalf("zero rowH: got (%d,%d) want (0,-1)", f, l)
	}
}

func TestVisibleWindowTop(t *testing.T) {
	// viewport 400px, row 20px -> 20 visible rows, buffer 6 -> pool 32.
	f, l := visibleWindow(0, 400, 20, 100, 6)
	if f != 0 {
		t.Fatalf("first at top: got %d want 0", f)
	}
	if l != 31 {
		t.Fatalf("last at top: got %d want 31 (pool of 32)", l)
	}
}

func TestVisibleWindowScrolled(t *testing.T) {
	// offset 1000 (row 50), pool 32 -> first = 50-6 = 44, last = 75.
	f, l := visibleWindow(1000, 400, 20, 100, 6)
	if f != 44 {
		t.Fatalf("first scrolled: got %d want 44", f)
	}
	if l != 75 {
		t.Fatalf("last scrolled: got %d want 75", l)
	}
}

func TestVisibleWindowBufferClampTop(t *testing.T) {
	// Near the top: first must not go negative.
	f, _ := visibleWindow(10, 400, 20, 100, 6)
	if f != 0 {
		t.Fatalf("first clamped: got %d want 0", f)
	}
}

func TestVisibleWindowBottomClamp(t *testing.T) {
	// Large offset pushes last to the end of the data set.
	f, l := visibleWindow(100000, 400, 20, 100, 6)
	if l != 99 {
		t.Fatalf("last clamped: got %d want 99", l)
	}
	if f > l {
		t.Fatalf("first %d > last %d", f, l)
	}
}

func TestVisibleWindowSmallerThanPool(t *testing.T) {
	// Fewer rows than the pool size: window must shrink to the data set.
	f, l := visibleWindow(0, 400, 20, 5, 6)
	if f != 0 || l != 4 {
		t.Fatalf("small set: got (%d,%d) want (0,4)", f, l)
	}
}

// TestExtentWidgetReportsFullScrollHeight guards the wheel-scroll fix: the
// scroll content's MinSize must span the whole result set, otherwise the
// virtualized grid has no vertical range and the wheel does nothing.
func TestExtentWidgetReportsFullScrollHeight(t *testing.T) {
	e := newExtentWidget()
	e.setSize(320, 5600)
	if got := e.MinSize(); got != (fyne.Size{Width: 320, Height: 5600}) {
		t.Fatalf("extent MinSize = %v, want (320,5600)", got)
	}
	// A no-layout container takes the max of its children's MinSize, so the
	// extent must be what makes the content tall enough to scroll.
	content := container.NewWithoutLayout(e)
	if got := content.MinSize().Height; got != 5600 {
		t.Fatalf("content MinSize height = %v, want 5600", got)
	}
}

// TestOffscreenRowSelectionCopyAndEdit guards the virtual-grid contract
// highlighted by Antares SQL's test:grid-scrolling: selection, clipboard copy
// and cell-edit values must address the data row by index even when no pooled
// row widget is on screen for it. Pooled widgets are recycled, not the source
// of truth.
func TestOffscreenRowSelectionCopyAndEdit(t *testing.T) {
	data := emptyTableData()
	data.Cols = []ColumnInfo{{Name: "id"}, {Name: "name"}}
	for i := 0; i < 200; i++ {
		v, n := itoa(i), "row "+itoa(i)
		data.Rows = append(data.Rows, []*string{&v, &n})
	}
	tbl := newDataTable(data, nil)

	// Row 170 is far outside any rendered window; selecting it must keep the
	// logical selection even with no pooled row widgets attached.
	tbl.selectCell(170, 1)
	if tbl.selRow != 170 || tbl.selCol != 1 {
		t.Fatalf("selection = (%d,%d), want (170,1)", tbl.selRow, tbl.selCol)
	}
	got := cellPlain(rowValues(tbl, tbl.selRow), tbl.selCol)
	if got != "row 170" {
		t.Fatalf("offscreen copy = %q, want %q", got, "row 170")
	}

	// A pending edit on an offscreen row applies to the data row, not to a
	// recycled row widget's cached text.
	edited := "edited 170"
	tbl.setCell(170, 1, &edited)
	if got := cellPlain(rowValues(tbl, 170), 1); got != "edited 170" {
		t.Fatalf("offscreen edited value = %q, want %q", got, "edited 170")
	}
	if got := cellPlain(rowValues(tbl, 169), 1); got != "row 169" {
		t.Fatalf("neighbouring row changed: %q", got)
	}

	// Scrolling the virtual window from row 0 to row 170 clamps to pool size
	// and never loses the selection or edit.
	if f, l := visibleWindow(170*20, 400, 20, len(data.Rows), virtualBuffer); f > tbl.selRow || l < tbl.selRow {
		t.Fatalf("visible window (%d,%d) does not cover selected row 170", f, l)
	}
}
