# Changelog

All notable changes to this project are documented here.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).
Because Go encodes the major version in the import path, every major release
also changes the module path. The current one is
`github.com/soulteary/httpcache-kit/v4`.

## [Unreleased]

## [4.4.2] — 2026-12-11

### Security

- Require Go 1.27.5 for the standard library security fixes.

## [4.4.1] — 2026-12-11

### Added

- Allow an explicitly offered, fixed-length HTTP/1.1 response to report a
  `PENDING` staging trailer and finish before its cache file closes. The
  optional handoff retains the temporary budget and publishes only after a
  successful close. Each handler bounds pending work and drains it on shutdown.

## [4.4.0] — 2026-12-06

### Added

- Transports that spool unknown-length responses can opt into
  `DirectStage.DeferSHA256`. It fingerprints the origin body with BLAKE3.
  During delivery, the handler verifies the file fingerprint and compares the
  file and downstream SHA-256 digests before cache publication.
- `PendingBody.OpenReaderWithBufferPool` can reuse a bounded HTTP transfer
  buffer. Verification runs synchronously when a buffer or worker is unavailable.

### Changed

- For an admitted fixed-length response, the handler flushes the headers and
  the first body segment when the response writer supports flushing. It uses
  incoming writes of 32 KiB or more directly and releases any grouping buffers.

## [4.3.0] — 2026-12-06

### Added

- Native disk caches can opt into publishing the response staging file for
  single-key GETs. Transports that verify a complete response before delivery
  can pass the sealed file to the handler. Both paths use the existing disk
  format and SHA-256 checks.

## [4.2.0] — 2026-12-06

### Added

- Native disk caches can use bounded, per-request snapshots to serve full
  GET responses from the bytes that passed SHA-256 verification.
- Handlers can opt into metadata-only Vary discovery. The selected variant
  still undergoes full verification. The disk format is unchanged.

## [4.1.7] — 2026-12-05

### Fixed

- Forward informational responses such as 103 Early Hints while waiting for
  the final response. Cache admission and revalidation use the final status
  and headers. A cache hit replays only the stored response.

## [4.1.5] — 2026-11-24

### Changed

- Update `logger-kit/v3` from v3.0.6 to v3.0.7 and `metrics-kit/v3` from
  v3.0.6 to v3.0.7.
- Update the indirect requirements `prometheus/common` from v0.73.1 to
  v0.74.0 and `golang.org/x/sys` from v0.49.0 to v0.50.0.
- Refresh transitive checksums for `klauspost/compress` v1.20.5 and
  `go.yaml.in/yaml/v2` v2.4.5.

The module path and the public API are unchanged. The Go requirement remains
1.27.4.

## [4.1.4] — 2026-11-13

### Changed

- Update `logger-kit/v3` to v3.0.6 and `metrics-kit/v3` to v3.0.6.

### Fixed

- `Clock` no longer returns the same instant twice. On a platform whose wall
  clock is coarser than a nanosecond (a microsecond on macOS), a handler in
  front of a `Cache` that does not report invalidation times could stamp an
  invalidation and the publication that followed it with the same instant,
  judge the new entry no newer than the invalidation and send the next
  request to the origin again. Stale content was not served.

## [4.0.2] — 2026-10-13

### Changed

- Update `vfs-kit` to v1.4.4, `metrics-kit/v3` to v3.0.2 and
  `logger-kit/v3` to v3.0.2.
- Expand cache, handler and validator regression coverage and reduce the
  complexity of cache storage, request handling, lookup and origin checks.

### Fixed

- Honor case-insensitive and repeated Cache-Control fields, explicit zero
  freshness and the distinction between shared and private cache policies.
- Accept only successful, uncanceled 304 responses for revalidation and
  preserve representation metadata when merging updated response headers.
- Remove transient 1xx Warning values after successful revalidation while
  retaining persistent warnings.

## [4.0.0] — 2026-09-21

### Changed — BREAKING

