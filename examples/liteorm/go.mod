module liteormexample

go 1.26.0

require (
	gosqlite.org v0.15.0
	liteorm.org v0.14.0
	liteorm.org/dialect/sqlite v0.0.0
)

require (
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/ncruces/go-strftime v1.1.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	golang.org/x/crypto v0.62.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	gosqlite.org/vfs/crypto v0.15.0 // indirect
	lukechampine.com/adiantum v1.1.1 // indirect
	modernc.org/libc v1.80.1 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.12.1 // indirect
	modernc.org/sqlite v1.64.0 // indirect
)

// liteorm (liteorm.org) is a separate module. This example builds against the
// local .liteorm reference clone so it tracks liteorm's current typed-search
// API; gosqlite resolves to this repo. Mirrors xorm-compat's local-replace setup.
replace gosqlite.org => ../..

replace liteorm.org => ../../.liteorm

replace liteorm.org/dialect/sqlite => ../../.liteorm/dialect/sqlite

// vfs/crypto resolves to the local tree like the core. gosqlite.org/vfs/compress is
// no longer part of gosqlite (its compression folded into vfs/vault); it survives in
// the require block above only as a transitive dependency of the liteorm dialect,
// pinned to its last published tag. It drops out once the liteorm dialect migrates
// off vfs/compress.
replace gosqlite.org/vfs/crypto => ../../vfs/crypto
