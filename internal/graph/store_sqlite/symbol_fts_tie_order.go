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
// Plans SQLite sorts itself order by bm25, node id and rowid directly
// (symbolFTSSortedHead).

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

// symbolFTSTieSlack is the least number of rows past the page a rank-sorted
// read asks for, so a run of equal scores at the page's end is read whole by
// the first query. FTS5 keeps the best LIMIT rows while it scores the match,
// so the extra rows cost next to nothing. On a store indexed from this
// repository, every word of its symbol names as a query: 128 rows covered the
// boundary run of all but 2 of 8,238 pages of 20 or 50 rows; for the 1,024-row
// page memo, a quarter page (256) covered all but 12 of 736.
const symbolFTSTieSlack = 128

func symbolFTSTieSlackFor(n int) int {
	return max(symbolFTSTieSlack, n/4)
}

type symbolFTSQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// symbolFTSRankSource is one rank-sorted symbol-FTS query: rows of node id,
// bm25 and rowid in FTS5 rank order, equal scores in rowid order.
type symbolFTSRankSource interface {
	// head reads the query's first limit rows.
	head(ctx context.Context, limit int) ([]symbolFTSRow, error)
	// scan reads the query without a LIMIT until yield returns false.
	scan(ctx context.Context, yield func(symbolFTSRow) bool) error
}

// sqlSymbolFTSRanks is a rank-sorted query without its LIMIT and its binds.
type sqlSymbolFTSRanks struct {
	q     symbolFTSQueryer
	query string
	args  []any
}

func (r sqlSymbolFTSRanks) head(ctx context.Context, limit int) ([]symbolFTSRow, error) {
	return readSymbolFTSRows(ctx, r.q, r.query+` LIMIT ?`, append(slices.Clip(r.args), limit))
}

func (r sqlSymbolFTSRanks) scan(ctx context.Context, yield func(symbolFTSRow) bool) error {
	rows, err := r.q.QueryContext(ctx, r.query, r.args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var row symbolFTSRow
		if err := rows.Scan(&row.id, &row.score, &row.rowid); err != nil {
			return err
		}
		if !yield(row) {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return ctx.Err()
}

// symbolFTSRankedHead returns the first n rows of a rank-sorted query in
// symbol search order, empty node ids included (they count toward the page,
// as they count toward a LIMIT). The first read asks for symbolFTSTieSlackFor
// rows past the page. Only when the run of equal scores at the page's end
// reaches the last row read does it read once more, without a LIMIT, and stop
// where that run ends: scoring the match is the cost of either read, so the
// work is at most two queries. complete reports that the query matched no
// more than n rows.
func symbolFTSRankedHead(ctx context.Context, src symbolFTSRankSource, n int) ([]symbolFTSRow, bool, error) {
	if n <= 0 {
		return nil, false, ctx.Err()
	}
	fetch := n + symbolFTSTieSlackFor(n)
	rows, err := src.head(ctx, fetch)
	if err != nil {
		return nil, false, err
	}
	exhausted := len(rows) < fetch
	if !exhausted && rows[len(rows)-1].score == rows[n-1].score {
		// The boundary comes from this read's own row n, so a write between
		// the two reads cannot leave a run half read.
		rows, exhausted = nil, true
		err = src.scan(ctx, func(row symbolFTSRow) bool {
			if len(rows) >= n && row.score != rows[n-1].score {
				exhausted = false
				return false
			}
			rows = append(rows, row)
			return true
		})
		if err != nil {
			return nil, false, err
		}
	}
	slices.SortFunc(rows, compareSymbolFTSRows)
	complete := exhausted && len(rows) <= n
	return symbolFTSPage(rows, n), complete, nil
}

// symbolFTSSortedHead reads a query SQLite already sorts in symbol search
// order (bm25, node id, rowid) and that ends with a LIMIT bind: n+1 rows, the
// last only to learn whether the query matched more than n.
func symbolFTSSortedHead(ctx context.Context, q symbolFTSQueryer, query string, args []any, n int) ([]symbolFTSRow, bool, error) {
	if n <= 0 {
		return nil, false, ctx.Err()
	}
	rows, err := readSymbolFTSRows(ctx, q, query, append(slices.Clip(args), n+1))
	if err != nil {
		return nil, false, err
	}
	return symbolFTSPage(rows, n), len(rows) <= n, nil
}

// symbolFTSPage cuts rows to n. A page memoized from a much larger read gets
// its own array, so the memo does not keep the whole read alive.
func symbolFTSPage(rows []symbolFTSRow, n int) []symbolFTSRow {
	if len(rows) > n {
		rows = rows[:n]
	}
	if cap(rows) > 2*len(rows) {
		rows = slices.Clone(rows)
	}
	return rows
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
