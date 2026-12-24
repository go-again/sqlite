package vec

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"iter"
	"strings"

	"gosqlite.org/internal/sqlid"
)

// Table is a typed handle to a sqlite-vec virtual table backed by an
// embedding column of fixed dimension. Construct one with Create (which runs
// the CREATE VIRTUAL TABLE statement) or Open (which assumes the table
// already exists).
//
// Table is safe for concurrent use as long as the underlying *sql.DB is — it
// holds no per-conn state.
type Table struct {
	db        *sql.DB
	name      string
	embedding string // column name; defaults to "embedding"
	dim       int
	metric    Metric
	encoding  Encoding
	columns   []Column // declared metadata / partition / auxiliary columns

	// Pre-rendered SQL strings for the per-row Insert / Update /
	// Delete paths. They depend only on (name, embedding, encoding,
	// columns) which are immutable after Create / Open, so caching at
	// construction avoids re-running fmt.Sprintf on every call.
	insertSQL string
	updateSQL string
	deleteSQL string
}

// buildSQL prepares the cached SQL strings; called from Create and
// Open after every Table field is populated. When the table declares extra
// columns (metadata / partition / auxiliary), the INSERT carries them after
// the embedding; UPDATE still touches only the embedding (change column values
// with a raw UPDATE or delete+insert).
func (t *Table) buildSQL() {
	cols := []string{"rowid", quote(t.embedding)}
	phs := []string{"?", t.encoding.Placeholder()}
	for _, c := range t.columns {
		cols = append(cols, quote(c.Name))
		phs = append(phs, "?")
	}
	t.insertSQL = fmt.Sprintf(
		"INSERT INTO %s (%s) VALUES (%s)",
		quote(t.name), strings.Join(cols, ", "), strings.Join(phs, ", "),
	)
	t.updateSQL = fmt.Sprintf(
		"UPDATE %s SET %s = %s WHERE rowid = ?",
		quote(t.name), quote(t.embedding), t.encoding.Placeholder(),
	)
	t.deleteSQL = fmt.Sprintf("DELETE FROM %s WHERE rowid = ?", quote(t.name))
}

// insertArgs builds the positional bind args for insertSQL: rowid, the encoded
// embedding, then each declared column's value from values (nil when absent, so
// the simple Insert path can pass a nil map).
func (t *Table) insertArgs(rowid int64, embedding []float32, values map[string]any) []any {
	args := make([]any, 0, 2+len(t.columns))
	args = append(args, rowid, t.encoding.Encode(embedding))
	for _, c := range t.columns {
		args = append(args, values[c.Name])
	}
	return args
}

// columnDDL renders the vec0 column-declaration fragment for c (validating the
// name). Partition keys get the "partition key" suffix; auxiliary columns the
// "+" prefix; metadata columns are bare "name type".
func columnDDL(c Column) (string, error) {
	if !validIdent(c.Name) {
		return "", fmt.Errorf("vec.Create: column %q is not a valid SQL identifier", c.Name)
	}
	if !validIdent(c.Type) {
		return "", fmt.Errorf("vec.Create: column %q has invalid type %q", c.Name, c.Type)
	}
	switch c.Kind {
	case Partition:
		return fmt.Sprintf("%s %s partition key", c.Name, c.Type), nil
	case Auxiliary:
		return fmt.Sprintf("+%s %s", c.Name, c.Type), nil
	default:
		return fmt.Sprintf("%s %s", c.Name, c.Type), nil
	}
}

// QuoteIdent returns name in backticks, escaping any embedded backticks.
// Used for SQL identifier interpolation outside the vec0 constructor —
// SQLite treats table/column names as identifiers, not bind parameters.
// Thin re-export of [internal/sqlid.QuoteIdentBacktick] so the
// internals share one implementation.
//
// Note: vec0's CREATE VIRTUAL TABLE column-argument parser does NOT
// accept quoted identifiers — only bare names — so identifiers fed
// into that constructor must pass ValidIdent and be interpolated raw.
func QuoteIdent(name string) string { return sqlid.QuoteIdentBacktick(name) }

