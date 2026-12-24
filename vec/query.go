package vec

import "errors"

// QueryOption configures a single KNN call. Compose with KNN, KNNSlice,
// and KNNSQL.
type QueryOption func(*queryConfig)

type queryConfig struct {
	whereSQL    string
	whereArgs   []any
	selectExtra string
	joinClause  string
	orderByExpr string
}

// WithFilter appends a custom WHERE conjunct to the KNN query. The SQL
// fragment is AND'd with the MATCH clause; bind parameters in args bind
// in declaration order. This is the supported way to do filtered KNN
// with sqlite-vec — restricting to "this user's documents", "items
// priced under $50", etc.
//
// # Trust model
//
// The fragment is **caller-trusted raw SQL**, interpolated into the
// query as-is. Values passed via args... are bound as parameters and
// are safe; the fragment text is not validated and not escaped. Same
// trust contract as gorm.Where(fragment, args...). Callers MUST:
//
//   - validate any identifier they interpolate into the fragment via
//     [ValidIdent] before passing the fragment in,
//   - route every literal through args... rather than building it into
//     the fragment string,
//   - never pass user-controlled SQL through here.
//
// # What vec0 accepts
//
// vec0 applies the filter while it searches, so the k results are the k
// nearest rows that pass it. It accepts:
//
//   - =, !=, <, <=, >, >= on an integer, float or text [Metadata] column, and
//     IN on a text or integer one; only = and != on a boolean one;
//   - =, !=, <, <=, >, >= on a [Partition] column;
//   - IN with two or more values on rowid, or on a [KeyedTable]'s key column
//     (SQLite turns a one-value IN into =, which vec0 can't use). On a string
//     key, sqlite-vec matches nothing at all if any listed key isn't in the
//     table, so list only stored keys there;
//   - those combined with AND, and forms SQLite rewrites into them, such as
//     BETWEEN or an OR of equalities on one column.
//
// vec0 refuses other predicates, such as a range on rowid, LIKE, IS NULL, or
// any predicate on an [Auxiliary] column, and the query fails with an error:
// a filter is never applied after the top-k on a direct scan. Under [WithJoin]
// a predicate on the joined table is applied after it; see [Table.KNNSQL].
//
// Example, with a "category" metadata column:
//
//	tbl.KNN(ctx, query, 5, vec.WithFilter("category = ?", "news"))
//
// The args slice is variadic; pass values inline.
func WithFilter(sql string, args ...any) QueryOption {
	return func(c *queryConfig) {
		c.whereSQL = sql
		c.whereArgs = args
	}
}

// WithSelect appends extra projected columns to the SELECT list of a
// KNN query. The default projection is "rowid, distance"; passing
// "items.title, items.tenant" yields "SELECT rowid, distance,
// items.title, items.tenant ...". Pair with [WithJoin] to source the
// extra columns from another table.
//
// # Trust model
//
// extraCols is **caller-trusted raw SQL** — interpolated as-is.
// Validate identifiers via [ValidIdent] before interpolating; never
// pass user-controlled SQL through here. Same contract as
// [WithFilter] / [WithJoin] / [WithOrderBy].
//
// IMPORTANT: WithSelect changes the row shape returned by the query,
// which means [Table.KNN] and [Table.KNNSlice] cannot scan the
// result — they expect exactly (rowid int64, distance float64). Use
// [Table.KNNSQL] together with [database/sql.DB.QueryContext] or
// gorm's `db.Raw(sql, args...).Scan(&out)` to scan the projected
// shape. Calling KNN / KNNSlice with WithSelect set returns an error.
func WithSelect(extraCols string) QueryOption {
	return func(c *queryConfig) { c.selectExtra = extraCols }
}

// WithJoin inserts a JOIN clause after "FROM <table>". The fragment
// must include the JOIN keyword and the ON predicate. Example:
//
//	vec.WithJoin("JOIN items ON items.id = items_vec.rowid")
//
// # Trust model
//
// joinClause is **caller-trusted raw SQL** — interpolated as-is. Same
// rules as [WithFilter] / [WithSelect] / [WithOrderBy].
//
// IMPORTANT: WithJoin (like WithSelect) is only honored by
// [Table.KNNSQL]; passing it to [Table.KNN] or [Table.KNNSlice]
// returns an error.
//
// vec0 picks its k nearest rows before the join, so a [WithFilter] on the
// joined table narrows those k rows rather than the search: it can return
// fewer than k rows, or none. Filter on vec0 metadata or partition columns to
// narrow the search itself; see [Table.KNNSQL].
func WithJoin(joinClause string) QueryOption {
	return func(c *queryConfig) { c.joinClause = joinClause }
}

// WithOrderBy replaces the default "ORDER BY distance" with the given
// expression. Use it with [WithJoin] to order the joined rows by something
// other than vec0 distance — e.g. a sidecar table's created_at. The rows are
// still vec0's k nearest; WithOrderBy only changes their order.
//
// # Trust model
//
// expr is **caller-trusted raw SQL** — interpolated as-is. Validate
// identifiers via [ValidIdent] before interpolating. Same contract as
// [WithFilter] / [WithSelect] / [WithJoin].
//
// IMPORTANT: WithOrderBy is only honored by [Table.KNNSQL] together
// with WithJoin. Without a join vec0 accepts no order but its own
// ascending distance and refuses the query, so [Table.KNN] and
// [Table.KNNSlice] refuse WithOrderBy up front with an error.
func WithOrderBy(expr string) QueryOption {
	return func(c *queryConfig) { c.orderByExpr = expr }
}

// checkDirect refuses the options a direct KNN scan can't honor: WithSelect
// and WithJoin change the row shape the typed scanner reads, and WithOrderBy
// works only over a join. op names the caller and alt the KNNSQL to use.
func (c *queryConfig) checkDirect(op, alt string) error {
	if c.selectExtra != "" || c.joinClause != "" {
		return errors.New(op + ": WithSelect / WithJoin change the row shape; use " + alt +
			" with db.QueryContext (or gorm db.Raw(...).Scan) to consume custom projections")
	}
	if c.orderByExpr != "" {
		return errors.New(op + ": WithOrderBy orders joined rows; vec0 orders a direct scan by distance only. " +
			"Use " + alt + " with WithJoin")
	}
	return nil
}
