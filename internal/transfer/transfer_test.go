package transfer

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/Ben-guanzhi/dbcore"
)

// fakeTransferDriver 满足 dbcore.SQLDriver 的桩：只实现 TransferTable 需要的
// BrowseRows；其余方法由嵌入的 nil 接口兜底（TransferTable 不会调用）。
type fakeTransferDriver struct {
	dbcore.SQLDriver
	rows [][]dbcore.Value
	cols []dbcore.ColumnInfo

	mu       sync.Mutex
	batches  []dbcore.BatchRequest
	readPage int
}

func (f *fakeTransferDriver) BrowseRows(ctx context.Context, _, _ string, req *dbcore.TableRowsRequest) (*dbcore.TableRowsResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.readPage = req.Page
	f.mu.Unlock()
	start := (req.Page - 1) * req.PageSize
	if req.Page < 1 || start >= len(f.rows) {
		return &dbcore.TableRowsResult{Columns: f.cols}, nil
	}
	end := start + req.PageSize
	if end > len(f.rows) {
		end = len(f.rows)
	}
	return &dbcore.TableRowsResult{Columns: f.cols, Rows: f.rows[start:end]}, nil
}

func (f *fakeTransferDriver) ListColumns(context.Context, string, string) ([]dbcore.ColumnInfo, error) {
	return f.cols, nil
}

func (f *fakeTransferDriver) ApplyBatch(ctx context.Context, req dbcore.BatchRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	f.batches = append(f.batches, req)
	f.mu.Unlock()
	return nil
}

type fakeTransferSession struct{ drv dbcore.SQLDriver }

func (s fakeTransferSession) TransferDriver() (dbcore.SQLDriver, error) { return s.drv, nil }

func newFakeTransferPair(n int) (src, dst *fakeTransferDriver) {
	cols := []dbcore.ColumnInfo{{Name: "id"}, {Name: "name"}}
	rows := make([][]dbcore.Value, n)
	for i := range rows {
		rows[i] = []dbcore.Value{
			{Kind: dbcore.ValInt, I: int64(i + 1)},
			{Kind: dbcore.ValText, S: "x"},
		}
	}
	src = &fakeTransferDriver{rows: rows, cols: cols}
	dst = &fakeTransferDriver{cols: cols}
	return src, dst
}

// 取消传输：进度回调里触发 cancel 后，内核在下一批前停住，返回已传行数
// 与取消错误，且不会再写后续批次。
func TestRunTransferJobCancelStopsAtBatchBoundary(t *testing.T) {
	src, dst := newFakeTransferPair(5)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var seen []int
	total, err := Run(ctx, fakeTransferSession{src}, fakeTransferSession{dst}, "t", 2,
		func(p dbcore.TransferProgress) {
			seen = append(seen, p.Rows)
			if p.Batch == 1 {
				cancel()
			}
		})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if total != 2 {
		t.Fatalf("total = %d, want 2 (first batch only)", total)
	}
	if len(seen) != 1 || seen[0] != 2 {
		t.Fatalf("progress = %v, want [2]", seen)
	}
	dst.mu.Lock()
	got := len(dst.batches)
	dst.mu.Unlock()
	if got != 1 {
		t.Fatalf("applied batches = %d, want 1's worth (no second batch after cancel)", got)
	}
}

// 正常传输：进度回调逐批上报累计行数，全部行写入目标。
func TestRunTransferJobCompletesAndReportsProgress(t *testing.T) {
	src, dst := newFakeTransferPair(5)
	var seen []int
	total, err := Run(context.Background(), fakeTransferSession{src}, fakeTransferSession{dst}, "t", 2,
		func(p dbcore.TransferProgress) { seen = append(seen, p.Rows) })
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if total != 5 {
		t.Fatalf("total = %d, want 5", total)
	}
	if len(seen) != 3 || seen[0] != 2 || seen[1] != 4 || seen[2] != 5 {
		t.Fatalf("progress = %v, want [2 4 5]", seen)
	}
}
