package main

import (
	"context"
	"errors"
	"testing"

	dbcore "github.com/Ben-guanzhi/dbcore"
)

// 字典适配层的外键面必须显式报 ErrNotSupported，不能返回 nil, nil——
// 后者把「插件会话没有外键能力」说成「这张表没有外键」（P19）。
func TestDictSourceForeignKeysUnsupported(t *testing.T) {
	_, err := dictSource{}.ListForeignKeys(context.Background(), "", "t")
	if !errors.Is(err, dbcore.ErrNotSupported) {
		t.Fatalf("ListForeignKeys err = %v, want ErrNotSupported", err)
	}
}