// ValidIdent reports whether name is a safe SQL identifier — the
// conservative ASCII subset: leading letter or underscore, then
// letters, digits, or underscores. Used to guard against SQL injection
// at the API boundary when callers pass arbitrary strings as table or
// column names. Thin re-export of [internal/sqlid.ValidIdent].
func ValidIdent(s string) bool { return sqlid.ValidIdent(s) }

// Package-local short aliases for the exported helpers — kept because
// every SQL-emitting helper in this package interpolates identifiers
// inline, and using the short forms keeps the formatted SQL readable.
func quote(name string) string { return QuoteIdent(name) }
func validIdent(s string) bool { return ValidIdent(s) }

// ErrAlreadyExists wraps the error returned by Create when the named
// virtual table already exists and WithIfNotExists was not passed.
// Match via errors.Is to branch between create-or-open without
// duplicating the existence check.
//
// Note that ErrAlreadyExists does NOT signal a schema mismatch — if
// the existing table was created with a different dim, metric, or
// encoding, you'll still get this error. Use Open to verify the
// schema you expect.
var ErrAlreadyExists = errors.New("vec: virtual table already exists")

// CreateOption configures a single Create call. Compose via the
// variadic Create(ctx, db, name, dim, opts, createOpts...) tail.
type CreateOption func(*createConfig)

type createConfig struct {
	ifNotExists bool
	keyColumn   string // KeyedTable primary-key column name; "" → "id"
}

// WithKeyColumn overrides the primary-key column name of a [KeyedTable]
// (default "id"). Ignored by the rowid-based [Create].
func WithKeyColumn(name string) CreateOption {
	return func(c *createConfig) { c.keyColumn = name }
}

// WithIfNotExists makes Create idempotent: if the table already exists,
// Create returns a Table handle for it instead of erroring with
// ErrAlreadyExists. The existing table's schema is NOT validated against
// the dim / metric / encoding you pass — if those differ from what the
// table was created with, Insert / KNN may fail at runtime. Use Open
// instead when you want strict schema-match semantics on an existing
// table.
//
// Typical use is migrate-on-startup where you want the create to be
// a no-op on subsequent runs:
//
//	tbl, err := vec.Create(ctx, db, "docs", 384, vec.Options{Metric: vec.Cosine},
//	    vec.WithIfNotExists())
func WithIfNotExists() CreateOption {
	return func(c *createConfig) { c.ifNotExists = true }
}

