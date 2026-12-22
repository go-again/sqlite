// Copyright 2025 The Sqlite Authors. All rights reserved.
// Use of this source code is governed by the Apache 2.0 license that can be
// found in the LICENSE file.

package sqlite // import "gosqlite.org"

import (
	"database/sql/driver"
	"fmt"
	"strings"
	"sync"
)

// remoteOpeners maps a lower-cased URL scheme to a function that opens a
// driver.Conn for a DSN of that scheme. It lets an out-of-tree package teach the
// built-in "sqlite"/"sqlite3" driver to reach a network backend without the root
// taking on that backend's dependencies.
var (
	remoteMu      sync.RWMutex
	remoteOpeners = map[string]func(string) (driver.Conn, error){}
)

// RegisterRemoteScheme teaches the built-in "sqlite"/"sqlite3" driver to open a
// DSN whose URL scheme is scheme by forwarding it to opener, instead of treating
// the DSN as a local database file. It is the seam a network driver — the
// quicSQL forwarding driver — uses from its init() so that
//
//	sql.Open("sqlite", "quicsql://host/db?token=…")
//
// reaches a remote server while ordinary file DSNs continue to open in-process.
// The root gains no network dependency of its own: opener and the transports it
// builds live in the caller's package, and enter a program's build only when
// that package is imported. A remote conn skips all local-engine setup
// (Extensions, ConnectHook, registered functions/collations, vtab modules) —
// those have no meaning against a server that runs the engine itself.
//
// A DSN targets a network backend only if it starts with a URL scheme directly
// followed by "://", and that scheme, matched case-insensitively, is not "file".
// A scheme is an ASCII letter followed by one or more ASCII letters, digits, "+",
// "-" or "." — the RFC 3986 grammar, less the one-letter schemes, which are
// Windows drives. Anything else is local, including a path or file: URI with
// "://" further in ("data/a://b.db"). The one ambiguous case is a relative path
// whose first directory is itself named like a scheme: "data://b.db" is remote,
// so write that path "./data://b.db" or "file:data://b.db".
//
// RegisterRemoteScheme panics if scheme does not match that grammar, is the
// reserved "file", or is already registered, and if opener is nil. Safe to call
// from init(); it must run before the first sql.Open that uses the scheme.
func RegisterRemoteScheme(scheme string, opener func(dsn string) (driver.Conn, error)) {
	if opener == nil {
		panic("sqlite: RegisterRemoteScheme: opener is nil")
	}
	s := strings.ToLower(scheme)
	if n := schemeLen(scheme); n == 0 || n != len(scheme) || s == "file" {
		panic(fmt.Sprintf("sqlite: RegisterRemoteScheme: invalid scheme %q", scheme))
	}
	remoteMu.Lock()
	defer remoteMu.Unlock()
	if _, dup := remoteOpeners[s]; dup {
		panic(fmt.Sprintf("sqlite: RegisterRemoteScheme: scheme %q already registered", scheme))
	}
	remoteOpeners[s] = opener
}

// dsnScheme returns the lower-cased URL scheme dsn starts with and whether it
// starts with one, by the rule documented on [RegisterRemoteScheme]. A "file://"
// URI does: its scheme is "file", which is reserved and handled locally.
func dsnScheme(dsn string) (string, bool) {
	n := schemeLen(dsn)
	if n == 0 || !strings.HasPrefix(dsn[n:], "://") {
		return "", false
	}
	return strings.ToLower(dsn[:n]), true
}

// schemeLen returns the length of the URL scheme s starts with, or 0 if it does
// not start with one. A single letter counts as a Windows drive, not a scheme.
func schemeLen(s string) int {
	n := 0
	for ; n < len(s); n++ {
		c := s[n]
		letter := 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
		if !letter && (n == 0 || !('0' <= c && c <= '9' || c == '+' || c == '-' || c == '.')) {
			break
		}
	}
	if n < 2 {
		return 0
	}
	return n
}

// remoteOpenerFor resolves the opener for a URL-shaped, non-file DSN. It returns
// (opener, true) when the DSN targets a remote scheme (whether or not an opener
// is registered — a nil opener means "remote-shaped but nobody registered it",
// which Driver.Open turns into a helpful error) and (nil, false) for a local DSN.
func remoteOpenerFor(dsn string) (func(string) (driver.Conn, error), bool) {
	scheme, ok := dsnScheme(dsn)
	if !ok || scheme == "file" {
		return nil, false
	}
	remoteMu.RLock()
	opener := remoteOpeners[scheme]
	remoteMu.RUnlock()
	return opener, true
}
