module gosqlite.org/vfs/vault

go 1.26.0

require (
	github.com/go-again/az v0.2.0
	gosqlite.org v0.14.0
)

require (
	filippo.io/age v1.3.1 // indirect
	filippo.io/edwards25519 v1.1.0 // indirect
	filippo.io/hpke v0.4.0 // indirect
	golang.org/x/crypto v0.53.0 // indirect
	lukechampine.com/adiantum v1.1.1 // indirect
)

require (
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/ncruces/go-strftime v1.1.0 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	golang.org/x/sys v0.49.0 // indirect
	gosqlite.org/crypto/keyring v0.14.0
	gosqlite.org/vfs/crypto v0.14.0
	modernc.org/libc v1.80.1 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.12.1 // indirect
	modernc.org/sqlite v1.64.0 // indirect
)

// Dev convenience so this module builds against the checkout it lives in;
// ignored by consumers, who resolve gosqlite.org from its own tags.
replace gosqlite.org => ../..

replace gosqlite.org/vfs/crypto => ../crypto

replace gosqlite.org/crypto/keyring => ../../crypto/keyring
