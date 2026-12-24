package sqlite

import (
	"testing"
)

// Regression: SQLite runs sessions on the preupdate hook, and
// RegisterPreUpdateHook took the same single slot. A hook registered before a
// session made the session code walk the conn handle as the next session (a
// SIGSEGV on the first change); a hook registered after a session unhooked it,
// so it recorded nothing and its Close faulted. Both orders now record the
// changes and run the hook.
func TestSession_CoexistsWithPreUpdateHook(t *testing.T) {
	for _, hookFirst := range []bool{true, false} {
		name := "session-first"
		if hookFirst {
			name = "hook-first"
		}
		t.Run(name, func(t *testing.T) {
			ctx, sc, c := newSessionDB(t)
			var hookCalls int
			hook := func(SQLitePreUpdateData) { hookCalls++ }
			if hookFirst {
				c.RegisterPreUpdateHook(hook)
			}
			sess, err := c.CreateSession("main")
			if err != nil {
				t.Fatal(err)
			}
			if err := sess.Attach("users"); err != nil {
				t.Fatal(err)
			}
			// A second session exercises the chain the session code keeps.
			sess2, err := c.CreateSession("main")
			if err != nil {
				t.Fatal(err)
			}
			if err := sess2.Attach("users"); err != nil {
				t.Fatal(err)
			}
			// The newest session heads the chain; sess2 ends up in the middle.
			sess3, err := c.CreateSession("main")
			if err != nil {
				t.Fatal(err)
			}
			if err := sess3.Attach("users"); err != nil {
				t.Fatal(err)
			}
			if !hookFirst {
				c.RegisterPreUpdateHook(hook)
			}
			if _, err := sc.ExecContext(ctx, `INSERT INTO users VALUES (1, 'ann')`); err != nil {
				t.Fatal(err)
			}
			if sess.IsEmpty() || sess2.IsEmpty() || sess3.IsEmpty() {
				t.Fatalf("sessions recorded nothing (empty: %v, %v, %v)", sess.IsEmpty(), sess2.IsEmpty(), sess3.IsEmpty())
			}
			if hookCalls != 1 {
				t.Fatalf("hook ran %d times, want 1", hookCalls)
			}
			// Close the middle session, then the head, with the hook in place.
			if err := sess2.Close(); err != nil {
				t.Fatal(err)
			}
			cs3, _ := sess3.Changeset()
			if _, err := sc.ExecContext(ctx, `UPDATE users SET name = 'anne' WHERE id = 1`); err != nil {
				t.Fatal(err)
			}
			if cs3b, _ := sess3.Changeset(); len(cs3b) == len(cs3) {
				t.Fatal("the head session stopped recording when a middle one closed")
			}
			if err := sess3.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := sc.ExecContext(ctx, `INSERT INTO users VALUES (2, 'bob')`); err != nil {
				t.Fatal(err)
			}
			cs, err := sess.Changeset()
			if err != nil || len(cs) == 0 {
				t.Fatalf("Changeset: %d bytes, %v", len(cs), err)
			}
			if hookCalls != 3 {
				t.Fatalf("hook ran %d times, want 3", hookCalls)
			}
			// Removing the hook leaves the remaining session recording.
			c.RegisterPreUpdateHook(nil)
			if _, err := sc.ExecContext(ctx, `INSERT INTO users VALUES (3, 'cy')`); err != nil {
				t.Fatal(err)
			}
			cs2, err := sess.Changeset()
			if err != nil || len(cs2) <= len(cs) {
				t.Fatalf("session stopped recording after the hook was removed: %d -> %d bytes, %v", len(cs), len(cs2), err)
			}
			if hookCalls != 3 {
				t.Fatalf("removed hook still ran: %d calls", hookCalls)
			}
			if err := sess.Close(); err != nil {
				t.Fatal(err)
			}
			// With no session left, a hook still works on its own.
			c.RegisterPreUpdateHook(hook)
			if _, err := sc.ExecContext(ctx, `DELETE FROM users`); err != nil {
				t.Fatal(err)
			}
			if hookCalls != 6 {
				t.Fatalf("hook ran %d times, want 6", hookCalls)
			}
			c.RegisterPreUpdateHook(nil)
		})
	}
}

// Regression: Old and New passed &dest[i] to the conversion, so a pointer
// destination (d.New(&id, &name), the Rows.Scan shape the doc promised) was
// never written; only the slot of the variadic slice changed.
func TestPreUpdate_OldNewScanIntoPointers(t *testing.T) {
	ctx, sc, c := newSessionDB(t)
	var (
		id      int64
		name    string
		oldName string
		vals    = make([]any, 2)
		errs    []error
	)
	c.RegisterPreUpdateHook(func(d SQLitePreUpdateData) {
		switch d.Op {
		case SQLITE_INSERT:
			errs = append(errs, d.New(&id, &name))
			errs = append(errs, d.New(vals...))
		case SQLITE_UPDATE:
			errs = append(errs, d.Old(nil, &oldName))
		}
	})
	defer c.RegisterPreUpdateHook(nil)
	if _, err := sc.ExecContext(ctx, `INSERT INTO users VALUES (7, 'hello')`); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.ExecContext(ctx, `UPDATE users SET name = 'bye' WHERE id = 7`); err != nil {
		t.Fatal(err)
	}
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if id != 7 || name != "hello" {
		t.Fatalf("New(&id, &name) = %d, %q; want 7, \"hello\"", id, name)
	}
	if vals[0] != int64(7) || vals[1] != "hello" {
		t.Fatalf("New(vals...) = %#v", vals)
	}
	if oldName != "hello" {
		t.Fatalf("Old(nil, &oldName) = %q", oldName)
	}
}
