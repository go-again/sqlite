package sqlite // import "gosqlite.org"

import "sync"

// callbackTable is a process-global registry mapping a minted id to a Go
// callback value. It threads Go closures through the uintptr context slot that
// transpiled-C trampolines hand back: register a closure to get an id, pass
// the id as the C-side context, and lookup it in the trampoline. Only live
// entries are kept, so the table doesn't grow across register/drop cycles.
//
// Ids are not reused right away: each register takes the next id after the
// last one minted (skipping 0 and any id still live once the counter wraps,
// which takes 2^32 registrations on a 32-bit platform). With immediate reuse,
// as idGen does, a drop that came late or twice would delete the entry of an
// unrelated registration that had since been handed the same id, and a
// lookup would return another caller's value.
//
// Every registry backing a C callback whose context is an id (changeset apply,
// rtree geometry/query, auxdata, vtab modules, FTS5 tokenizers) uses one of
// these instead of re-declaring the {mu, m, ids} shape and hand-rolling its
// lock + reclaim dance. (The older UDF / collation / aggregate registries in
// sqlite.go predate this and are left as-is.)
type callbackTable[T any] struct {
	mu   sync.RWMutex
	m    map[uintptr]T
	last uintptr // the last id minted
}

func newCallbackTable[T any]() *callbackTable[T] {
	return &callbackTable[T]{m: make(map[uintptr]T)}
}

// register stores v under a fresh id and returns it.
func (t *callbackTable[T]) register(v T) uintptr {
	t.mu.Lock()
	defer t.mu.Unlock()
	for {
		t.last++
		if _, live := t.m[t.last]; t.last != 0 && !live {
			break
		}
	}
	t.m[t.last] = v
	return t.last
}

// lookup returns the value stored under id, if present.
func (t *callbackTable[T]) lookup(id uintptr) (T, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	v, ok := t.m[id]
	return v, ok
}

// drop removes the value under id. Dropping an id that is not registered does
// nothing.
func (t *callbackTable[T]) drop(id uintptr) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.m, id)
}