// Create runs `CREATE VIRTUAL TABLE name USING vec0(embedding float[dim])`
// with the supplied options and returns a Table handle. By default the
// call errors with [ErrAlreadyExists] (wrapped) if name is already a
// virtual table; pass [WithIfNotExists] to make the call idempotent.
//
// dim is required and must be positive. opts may be the zero value, in
// which case Metric defaults to L2 and Encoding defaults to JSON.
func Create(ctx context.Context, db *sql.DB, name string, dim int, opts Options, createOpts ...CreateOption) (*Table, error) {
	if dim <= 0 {
		return nil, fmt.Errorf("vec.Create: dim must be > 0, got %d", dim)
	}
	if !validIdent(name) {
		return nil, fmt.Errorf("vec.Create: %q is not a valid SQL identifier", name)
	}
	// bit[N] vectors are byte-packed, so N must be a multiple of 8. sqlite-vec
	// accepts the DDL but fails confusingly at insert ("length divisible by 8");
	// reject early with a clear message.
	if opts.Encoding == Bit && dim%8 != 0 {
		return nil, fmt.Errorf("vec.Create: bit encoding requires dim divisible by 8, got %d", dim)
	}
	if err := checkChunkSize(opts.ChunkSize); err != nil {
		return nil, fmt.Errorf("vec.Create: %w", err)
	}
	cfg := &createConfig{}
	for _, opt := range createOpts {
		opt(cfg)
	}
	col := "embedding"
	// The Bit encoding (bit[N] column) ranks by Hamming distance only; force
	// it so a stray L2/Cosine default doesn't produce an invalid DDL.
	metric := opts.Metric
	if opts.Encoding == Bit {
		metric = Hamming
	}
	// vec0's column-argument parser is strict: bare identifiers only, with
	// options space-separated. We assemble the column declaration without
	// backticks; the table name itself goes through quote() because the
	// surrounding CREATE VIRTUAL TABLE keyword accepts quoted identifiers. The
	// column storage type (float / int8 / bit) comes from the encoding.
	ifNotExists := ""
	if cfg.ifNotExists {
		ifNotExists = "IF NOT EXISTS "
	}
	// bit[N] columns rank by Hamming implicitly and reject a distance= clause;
	// every other column type takes the explicit metric keyword.
	colDecl := fmt.Sprintf("%s %s[%d]", col, opts.Encoding.columnType(), dim)
	if opts.Encoding != Bit {
		colDecl += " distance=" + metric.Keyword()
	}
	// Assemble the column list: embedding first, then declared metadata /
	// partition / auxiliary columns, then chunk_size (verified to parse in this
	// order against sqlite-vec).
	specs := []string{colDecl}
	for _, c := range opts.Columns {
		decl, err := columnDDL(c)
		if err != nil {
			return nil, err
		}
		specs = append(specs, decl)
	}
	if opts.ChunkSize > 0 {
		specs = append(specs, fmt.Sprintf("chunk_size=%d", opts.ChunkSize))
	}
	stmt := fmt.Sprintf("CREATE VIRTUAL TABLE %s%s USING vec0(%s)", ifNotExists, quote(name), strings.Join(specs, ", "))
	if _, err := db.ExecContext(ctx, stmt); err != nil {
		if isAlreadyExistsErr(err) {
			return nil, fmt.Errorf("vec.Create %q: %w", name, ErrAlreadyExists)
		}
		return nil, fmt.Errorf("vec.Create %q: %w", name, err)
	}
	t := &Table{
		db:        db,
		name:      name,
		embedding: col,
		dim:       dim,
		metric:    metric,
		encoding:  opts.Encoding,
		columns:   opts.Columns,
	}
	t.buildSQL()
	return t, nil
}

// isAlreadyExistsErr is a thin local alias for [internal/sqlid.IsAlreadyExistsErr]
// — both vec and fts need the same upstream-message-fragment match, so the
// implementation lives in the shared internal/sqlid helper.
func isAlreadyExistsErr(err error) bool { return sqlid.IsAlreadyExistsErr(err) }

// Open returns a Table handle for a vec0 virtual table that already exists in
// db. It does not validate the table's schema — the dim/encoding/metric
// arguments must match what was declared when the table was created. Use
// Create instead when you want the package to issue CREATE for you.
func Open(db *sql.DB, name string, dim int, opts Options) (*Table, error) {
	if dim <= 0 {
		return nil, fmt.Errorf("vec.Open: dim must be > 0, got %d", dim)
	}
	// Use the same admission rule as Create: ValidIdent rejects names
	// that vec0 would mishandle anyway, AND blocks string-builder
	// injection through this entry point. The previous empty-string
	// check let `Open(db, "items; DROP", …)` past the door.
	if !validIdent(name) {
		return nil, fmt.Errorf("vec.Open: %q is not a valid SQL identifier", name)
	}
	if opts.Encoding == Bit && dim%8 != 0 {
		return nil, fmt.Errorf("vec.Open: bit encoding requires dim divisible by 8, got %d", dim)
	}
	metric := opts.Metric
	if opts.Encoding == Bit {
		metric = Hamming
	}
	t := &Table{
		db:        db,
		name:      name,
		embedding: "embedding",
		dim:       dim,
		metric:    metric,
		encoding:  opts.Encoding,
		columns:   opts.Columns,
	}
	t.buildSQL()
	return t, nil
}