- **Prometheus moved to the `prometheusmetrics` subpackage.** The root package
  no longer imports `prometheus/client_golang`, so a service that never
  exports metrics no longer links it — or protobuf. Measured for a program
  importing only the root package, built `-trimpath` against v3.0.0 and
  v4.0.0:

  | | v3.0.0 | v4.0.0 |
  |---|---|---|
  | binary | 10,789,883 B | 7,284,398 B (**−32.5%**) |
  | linked packages | 281 | 230 (−51) |
  | modules in `go.mod` | 52 | 35 (−17) |
  | lines in `go.sum` | 46 | 36 (−10) |
  | Prometheus/protobuf packages | 41 | **0** |

  A program that *does* record metrics pays 10,880,440 B — 0.8% more than it
  did on v3, for the interface indirection and one extra package. The cost is
  deferred to the services that want it, not removed.

  | Removed from the root package | Replacement |
  |---|---|
  | `httpcache.CacheMetrics` (struct) | `prometheusmetrics.Metrics` |
  | `httpcache.NewCacheMetrics` | `prometheusmetrics.New` |

  `httpcache.Metrics` now names the *interface* the cache records through, not
  a Prometheus struct. Keeping a deprecated alias was not an option, for the
  reason health-kit could not keep one when it split its Redis probe: an alias
  has to import `prometheus/client_golang`, which relinks it and gives back
  the entire benefit.

  **The module path is therefore now `github.com/soulteary/httpcache-kit/v4`**,
  by the import compatibility rule. Every user must update the import path,
  including services with no metrics at all, which are otherwise unaffected.

- **`GetDefaultMetrics` never returns nil.** It returned `*CacheMetrics`,
  which was nil until something registered metrics; nil-receiver methods made
  that safe. An interface has no such courtesy — calling a method on a nil
  interface panics — so "unset" is now a real object, [`NopMetrics`]. Code
  written as `if httpcache.GetDefaultMetrics() != nil` will now always take
  the true branch; delete the check. `SetDefaultMetrics(nil)` installs
  `NopMetrics` rather than arming a nil.

- **`Handler.SetMetrics` takes the interface**, and likewise treats nil as
  `NopMetrics`.

- Nothing else changed. Cache behaviour, the handler, the backends, cache keys,
  invalidation and the recorded metric names, labels and buckets are all
  identical — the Prometheus constructors were moved verbatim.

### Added

- The `prometheusmetrics` subpackage: `prometheusmetrics.New(registry)` builds
  the collectors, installs itself as the process-wide recorder and returns it,
  exactly as `NewCacheMetrics` did.
- **`Metrics`**, the interface, and **`NopMetrics`**, the no-op default. Embed
  `NopMetrics` to implement only the methods you care about, so a method added
  in a later minor release cannot break your recorder. Recording into
  OpenTelemetry, statsd or a test double no longer requires Prometheus.
- A package doc in `doc.go` describing the layout, the shared/private
  distinction and how to record metrics.
- `.github/workflows/release.yml`. Three major versions have been tagged with
  nothing checking any of them, and a tag whose major version disagrees with
  the module path is unfetchable — caught at tag time or not at all. It runs
  the CI gate against the tagged commit plus two checks that only matter at
  tag time: the module path must carry the tag's major version (v0 and v1
  taking no suffix), and both READMEs' `go get` line must name that path.
- `CHANGELOG.md` — this file.

### Fixed

- **A handler can no longer panic on a missing recorder.** Every hazard the
  interface introduces is the same one: what used to be a nil `*CacheMetrics`
  with harmless nil-receiver methods is now a nil interface that panics on
  first use. `Handler` records through an internal accessor that falls back to
  `NopMetrics`, matching the `logRef` accessor the package already used for
  its logger, so a zero-value `Handler`, a `SetMetrics(nil)` and an
  unregistered default are all safe. Each is covered by a test that fails
  with a nil dereference if the guard is removed.
- **The cache's own tests no longer need Prometheus.** `TestEvictIfNeeded_WithMetrics`
  and `TestCleanup_WithMetrics` had to build real collectors to exercise the
  recording paths, and then asserted nothing about them — they logged
  "eviction may have run". They now use an in-package counting recorder and
  assert the call actually happened. That matters here specifically: this
  release removed the `if getDefaultMetrics() != nil` guards those calls sat
  behind, and nothing would have noticed if a call had been dropped with them.
