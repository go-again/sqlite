# Coverage: modernc upstream test suite (vendored subset)

We forked `modernc.org/sqlite`'s hand-written Go wrapper to add per-conn APIs. To prove the fork still honors modernc's contract, we vendor a subset of their test suite into this repository under the `modernc_upstream` build tag. The tests live alongside our own (root package, `*_upstream_test.go`) so they have full access to internal types, but are gated by the build tag so the default `go test ./...` isn't dragged down by the long-running upstream suite.

Last reviewed against the `modernc.org/sqlite` pin in `go.mod` on 2026-12-18.

## Reproduction

```sh
go test -tags=modernc_upstream -count=1 -timeout 12m .
```

## Vendored test files

| File | Status |
|---|---|
| `null_upstream_test.go` | ✓ runs clean |
| `backup_upstream_test.go` | ✓ runs clean |
| `fcntl_upstream_test.go` | ✓ runs clean |
| `module_upstream_test.go` | ✓ runs clean |
| `pre_update_hook_upstream_test.go` | ✓ runs clean |
| `func_upstream_test.go` | ✓ runs clean; its two `… with context expiring` subtests run for 200 s each by design (1000 tries × 200 ms), hence the 12-minute timeout |
| `module_volatile_upstream_test.go` | ✓ runs clean (from `module_volatile_test.go`: `VolatileArgsOpter` modules registered through `vtab.RegisterModule`) |

Each file was copied verbatim from the corresponding upstream `modernc.org/sqlite` source at the snapshot pinned in `go.mod`, with two mechanical edits:

1. A `//go:build modernc_upstream` tag and a "Vendored from" comment prepended.
2. `package sqlite_test` → `package sqlite` (where applicable) so the tests run in our package and can reach internal types like `*conn`. The single explicit reference to `sqlite.Foo` in `pre_update_hook_upstream_test.go` was dropped to bare `Foo` since we're already in `package sqlite`.

## Explicitly NOT vendored

| File | Reason |
|---|---|
| `all_test.go` (4525 lines, 64 tests) | Re-execs `go test ... -inner` for `TestConcurrentGoroutines`; pulls `modernc.org/fileutil/ccgo` and `modernc.org/mathutil`; embeds two SQLite test databases. Porting these means rewriting the self-exec machinery to honor our build tag, which is more harness adaptation than driver-validation work. |
| `vec_test.go` | Already covered by our own `vec/raw_test.go`, which mirrors the same fixture (rowids 2,1; distances 2.38687, 2.38978) plus exercises every documented sqlite-vec helper. Vendoring would just duplicate. |
| `leak_test.go` | Uses pprof-driven leak detection that's brittle to harness changes. Low-value validation for our fork. |

## `func_test.go`: the "hang" was the test's own length

An earlier port left `func_test.go` out because `QueryContext_with_context_expiring` seemed to hang against this driver. It does not: the subtest loops 1000 times for 200 ms each, cancelling the context mid-loop, so it takes 200 s by design (as does its `ExecContext` twin), against modernc too. Vendored on 2026-12-18 and green; the suite's timeout accounts for it.

## Why we keep these vendored rather than running modernc's suite directly

Running modernc's tests against modernc itself would prove only that their bundled SQLite + libc are healthy — not that our fork hasn't drifted from their contract. Since we modified the wrapper to add per-conn methods (`RegisterFunc`, `RegisterAuthorizer`, etc.) and reshuffle some internals, a contract drift would silently pass modernc's own CI. Vendoring runs the tests against **our** code, against our build tag.

## When modernc bumps

1. `just bump-modernc vX.Y.Z` (this also pulls libc forward).
2. Run `go test -tags=modernc_upstream .` and confirm all vendored tests still pass.
3. If a test starts failing, classify: genuine wrapper drift (fix the wrapper), upstream behavior change (port the new test version), or environment change (skip with rationale).
4. Re-copy any of the deliberately-excluded files where the listed excuse no longer applies, and refresh the vendored ones from the new pin.
