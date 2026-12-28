# @go/log

`collector.Client.CallTopology` and `StreamTopology` report cancellations in `CallEdge.Canceled`. They count toward request rate and leave success, failure and health unchanged. Legacy `context canceled` records are recognized. Health is unknown if an old snapshot retains only a cancellation.

Meta-driven structured logging with trace IDs, redaction and asynchronous output.

File output now defaults to independent gzip members plus one per-file `.dict` pool. Always move, archive and delete both files together. This is a versioned log format: use logv or the application's built-in log command; zcat is unsupported. `Config.NoCompress` retains legacy plaintext JSONL. Console and custom writers are unchanged.

Repeated JSON string tokens are interned on second occurrence, with bounded dictionaries. Dictionary additions are synced before data references. Complete members are checksummed; incomplete final members can be repaired when reopening. Only one writing process may own a file. Metadata is captured at file creation, so register models before first write and use a new file when changing layouts.

`server log` defaults to `-tail 100 -f`. Use `-tail N`, `-head N`, or `-cat`, optionally a filename before or after options. Explicit ranges exit unless `-f` is supplied. `-json` emits named JSON, `-raw` restored original JSONL, and `-color` enables ANSI. Output can be piped to native grep/awk. Configured follow tracks date rotation. Tail scans member headers and decompresses only selected blocks.

`logv [files ...]` restores compressed files and their automatically paired dictionaries. Without files it formats stdin; compressed stdin requires `-dict path`. Legacy plaintext remains readable.

Public query APIs: `QueryOptions`, `LogPath`, `DefaultConfig`, `Query`, `QueryFile`, `FormatStream`, `FormatArchiveStream`, and `RunCommand`. All query functions accept a context and an output writer. `FileWriter.Err` reports output failures; `WriterService.Stop` flushes, closes files and returns failures. See [Chinese API reference](README.md) for the complete logger/model/extension API and configuration.

### Realtime log integration (unreleased, 2026-11-12)

Released in v1.5.19 with published dependencies and no development replacements. File logs use paired .gz/.dict files; read through logv or embedded commands. Keep both files together; NoCompress retains plaintext.

Dictionary and candidate pools each have an 8 MiB byte budget and 16384-entry cap; values beyond limits stay literal. Follow drains the old file before switching and applies the initial tail limit only once. Legacy inputs retain .log.meta.json formatting, while archives use their own metadata snapshots.


### Release v1.5.19 — 2026-11-12

Released GitHub dependencies; no local development replacements. Full tests and benchmarks validated with GOWORK=off.


Default human-readable log/logv output preserves ANSI colors; JSON/raw output remains structured. Existing archives retain field indices while matching fields use current presentation metadata.


## v1.5.20 — 2026-11-13

Human-readable output is always colored; -json emits ANSI-free JSONL for collection (-raw remains unformatted JSONL). `./server log -tail -f -json` means the latest 100 records followed by new records; use -tail 0 is unsupported. Compression applies only to configured file output, not console or other writers.

v1.5.21: dependency alignment with safe v1.5.6 / crypto v1.5.11. Development uses explicit local replacements; remove before release. Public API unchanged.

Release v1.5.21: verified with published dependencies and GOWORK=off; all temporary replacements have been removed. Earlier development-validation notes describe historical local checks.

## Archive collection

Use `github.com/api-go/log/collector` to transfer gzip blocks and dictionary updates. `Client.Run` follows rotating files until its context is cancelled. `Server` acknowledges the persisted cursor, serves recent logs and live Tail, and exposes alerts and call topology. It supports optional daily indexes and rebuilds. Use separate credentials for writing and querying. Read operations retain caller-defined application scope.