// Close is a no-op kept for API symmetry with [fts.Index.Close] and
// io.Closer-shaped consumer code. Table holds no per-instance resource
// (the *sql.DB is caller-owned), so `defer tbl.Close()` is safe to add
// without any teardown cost. Always returns nil.
func (t *Table) Close() error { return nil }

// Name returns the table name as known to SQLite.
func (t *Table) Name() string { return t.name }

// Dim returns the vector dimension this table was created with.
func (t *Table) Dim() int { return t.dim }

// Metric returns the distance metric this table uses.
func (t *Table) Metric() Metric { return t.metric }

// Encoding returns the wire encoding used for vector values.
func (t *Table) Encoding() Encoding { return t.encoding }

// Insert adds a single row keyed by rowid. Returns an error if the rowid
// already exists — sqlite-vec's vec0 INSERT does not honor SQLite's
// OR REPLACE conflict resolution, so we report the conflict honestly. Use
// Update to overwrite an existing row.
//
// The embedding length must match the table's dim.
func (t *Table) Insert(ctx context.Context, rowid int64, embedding []float32) error {
	if err := checkEmbedding(embedding, t.dim); err != nil {
		return fmt.Errorf("vec.Insert: %w", err)
	}
	// nil values map: declared columns (if any) bind NULL. Use InsertRow /
	// BatchInsert with Row.Values to set them.
	_, err := t.db.ExecContext(ctx, t.insertSQL, t.insertArgs(rowid, embedding, nil)...)
	return err
}

// Row is a single (rowid, embedding) pair consumed by BatchInsert and
// InsertRow. Values supplies the declared metadata / partition / auxiliary
// column values keyed by column name; a column absent from the map binds NULL.
//
// Note: sqlite-vec requires a value for metadata and partition-key columns — a
// NULL (i.e. an omitted entry) is rejected at insert. Only auxiliary columns
// may be omitted. The simple [Table.Insert] therefore works only on tables with
// no extra columns (or auxiliary-only); use InsertRow / BatchInsert with Values
// for tables that declare metadata or partition columns.
type Row struct {
	Rowid     int64
	Embedding []float32
	Values    map[string]any
}

// InsertRow inserts a single row including its declared column values (Row.Values).
// Use it instead of Insert when the table has metadata / partition / auxiliary
// columns. Like Insert, a duplicate rowid is an error (vec0 INSERT ignores
// OR REPLACE).
func (t *Table) InsertRow(ctx context.Context, row Row) error {
	if err := checkEmbedding(row.Embedding, t.dim); err != nil {
		return fmt.Errorf("vec.InsertRow: %w", err)
	}
	_, err := t.db.ExecContext(ctx, t.insertSQL, t.insertArgs(row.Rowid, row.Embedding, row.Values)...)
	return err
}

// BatchInsert inserts every item in a single transaction. Each rowid must be
// unique within the table; conflicts surface as errors (sqlite-vec's vec0
// INSERT does not honor OR REPLACE).
func (t *Table) BatchInsert(ctx context.Context, items []Row) error {
	tx, err := t.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, t.insertSQL)
	if err != nil {
		return errors.Join(err, tx.Rollback())
	}
	defer stmt.Close()
	for i, it := range items {
		if err := checkEmbedding(it.Embedding, t.dim); err != nil {
			return errors.Join(fmt.Errorf("vec.BatchInsert[%d]: %w", i, err), tx.Rollback())
		}
		if _, err := stmt.ExecContext(ctx, t.insertArgs(it.Rowid, it.Embedding, it.Values)...); err != nil {
			return errors.Join(fmt.Errorf("vec.BatchInsert[%d]: %w", i, err), tx.Rollback())
		}
	}
	return tx.Commit()
}

