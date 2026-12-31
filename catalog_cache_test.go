package main

import (
	"testing"

	"fyne.io/fyne/v2/test"

	"fynequery/proto"
)

// The catalog cache is stamped by a generation: a DDL on one object drops only
// that object's entry, an entry fetched under an older generation is ignored,
// and reconnect bumps the generation (so every old entry is stale).
func TestCatalogCacheInvalidatesOnlyChangedObject(t *testing.T) {
	ws := &workspace{}
	ws.setInvCache([]proto.ObjectInfo{
		{Name: "users", Kind: "table", Rows: 42, ApproxRows: true},
		{Name: "orders", Kind: "table", Rows: 7, ApproxRows: true},
	})
	if got := len(ws.cachedInventory()); got != 2 {
		t.Fatalf("cachedInventory = %d, want 2", got)
	}
	if n, ok := ws.approxRows("users"); !ok || n != 42 {
		t.Fatalf("approxRows(users) = %d,%v", n, ok)
	}

	ws.invalidateCatalogObject("users")
	got := ws.cachedInventory()
	if len(got) != 1 || got[0].Name != "orders" {
		t.Fatalf("after invalidate: %v", got)
	}
	if _, ok := ws.approxRows("users"); ok {
		t.Fatal("stale entry for users must not be served")
	}
	if n, ok := ws.approxRows("orders"); !ok || n != 7 {
		t.Fatalf("approxRows(orders) = %d,%v, want 7,true", n, ok)
	}

	// An entry stamped at an older generation is stale, even if it was never
	// explicitly invalidated (a fetch that raced the DDL).
	ws.loadingMu.Lock()
	ws.invCache = append(ws.invCache, invEntry{obj: proto.ObjectInfo{Name: "ghost"}, ver: ws.catalogVersion - 1})
	ws.loadingMu.Unlock()
	for _, o := range ws.cachedInventory() {
		if o.Name == "ghost" {
			t.Fatal("entry from an older catalog generation must be ignored")
		}
	}
	if _, ok := ws.approxRows("ghost"); ok {
		t.Fatal("approxRows must ignore entries from an older generation")
	}

	// Unknown change ("" = drop everything).
	ws.invalidateCatalogObject("")
	if ws.cachedInventory() != nil {
		t.Fatalf("invalidate('') must clear the cache, got %v", ws.cachedInventory())
	}
}

// A saved-query Run Now must fire when the editor text lands, not on a timer.
// OnChanged is the signal; text that differs from the armed statement keeps it
// armed.
func TestRunOnTextFiresFromOnChanged(t *testing.T) {
	a := test.NewApp()
	w := a.NewWindow("q")
	qp := newQueryPane(w, Connection{Driver: "mysql"}, nil, nil)
	qp.CreateRenderer()
	qp.runOnText = "SELECT 1"

	qp.editor.SetText("SELECT 2")
	if qp.runOnText != "SELECT 1" {
		t.Fatalf("runOnText = %q, want still armed", qp.runOnText)
	}
	qp.editor.SetText("SELECT 1")
	if qp.runOnText != "" {
		t.Fatalf("runOnText = %q, want consumed once text lands", qp.runOnText)
	}
}

// The renderer-not-built path: text is applied when the renderer is created.
func TestPendingTextAppliedOnRendererCreate(t *testing.T) {
	a := test.NewApp()
	w := a.NewWindow("q")
	qp := newQueryPane(w, Connection{Driver: "mysql"}, nil, nil)
	qp.pendingText = "SELECT 42"
	qp.CreateRenderer()
	if qp.pendingText != "" {
		t.Fatalf("pendingText = %q, want consumed", qp.pendingText)
	}
	if qp.editor.Text != "SELECT 42" {
		t.Fatalf("editor text = %q, want SELECT 42", qp.editor.Text)
	}
}
