// Package transfer runs a table copy between two connections through the
// kernel's dbcore.TransferTable. It lives outside package main so the
// cancellation semantics are testable without pulling in the Fyne UI.
package transfer

import (
	"context"

	"fynequery/db"

	"github.com/Ben-guanzhi/dbcore"
)

// Run asks both sessions for their kernel SQLDriver view and copies table
// into dst in batches of batchSize rows. Cancelling ctx stops at the next
// batch boundary and reports how many rows were already written (kernel
// contract).
func Run(ctx context.Context, src, dst db.TransferSession, table string, batchSize int, onProgress func(dbcore.TransferProgress)) (int64, error) {
	srcDrv, err := src.TransferDriver()
	if err != nil {
		return 0, err
	}
	dstDrv, err := dst.TransferDriver()
	if err != nil {
		return 0, err
	}
	return dbcore.TransferTable(ctx, srcDrv, dstDrv,
		dbcore.TransferSpec{Table: table, BatchSize: batchSize}, onProgress)
}
