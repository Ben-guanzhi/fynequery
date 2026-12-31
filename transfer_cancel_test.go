package main

import "testing"

// 导出快照与源网格解耦：生成快照后改源 grid 的 dirty / rows 不影响渲染结果，
// 且超过 maxCopyRows 的行被截断。
func TestExportSnapshotIsolationAndCap(t *testing.T) {
	tbl := newDataTable(&TableData{
		Cols: []ColumnInfo{{Name: "id"}},
		Rows: [][]*string{{strp("1")}, {strp("2")}},
	}, newStatusBar())
	tbl.driver = "mysql"
	tbl.dirty = map[int]map[int]*string{0: {0: strp("1b")}}

	snap := tbl.exportSnapshot()
	// 快照后源网格继续被改：快照必须保持捕获时的值。
	tbl.dirty[0][0] = strp("1c")
	tbl.data.Rows[1][0] = strp("2b")

	got := snap.allCSV()
	want := "id\n\"1b\"\n\"2\"\n"
	if got != want {
		t.Fatalf("snapshot CSV = %q, want %q", got, want)
	}

	// 大表导出在快照时就被 maxCopyRows 截断。
	big := &TableData{Cols: []ColumnInfo{{Name: "n"}}}
	for i := 0; i < maxCopyRows+50; i++ {
		big.Rows = append(big.Rows, []*string{strp("x")})
	}
	bt := newDataTable(big, newStatusBar())
	if n := len(bt.exportSnapshot().data.Rows); n != maxCopyRows {
		t.Fatalf("snapshot rows = %d, want cap %d", n, maxCopyRows)
	}
}
