package sqlite // import "gosqlite.org"

import "sync"

// openHandles records, per connection, the [Blob] and [Session] handles still
// open on it, so that closing the connection can deal with them.
//
// Without it, a handle that outlives its connection is a trap. close_v2 leaves
// the database a zombie while a blob's internal statement is live, keeping the
// file and its locks held, and a later Blob.Close would call into SQLite with
// the connection's released TLS and crash, so the zombie could never be
// finished. A later Session.Close would run sqlite3session_delete on the freed
// database handle. The registry is keyed by connection rather than held on it
// because the handles are this file's concern and the conn type is not.
// ([Snapshot]s are not tracked: they do not depend on their connection.)
var openHandles = struct {
	mu sync.Mutex
	m  map[*conn]*connHandles
}{m: map[*conn]*connHandles{}}

type connHandles struct {
	blobs    map[*Blob]struct{}
	sessions map[*Session]struct{}
}

// handlesOf returns c's handle set, creating it. Callers hold openHandles.mu.
func handlesOf(c *conn) *connHandles {
	h := openHandles.m[c]
	if h == nil {
		h = &connHandles{
			blobs:    map[*Blob]struct{}{},
			sessions: map[*Session]struct{}{},
		}
		openHandles.m[c] = h
	}
	return h
}

func trackHandle[T comparable](c *conn, set func(*connHandles) map[T]struct{}, v T) {
	openHandles.mu.Lock()
	set(handlesOf(c))[v] = struct{}{}
	openHandles.mu.Unlock()
}

func untrackHandle[T comparable](c *conn, set func(*connHandles) map[T]struct{}, v T) {
	openHandles.mu.Lock()
	if h := openHandles.m[c]; h != nil {
		delete(set(h), v)
	}
	openHandles.mu.Unlock()
}

func blobSet(h *connHandles) map[*Blob]struct{}       { return h.blobs }
func sessionSet(h *connHandles) map[*Session]struct{} { return h.sessions }

// closeOpenSessions deletes every session still open on c. It runs from Close
// before sqlite3_close_v2, because sqlite3session_delete reads the database
// handle, which close_v2 may free. Each session is left closed, so its later
// Close is a no-op and its other methods return [ErrSessionClosed].
func (c *conn) closeOpenSessions() {
	openHandles.mu.Lock()
	var open []*Session
	if h := openHandles.m[c]; h != nil {
		for s := range h.sessions {
			open = append(open, s)
		}
	}
	openHandles.mu.Unlock()
	for _, s := range open {
		_ = s.Close()
	}
}

// closeOpenHandles deals with every handle still open on c. It runs from
// Close after sqlite3_close_v2; the sessions were deleted before it (see
// closeOpenSessions).
//
// Blobs are closed: each holds a statement that keeps the zombie alive, and
// finalizing the last one completes the close and releases the file and its
// locks. Each handle is left closed, so its later Close is a no-op and its
// other methods report a closed handle.
func (c *conn) closeOpenHandles() {
	openHandles.mu.Lock()
	h := openHandles.m[c]
	delete(openHandles.m, c)
	openHandles.mu.Unlock()
	if h == nil {
		return
	}
	for b := range h.blobs {
		b.mu.Lock()
		b.release()
		b.mu.Unlock()
	}
}
