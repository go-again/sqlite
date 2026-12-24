// Package crypto provides a pure-Go encryption-at-rest VFS for SQLite.
//
// Wrap the default OS VFS with [New], pass the returned name into the
// DSN via `?vfs=<name>`, and SQLite transparently encrypts every file
// it opens through the VFS: the main database, the rollback journal,
// the super-journal of a transaction across attached databases, the
// WAL, the temp database, the transient databases that large queries
// spill (DISTINCT, IN (subquery)), and the temp and sub journals (which
// also hold sort spills). The main database is encrypted at the page
// boundary; every other file — whose record and frame writes never
// land on a page boundary, or whose page size need not be the main
// database's — at a small fixed unit, so misaligned writes don't force
// a read-modify-write of a whole page (a several-fold speedup on large
// sequential writes in WAL mode). Units are always encrypted whole. A
// truncation that would cut one short is rounded up, except in the
// rollback journals and super-journals, whose exact length SQLite
// reads: those carry it in their size on disk, every unit whole plus
// as many bytes of padding as the last unit holds (see
// [ExactLengthOnDisk]), so a journal is up to one unit longer on disk
// than its content, and recovers after a crash at any point. The WAL
// `-shm` index stays plaintext — it's an in-process memory-mapped
// region (not user data), and the WAL path consults it via xShmMap
// rather than xRead/xWrite. Set PageSize to the database's
// `PRAGMA page_size` (default 4096); see [Options.PageSize].
//
// Because a write that does not cover whole units rewrites the units it
// touches, the VFS does not advertise SQLITE_IOCAP_POWERSAFE_OVERWRITE or
// SQLITE_IOCAP_SAFE_APPEND (every other device flag of the wrapped VFS
// passes through), and it reports a sector size of at least one unit.
// SQLite therefore pads each synced WAL commit to a sector boundary, so a
// later frame never shares a unit with a synced one: up to one sector of
// extra WAL per commit made with synchronous=FULL or EXTRA. Likewise it
// starts a new rollback-journal header at a sector boundary after each
// sync, rather than appending records into the unit synced ones are in.
//
// Cipher choice: Adiantum (default, 32-byte key, length-preserving
// wide-block construction from lukechampine.com/adiantum) or
// AES-XTS-256 (64-byte key = two AES-256 keys, golang.org/x/crypto/xts).
// Both modes encrypt in place; an on-disk file is as long as its
// plaintext, give or take the rounding of its last unit.
// Pick AES-XTS only when a compliance regime requires AES; otherwise
// Adiantum is the better default — wide-block (full-page corruption
// on tamper), faster on CPUs without AES-NI, no AES side-channel
// surface to reason about.
//
// # Lifecycle
//
// Call [New] once per process per encryption configuration. The
// returned *FS owns the cipher state and an underlying libc TLS;
// call [FS.Close] after every sql.DB / sql.Conn that opened against
// this VFS has been closed. While one is still open, or another VFS
// wraps this one, Close refuses with an error wrapping vfs.ErrInUse
// and the VFS stays usable. Order shutdowns: drain DBs first, then
// Close the FS (with stacked VFSes, the top layer first).
//
// # Crypto contract
//
//   - Confidentiality at rest only. No MAC, no SQLCipher format
//     compatibility, no integrity tag. An attacker with passive read
//     access to disk recovers nothing without the key.
//   - No integrity / no tamper detection. A write-capable attacker can
//     flip ciphertext bytes; SQLite usually sees corruption (page
//     checksum failure, header parse error). The one tamper that is NOT
//     surfaced as garbage is ZEROING a unit: an all-zero on-disk unit is
//     read back as zeros (it is treated as a never-written sparse hole,
//     so the cipher is skipped), which for the main database is often a
//     valid blank/free page rather than visible corruption. Either way
//     nothing here authenticates the data. Pair with disk-level integrity
//     (LUKS dm-integrity, ZFS checksums) if active tampering is in scope.
//     Note that composing with `vfs/cksm` does NOT close this gap —
//     cksm's Fletcher trailer detects bit-rot / cosmic-ray flips, not
//     adversarial tampering, and is trivially forged by a write-
//     capable attacker. `crypto + cksm` is still not authenticated
//     encryption against a write-capable adversary.
//   - Cross-file substitution between distinct file KINDS is detected:
//     the tweak includes the file-kind tag (main DB / journal / WAL /
//     temp / sub-journal), so a ciphertext block from one file kind
//     does not decrypt cleanly when copied into another at the same
//     offset. See cipher.go's file-kind enum for the wire values.
//   - Within-kind substitution between distinct files of the SAME
//     kind is undetected. SQLite can open multiple concurrent temp
//     DBs / sub-journals (e.g. during a query with multiple sort
//     spills), all sharing the same kind byte and the same key — so
//     a tweak `(kind, pageNum)` repeats across the temp-class files.
//     Cross-temp swap by an offline attacker decrypts cleanly. Within
//     the engine SQLite is strict about file-handle identity, so
//     runtime confusion is not a concern; this matters only for
//     forensic-byte-swap attackers.
//   - Within-file replay IS undetected: an older `-wal` byte range
//     swapped over a newer one at the same offset (same file kind,
//     same page number) decrypts cleanly. Inherent to length-
//     preserving disk encryption with no authenticated counter.
//   - Adiantum vs AES-XTS corruption granularity: a single ciphertext
//     bit flip under Adiantum (wide-block) garbles the entire
//     decrypted page — SQLite's header parser fails fast. The same
//     flip under AES-XTS (narrow 16-byte blocks) corrupts only the
//     affected XTS block; the rest of the page decrypts intact and
//     may be accepted by SQLite if the corruption lands outside the
//     header / checksum region. Pair AES-XTS with disk-level
//     integrity (LUKS dm-integrity, ZFS) if active tampering is in
//     scope.
//   - Adiantum vs AES-XTS equality granularity: because the cipher is
//     deterministic per `(kind, offset)` with no nonce, two ciphertexts
//     at the same offset are equal iff their plaintexts are. Under
//     AES-XTS an offline attacker comparing two versions of a page (or
//     successive `-wal` writes to one slot) learns equality at 16-byte-
//     block granularity — which sub-regions of the page changed — while
//     Adiantum (wide-block) reveals only whole-page equality. Prefer the
//     Adiantum default where this finer leak matters.
//   - Key is the caller's problem. We treat the byte slice as opaque
//     once you hand it to [New]. To turn a passphrase + salt into a
//     correctly-sized key, use [DeriveKey] (Argon2id with interactive
//     parameters that match the cipher's required key length); scrypt
//     is also fine if you prefer.
//   - PageSize is part of the format. Reopening with a different
//     [Options.PageSize] than the database was written with scrambles
//     every read — SQLite reports "file is not a database" on the first
//     query. Keep the database's page_size equal to PageSize: a smaller
//     one is not crash-safe (see [Options.PageSize]). [Open] creates new
//     databases with page_size = PageSize and refuses a cfg that sets
//     another.
//
// # When to use vfs/vault instead
//
// This VFS is confidentiality-only with a single raw [Options.Key]: a headerless,
// length-preserving page cipher, no extra files. When you need several parties to
// open one database with their own key and no shared secret (a wrapped data key),
// crash-safe key rotation, or tamper-evident / rollback-resistant storage
// (per-page integrity and a signed root), use [gosqlite.org/vfs/vault] — a
// self-contained container format that carries the keyslot inside the file.
//
// # Drift discipline
//
// This package reaches into modernc.org/sqlite/lib's exported
// Tsqlite3_vfs / Tsqlite3_io_methods struct types via named-field struct
// literals (never memcpy). The protection that gives is precise, so it is
// worth stating exactly rather than overclaiming:
//
//   - A field this package references by name that upstream RENAMES or
//     REMOVES fails to compile — the literal no longer resolves. That is
//     the real compile-time guard.
//   - A field upstream ADDS or REORDERS does not fail to compile: named
//     fields bind by name regardless of order, and an unlisted new field
//     is simply left zero. Safety in that case comes from hard-coding
//     FiVersion (and the io-methods iVersion) below any field we do not
//     forward — SQLite only reads fields valid for the version we declare,
//     so a higher-version field left zero is never consulted.
//
// So a bump cannot silently scramble the fields we copy, but it also will
// not flag a benign addition. The same libc-version-pin discipline that
// AGENTS.md describes for conn.go, vtab.go, etc. applies: when you bump
// modernc.org/sqlite, re-check the field lists in crypto.go's [New] (and
// the io-methods table) by hand against the new struct definitions.
//
// # On-disk format
//
// Length-preserving page-level encryption. No header, no magic bytes,
// no per-page IV or MAC: the on-disk byte count equals plaintext (up
// to the rounding of a file's last unit), and every block looks like
// uniform random data to an attacker without the key. The tweak fed to
// the cipher mixes the unit number with a 1-byte file-kind tag (main
// DB / journal / WAL / temp / sub-journal / …; see the FileKind*
// constants in cipher.go) so a ciphertext page
// from -wal does not decrypt to the same plaintext when copied into
// the main DB at the same offset.
//
// The file-kind byte is part of the on-disk format. Databases
// written by a build that predates the file-kind tweak are not
// readable by this package, and vice versa. There's no version
// banner in the file itself — SQLite reports "file is not a
// database" when the cipher decrypts garbage. If you have an
// archived pre-format-break encrypted DB, decrypt it with the older
// build into plaintext first and re-encrypt with the current one.
//
// # Threat model boundaries
//
// In scope:
//   - Plaintext recovery from a stolen disk / unencrypted backup.
//   - Forensic byte-level inspection of database files.
//
// Out of scope:
//   - Live process memory: keys, decrypted pages, prepared statement
//     parameters all exist in RAM unprotected.
//   - Active tampering and rollback to an older valid state.
//   - Side channels (timing, cache).
//   - Key derivation / rotation / storage. The package treats
//     [Options.Key] as opaque material; how you get it there and
//     dispose of it is your concern.
//
// # Key rotation recipe
//
// We don't ship a rotation API because rotation is a row-level
// operation under the covers, not a cipher one. The portable recipe:
//
//  1. Open the source DB with [New] using the old key.
//  2. Open a fresh destination DB with [New] using the new key.
//  3. Stream rows from source to destination (`INSERT INTO dest …
//     SELECT … FROM source`, in a single transaction per table, or
//     via the standard sqlite3 `.dump` / `.read` if you prefer SQL).
//  4. Close both, atomically rename the destination over the source
//     (`os.Rename` is atomic on the same filesystem).
//  5. Have all consumers reopen with the new key.
//
// This pattern also works for cipher rotation (e.g. Adiantum →
// AES-XTS) and for migrating from a pre-format-break encrypted DB
// to the current file-kind-tweaked format.
//
// # Observability
//
// Pass a [Recorder] via [Options.Recorder] to receive one event per
// xRead / xWrite trampoline invocation, tagged with the file kind so
// dashboards can split metrics per main-DB / journal / WAL / temp.
// [NewSlogRecorder] is the built-in recorder that emits one slog
// record per op (Debug-level for normal-path ops and SHORT_READ;
// Warn-level for anything else). [FileKindName] turns the file-kind
// byte into a stable human-readable string for log/metric labels.
//
// Shape difference from [gosqlite.org/vec.Recorder] and
// [gosqlite.org/fts.Recorder]: those packages expose
// Recorder via a `Wrap(table, WithRecorder(...))` decorator because
// callers wrap individual Table / Index handles. vfs/crypto registers
// a VFS once at boot, so Recorder lives on Options instead. The
// Recorder method shape also drops the ctx argument (VFS trampolines
// fire from transpiled C with no Go-side ctx in scope) and surfaces
// an int32 rc instead of a Go error (SQLite returns result codes,
// not Go errors). Both differences are intentional, not divergence.
//
// # See also
//
//   - the example subdirectory of this module — a runnable crypto.Open
//     end-to-end demo (cd vfs/crypto && go run ./example).
//   - [gosqlite.org/vec] / [gosqlite.org/fts]
//     — both compose with this VFS transparently. The same Recorder-
//     shaped observability surface is parallel across all three.
package crypto
