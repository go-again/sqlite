// Package vault stores a SQLite database in a block-structured container on
// disk, where compression and encryption are independent options.
//
// The container is a pure-Go, file-backed storage engine: it translates SQLite's
// page reads and writes to block-aligned slots (page directory + block allocator
// + a crash-safe copy-on-write commit). Each page can be stored raw or
// compressed, in the clear or encrypted, so a database may be plain, compressed,
// encrypted, or both — four combinations from one format. The default
// (Options{}) is a plain container. Set [Options.Level] to compress (see
// [Compression]); set [Options.Key] or [Options.Recipients] to encrypt (see
// Encryption at rest, below); set both for both.
//
// [Open] is the live mode: it keeps the on-disk file in container form the whole
// time the database is open and queries it in place. The main database is never
// on disk in a weaker form than configured: never uncompressed when compression is
// on, never plaintext when a key is set. The rollback journal and the -wal hold
// uncompressed page images; they are encrypted when a key is set, and an
// encrypted rollback journal keeps its exact length, which SQLite's crash
// recovery reads. Durability is
// per-TRANSACTION: each commit atomically flips a ping-pong superblock, so a crash
// leaves the last committed state whole, and under WAL SQLite recovers the commits
// the -wal holds (in an authenticated container, as far as it is sealed; see
// Tamper-evidence).
//
// The page directory is stored in fixed-size segments under a small segment index,
// so a commit re-encodes (and re-encrypts) only the segments whose pages changed,
// plus the index — the per-commit directory write is O(changed pages), not O(total
// pages), so it does not grow with the database. [Options.DirSegmentPages] tunes
// the segment size (smaller bounds the per-commit write at the cost of a larger
// index). Under WAL this also bounds the per-checkpoint fold, so a checkpoint holds
// the write lock only for the segments it touches; checkpoint cadence is SQLite's
// standard PRAGMA wal_autocheckpoint (vault does not override it), and a snapshot
// read on another connection proceeds against the last committed state rather than
// blocking on a concurrent writer.
//
//	db, err := vault.Open(ctx, sqlite.Config{Path: "app.db"}, vault.Options{}) // plain container
//	if err != nil { ... }
//	defer db.Close()
//	// use db exactly like *sql.DB
//
// [Open] supports multiple pooled connections: they share one in-memory container
// and coordinate through the VFS's in-process advisory locks — many concurrent
// readers, one writer at a time. It sets a large page size to match the container,
// disables mmap, and defaults a busy timeout. The default is a rollback journal;
// set Pragmas.JournalMode to WAL to opt into WAL mode, where the main DB stays in
// container form and the -wal frames are written uncompressed (encrypted under a
// key), folded back into container slots on checkpoint. A database is open in one
// process at a time: vault takes an advisory lock on the file (shared when it is
// opened read-only), and an open or an offline operation from another process
// fails with [ErrBusy]. The lock is flock on Unix and LockFileEx on Windows; on a
// filesystem that doesn't support it, nothing stops a second process. In one
// process, a read-write open of a database already open read-only fails with
// ErrBusy too. It refuses a non-container file rather than risk clobbering it.
// [NewVFS] exposes the underlying [VFS] for advanced wiring; most callers want
// [Open].
//
// # Snapshot mode — [OpenSnapshot]
//
// [OpenSnapshot] is the alternative: it inflates the file (compressed or raw) into
// a private working copy, opens that copy, and repacks it back over the original
// path at Close — so a single defer db.Close() drains the pool and rewrites the
// file.
//
//	db, err := vault.OpenSnapshot(ctx, sqlite.Config{Path: "app.db"}, vault.Options{Level: vault.CompressionDefault})
//	defer db.Close()
//
// It compresses the database AT REST only; while open it runs from a full,
// uncompressed working copy (under the OS temp dir, or Options.TempDir). Two
// consequences follow, and they are the reason to prefer [Open] for a long-lived
// database:
//
//   - Durability is per-SESSION, not per-transaction. The durable artifact is
//     the snapshot written at Close; a crash while the database is open loses
//     that session's changes (no corruption — the file reverts to its previous
//     Close).
//   - The working copy is plaintext on disk for the lifetime of the handle, so
//     it is NOT a substitute for at-rest encryption.
//
// [OpenSnapshot] fits archival, distribution, backups, and open-modify-close
// tooling. Opening a raw (uncompressed) database with it adopts the file
// (rewritten compressed on Close).
//
// [Pack] and [Unpack] are the same transform without a session — compress an
// existing .db for shipping or storage, and inflate it back.
//
// [Compact] reclaims space on a closed database: under churn the container reuses
// freed blocks (the at-rest file plateaus rather than growing), and Compact rewrites
// every physical page into a fresh, densely-packed file — returning the freed blocks
// to the OS — while continuing the commit generation so an [Options.Anchor] stays
// valid. [CompactLogical] is the O(live) closed-database reclaim: a VACUUM INTO
// through a fresh container copies only the live b-tree, so reclaiming a large
// deletion needs no prior vacuum and is one pass proportional to what is kept; it
// preserves the key/membership (a reclaim, not a rotation) but starts a fresh
// generation, so an anchored database uses [Compact] instead.
// [CompactLogicalOnline] is the O(live) ONLINE reclaim: while the database stays open
// it reads SQLite's freelist, drops the dead pages' container slots (no page is
// written, moved, or re-encrypted), and relocates + trims the freed blocks back to the
// OS — so a large deletion shrinks the mounted image in time proportional to the live
// data, with no incremental_vacuum (which would re-encrypt every page it moves, since
// the cipher tweak is the page number). [CompactOnline] is the online RELOCATING
// reclaim: while open it moves live slots down into the holes a delete scatters and
// truncates the tail, recovering space that tail-only [Trim] cannot (use it after
// incremental_vacuum, or as the trim step of the logical reclaim). [Trim] is the cheap
// online tail reclaim: it returns TRAILING free blocks to the OS (a truncate, no
// relocation). [ReclaimableBytes] reports how much any of these would return. Do NOT
// run a full SQLite VACUUM to reclaim a container — copy-on-write makes it roughly
// DOUBLE the file rather than shrink; use [CompactLogicalOnline] (online) or
// [CompactLogical] / [Compact] (offline). [Snapshot] writes a consistent, encrypted,
// compressed copy to a NEW path (optionally re-sealed to a different recipient set)
// without plaintext on disk — the at-rest analogue of [Pack] for an encrypted database.
//
// # Untrusted input
//
// Opening a compressed file from an untrusted source (a downloaded or
// distributed artifact) can inflate a tiny crafted frame into an arbitrarily
// large working copy — a decompression bomb that fills the disk. Set
// [Options.MaxInflatedSize] to cap how much [OpenSnapshot] will inflate, so a
// malformed or hostile file fails instead. [Open] validates its container's
// metadata on open and bounds every page decode, so it rejects a hostile
// container rather than trusting it.
//
// [Open] reads one version of the container format, the one it writes, and fails
// with "unsupported container version" on any other. To move such a file over,
// export its contents with a release that reads it.
//
// # Compression
//
// Compression is optional and chosen with Options.Level (see [Compression]). The
// zero value ([CompressionNone]) is off — pages are stored raw. Set a level to
// compress: levels 1–2 are LZ4 (fast), 3–5 are zstd (denser). Compression is
// per-page, so a level applies to pages written under it; decoding auto-detects
// the algorithm, so a file written at one level (or raw) always reads back
// regardless of the level configured later.
//
// # Encryption at rest
//
// [Open] encrypts the database at rest when [Options.Key] is set: each
// compressed block is encrypted (compress THEN encrypt, so the on-disk bytes are
// both compressed and encrypted), along with the page directory and the
// transient -journal/-wal, reusing the length-preserving cipher of
// [gosqlite.org/vfs/crypto] (Adiantum by default; AES-XTS-256 via
// [Options.Cipher]). The key is the raw cipher key — 32 bytes for Adiantum, 64
// for AES-XTS-256; derive one from a passphrase with
// [gosqlite.org/vfs/crypto.DeriveKey]:
//
//	key, _ := crypto.DeriveKey(passphrase, salt, crypto.Adiantum)
//	db, err := vault.Open(ctx, sqlite.Config{Path: "app.db"}, vault.Options{Key: key})
//
// To let several parties open one database, each with their own key and no shared
// secret, set [Options.Recipients] instead of [Options.Key]: a random data key
// encrypts the container and is wrapped once per recipient — an age post-quantum
// key, an SSH key, or a passphrase, built with [gosqlite.org/crypto/keyring] — into
// a keyslot any one of them can open. Reopen with [Options.Identities]; the first
// identity that matches a keyslot unlocks the database. Key and Recipients are
// mutually exclusive and set only at create time. A keyslot holds post-quantum
// keys or classic ones (SSH, passphrase), not both, masters and writers included
// ([keyring.ErrMixedPostQuantum]).
//
//	alice, _ := keyring.PostQuantumRecipient(alicePubKey) // age1pq1…, from `age-keygen -y key.txt`
//	bob, _ := keyring.PostQuantumRecipient(bobPubKey)
//	db, err := vault.Open(ctx, sqlite.Config{Path: "app.db"}, vault.Options{Recipients: []keyring.Recipient{alice, bob}})
//
// The recipient set changes on a closed database without re-encrypting via
// [Rewrap] (rewrap the data key to a new set — O(1), access-list management) or,
// for true cryptographic revocation, [Rekey] (re-encrypt under a fresh data key —
// O(database size)).
//
// By default every recipient is an administrator (any of them can [Rewrap]). To
// restrict that, pin one or more masters with [Options.Masters] (ed25519 signing
// keys, paired with an age post-quantum key in a post-quantum keyslot, plus
// [Options.SignWith] at create): the keyslot's membership is then signed, and only
// a master can add or remove recipients and masters. A reader enforces this by
// pinning the masters it trusts in [Options.Masters] at open — a membership not
// signed by a trusted master is rejected with [ErrUnauthorized], and a non-master
// that tries to administer gets [ErrNotMaster]. Removing a master means [Rekey] by
// another master (a fresh data key, so the removed party — and any rolled-back old
// keyslot — can read nothing).
//
//	master, masterID, _ := keyring.GeneratePostQuantumMaster()
//	db, _ := vault.Open(ctx, cfg, vault.Options{Masters: []keyring.MasterRecipient{master}, SignWith: masterID, Recipients: []keyring.Recipient{alice}})
//	// later, on the closed database, only a master may change membership:
//	err := vault.Rewrap(path, masterID, nil, keyring.Membership{Masters: []keyring.MasterRecipient{master}, Members: []keyring.Recipient{alice, bob}})
//
// A master lists the full current membership — masters, writers, and read-only
// members, each with its public key and optional label — with [Members]. It is
// master-only (the member list is sealed to the masters inside the keyslot, so
// writers and members cannot enumerate it), answering "who has access?" — which the
// age envelope alone cannot for read-only members — so an admin can recompute a set
// before [Rewrap] or [Rekey].
//
// # Tamper-evidence (authenticated mode)
//
// By default encryption gives confidentiality only: a tampered or rolled-back
// container still opens (the checksums catch accidental corruption, not deliberate
// edits). Authenticated mode adds integrity — every commit carries a keyed proof
// over the committed state and each slot a hash, so a modified, truncated, or
// partially-rolled-back container (one block old, the rest new) fails with
// [ErrTampered]. There are two flavors, by who the attacker is.
//
// Opening checks the root, the directory and the first page; every other page is
// checked when it is read. So damage to one of those fails the query that reaches
// it, not the open, and [errors.Is] matches [ErrTampered] on the query's error just
// the same. (The SQLite result code there is SQLITE_IOERR_AUTH.)
//
// Set [Options.Authenticate] for the symmetric flavor: the root proof is an HMAC
// keyed by a key derived from the data key, so any holder of the data key can both
// write and verify. It protects against an attacker WITHOUT the key — modification
// or a partial/inconsistent rollback is detected and rejected with [ErrTampered] —
// and needs no extra keys (it requires only encryption, Key or Recipients).
//
// A container keeps its mode without being told again. The flag that records it is
// part of the root, and the root of every encrypted container is keyed, including one
// created without authentication: changing the flag, or anything else in the root,
// without the key fails an open with the Key or Identities, whatever other Options
// it is given, with [ErrTampered]. The one exception is a superblock that no longer
// names a keyslot, seen by an opener with Identities: with no keyslot to unwrap, it
// has no key to check with, and gets [ErrEncrypted] (or, with the encryption marker
// cleared too, the error for a key given to an unencrypted database). So reopening
// an authenticated container needs only its Key or Identities.
// Setting [Options.Authenticate] there as well is a policy: refuse the file unless it
// is authenticated. That matters for a container that was created without
// authentication, which is intact but whose pages nothing vouches for; it is refused
// with [ErrNotAuthenticated].
//
// Two changes do not fail the open. A superblock whose checksum is wrong counts as
// an interrupted commit, so the previous commit opens in its place; and a file cut
// to nothing becomes a new, empty database, if the options are enough to create one.
// An [Options.Anchor] catches both.
//
// What none of this covers is a different file in the container's place. Recipient
// keys are public, so anyone can create a new container for them; pin
// [Options.Masters] to accept only one that a master you trust has signed. And an
// unauthenticated copy made with the same key, by [Snapshot] say, opens like the
// original unless the open sets [Options.Authenticate].
//
// It is tamper-evident; rollback resistance is OPTIONAL. The signed root binds the
// commit generation, so an attacker cannot renumber a state — but a complete, self-
// consistent earlier committed image (every block from one past generation) is still
// validly signed. Supply [Options.Anchor] — an external monotonic counter kept
// OUTSIDE the file (a TPM/keystore counter, or [FileAnchor] on separate storage) —
// to reject such a rollback with [ErrRolledBack]: each commit records its generation
// in the anchor, and open refuses a generation below the recorded floor. Without an
// anchor, [Rekey] is the durable revocation path (a fresh data key, so a rolled-back
// snapshot's data and stale keyslot can no longer be read).
//
//	db, err := vault.Open(ctx, cfg, vault.Options{Key: key, Authenticate: true})
//
// For the asymmetric flavor — where a holder of the read key must NOT be able to
// forge a write others accept — pin one or more writers with [Options.Writers]
// (ed25519 keys; requires Masters). Every commit is then signed by a writer, so a
// recipient that is not a writer can read and verify but cannot produce a write
// others accept: it is read-only. A connection opened with a writer identity
// ([Options.WriteAs]) may write; without one it is read-only and the VFS refuses
// writes with [ErrReadOnlyRecipient]. A reader pins [Options.Masters] (the trust
// anchor that authorizes the writer list); a state not signed by an authorized
// writer is rejected with [ErrUnauthorized], and one changed by someone who does
// not even have the data key with [ErrTampered], as in the symmetric flavor. The
// writer set is changed by a master via [Rewrap]/[Rekey] (which re-sign the state);
// remove a writer or master with [Rekey].
//
// In either flavor the files beside the database are covered too. Under WAL each
// commit seals the -wal into the container: SQLite's sync of the -wal at the
// commit also commits a superblock that records how long the -wal is and a digest
// of its bytes, so a crash keeps every commit, at the cost of a superblock write
// and sync per commit. An open that finds a -wal other than the one sealed — put
// back from earlier, cut short, removed or changed — fails with [ErrTampered];
// bytes past the seal belong to a commit that never finished, and SQLite never
// sees them. That needs SQLite to sync at every commit, so an authenticated
// database in WAL mode runs with synchronous=FULL or EXTRA: NORMAL or OFF, set
// through sqlite.Config Pragmas.Synchronous, Pragmas.Extra or URIParams, fails
// the open, and a PRAGMA synchronous to either fails (the level is read as SQLite
// reads it: "on", "yes" and "true" are NORMAL). Switching the database to WAL
// fails too while a connection open on it is at one; one that asked for FULL
// again inside a transaction, where SQLite may have refused it, counts as still
// below FULL until it asks outside one or closes. Rollback mode, and a database
// that is not authenticated, take any level.
//
// A rollback journal, a temp file or a statement journal is checked against
// tags kept in memory for the session that wrote it, so a change made to one
// under a connection fails the read with [ErrTampered]. A rollback journal is
// never played back in a later session: each commit is already atomic in the
// container, and nothing vouches for a journal a crash left behind, so an open
// treats it as absent and empties it. The cost is a transaction across ATTACHed
// authenticated databases in rollback mode: it commits as a whole, but after a
// crash it is atomic per database, not across them, as SQLite's super-journal
// would make it. Each database keeps all of its part or none of it, but one may
// keep its part and another not. A super-journal is not encrypted (it holds only
// the names of the journals, which the directory shows anyway).
//
// Reopening without a key or matching identity fails with [ErrEncrypted], with
// the wrong raw key with [ErrWrongKey], and with no matching identity with
// [ErrNoIdentity]. Outside authenticated mode the pages get confidentiality at
// rest only: like vfs/crypto it adds no integrity tag to them (the root still has
// its HMAC), so the container checksums catch accidental corruption (a read of a
// corrupt page fails with SQLITE_IOERR_DATA) but not deliberate tampering, and a
// passive attacker still learns the container geometry and per-page compressed
// sizes. The snapshot [OpenSnapshot] does NOT encrypt — its working copy is
// plaintext on disk — so use live [Open] with a Key for an encrypted database; for
// a shipped artifact, [Pack] output can be piped through any encryptor.
package vault // import "gosqlite.org/vfs/vault"
