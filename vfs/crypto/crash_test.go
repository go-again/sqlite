package crypto_test

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs"
	"gosqlite.org/vfs/crypto"
)

// crashScenario is a sequence of transactions on databases in a snoopVFS. run
// marks the end of its setup (0), and each transaction k before its COMMIT (k)
// and after it returns (-k); state reads the recovered databases and reports
// the transaction they hold.
type crashScenario struct {
	name     string
	extra    string // DSN query appended after vfs=
	run      func(t *testing.T, db *sql.DB, mark func(int))
	attach   bool // the scenario ATTACHes aux.db
	state    func(db *sql.DB) (int, error)
	devFlags vfs.DeviceFlags // what the layer below reports while run runs
	// hit, if set, checks that the run reached the code the scenario is for.
	hit func(ops []snoopOp) bool
}

const crashTxns = 3

// counterState reads the counter of main.c, and of aux.c when attached (the
// two must agree: the transaction is atomic across them), and checks both
// databases' integrity.
func counterState(attach bool) func(db *sql.DB) (int, error) {
	return func(db *sql.DB) (int, error) {
		var k int
		if err := db.QueryRow(`SELECT v FROM main.c`).Scan(&k); err != nil {
			return 0, err
		}
		schemas := []string{"main"}
		if attach {
			schemas = append(schemas, "aux")
			var a int
			if err := db.QueryRow(`SELECT v FROM aux.c`).Scan(&a); err != nil {
				return 0, err
			}
			if a != k {
				return 0, fmt.Errorf("not atomic: main.c = %d, aux.c = %d", k, a)
			}
		}
		for _, s := range schemas {
			var ok string
			if err := db.QueryRow(`PRAGMA ` + s + `.integrity_check`).Scan(&ok); err != nil {
				return 0, err
			}
			if ok != "ok" {
				return 0, fmt.Errorf("%s.integrity_check: %s", s, ok)
			}
		}
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM main.f`).Scan(&n); err != nil {
			return 0, err
		}
		if n != k*rowsPerTxn {
			return 0, fmt.Errorf("main.f has %d rows at transaction %d, want %d", n, k, k*rowsPerTxn)
		}
		return k, nil
	}
}

const rowsPerTxn = 40

// counterTxns runs crashTxns transactions, each adding rowsPerTxn filler rows
// to main.f (and to aux.f when attached) and setting the counters to k.
func counterTxns(attach bool, rows int) func(t *testing.T, db *sql.DB, mark func(int)) {
	return func(t *testing.T, db *sql.DB, mark func(int)) {
		t.Helper()
		setup := []string{`CREATE TABLE main.c (v)`, `INSERT INTO main.c VALUES (0)`, `CREATE TABLE main.f (v)`}
		if attach {
			setup = append(setup, `CREATE TABLE aux.c (v)`, `INSERT INTO aux.c VALUES (0)`, `CREATE TABLE aux.f (v)`)
		}
		for _, q := range setup {
			if _, err := db.Exec(q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		mark(0)
		for k := 1; k <= crashTxns; k++ {
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			qs := []string{
				fmt.Sprintf(`WITH RECURSIVE r(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM r WHERE i < %d) INSERT INTO main.f SELECT randomblob(%d) FROM r`, rowsPerTxn, rows),
				fmt.Sprintf(`UPDATE main.c SET v = %d`, k),
			}
			if attach {
				qs = append(qs,
					fmt.Sprintf(`WITH RECURSIVE r(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM r WHERE i < %d) INSERT INTO aux.f SELECT randomblob(%d) FROM r`, rowsPerTxn, rows),
					fmt.Sprintf(`UPDATE aux.c SET v = %d`, k))
			}
			for _, q := range qs {
				if _, err := tx.Exec(q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			mark(k)
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			mark(-k)
		}
	}
}

// boundaryRows is the number of rows, one per page, in boundaryTxns' table.
const boundaryRows = 80

// boundaryUpdated is the number of rows transaction k of boundaryTxns updates.
func boundaryUpdated(k int) int { return 60 + k }

// boundaryTxns runs crashTxns transactions, each rewriting the first
// boundaryUpdated(k) rows of main.f, a row per page, and setting main.c to k.
// A 4096-byte page journals as a 4104-byte record after a 512-byte header, so
// a journal of 64 records ends on a unit boundary: transaction 2 journals its
// 62 rows, main.c's page and page 1.
func boundaryTxns(t *testing.T, db *sql.DB, mark func(int)) {
	t.Helper()
	for _, q := range []string{
		`CREATE TABLE c (v)`, `INSERT INTO c VALUES (0)`,
		`CREATE TABLE f (id INTEGER PRIMARY KEY, k INT, v BLOB)`,
		fmt.Sprintf(`WITH RECURSIVE r(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM r WHERE i < %d) INSERT INTO f SELECT i, 0, randomblob(3000) FROM r`, boundaryRows),
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mark(0)
	for k := 1; k <= crashTxns; k++ {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{
			fmt.Sprintf(`UPDATE f SET k = %d, v = randomblob(3000) WHERE id <= %d`, k, boundaryUpdated(k)),
			fmt.Sprintf(`UPDATE c SET v = %d`, k),
		} {
			if _, err := tx.Exec(q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		mark(k)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		mark(-k)
	}
}

// boundaryState reports the transaction boundaryTxns' database holds, checking
// that main.f holds exactly that transaction's rows.
func boundaryState(db *sql.DB) (int, error) {
	var k int
	if err := db.QueryRow(`SELECT v FROM c`).Scan(&k); err != nil {
		return 0, err
	}
	var ok string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&ok); err != nil {
		return 0, err
	}
	if ok != "ok" {
		return 0, fmt.Errorf("integrity_check: %s", ok)
	}
	want := boundaryRows
	if k > 0 {
		want = boundaryUpdated(k)
	}
	var n, newer int
	if err := db.QueryRow(`SELECT count(*), count(*) FILTER (WHERE k > ?) FROM f WHERE k >= ?`, k, k).Scan(&n, &newer); err != nil {
		return 0, err
	}
	if n-newer != want || newer != 0 {
		return 0, fmt.Errorf("transaction %d: %d rows hold it and %d a later one, want %d and 0", k, n-newer, newer, want)
	}
	return k, nil
}

// isDatabase reports whether a snoopVFS file name is a database, not a journal.
func isDatabase(name string) bool { return strings.HasSuffix(name, ".db") }

// crashCommit is where a transaction becomes durable in the operation log.
type crashCommit struct {
	k int
	// at is the operation whose completion commits k under a process crash:
	// the first journal operation after the databases' last sync of the COMMIT
	// (deleting the super-journal or the journal, or zeroing a PERSIST journal's
	// header). durable is the operation whose completion commits k under a
	// power loss: at, or the sync after it when at is a write.
	at, durable int
}

// crashCommits finds each transaction's commit point in ops, and the index of
// the setup's end mark.
func crashCommits(ops []snoopOp) (setup int, commits []crashCommit, err error) {
	setup = -1
	start := 0
	for i, op := range ops {
		if op.kind != 'm' {
			continue
		}
		switch {
		case op.mark == 0:
			setup = i
		case op.mark > 0:
			start = i
		default:
			c := crashCommit{k: -op.mark, at: -1}
			lastSync := start
			for j := start; j < i; j++ {
				if ops[j].kind == 's' && isDatabase(ops[j].name) {
					lastSync = j
				}
			}
			for j := lastSync + 1; j < i && c.at < 0; j++ {
				if ops[j].kind != 'm' && ops[j].kind != 's' && !isDatabase(ops[j].name) {
					c.at = j
				}
			}
			if c.at < 0 {
				return 0, nil, fmt.Errorf("transaction %d: no commit point in operations %d to %d", c.k, start, i)
			}
			c.durable = c.at
			if ops[c.at].kind == 'w' {
				c.durable = -1
				for j := c.at + 1; j < i && c.durable < 0; j++ {
					if ops[j].kind == 's' && ops[j].name == ops[c.at].name {
						c.durable = j
					}
				}
				if c.durable < 0 {
					return 0, nil, fmt.Errorf("transaction %d: commit write %d is never synced", c.k, c.at)
				}
			}
			commits = append(commits, c)
		}
	}
	if setup < 0 {
		return 0, nil, errors.New("no setup mark")
	}
	return setup, commits, nil
}

// crashWant returns the transactions a crash after the first n operations may
// recover to under model: one, or two when a torn write of the commit point
// can go either way.
func crashWant(n int, model crashModel, commits []crashCommit) []int {
	k := 0
	for _, c := range commits {
		switch {
		case model == processCrash && n > c.at,
			model != processCrash && n > c.durable:
			k = c.k
		case model == tornPowerLoss && n > c.at:
			return []int{k, c.k} // the commit write is garbage, or not
		}
	}
	return []int{k}
}

var crashVFSSeq atomic.Int64

// openCrashCopy opens files through a fresh snoopVFS with a crypto VFS over
// it, and returns the database and a function that closes all three.
func openCrashCopy(t *testing.T, files map[string][]byte, opts crypto.Options, sc crashScenario) (*sql.DB, func(), error) {
	t.Helper()
	lowerName := fmt.Sprintf("crash-%d", crashVFSSeq.Add(1))
	if err := vfs.Register(lowerName, newSnoopVFSFrom(files)); err != nil {
		t.Fatal(err)
	}
	opts.WrapVFS = lowerName
	name, cfs, err := crypto.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open(sqlite.DriverName, "file:main.db?vfs="+name+sc.extra)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	closeAll := func() {
		_ = db.Close()
		_ = cfs.Close()
		_ = vfs.Unregister(lowerName)
	}
	if sc.attach {
		if _, err := db.Exec(`ATTACH 'aux.db' AS aux`); err != nil {
			closeAll()
			return nil, nil, fmt.Errorf("ATTACH: %w", err)
		}
	}
	return db, closeAll, nil
}

// TestCrashAtEveryPoint runs each scenario once, logging every file operation
// below crypto, then replays the files as a crash after each operation would
// leave them — every completed write kept (a process crash), only what was
// synced (a power loss), and what was synced with garbage in every byte
// written since (a torn power loss) — and opens them again. The databases
// must recover, intact and with no error, to the last transaction whose
// commit point the crash came after, or either side of a torn commit write.
//
// Journals end mid-unit throughout: a super-journal name at the end of each
// journal of a transaction across attached databases, PERSIST with
// journal_size_limit above and below one unit, and a transaction that spills
// its cache and syncs the journal midway. One scenario's journal ends on a
// unit boundary, and one spills over a layer below that reports safe append.
func TestCrashAtEveryPoint(t *testing.T) {
	journalTruncated := func(ops []snoopOp) bool {
		return slices.ContainsFunc(ops, func(op snoopOp) bool { return op.kind == 't' && op.name == "main.db-journal" })
	}
	scenarios := []crashScenario{
		{name: "super-journal", attach: true, run: counterTxns(true, 300), state: counterState(true)},
		{name: "persist-limit-600", extra: "&_pragma=journal_mode(PERSIST)&_pragma=journal_size_limit(600)", run: counterTxns(false, 300), state: counterState(false)},
		{name: "persist-limit-100", extra: "&_pragma=journal_mode(PERSIST)&_pragma=journal_size_limit(100)", run: counterTxns(false, 300), state: counterState(false)},
		{name: "cache-spill", extra: "&_pragma=cache_size(2)", run: counterTxns(false, 1500), state: counterState(false)},
		// A write ending on a unit boundary drops the padding unit, the only
		// truncation of a DELETE-mode journal.
		{name: "unit-boundary", run: boundaryTxns, state: boundaryState, hit: journalTruncated},
		// SQLite evicts pages whose records it has synced, before the next sync,
		// while a layer below that reports safe append would let it append to
		// the unit that holds those records.
		{name: "spill-safe-append", extra: "&_pragma=cache_size(2)", run: boundaryTxns, state: boundaryState, devFlags: vfs.IOCapSafeAppend},
		// A page_size below Options.PageSize puts several pages in one unit, so
		// a torn write of one page damages its neighbors; the sector size makes
		// SQLite journal them all.
		{name: "small-page", extra: "&_pragma=page_size(1024)", run: counterTxns(false, 300), state: counterState(false)},
	}
	ciphers := []struct {
		name string
		opts crypto.Options
	}{
		{"adiantum", crypto.Options{Key: freshKey(60)}},
		{"aes-xts", crypto.Options{Key: append(freshKey(61), freshKey(62)...), Cipher: crypto.AESXTS}},
	}
	for _, c := range ciphers {
		for _, sc := range scenarios {
			t.Run(c.name+"/"+sc.name, func(t *testing.T) {
				t.Parallel()
				snoop := newSnoopVFS()
				snoop.devFlags = sc.devFlags
				lower := snoop.registerAs(t, fmt.Sprintf("crash-src-%d", crashVFSSeq.Add(1)))
				opts := c.opts
				db := openOver(t, opts, lower, "main.db", "&_pragma=synchronous(FULL)"+sc.extra)
				if sc.attach {
					if _, err := db.Exec(`ATTACH 'aux.db' AS aux`); err != nil {
						t.Fatal(err)
					}
				}
				sc.run(t, db, snoop.mark)
				ops := snoop.opLog()
				if sc.hit != nil && !sc.hit(ops) {
					t.Fatal("the run never reached the case this scenario is for")
				}
				setup, commits, err := crashCommits(ops)
				if err != nil {
					t.Fatal(err)
				}
				sc.extra = "&_pragma=synchronous(FULL)" + sc.extra
				for n := setup + 1; n <= len(ops); n++ {
					for _, model := range []crashModel{processCrash, powerLoss, tornPowerLoss} {
						files, _ := snoop.replay(n, model)
						want := crashWant(n, model, commits)
						cdb, closeAll, err := openCrashCopy(t, files, opts, sc)
						k := 0
						if err == nil {
							k, err = sc.state(cdb)
							closeAll()
						}
						switch {
						case err != nil:
							t.Fatalf("%s after op %d/%d: recovery failed: %v", model, n, len(ops), err)
						case !slices.Contains(want, k):
							t.Fatalf("%s after op %d/%d: recovered transaction %d, want %v", model, n, len(ops), k, want)
						}
					}
				}
			})
		}
	}
}
