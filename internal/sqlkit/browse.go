package sqlkit

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"fynequery/proto"

	"github.com/Ben-guanzhi/dbcore"
	"github.com/Ben-guanzhi/dbcore/plugindriver"
)

// DefaultBrowseLimit caps a Browse call that passes Limit <= 0.
const DefaultBrowseLimit = 1000

// dm8Dialect is dbcore's DM8 dialect with Oracle-compatible OFFSET/FETCH replaced
// by a ROWNUM window: DM's Oracle mode has no LIMIT and live tests pin ROWNUM
// paging (dm/dm_live_test.go).
type dm8Dialect struct {
	dbcore.Dialect
}

// NewDM8Dialect wraps d (a DMDialect) so LimitOffset emits a ROWNUM predicate.
func NewDM8Dialect(d dbcore.Dialect) dbcore.Dialect { return dm8Dialect{Dialect: d} }

// LimitOffset renders "ROWNUM <= N" where N = offset + limit. BuildRowsQuery
// lifts it out of the tail position into an outer subquery window so both the
// lower and upper row bounds apply and ORDER BY runs before row limiting.
func (dm8Dialect) LimitOffset(limit, offset int) string {
	if limit <= 0 {
		return ""
	}
	return fmt.Sprintf("ROWNUM <= %d", offset+limit)
}

// BuildBrowseQuery assembles SELECT * FROM <table> [WHERE ...] [ORDER BY ...]
// <page> on top of dbcore's dialect contract (QuoteIdent, Placeholder,
// LimitOffset). Unlike dbcore's BuildRowsQuery it:
//   - omits an empty schema instead of quoting `""."table"`;
//   - renders Offset directly rather than 1-based Page rounding;
//   - supports "not like" and "in" (the UI filter sheet offers both), binding
//     every value as a placeholder parameter — never inline literals;
//   - refuses keyset `After` with ErrNotSupported rather than ignoring it.
func BuildBrowseQuery(d dbcore.Dialect, schema, table string, limit, offset int,
	filters []dbcore.FilterExpr, orderBy []dbcore.SortKey, where string, after []dbcore.Value) (string, []any, error) {
	if len(after) > 0 {
		return "", nil, fmt.Errorf("%w: browse keyset continuation is not supported", dbcore.ErrNotSupported)
	}
	limit, offset = normalizeBrowsePage(limit, offset)

	qtable := quoteBrowseTable(d, schema, table)
	var b strings.Builder
	b.WriteString("SELECT * FROM ")
	b.WriteString(qtable)

	var args []any
	var conds []string
	for _, f := range filters {
		clause, vals, err := filterClause(d, f, len(args))
		if err != nil {
			return "", nil, err
		}
		conds = append(conds, clause)
		args = append(args, vals...)
	}
	if w := strings.TrimSpace(where); w != "" {
		// Parenthesize so a caller's `a OR b` never escapes an AND-joined
		// structured filter. The raw WHERE text is the documented escape hatch
		// of the filter dialog (multi-condition expressions are typed there).
		conds = append(conds, "("+w+")")
	}
	orderClause := renderOrderBy(d, orderBy)

	// ROWNUM dialects (DM8): outer window bounds rows AFTER inner ORDER BY runs.
	if rowNumDialect(d) {
		inner := "SELECT _fq_t.* FROM " + qtable + " _fq_t"
		innerTail := strings.Builder{}
		if len(conds) > 0 {
			innerTail.WriteString(" WHERE ")
			innerTail.WriteString(strings.Join(conds, " AND "))
		}
		innerTail.WriteString(orderClause)
		return fmt.Sprintf("SELECT * FROM (SELECT _fq_t.*, ROWNUM AS _fq_rn FROM (%s) _fq_t%s) WHERE _fq_rn > %d",
			inner, innerTail.String(), offset), args, nil
	}

	if len(conds) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(conds, " AND "))
	}
	b.WriteString(orderClause)
	tail := d.LimitOffset(limit, offset)
	if tail != "" {
		// SQL Server requires ORDER BY before OFFSET/FETCH.
		if strings.HasPrefix(strings.ToUpper(tail), "OFFSET ") && len(orderBy) == 0 {
			b.WriteString(" ORDER BY (SELECT NULL)")
		}
		b.WriteByte(' ')
		b.WriteString(tail)
	}
	return b.String(), args, nil
}