// Update replaces the embedding for an existing rowid. If the rowid doesn't
// exist, Update is a no-op and returns nil (matching SQL's
// UPDATE-without-matching-row semantics). The row's other column values
// are left as they are.
//
// On an [Int8] or [Bit] table Update deletes the row and inserts it again
// with the new embedding and all its other column values, read from the
// table itself, in one transaction: vec0 loses the type of a quantized vector
// in an UPDATE and rejects it.
//
// Use Insert to add a new rowid. Callers wanting upsert behavior should
// dispatch on a prior existence check or fall back from Update to Insert
// based on rows-affected.
func (t *Table) Update(ctx context.Context, rowid int64, embedding []float32) error {
	if err := checkEmbedding(embedding, t.dim); err != nil {
		return fmt.Errorf("vec.Update: %w", err)
	}
	if t.encoding.quantized() {
		return t.reinsert(ctx, rowid, embedding)
	}
	_, err := t.db.ExecContext(ctx, t.updateSQL, t.encoding.Encode(embedding), rowid)
	return err
}

// reinsert is Update for the quantized encodings.
func (t *Table) reinsert(ctx context.Context, rowid int64, embedding []float32) error {
	return reinsertRow(ctx, t.db, t.name, "rowid", t.embedding, rowid, t.encoding, embedding)
}

// reinsertRow replaces the embedding of the row whose keyCol is key by
// deleting the row and inserting it again, in one transaction. The other
// column values come from the row itself (SELECT *), not from the handle's
// declared columns, so a handle opened without listing them doesn't drop
// them. A missing row is a no-op.
//
// The transaction begins IMMEDIATE: it reads the row before it writes, and a
// deferred one would fail with SQLITE_BUSY, without waiting out the busy
// timeout, when another connection wrote in between.
func reinsertRow(ctx context.Context, db *sql.DB, table, keyCol, embCol string, key any, enc Encoding, embedding []float32) (err error) {
	tx, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("vec.Update: %w", err)
	}
	defer tx.Close()
	if _, err := tx.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("vec.Update: %w", err)
	}
	finished := false
	defer func() {
		if finished {
			return
		}
		_, rerr := tx.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		if rerr != nil {
			// The transaction may still be open: discard the connection
			// rather than return it to the pool with one.
			_ = tx.Raw(func(any) error { return driver.ErrBadConn })
		}
		switch {
		case err != nil:
			err = errors.Join(fmt.Errorf("vec.Update: %w", err), rerr)
		case rerr != nil:
			err = fmt.Errorf("vec.Update: %w", rerr)
		}
	}()
	where := " WHERE " + quote(keyCol) + " = ?"
	if keyCol == "rowid" {
		where = " WHERE rowid = ?"
	}
	rows, err := tx.QueryContext(ctx, "SELECT * FROM "+quote(table)+where, key)
	if err != nil {
		return err
	}
	names, err := rows.Columns()
	if err != nil {
		rows.Close()
		return err
	}
	vals := make([]any, len(names))
	ptrs := make([]any, len(names))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	found := rows.Next()
	if found {
		err = rows.Scan(ptrs...)
	}
	if err == nil {
		err = rows.Err()
	}
	if cerr := rows.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if !found {
		return nil // the deferred rollback ends the read
	}
	cols := []string{quote(keyCol), quote(embCol)}
	phs := []string{"?", enc.Placeholder()}
	args := []any{key, enc.Encode(embedding)}
	for i, n := range names {
		if n == keyCol || n == embCol {
			continue
		}
		cols = append(cols, quote(n))
		phs = append(phs, "?")
		args = append(args, vals[i])
	}
	if keyCol == "rowid" {
		cols[0] = "rowid"
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM "+quote(table)+where, key); err != nil {
		return err
	}
	insert := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", quote(table), strings.Join(cols, ", "), strings.Join(phs, ", "))
	if _, err = tx.ExecContext(ctx, insert, args...); err != nil {
		return err
	}
	// COMMIT must not be interrupted: a cancel landing after SQLite commits
	// would report the committed change as failed.
	if _, err = tx.ExecContext(context.WithoutCancel(ctx), "COMMIT"); err != nil {
		return err
	}
	finished = true
	return nil
}

// Delete removes the row with the given rowid. Returns nil if the row didn't
// exist.
func (t *Table) Delete(ctx context.Context, rowid int64) error {
	_, err := t.db.ExecContext(ctx, t.deleteSQL, rowid)
	return err
}

