package sqlite

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// seedJoin creates two joined, indexed tables. A "col = ?" term in a join or
// an ORDER BY query is what makes SQLite 3.54 tie the plan to the bound value.
func seedJoin(t *testing.T, c *Conn) {
	t.Helper()
	for _, q := range []string{
		`CREATE TABLE a(id INTEGER PRIMARY KEY, k INT)`, `CREATE INDEX ak ON a(k)`,
		`CREATE TABLE b(id INTEGER PRIMARY KEY, a_id INT)`, `CREATE INDEX ba ON b(a_id)`,
		`WITH RECURSIVE n(v) AS (SELECT 1 UNION ALL SELECT v+1 FROM n WHERE v<200) INSERT INTO a(k) SELECT v%5 FROM n`,
		`WITH RECURSIVE n(v) AS (SELECT 1 UNION ALL SELECT v+1 FROM n WHERE v<200) INSERT INTO b(a_id) SELECT v FROM n`,
	} {
		if _, err := c.ExecContext(context.Background(), q, nil); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func queryAll(t *testing.T, st driver.Stmt, v any) {
	t.Helper()
	r, err := st.(driver.StmtQueryContext).QueryContext(context.Background(), []driver.NamedValue{{Ordinal: 1, Value: v}})
	if err != nil {
		t.Fatal(err)
	}
	dest := make([]driver.Value, len(r.Columns()))
	for r.Next(dest) == nil {
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestBindingsDoNotForceReprepare pins the fix for SQLite 3.54's
// re-planning of statements whose bindings are cleared between runs: a
// reused statement must not be parsed and planned again on every execution.
// Before the fix every one of these runs re-prepared (N of N).
func TestBindingsDoNotForceReprepare(t *testing.T) {
	_, _, c := withSQLite3Conn(t, ":memory:")
	seedJoin(t, c)
	const q = `SELECT a.id, b.id FROM a JOIN b ON b.a_id = a.id WHERE a.k = ? ORDER BY a.id`
	const N = 50

	cases := map[string]func(i int) any{
		"constant int": func(int) any { return int64(3) },
		// 1 is plan-relevant: unbinding it to NULL between runs (a regression
		// to unbinding every parameter) would expire the statement each time.
		"constant 1":             func(int) any { return int64(1) },
		"int avoiding 0 and 1":   func(i int) any { return int64(i%3 + 2) },
		"text":                   func(i int) any { return fmt.Sprint(i % 5) },
		"float":                  func(i int) any { return float64(i%3 + 2) },
		"text then int then nil": func(i int) any { return []any{"2", int64(3), nil}[i%3] },
	}
	for name, arg := range cases {
		t.Run("held/"+name, func(t *testing.T) {
			st, err := c.Prepare(q + " -- " + name)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			for i := range N {
				queryAll(t, st, arg(i))
			}
			if got := st.(*stmt).Status(StmtStatusReprepare, false); got > 1 {
				t.Fatalf("%d of %d executions re-prepared, want at most 1", got, N)
			}
		})
	}

	// The statement cache path: Prepare+Close per run takes the cached
	// statement and donates it back each time.
	t.Run("cache take/put", func(t *testing.T) {
		var last int
		for i := range N {
			st, err := c.Prepare(q + " -- cached")
			if err != nil {
				t.Fatal(err)
			}
			queryAll(t, st, int64(i%3+2))
			last = st.(*stmt).Status(StmtStatusReprepare, false)
			_ = st.Close()
		}
		if last > 1 {
			t.Fatalf("cached statement re-prepared %d of %d times, want at most 1", last, N)
		}
	})
}

// TestBindingsReleasedAfterEachRun checks that a reused statement still
// releases what its run bound: text and blob buffers are freed (no stale
// value leaks into the next run) and a Pointer argument is released at the
// end of the execution, not when the statement is next reused or finalized.
func TestBindingsReleasedAfterEachRun(t *testing.T) {
	_, _, c := withSQLite3Conn(t, ":memory:")
	pointers := func() int {
		pointerRegistry.mu.RLock()
		defer pointerRegistry.mu.RUnlock()
		return len(pointerRegistry.m)
	}
	before := pointers()

	st, err := c.Prepare(`SELECT ?1 IS NOT NULL`)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, v := range []any{"text", []byte("blob"), Pointer(42)} {
		queryAll(t, st, v)
	}
	if got := pointers(); got != before {
		t.Fatalf("pointer registry holds %d entries after the runs, want %d (Pointer not released)", got, before)
	}

	// Between runs the text and blob parameters are unbound — their buffers
	// are freed, so leaving them bound would point SQLite at freed memory —
	// while a number stays bound.
	two, err := c.Prepare(`SELECT ?1, ?2, ?3`)
	if err != nil {
		t.Fatal(err)
	}
	defer two.Close()
	r, err := two.(driver.StmtQueryContext).QueryContext(context.Background(), []driver.NamedValue{
		{Ordinal: 1, Value: int64(5)}, {Ordinal: 2, Value: "secret"}, {Ordinal: 3, Value: []byte{1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	ps := two.(*stmt).pstmt
	ex0 := sqlite3.Xsqlite3_expanded_sql(c.tls, ps)
	got := libc.GoString(ex0)
	sqlite3.Xsqlite3_free(c.tls, ex0)
	if want := "SELECT 5, NULL, NULL"; got != want {
		t.Fatalf("held statement after a run expands to %q, want %q", got, want)
	}

	// Exec on the same held statement goes through the exec path's release.
	ex, err := c.Prepare(`SELECT length(?1)`)
	if err != nil {
		t.Fatal(err)
	}
	defer ex.Close()
	for range 3 {
		if _, err := ex.(driver.StmtExecContext).ExecContext(context.Background(), []driver.NamedValue{{Ordinal: 1, Value: Pointer("x")}}); err != nil {
			t.Fatal(err)
		}
	}
	if got := pointers(); got != before {
		t.Fatalf("pointer registry holds %d entries after Exec, want %d", got, before)
	}
}

// TestArgFinderMatchesScan pins argFinder (the O(1)-per-parameter lookup that
// replaced the quadratic scan) to scanArgs, which defines the matching rules:
// for every argument shape and parameter name, both must pick the same
// argument. Sizes on both sides of nameIndex's 32-argument map switch.
func TestArgFinderMatchesScan(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	names := []string{"", "", "a", "b", "id", "x1"}
	for round := range 2000 {
		n := 1 + rng.IntN(60)
		args := make([]driver.NamedValue, n)
		for j := range args {
			args[j] = driver.NamedValue{Ordinal: j + 1, Name: names[rng.IntN(len(names))], Value: int64(j)}
		}
		if round%5 == 0 { // database/sql never does this, but find must cope
			rng.Shuffle(n, func(a, b int) { args[a], args[b] = args[b], args[a] })
		}
		f := newArgFinder(args)
		params := []string{"", "?1", "$2", "?" + fmt.Sprint(n), "$" + fmt.Sprint(n+1), "?0", "$07", ":a", "@b", "$id", ":x1", ":zz"}
		for i := 1; i <= n+1; i++ {
			for _, name := range params {
				want, wantOK := scanArgs(args, name, i)
				got, gotOK := f.find(name, i)
				if gotOK != wantOK || got.Ordinal != want.Ordinal || got.Name != want.Name {
					t.Fatalf("round %d, param %q at %d: find = (%v,%v), scanArgs = (%v,%v); args=%v",
						round, name, i, got, gotOK, want, wantOK, args)
				}
			}
		}
	}
}

// TestMultiStatementBindingsOutliveFinalize: in a multi-statement Exec, SQLite
// fires the profile trace of a statement abandoned between rows (its context
// ended) while finalizing it, and expands its SQL from the bound values then.
// The text buffers must still be live: the expanded SQL shows the bound value,
// not freed (reused or zeroed) memory.
//
// cancel_now() ends the context while the first row is computed and waits until
// the driver has seen it, so the statement is always abandoned between rows —
// never stopped inside a step, where the trace would fire before any free.
func TestMultiStatementBindingsOutliveFinalize(t *testing.T) {
	_, _, c := withSQLite3Conn(t, ":memory:")
	const marker = "MARKER-0123456789-abcdefghijklmnopqrstuvwxyz"
	var expanded []string
	if err := c.SetTrace(&TraceConfig{
		EventMask:       TraceProfile,
		WantExpandedSQL: true,
		Callback: func(ti TraceInfo) int {
			expanded = append(expanded, ti.ExpandedSQL)
			return 0
		},
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := c.RegisterFunc("cancel_now", func() int64 {
		cancel()
		for deadline := time.Now().Add(5 * time.Second); c.canceled.Load() == 0 && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		return 1
	}, false); err != nil {
		t.Fatal(err)
	}

	const q = `SELECT cancel_now(), ?1 FROM (SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3); SELECT 1`
	if _, err := c.ExecContext(ctx, q, []driver.NamedValue{{Ordinal: 1, Value: marker}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ExecContext = %v, want context.Canceled", err)
	}

	found := false
	for _, e := range expanded {
		if strings.Contains(e, "cancel_now()") {
			found = true
			if !strings.Contains(e, marker) {
				t.Fatalf("expanded SQL after finalize = %q, want it to carry the bound %q", e, marker)
			}
		}
	}
	if !found {
		t.Fatalf("no profile event for the abandoned statement (events: %q)", expanded)
	}
}
