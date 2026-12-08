package store_sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"strings"
)

// Symbol search ranks by bm25 and breaks equal scores by node id, then rowid.
//
// FTS5's own rank sort, and SQLite's sort on bm25 alone, return equal scores
// in rowid order. Rowids record when a document was last written, so that
// order changed whenever a reindex rewrote some documents and not others, and
// the ranker reads full-text position as a signal. Every symbol-FTS read
// therefore returns rows in this one order.
//
// The rank-sorted FTS5 queries keep their own LIMIT: FTS5 then keeps only the
// best rows while it scores the match, which an ORDER BY with a second key
// cannot do. Ties are put in order after the read (symbolFTSRankedHead).

// symbolFTSRow is one ranked row of a symbol-FTS read. score is bm25 as
// SQLite returns it: lower is better.
type symbolFTSRow struct {
	id    string
	score float64
	rowid int64
}

func compareSymbolFTSRows(a, b symbolFTSRow) int {
	if c := cmp.Compare(a.score, b.score); c != 0 {
		return c
	}
	if c := strings.Compare(a.id, b.id); c != 0 {
		return c
	}
	return cmp.Compare(a.rowid, b.rowid)
}

// symbolFTSTieSlack is how many rows past the page a rank-sorted read asks
// for, so a run of equal scores at the page's end is usually read whole by
// the first query. FTS5 keeps the best LIMIT rows while it scores the match,
// so a few more rows cost the same as the page alone.
const symbolFTSTieSlack = 32

type symbolFTSQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// symbolFTSRankedHead returns the first n rows of a rank-sorted symbol-FTS
// query in symbol search order, empty node ids included (they count toward
// the page, as they count toward the query's own LIMIT). query selects node
// id, bm25 and rowid and ends with a LIMIT bind; args are the binds before
// it. The read widens until the run of equal scores at the page's end is
// complete, so the rows kept never depend on rowid order. complete reports
// that the query matched no more than n rows.
func symbolFTSRankedHead(ctx context.Context, q symbolFTSQueryer, query string, args []any, n int) ([]symbolFTSRow, bool, error) {
	if n <= 0 {
		return nil, false, ctx.Err()
	}
	fetch := n + symbolFTSTieSlack
	for {
		rows, err := readSymbolFTSRows(ctx, q, query, append(slices.Clip(args), fetch))
		if err != nil {
			return nil, false, err
		}
		exhausted := len(rows) < fetch
		if !exhausted && len(rows) > n && rows[len(rows)-1].score == rows[n-1].score {
			fetch *= 4
			continue
		}
		slices.SortFunc(rows, compareSymbolFTSRows)
		complete := exhausted && len(rows) <= n
		if len(rows) > n {
			rows = rows[:n]
		}
		return rows, complete, nil
	}
}

func readSymbolFTSRows(ctx context.Context, q symbolFTSQueryer, query string, args []any) ([]symbolFTSRow, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []symbolFTSRow
	for rows.Next() {
		var row symbolFTSRow
		if err := rows.Scan(&row.id, &row.score, &row.rowid); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, ctx.Err()
}

// symbolFTSTieGroup collects a rank-sorted stream's run of equal scores, so a
// read without a LIMIT can hand each run on in symbol search order.
type symbolFTSTieGroup[T any] struct {
	rows  []T
	key   func(T) symbolFTSRow
	score float64
}

// add returns the finished run, in symbol search order, when row starts a
// new one.
func (g *symbolFTSTieGroup[T]) add(row T) []T {
	var done []T
	if r := g.key(row); len(g.rows) > 0 && r.score != g.score {
		done = g.flush()
	}
	if len(g.rows) == 0 {
		g.score = g.key(row).score
	}
	g.rows = append(g.rows, row)
	return done
}

// flush returns the collected run in symbol search order and starts a new one.
func (g *symbolFTSTieGroup[T]) flush() []T {
	done := g.rows
	g.rows = nil
	slices.SortFunc(done, func(a, b T) int { return compareSymbolFTSRows(g.key(a), g.key(b)) })
	return done
}
