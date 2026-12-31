package main

import (
	"testing"

	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/test"

	"fynequery/db"
)

// 只读 session 不显示编辑模式按钮，也不能通过 toggleEditMode 进入编辑态。
func TestEditButtonHiddenWhenSessionCannotEdit(t *testing.T) {
	ws := newTabHarness()
	ws.tableName = "users"
	ws.editBtn = newToolButton(nil, nil)
	ws.editMode = true
	ws.grid.setEditable(true)
	ws.syncChrome()

	if ws.editBtn.Visible() {
		t.Fatal("edit button must be hidden for a session without Update/BatchUpdate capability")
	}
	if ws.editMode || ws.grid.editable {
		t.Fatal("edit mode must be reset when switching to a non-editable session")
	}

	// toggleEditMode is a no-op on non-editable sessions.
	ws.toggleEditMode()
	if ws.editMode {
		t.Fatal("toggleEditMode must not enable edit mode on a non-editable session")
	}
}

// 不支持 IndexLister 的会话在索引面板显示显式提示而不是空白页。
func TestLoadIndexesExplicitUnsupportedNotice(t *testing.T) {
	ws := newTabHarness()
	ws.setSession(&fakeSession{})
	tab := &dataTableTab{name: "users", grid: ws.grid}
	ws.activeData = tab
	ws.loadIndexesTab(tab, ws.sess)
	if tab.indexObj == nil {
		t.Fatal("index pane must be populated with an explicit notice")
	}
	if len(ws.indexPane.Objects) != 1 || ws.indexPane.Objects[0] != tab.indexObj {
		t.Fatal("index pane container must display the unsupported notice")
	}
}

// 不支持 KillQuery 的会话取消运行不弹模态框，仅写状态提示。
func TestCancelRunUnsupportedDoesNotPanicOrBlock(t *testing.T) {
	a := test.NewApp()
	w := a.NewWindow("q")
	ws := &workspace{window: w, sess: &fakeSession{}}
	qp := newQueryPane(w, Connection{Name: "c"}, &fakeSession{}, nil)
	w.SetContent(container.NewStack(qp))
	qp.cancelRun()
	if db.Capabilities(ws.sess).Cancel {
		t.Fatal("fakeSession must not advertise Cancel")
	}
}