// Drop removes the underlying virtual table. After calling Drop, the Table
// handle is no longer usable.
func (t *Table) Drop(ctx context.Context) error {
	_, err := t.db.ExecContext(ctx, fmt.Sprintf("DROP TABLE IF EXISTS %s", quote(t.name)))
	return err
}

// Neighbor is one row returned by KNN: the matched rowid and the
// distance scored by the table's [Metric].
type Neighbor struct {
	Rowid    int64
	Distance float64
}

// KNN issues an approximate k-nearest-neighbor query for the given vector
// and returns an iter.Seq2 cursor over the results in ascending-distance
// order. Yielding stops at k rows or on error.
//
// Optional QueryOptions filter the result set. WithFilter appends a
// custom WHERE conjunct (e.g. "rowid IN (1, 2, 3)" to restrict to known
// IDs); see [WithFilter] for details. WithSelect, WithJoin and WithOrderBy
// are refused: they need [Table.KNNSQL].
//
// The yielded error is always nil except for the final iteration after a
// row-scan failure, where it carries the scan error and the Neighbor is
// the zero value. Iterating with `for m, err := range tbl.KNN(...)`
// follows the idiomatic Go-1.23 range-over-func convention.
func (t *Table) KNN(ctx context.Context, query []float32, k int, opts ...QueryOption) iter.Seq2[Neighbor, error] {
	cfg := &queryConfig{}
	for _, opt := range opts {
		opt(cfg)
	}
	return func(yield func(Neighbor, error) bool) {
		if err := cfg.checkDirect("vec.KNN", "Table.KNNSQL"); err != nil {
			yield(Neighbor{}, err)
			return
		}
		sql, args, err := t.buildKNNSQL(query, k, cfg)
		if err != nil {
			yield(Neighbor{}, err)
			return
		}
		if sql == "" {
			// k <= 0 — no error, no rows. Mirrors the prior behavior.
			return
		}
		rows, err := t.db.QueryContext(ctx, sql, args...)
		if err != nil {
			yield(Neighbor{}, err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var m Neighbor
			if err := rows.Scan(&m.Rowid, &m.Distance); err != nil {
				yield(Neighbor{}, err)
				return
			}
			if !yield(m, nil) {
				return
			}
		}
		if err := rows.Err(); err != nil {
			yield(Neighbor{}, err)
		}
	}
}

// KNNSlice is a convenience wrapper that collects the first k matches into a
// slice. Use it when you don't need streaming behavior. Accepts the same
// QueryOptions as KNN; WithSelect / WithJoin / WithOrderBy are refused (use
// [Table.KNNSQL] instead).
func (t *Table) KNNSlice(ctx context.Context, query []float32, k int, opts ...QueryOption) ([]Neighbor, error) {
	// Cap the initial slice capacity so a caller passing a pathological
	// k (millions) doesn't pre-allocate gigabytes before the query
	// runs, and clamp negative k to 0 so make() doesn't panic. The
	// streaming KNN iter already returns no rows for k<=0; mirror that.
	capHint := min(max(k, 0), 1024)
	out := make([]Neighbor, 0, capHint)
	for m, err := range t.KNN(ctx, query, k, opts...) {
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// KNNSQL returns the SQL statement and bound arguments that KNN would
// execute, without actually running it. Pair with [database/sql.DB.QueryContext]
// or gorm's `db.Raw(sql, args...).Scan(&out)` when you want to extend
// the projection (via [WithSelect]) or join companion data (via
// [WithJoin]) and scan rows into a custom struct.
//
// The returned SQL is parameterized: the query embedding is bound as
// the first argument; the contract is "args in the order they appear in
// the SQL". The vector encoding
// matches the Table's configured Encoding.
//
// Example with [WithJoin] + [WithSelect], for a table created with a
// tenant partition column:
//
//	sql, args, err := tbl.KNNSQL(query, 10,
//	    vec.WithSelect("items.id, items.title"),
//	    vec.WithJoin("JOIN items ON items.id = items_vec.rowid"),
//	    vec.WithFilter("items_vec.tenant = ?", "acme"),
//	)
//	if err != nil { return err }
//	rows, _ := db.QueryContext(ctx, sql, args...)
//
// With a join, vec0 first picks the k rows nearest the query, and only those
// are joined. A filter on a vec0 metadata or partition column, like tenant
// above, is part of that pick, so the result is the k nearest acme rows. A
// filter on the joined table, such as "items.tenant = ?", is applied
// afterwards, to those k rows: if acme's rows aren't among the nearest k
// overall, it returns fewer rows, or none. Keep the values you filter on in
// metadata or partition columns (see [Column]).
//
// k=0 returns an empty SQL string and no args; callers should
// short-circuit. Negative k is treated the same.
func (t *Table) KNNSQL(query []float32, k int, opts ...QueryOption) (string, []any, error) {
	cfg := &queryConfig{}
	for _, opt := range opts {
		opt(cfg)
	}
	return t.buildKNNSQL(query, k, cfg)
}

// buildKNNSQL composes the SQL + bind args for KNN / KNNSlice / KNNSQL.
// Returns an empty string with nil args when k <= 0 so callers can
// short-circuit without iterating an empty Rows.
func (t *Table) buildKNNSQL(query []float32, k int, cfg *queryConfig) (string, []any, error) {
	if err := checkEmbedding(query, t.dim); err != nil {
		return "", nil, fmt.Errorf("vec.KNN: query: %w", err)
	}
	if k <= 0 {
		return "", nil, nil
	}
	var b strings.Builder
	b.WriteString("SELECT rowid, distance")
	if cfg.selectExtra != "" {
		b.WriteString(", ")
		b.WriteString(cfg.selectExtra)
	}
	b.WriteString(" FROM ")
	b.WriteString(quote(t.name))
	if cfg.joinClause != "" {
		b.WriteString(" ")
		b.WriteString(cfg.joinClause)
	}
	b.WriteString(" WHERE ")
	b.WriteString(quote(t.embedding))
	b.WriteString(" MATCH ")
	b.WriteString(t.encoding.Placeholder())
	// k = N is required ONLY when there's a JOIN: the LIMIT then bounds the
	// outer (post-join) result, so the vtab still needs the vec0-recognized
	// `k = N` hint to bound its KNN. On a direct vtab scan (no join — even with
	// WithSelect adding projection columns) emitting both k= and LIMIT is
	// rejected by sqlite-vec ("Only LIMIT or 'k =?' can be provided, not
	// both"), so we rely on LIMIT alone there.
	if cfg.joinClause != "" {
		fmt.Fprintf(&b, " AND k = %d", k)
	}
	emitWhereArgs := false
	if cfg.whereSQL != "" {
		b.WriteString(" AND (")
		b.WriteString(cfg.whereSQL)
		b.WriteString(")")
		emitWhereArgs = true
	}
	if cfg.orderByExpr != "" {
		b.WriteString(" ORDER BY ")
		b.WriteString(cfg.orderByExpr)
	} else {
		b.WriteString(" ORDER BY distance")
	}
	// LIMIT is inlined as a literal integer (no injection risk; k is a
	// Go int controlled by the caller). For the join case we still
	// emit a LIMIT so the outer SELECT bounds rows correctly when
	// the join expands cardinality.
	fmt.Fprintf(&b, " LIMIT %d", k)

	// Bind args mirror placeholders: 1 for MATCH, then the WHERE args
	// only when the WHERE clause was actually emitted. WithFilter("", x, y)
	// stripping the SQL but still binding x, y would smuggle extra
	// positional binds into the prepared statement; gate on the boolean
	// so the two move together.
	argCap := 1
	if emitWhereArgs {
		argCap += len(cfg.whereArgs)
	}
	args := make([]any, 0, argCap)
	args = append(args, t.encoding.Encode(query))
	if emitWhereArgs {
		args = append(args, cfg.whereArgs...)
	}
	return b.String(), args, nil
}