func rowNumDialect(d dbcore.Dialect) bool {
	_, ok := d.(dm8Dialect)
	return ok
}

func renderOrderBy(d dbcore.Dialect, orderBy []dbcore.SortKey) string {
	if len(orderBy) == 0 {
		return ""
	}
	parts := make([]string, len(orderBy))
	for i, s := range orderBy {
		dir := ""
		if s.Desc {
			dir = " DESC"
		}
		parts[i] = d.QuoteIdent(s.Column) + dir
	}
	return " ORDER BY " + strings.Join(parts, ", ")
}

func normalizeBrowsePage(limit, offset int) (int, int) {
	if limit <= 0 {
		limit = DefaultBrowseLimit
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

func quoteBrowseTable(d dbcore.Dialect, schema, table string) string {
	if strings.TrimSpace(schema) != "" {
		return d.QuoteIdent(schema, table)
	}
	return d.QuoteIdent(table)
}

func filterClause(d dbcore.Dialect, f dbcore.FilterExpr, base int) (string, []any, error) {
	col := d.QuoteIdent(f.Column)
	op := strings.ToLower(strings.TrimSpace(string(f.Op)))
	switch op {
	case "is null":
		return col + " IS NULL", nil, nil
	case "is not null":
		return col + " IS NOT NULL", nil, nil
	case "", "=", "!=", "<>", ">", ">=", "<", "<=", "like", "not like":
		if op == "" {
			op = "="
		}
		ph := d.Placeholder(base + 1)
		return col + " " + strings.ToUpper(op) + " " + ph, []any{bindArg(f.Value)}, nil
	case "in", "not in":
		if f.Value.Kind != dbcore.ValText {
			return "", nil, fmt.Errorf("%w: browse %s requires a text value list", dbcore.ErrNotSupported, strings.ToUpper(op))
		}
		phs := make([]string, 0)
		args := make([]any, 0)
		for _, p := range strings.Split(f.Value.S, ",") {
			if p = strings.TrimSpace(p); p != "" {
				phs = append(phs, d.Placeholder(base+len(args)+1))
				args = append(args, scalarBindArg(p))
			}
		}
		if len(phs) == 0 {
			return "", nil, fmt.Errorf("browse %s has an empty value list", strings.ToUpper(op))
		}
		return col + " " + strings.ToUpper(op) + " (" + strings.Join(phs, ", ") + ")", args, nil
	}
	return "", nil, fmt.Errorf("%w: browse filter operator %q", dbcore.ErrNotSupported, f.Op)
}

func scalarBindArg(s string) any {
	t := strings.TrimSpace(s)
	if len(t) >= 2 && t[0] == '\'' && t[len(t)-1] == '\'' {
		return strings.ReplaceAll(t[1:len(t)-1], "''", "'")
	}
	if n, err := strconv.ParseInt(t, 10, 64); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(t, 64); err == nil {
		return f
	}
	return s
}

func bindArg(v dbcore.Value) any {
	switch v.Kind {
	case dbcore.ValNull:
		return nil
	case dbcore.ValInt:
		return v.I
	case dbcore.ValFloat:
		return v.F
	case dbcore.ValText, dbcore.ValDecimal:
		return v.S
	case dbcore.ValBlob:
		return v.B
	case dbcore.ValBool:
		return v.Bool
	case dbcore.ValTime:
		return v.T
	}
	return nil
}

// RunBrowseQuery executes a parameterized SELECT against q (a pool or an
// active transaction), returning grid cells and marking Truncated when more
// than limit rows exist.
func RunBrowseQuery(ctx context.Context, q Querier, sqlText string, args []any, limit int) (proto.QueryResult, error) {
	limit, _ = normalizeBrowsePage(limit, 0)
	rows, err := q.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return proto.QueryResult{}, err
	}
	defer rows.Close()
	return ReadRows(rows, limit, time.Now())
}

// BrowseFilterFromProto converts one wire FilterArg into a dbcore.FilterExpr.
func BrowseFilterFromProto(f proto.FilterArg) (dbcore.FilterExpr, error) {
	v, err := plugindriver.DecodeValue(f.Value)
	if err != nil {
		return dbcore.FilterExpr{}, err
	}
	return dbcore.FilterExpr{Column: f.Column, Op: dbcore.FilterOp(f.Op), Value: v}, nil
}
