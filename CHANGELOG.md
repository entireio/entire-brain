# Changelog

All notable changes to `entire-brain` are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## [Unreleased]

### Fixed

- On macOS the background watcher no longer runs in the throttled background
  class, where Graph could take many times longer and overrun its time limits,
  so the code index stopped refreshing. It now runs at low priority, as on
  Linux. Run `entire brain setup` again to update an installed watcher.
- When reading the Graph store takes too long, the error now names the time
  limit instead of `signal: killed`.

## [0.7.0] - 2026-12-26

### Upgrade requirements

- Run `entire brain setup` in each repository after upgrading. This refreshes
  the agent instructions and the Git push hook. Existing memories stay in place.
- If you return to v0.6.0, rerun setup with that version. Older binaries
  cannot use the new push hook.

### Changed

- Import past sessions once during setup. Use `entire brain setup --backfill`
  to resume an incomplete import. The watcher still updates local indexes.
  It no longer extracts memories from new sessions. The old `watch --distill`
  option has no effect.
- Agents now use `entire brain remember` to save verified lessons locally.
  Save a lesson after the final commit and before pushing. If you save it
  later, automatic upload waits for the next push.
- In connected repositories, a Git push starts a background upload check.
  Brain keeps commit-linked memories local until Git confirms the commit
  on `origin`. A rejected push leaves those memories available for retry.
  Use `entire brain memories sync` for a manual sync.
- Hosted memory sync now uses the `/brain` API routes.

### Fixed

- Remembered lessons retain their session and commit references. Brain
  uses checkpoint capture times to associate lessons with checkpoints.
- A session can return to an earlier transcript without leaving its
  background processing job stalled.

## [0.6.0] - 2026-11-29

### Added

- Windows support. Releases ship a `windows/amd64` binary that the release
  workflow tests and smoke-runs before publishing (`windows/arm64` is
  cross-compiled only). A standalone `entire-brain.exe` now resolves its data
  directory the way the host CLI does on Windows (`%LOCALAPPDATA%`, not XDG),
  so both see the same store; detached background work survives closing the
  terminal; shell scripts and Go sources are pinned to LF so a Windows clone
  builds and runs. `docs/limits.md` records the `core.longpaths` clone
  requirement and the path-length ceiling.

### Changed

- The in-repo trail runner definitions (`.entire/runners/*.json`) are removed.
  Review and monitoring on new entire-brain Changes come from the entireio
  project-level agents, which already covered the same ground, so the in-repo
  runners only duplicated reviews (#662).

- Dead-code sweep (COR-2317). Removed: the retired semantic-relevance
  calibration, the experimental compact brief serializers (no CLI flag ever
  selected them; the brief renders text and JSON), the `--confidence` distill
  flag (production reconcile never applied confidence; the old default stays
  frozen inside existing cache keys), the proposal-framework counters
  (always-zero `proposals`/`branches` in status, the brief and the detailed
  status JSON), always-"removed" conversation vector-state render lines, and
  four uncalled factgitmeta methods. The legacy store cleanup now also sweeps
  known orphan files of removed subsystems (old `proposals.ndjson`,
  per-branch `vitality.*` copies, `embeddings/`) so emptied branch
  directories actually disappear instead of logging "retained" forever.

- `ENTIRE_BRAIN_MEMORIES_BACKEND` is the canonical spelling of the memories
  sync backend variable; `ENTIRE_BRAIN_FACTS_BACKEND` keeps working as a
  fallback, like the `--facts-backend` flag alias. `docs/reference.md` now
  teaches the `memories` command group with a note that the `facts` spellings
  remain aliases (COR-2193).

- The seed freshness axis is drift-aware. One brain is shared by every
  worktree of a repo, so `seed commit != HEAD` was the permanent state of all
  but one worktree and the stale warning was permanent noise. A seed within 50
  commits of HEAD on one line of history now reads ok with a "built from
  <sha>, N commits behind/ahead" detail; real distance, divergence, or an
  unreadable comparison still warns (COR-2315). Near drift does not skip the
  other seed gates: a dirty tree keeps its dirty-unindexed cause line, and a
  `--worktree` overlay built on another commit reads stale.

- A dirty worktree no longer blocks the background refresh: the repository
  context (seed) is built from a materialized committed-HEAD snapshot, so
  permanently-dirty worktrees still get periodic full refreshes of
  committed-state indexes. Uncommitted content stays excluded, `--worktree`
  still opts into indexing it, and the old refusal remains only as the
  fallback when the snapshot cannot be built (COR-2316). The snapshot is a
  scratch-index `git checkout-index`, and its file list comes from
  `git ls-tree`, so `export-ignore`/`export-subst` attributes and
  denied-directory enumeration cannot make it differ from a clean worktree at
  the same commit.

- Facts ranking (recall, brief, the facts arms) changed in three ways
  (COR-2311). The flat closed-negative score bonus is gone: it boosted ~17% of
  the corpus on any match and let topically-similar closed-negatives displace
  the decision fact; kind no longer affects ranking. A gentle recency prior
  (±15%, 90-day half-life) now applies by default: it breaks stale-vs-current
  ties between near-duplicate facts and leaves dateless facts neutral. Facts
  cross-linked via `related_ids` get one primary rank — the highest-ranked
  member represents the family, the freed slots backfill, and the other
  members are demoted behind every unlinked result rather than dropped, so a
  complementary (not duplicate) relative still surfaces when the limit leaves
  room; `--all` skips the collapse. Each change was
  gated on a 60-task provenance-labeled `memories eval` comparison with no
  significant relevance regression.

- Building from source needs Go 1.27.3 or newer (was 1.27). Brain now reads
  compact transcripts with the CLI's own `transcript` package
  (`github.com/entireio/cli` v0.13.1), whose module requires it. The source
  installer's Go check compares the patch version too (#607).
- Say that global memories stay on the machine that recorded them.
  `memories sync` reports how many it did not upload (`global_not_synced` in
  JSON), and `memories global` and `remember --global` name the limit. Global
  memories are still not synced across machines (#570).

### Fixed

- A commit in another session no longer fails a history rebuild, such as the one
  in `refresh` or the background history lane, with `memory_source_stale`.
  Finalizing a checkpoint rewrites its transcript on the checkpoint ref, and a
  rebuild read that transcript several times through the moving ref. A rebuild
  now reads one fixed set of blobs, so a finalize that lands mid-rebuild belongs
  to the next one (#580).
- A background memory worker no longer fails `refresh history` (or any other
  history rebuild) with `memory_source_stale`. The short-term overlay left the
  projection identity: the rebuild derives from canonical sessions only, and
  an overlay written mid-rebuild is voided by its base-generation pin exactly
  like one written just after publish, so only real session changes abort a
  rebuild now. `setup --no-daemon` also stops launching the detached
  `memory worker --once` that used to outlive setup; the durable queue keeps
  the work for the next notify or watch tick (#582).
- The pattern corpus now reads current Codex sessions (the cli's item path,
  in cli 0.13.1 and later). A command that failed is stored as failed, with no
  exit code since the session records none, and counts in `exit_fails`. A file
  edit gives a file ref, stored relative to the repository root (taken from the
  files the session's checkpoint touched) so it links to the file's symbols.
  The indexer version moves, so the next refresh re-indexes existing
  sessions (#600).
- The pattern corpus works out a Codex session's repository root from the
  same edit records it stores file refs from, so the two can no longer
  disagree about which records are edits.
- `recall --evidence` no longer returns harness-injected `<system-reminder>`
  text as `role: "user"` evidence. User-role strings and text blocks now go
  through the same wrapper filter as the conversation reader, so reminders,
  `Caveat:` notes and environment envelopes are skipped like system-role
  records already were. As in conversation, user text that itself starts with
  `<` is skipped too. Assistant text is unchanged (#565).
- The pattern corpus reads a Codex command's exit code only from the header
  Codex writes before its `Output:` line. Exit-like text the command printed,
  such as a test logging `child process exited with code 1`, is no longer
  stored as the command's exit code or failure. The next corpus build
  re-indexes existing sessions (#607).
- The history-fragment reader now mines compact v1 transcripts: tool output
  inlined as `tool_use.result.output` becomes code facts, and a history index,
  scan cache or short-term overlay built by another extractor revision is
  rebuilt once on the next refresh instead of being reused. `doctor` reports an
  index built by a different revision instead of calling it current (#560).
- Episode tool sequences, the pattern corpus, and `recall --evidence` now read
  compact v1 transcripts. Compact sessions previously produced episodes with
  empty tool and command sequences, no corpus tool ops or file refs, and no
  evidence spans — each compact session was reported as unreadable or
  unsupported content. The pattern corpus and episode layer rebuild once on
  the first refresh after upgrading (#564).
- Compact codex sessions now record `apply_patch` file refs and command exit
  codes the same way native codex records do. A patch-only turn is no longer
  classified read-only, and a failing command is no longer stored as a
  success (#566, #567).
- Claude Code child processes that Brain starts no longer run your Claude
  Code plugins and hooks. This covers distill, reconcile, `remember`
  classification, memory abstracts, seed synthesis, the eval judge, query
  expansion, outline, patterns and skills. Before, a session-memory plugin's
  SessionStart context reached every extraction prompt, and its Stop and
  SessionEnd hooks recorded each call as a new session. Every claude child now
  gets `--settings '{"disableAllHooks":true}'`, which works on every supported
  Claude Code version, and `CLAUDE_CODE_SAFE_MODE=1`, which on Claude Code
  2.1.169 or later also leaves out plugins and your global `~/.claude/CLAUDE.md`.
  Signed-in (OAuth) auth and the `model`, `env` and `apiKeyHelper` values in
  your user settings still apply. `--agent command` is unchanged (#552).

- `remember --path` rejects a malformed path even when another path in the list
  is valid. Previously it was dropped and the memory was stored under fewer
  paths. The error names the rejected path and the rule: `category.subcategory.type`,
  lowercase letters, digits and `_`, no hyphens. `remember --help` and the agent
  guide written by `setup` now state the rule too.
- A transcript line over the 1 MiB read limit no longer drops the whole
  session from history. The reader skips the oversized line and keeps the
  completed exchanges around it; recall rejects saved ranges that cross a
  skipped line, and raw inspect reports the skipped-line count and marks the
  result partial. The history scan cache version moves, so every repo rescans
  its history once on the first refresh after upgrading — slow on large
  repos, and it restores sessions earlier versions dropped (#660).
- Oversized Codex `compacted` and `event_msg/item_completed` records no
  longer end a conversation exchange: these records are classified from a
  bounded leading prefix, so the turns around them survive. Unknown record
  types, oversized genuine requests, and ambiguous Claude records still end
  exchanges (#663).
- A transcript that fails to scan is retried only after its content or the
  extractor changes, instead of on every delta build. `doctor` and the
  foreground delta report the retained failures, and watch logs each failure
  identity once instead of scheduling futile repairs (#661).
- A `.brainignore` that starts with a UTF-8 byte-order mark now parses. A BOM
  is what PowerShell's `Set-Content -Encoding utf8` writes, and it stuck to
  the first pattern, which then matched nothing — the path the file asked to
  keep out of the index was indexed silently.
- Merging a hook into `.claude/settings.json` no longer HTML-escapes the file:
  `>` and `&` in existing hook commands came back as the JSON escapes
  `\u003e` and `\u0026`. Setup runs stopped producing noisy diffs in a file
  the merge promises to preserve.
- The brief's precedent section checks transcript anchors with the same
  symlink-rejecting containment guard as the package's other brain-relative
  readers, so a synced anchor pointing through a symlink cannot read files
  outside the brain directory. Pattern file refs also refuse `..` paths.

### Upgrade requirements

- The first refresh after upgrading rescans the whole session history once
  (the scan cache version moved, #660, #663). This is intended — it restores
  sessions earlier versions dropped — but it is slow on large repositories.
- `distill --confidence` is removed. A script that passes it gets an error.
- Building from source needs Go 1.27.3 or newer.

## [0.5.1] - 2026-11-04

### Fixed

- Give waiting foreground writers priority over background work. Watchers,
  memory workers, and detached backfills wait without spending job retries on
  writer contention. Active atomic writes finish before another writer starts.
- Fetch and filter hosted memories outside the writer lock. Recheck the feed
  cache and connection before committing, and preserve concurrent local writes.
- Limit hosted pull retries when concurrent syncs keep changing the feed cache.
  Wait briefly between attempts, and allow cancellation during that wait.
- Preserve completed distillation results and cache entries when cancellation
  interrupts a wait for the writer lock.
- Avoid re-reading the complete memory store when updating the manifest after
  `remember` or a hosted pull. Storage and hosted wire formats remain unchanged.

- Remove verified redundant legacy memory files automatically during normal
  writes and refreshes, and during unchanged watcher passes. This also covers
  copies retained by v0.5.0. Repository and global stores need no cleanup command.
- Verify complete migrated records before cleanup. Preserve unrecognized or
  unverified data, and resume interrupted cleanup from durable verification
  receipts. Large-file verification runs outside the brain write lock.
- Report pending cleanup, retained recovery data, and recorded reclaimed bytes
  through `memories storage status --json`. Reads remain read-only. Background
  pause settings remain effective.

## [0.5.0] - 2026-11-03

### Changed

- Durable memories now use one repository-level `facts/store.json` file.
  Memories are visible across branches by default. Migration merges copies with
  the same ID and retains provenance and lifecycle state.
- Local storage migration is one-way. Stable v0.2.0, v0.3.0, and v0.4.0 can
  upgrade, but cannot read the migrated store.
- Migration retains original branch directories under `facts/.legacy-*`.
  Total disk usage can increase until these recovery copies are removed after
  verification. Automatic removal is not included.
- Hosted Brainstore sync keeps its per-fact wire format. Older and newer clients
  can exchange memories through separate local stores.

### Added

- `memories storage status` and `memories storage migrate`, also with `--global`.
  Migration supports legacy branch files and the unreleased schema 1 and schema 2
  layouts. Interrupted migration can be retried. Later legacy writes are imported
  with a warning to update the older client.
- Upgrade and hosted-sync checks against stable v0.2.0, v0.3.0, and v0.4.0.
  The release compatibility matrix excludes v0.1.0 and nightly releases.

### Upgrade requirements

- Stop every writer that shares the local store before backup and migration.
  Back up the complete Brain data and repository checkpoint refs.
  `brain stop` pauses future background work; it does not wait for an active pass.
- To use an older release, restore a complete pre-migration backup into a separate
  environment. That backup does not contain later writes. A post-migration bundle
  is not a downgrade format.
- Do not run mixed old and new versions against the same migrated local directory.
  Hosted compatibility requires separate local stores.
- Verify migration and the backup before removing retained legacy directories.
  Do not delete the flat store or checkpoint refs to reclaim disk space.
- Claude capture requires Claude Code **2.1.78 or later** with the generated hooks.
  Check `claude --version` and verify a checkpoint after a real turn and commit.
  The CLI version-check fix will follow this release.
- Large-store concurrent writers can still report `brain_locked`.
  Keep affected stores' background work paused during initial migration and
  verification. Run foreground writers one at a time with support.
  This release does not resolve all writer contention.

### Removed

- `memories storage rollback`. The flat store has no supported conversion back
  to the released branch-file layout.
- `memories promote` and `memories review`. Memories use the repository-level
  store without branch promotion.

- The brain-local privacy layer: the `privacy` command family
  (`list|exclude|include|purge|verify|retention`), session tombstones, read
  gates, and the per-response privacy policy machinery. The brain is a
  derived index that mirrors the repository's checkpoint refs, so deletion
  happens at the capture layer: `entire checkpoint delete` removes a
  checkpoint, and the next `entire brain refresh` drops everything derived
  from it — including the deleted session's fact provenance (a distilled
  fact with no provenance left is deleted; authored memories and pulled
  teammate copies are never touched). Caches of vanished sessions are swept
  instead of retained. "Stop serving now" is
  `entire checkpoint delete <checkpoint> && entire brain refresh`.
  Upgrade note: a leftover `history/tombstones.json` is no longer honored —
  sessions it excluded re-enter projections while their checkpoints exist.
  Refresh warns when one is found; delete those checkpoints to keep the
  sessions out, then remove the file. `memory repair --json` no longer
  reports the `verify_clean`/`verify_available` fields.

- `entire brain publish` and the brain-bundle wire package (`internal/brainwire`).
  The `/brain/artifacts` endpoint publish posted to was never deployed — the
  server exists only in unmerged entire-api PRs — so the command failed for
  every host, and its github.com-only client gate dead-ended Entire-native
  users with a misleading refusal (COR-2290). Memories travel the per-fact
  wire: `entire brain memories sync` on a connected repo works for any host
  and is the manual push path. Invoking `publish` now fails with a tombstone
  naming that replacement, following the `init-agents` precedent. The https
  floor and malformed-URL fences moved from publish to the memories-sync
  surface, which shares the same hosted-target resolution.

### Fixed

- The watcher starts its memory worker after its own refresh, seed, and distillation
  steps finish. This prevents that worker from blocking those steps in the same
  pass. Other processes can still compete for the write lock.
- Released-client repository visibility tests now use each binary's actual storage
  path. Upgrades from v0.2.0, v0.3.0, and v0.4.0 execute without this test being skipped.

- The conversation and history parsers now read the compact transcript
  dialect the Entire CLI stores per checkpoint (Entire Transcript Format:
  content blocks at the record's top level, no `message` wrapper). A default
  (compact) export previously produced zero conversation exchanges — no
  searchable exchanges, no user-prompt history records — until the user
  re-exported with `refresh sessions --raw` (COR-2289).

  The history extraction revision invalidates cached scan results. Caches filled
  by the pre-compact scanner are discarded instead of reused. The cache wire
  version remains compatible with supported stable clients. No re-export is needed; the next
  `refresh` rescans the transcripts already on disk, and stored memories,
  their anchors and their ids are unaffected.

- `verify` no longer byte-compares transcripts in checkpoint-backed brains,
  where the transcript it just read came out of the checkpoint store itself —
  the comparison re-resolved the transcript flavor through an all-or-nothing
  switch, so one session without a compact transcript anywhere in the store
  marked every session-anchored memory "stale: exported transcript differs
  from local checkpoint transcript" on each default (compact) refresh
  (COR-2289). Brains with materialized transcript files (standalone bundles,
  pre-0.4.0 brains) keep the comparison in the manifest's declared flavor and
  report "unverifiable here" instead of a false stale when the local store
  can no longer resolve that flavor.

## [0.4.0] - 2026-10-27

### Removed

- The local MCP surface: `brain mcp` (stdio and `--http`), the `/v1` REST API
  it mounted, and the Python/TypeScript SDKs with their LangChain/LlamaIndex
  integrations. The CLI is the canonical agent surface — the agent guide
  drives every interaction through `entire brain` verbs, and the MCP tools
  were thin wrappers returning the same `--json` payloads — so the surfaces
  carried ~15k lines and an HTTP listener with bearer tokens that SECURITY.md
  had to reason about, with no recorded dependency. `capabilities` no longer
  reports an `mcp` feature. The CLI behavior `docs/semantic_mcp_guide.md`
  described stays, rewritten as `docs/semantic_features.md`.

### Fixed

- Hosted facts sync no longer retries a 403 forever against a stale repo
  binding (COR-2279: deleted or access-revoked repos tripped brainstore's
  auth-failure monitor from every session-end hook, daemon tick, and push
  hint). A pull denial now re-resolves placement once — a repo deleted and
  re-onboarded in the same cell rebinds and retries — and otherwise records
  a 24h no-access pause that background triggers skip, with one actionable
  line naming `connect`. A push-only 403 (read-only grant) keeps pulling,
  and 401 still reaches the monitor.

- The no-access pause unwinds on its own once access returns: a successful
  hosted pull retires the recorded pause, and `status` only reports a pause
  that was actually written and is still in the future. Previously a
  restored grant kept `status` claiming the repo was paused and
  recommending `connect` forever, and a declined pause write still printed
  "sync paused".

- `doctor` and the brief warnings no longer flag a brain holding staged
  distill candidates as a stale facts manifest. The readable-count
  cross-check now includes `pending_reconcile` records, so the
  "memory count does not match the manifest — run refresh" error that
  survived every refresh is gone; the stale/lossy messages name the staged
  share so their arithmetic adds up.

## [0.3.0] - 2026-10-26

### Removed

- The one-time migrations for Brain's old code stores. Refresh, code inspection,
  and bundle operations now refuse old layouts with recovery instructions;
  status and doctor report the same problem. Run `entire brain refresh index`
  with entire-brain 0.2.0 once before upgrading to preserve runtime traces, or
  back up and remove the brain directory and refresh to rebuild. Legacy vector
  detection remains in place for health and privacy checks.

### Changed

- Releases no longer re-prove retained performance evidence at tag time. The
  `release-evidence` job moved from the `test` workflow (where it ran on `v*`
  tags and blocked publishing) to a dispatch-only `evidence` workflow. Evidence
  is a point-in-time record: each manifest names the `source_head` it measured,
  every `mise run <lane>:evidence:update` audits with `--fail-on-flags` before
  writing reports, and the timed distill lanes' corpora are machine-bound, so
  re-measuring at every tag made releases wait on measurements the release did
  not change. Tagging now only builds, verifies, and publishes binaries.

- Re-recorded the Radar tool-contract evidence and the current-repo distill
  scheduler evidence against current main (median 1.89x of five pairs vs the
  1.25x floor, measured on a fresh zero-fact store so reconcile stays quiet).
  The large-repo distill lane still carries its September record; its corpus
  (a 2,375-session local brain store) exists only on the original recorder's
  machine.

### Fixed

- The sessions export no longer stalls for hours on a host CLI whose remote
  metadata fetch times out per checkpoint (entireio/cli#2902: 319 routed
  checkpoints × a 120s fetch deadline read as a `setup` hang). After three
  consecutive `checkpoint explain` reads each over 60 seconds, a circuit
  breaker stops asking, folds every skipped checkpoint into one counted
  warning naming the cause and the remedy, and the export finishes degraded
  in minutes. Validation tracked in COR-2277.

- A first `setup` no longer ends on `freshness: degraded`. The agent wiring
  files setup itself writes — `AGENTS.md`, `CLAUDE.md`, and the PreToolUse
  entry in `.claude/settings.json` — no longer count as a dirty worktree in the
  live state report, the same exemption the dirty-worktree gate already
  applied. The files stay in the indexed corpus.

- `status --fail-on degraded` and `--fail-on unsafe` no longer pass without
  looking when the brain has no semantic assessment: a degraded or unsafe
  retrieval freshness now trips the gate even when no graph provider is
  installed. A healthy retrieval report still does not substitute for the
  missing assessment, so `--fail-on release` keeps failing on unindexed brains.

- `mise run release:smoke` leg 1 gates on `--fail-on release` instead of
  `--fail-on degraded`, so a runner without the entire-graph provider fails
  loudly ("freshness is unset") instead of passing a gate that assessed
  nothing — which is how the gate silently weakened on machines without the
  provider. The honest gate immediately caught a second suite bug: the
  per-machine brain state dirs lived inside the scratch repo, so the brain's
  own writes dirtied the tree and the seed never built; the state dirs now
  live beside the repo.

## [0.2.0] - 2026-10-23

### Removed

- The `init-agents` command. `setup` already ran the same installer; the
  command's two unique behaviors moved onto `setup`: `--strict` / `--normal`
  save the guidance mode, and the nested-repository warning prints before any
  phase runs. The agent wiring stays best-effort — a repository that will not
  accept the instruction files still gets a working brain and one warning
  naming a `setup` re-run as the repair. `agent-guide` remains the read-only
  preview. The removed command fails with an error naming `setup` as the
  replacement (#453).

- Semantic (embedding) memory retrieval. A 1,748-run agent eval measured BM25
  lexical ranking matching or beating the embedder stack end-to-end (see
  `docs/eval_ledger.md` and trail #278), so the Model2Vec vector arm is gone
  and the cgo build dependency was stripped (#416). BM25 lexical is the only
  ranking. `query --semantic`, `vsearch`, MCP `brain_vsearch`, and
  `recall --no-semantic` are accepted as no-op compatibility aliases that run
  the same BM25 ranking; `--semantic` and `vsearch` print a stderr notice.
  `entire brain capabilities --json` reports `semantic_compiled: false`.
  Graph's semantic code retrieval (`brain_code`, `brain_context`,
  `brain_impact`) is unaffected.

- The gitmeta memory-sync backend and the branch-head CAS sync client: the
  `--memories-backend` flag, the hosted proposals queue, and the
  `memories proposals` command. One sync mechanism remains — the hosted
  per-fact wire. A connected repository syncs hosted by default (connecting is
  the consent); an unconnected repository keeps memories local and
  `memories sync` fails with an error naming `connect`. Removed flag values
  fail with a clear message (#452).

### Changed

- Code inspection reads Graph's shared committed-tree store. `refresh index`
  asks Graph to build it and migrates runtime observations before retiring
  Brain's duplicate code snapshots and SQLite generations. Briefs still work
  without Graph; code context requires Graph's read-only store interface.
- Bundles carry Brain data and runtime observations without copying code indexes.
  Persistent worktree code indexes are retired; use Graph queries without
  `--head` to inspect uncommitted code.

- An installed Graph that predates the read-only store contract is reported as
  a skipped optional capability, not a failure. `setup` records the semantic
  component as skipped with the upgrade remedy, `status` renders it with the
  skipped glyph, and the verdict names the Graph upgrade instead of pairing
  "semantic failed" with a dirty-worktree remedy that cannot fix it. A store
  contract newer than the running build still reports as failed: that one is
  fixed by upgrading entire-brain.

- Durable facts are now called memories on the command surface: the `facts`
  command group is renamed to `memories`, and help text, flag names
  (`--min-memories`, `--memories-backend`, `vitality --memory`) and human
  output say "memories". Every old spelling keeps working: `facts` remains an
  alias and the old flag names are accepted. JSON output keys, record ids
  (`fact:<hex>`), on-disk file names, the sync wire, and the eval harness are
  unchanged (tracked in COR-2190).
- The brain manifest schema is v4. Older stores migrate forward on first use;
  destructive migrations run only in the foreground, never from background
  jobs (#459).
- Bundle import rejects a bundle whose schema is newer than the binary and
  announces discarded code indexes instead of silently dropping them (#454).
- Every degraded-state warning names the command that repairs it, including
  the previously dead-end "history index must not be hardlinked" failure, and
  Graph-store version errors name the right binary and the command that
  installs it (#457, #458, #461).
- The default terminal theme is the Entire CLI palette, so brain output
  matches the host CLI. The previous neutral 256-color scheme remains
  available as a named theme via `--theme` / `ENTIRE_BRAIN_THEME` (#460).

### Added

- `mise run release:smoke`: an end-to-end release gate that exercises setup,
  capture, distill, recall, graph query, hosted upload, and second-clone
  pull/merge on scratch repositories (#451).
- Nightly and release publishing are gated on a Windows verification job, so
  Windows artifacts no longer ship untested (#455).

## [0.1.0] - 2026-09-19

First numbered release of the public line. Work that shipped as 0.2.0 and 0.3.0
during private development is folded in here; numbering restarts at 0.1.0 so the
public history begins at the beginning.

### Added

- Automated release workflow: tag-triggered cross-platform builds for
  linux/darwin/windows on amd64 and arm64 with `checksums.txt`, matching the
  process `entire-graph` already uses.
- Nightly prereleases at 06:00 UTC, skipped on days main has not moved.

### Changed

- Go module path is now `github.com/entireio/entire-brain`, matching
  `entire-graph` and `entire-judge`.


### Added

- `init-agents` installs a shared Brain operating guide and preserves existing
  AGENTS.md/CLAUDE.md text with managed blocks.
- `capabilities` reports compiled features and retrieval requirements without
  requiring a repository, model, or initialized Brain.


### Changed

- Renamed `guide` to `agent-guide` (the old name remains an alias) and grouped
  the agent setup commands together in top-level help.

- Unified retrieval under `query`: hybrid by default, with mutually exclusive
  `--keyword` and `--semantic` modes. Query text can be positional or passed
  with `--query`, with flags before or after it. Workspace queries support the
  same forms. `search` and `vsearch` remain hidden compatibility commands.
- MCP `brain_query` now accepts `keyword` and `semantic` booleans; existing
  retrieval tools remain compatible. Updated CLI help, docs, and agent guidance.

### Fixed

- A repository reached through a symlinked path no longer ends up with two
  brains and then locked out of both. A local repo key was the hash of whatever
  path string the caller supplied, so one checkout could have two identities:
  a relative invocation resolves symlinks (git and the `getcwd` syscall both
  report the physical root), while an absolute `ENTIRE_REPO_ROOT` kept the
  caller's spelling — and `mcp --print-config` baked in the UNRESOLVED path,
  because `os.Getwd` honours `$PWD`. On macOS `/tmp` is a symlink to
  `/private/tmp`, so this was the default for any repository created under
  `/tmp`, not an edge case. Once both stores existed, every repo-scoped command
  refused with `repo_identity_conflict`, including `brain_delete_project` — the
  one call that could have cleared them — so the MCP surface had no recovery
  path at all.
  - A local repo key is now derived from the FULLY symlink-resolved root, so it
    is a property of the directory rather than of the route taken to it. Every
    spelling collapses onto one key.
  - A brain already stored under an older key spelling is adopted **in place**:
    nothing moves on disk, so no existing store is orphaned and there is no
    half-finished migration to recover from. Repositories on paths with no
    symlinked ancestor keep byte-identical keys.
  - An existing root whose symlinks cannot be resolved is now reported instead
    of silently keyed on its lexical spelling, which would mint the second key
    this change exists to prevent. A root that does not exist yet still keeps
    its spelling: workspace manifests use those paths as durable hints.
  - `mcp --print-config` emits the canonical spelling, so a config-file launch
    and a `cd`-and-run launch of the same repository agree.
  - `brain_delete_project` resolves storage through the conflict-tolerant path
    and erases every store the repository resolves to, so it can clear a
    conflict rather than be blocked by one. It now removes the per-repo head
    store alongside the brain; leaving it behind left a cursor pointing at a
    deleted brain, and left the duplicate identity standing.

### Added

- `entire brain repo-identity` reports every brain store a repository resolves
  to, and `--keep <repo-key>` resolves a `repo_identity_conflict` by keeping one
  store and RENAMING the rest to a dated sibling — nothing is deleted, so a
  wrong choice is undone with `mv`. The kept history is moved onto the canonical
  key so every spelling of the repository finds it. The conflict message now
  names this command; it used to end with "move one brain/head store aside and
  retry", an instruction to run `mv` by hand with nothing behind it.
- `bundle export` carried one layer of seven and said nothing about the other
  six. The exporter hardcoded `Sources: &brainSources{Semantic: …}` and wrote
  only the `semantic/` subtree, so an export/import round trip into a fresh
  store destroyed every authored fact — in the one command whose job is moving a
  brain without losing it. It was never a scope decision: the code was written
  the day `semantic` was a brain's only source, and `history`, `facts`, `docs`
  and `patterns` all arrived afterwards. A bundle now carries the semantic
  index, seed, docs and facts by default; captured sessions and the history and
  patterns projections built from them travel under `--include-sessions`;
  session tombstones, privacy transactions and local worker state are never
  bundled and are refused on import. `bundle import` restores every layer it
  receives with its manifest source, and refuses — before writing anything — to
  overwrite a layer the destination already holds unless `--overwrite` is
  passed. Export prints what it included and what it omitted. The bundle
  manifest also stops claiming `generated_at: 0001-01-01T00:00:00Z`, keeps
  `branches`, and records `brain_version`, the build that produced the artifact.
- `privacy exclude` and `privacy purge` could not run at all on Windows for any
  session id containing a colon. Both write a durable transaction record before
  anything else, and its filename was built with `url.PathEscape`, which is
  specified against URL path segments and therefore deliberately leaves a colon
  alone — legal in a URL, an alternate data stream on NTFS. The first write
  failed with `ERROR_INVALID_PARAMETER` ("The parameter is incorrect"). Captured
  session ids are UUIDs and were never affected, which is how it survived: every
  fixture in the suite used a hyphenated id. Ids an operator types are affected,
  and this tool's own vocabulary is full of colons (`conversation-session:…`,
  `fact:…`, `history:…`). `memoryJobRel` already hashes job ids with the comment
  "Job IDs contain a colon, which is not a valid Windows filename"; this path
  simply never got the same treatment. The colon and the reserved DOS device
  names are now escaped, and nothing else is, so every id whose characters were
  already safe — every UUID, and so every real captured session — keeps a
  byte-identical filename and no existing record is renamed.
- `privacy exclude` reported cleanup it had not performed. Excluding a session
  id that no captured session answers to is a legitimate pre-emptive privacy
  operation and still succeeds, but it printed "removed or rebuilt its derived
  projections" for a session that had produced none, and `privacy list` then
  rendered the tombstone exactly like a completed exclusion forever. Exclude now
  reports the real inventory the way `purge` already did, names a tombstone that
  matched nothing, and `privacy list` marks it `UNMATCHED` (`unmatched` in
  `--json`).
- `doctor` called an unreadable semantic store a warning, so the default
  `--fail-on error` gate exited 0 on a brain whose SQLite store was not a
  database. The `semantic` check is a mixed one — its axes include
  host-environment reasons like a missing `entire` binary — so it is now split
  along the scope line #239 introduced: the artifact axes (snapshot, store)
  become a brain-scoped `error` when unreadable, and the provider axis becomes a
  separate environment-scoped finding, reported at full severity and never
  gated. Staleness and a never-built index stay warnings.
- `facts proposals --json` printed twelve lines of human help to stdout and
  exited 0 — the only `--json` violation among the 92 nodes that advertise the
  flag. It now emits the standard JSON error envelope naming the missing verb
  and exits nonzero. Without `--json` the help is unchanged.
- `refresh index` exited 1 whenever an index existed, so a scripted refresh loop
  containing the documented step could be green exactly once. An already-current
  index is now a no-op that succeeds and says so; a stale or unreadable one is
  rebuilt; `--force` still rebuilds unconditionally; real failures still exit
  nonzero.
- `--version`, `-v` were "unknown flag". `Options.Version` was set but the
  `cobra.Command`'s own `Version` field never was, so cobra's
  `InitDefaultVersionFlag` no-opped. Both now print the same string as
  `entire-brain version`.

### Changed

- Every printed repair command resolves in the dispatch mode that printed it.
  The memory health and error surfaces named `entire memory repair` and
  `entire memory migrate` — commands NEITHER mode can run, because `memory` is a
  subcommand of this binary and not a verb of the host CLI. They now carry the
  spelling `setupCommandPrefix` resolves, the same as every other printer.
- `doctor` and `config` are visible in `--help` again. Both were hidden in June
  2026 as plugin plumbing; since then `doctor` became the documented
  verification step with an exit-code contract (`--fail-on`) that CI is meant to
  gate on, `scripts/install.sh` runs both and tells the reader to re-run
  `doctor`, and a user who did that and then grepped `--help` found nothing.

### Fixed

- **The v0.3.0 fact-integrity cross-check compared counts, so a corruption that
  preserved the count was invisible.** Overwriting one line of `facts.ndjson`
  with a copy of another leaves the store parseable, the line count unchanged
  and the manifest's number correct — and the fact whose line was taken is gone.
  `get fact:<id>` answered "not found" while `doctor` said `facts: ok`, `status`
  raised no warning, and `search` went back to volunteering that "the answer may
  genuinely not be in the brain" — the exact false statement #242 was written to
  eliminate, reached by a route the count could not see. The check now also
  compares IDENTITY: within a branch an id names exactly one fact (every writer
  keys by id before it writes), so a branch that yields the same id twice was
  not written by this program and the repeat is standing where another fact used
  to be. The four existing modes keep their own words; this is a fifth,
  `duplicated`, because a substitution is not a shortfall — nothing is short,
  something was replaced. The comparison is scoped to a branch and never to the
  brain: a fact id is derived from text and paths only, so `facts promote`
  carrying a fact between branches stores one id twice on purpose, and a
  brain-wide id set would have reported every promote as data loss. A duplicate
  that was appended rather than written over used to land in `stale`, whose
  advice — "the manifest is behind the store — run `entire brain refresh`" —
  would have re-declared the collided store and silenced the brain about it; it
  now lands in `duplicated`, which names the re-distill.
- **A missing `git` was reported as a missing repository.** `git rev-parse
  --show-toplevel` fails for both reasons and the four repo-ness gates (`setup`,
  `path`, `refresh`, `workspace add`) read every failure as the second. On a
  machine with no git, a perfectly good repository was reported as "not a git
  repository" and the remedy offered was `git init` — which needs the program
  that is missing. The two are now told apart by a `git --version` probe, which
  answers on git's presence alone and so cannot be confounded by the state of
  the directory, and each gets its own message and its own followable remedy.
- `docs/getting-started.md` advertised two install methods that do not exist: a
  "prebuilt release archive" (the tagged releases carry no binaries and no
  source archive) and `go install` (which the same file later admits is
  unavailable). It now describes only the source install that works, and says
  plainly that the Go toolchain is therefore not optional.
- `scripts/install.sh`'s Entire CLI prerequisite said "install the Entire CLI",
  which is the restatement of the problem, not a fix. It now gives the same
  grade of answer the Go check already gave: the Homebrew cask, the install
  script, and the repository.
- `CHANGELOG.md` had exactly one heading, `## [Unreleased]`, covering work that
  shipped in `v0.3.0` — no version section had ever been cut at any tag. The
  `0.3.0` and `0.2.0` sections below are that history, recorded from the
  published release notes.

## [0.3.0] - 2026-09-13

219 commits since `v0.2.0`, 62 merged PRs. Cut after an adversarial campaign of
roughly 400 hostile invocations across nine attack families: zero panics, zero
stack traces, zero escapes outside the store, no lost updates under 12
concurrent writers, and `bundle import` rejecting traversal, absolute paths,
symlinks, hardlinks, device nodes and a 600 MB decompression bomb. What the
campaign found instead was commands that reported success while something was
wrong, which is most of what follows.

### Changed

- The documented journey now ends where a user actually ends up: a brain
  onboarded in *their* repository. It used to stop at the install. `README.md`
  said "That is the whole install" and the next thing a reader was given was
  `entire brain refresh --agent none`; `entire brain setup` appeared only as an
  aside two sections later, and `docs/getting-started.md` — a guide whose whole
  job is the journey — never mentioned `setup` at all in 762 lines. The install
  is machine-scoped and gives no repository a brain, so a reader finished it
  with working plugins and nothing to show for them.
  - `README.md` opens `## Install` with the two commands the whole journey is
    (install once per machine, `entire brain setup` once per repository), renames
    step 1 to "Install the plugins on this machine", and promotes `setup` to
    **step 3**, the next thing a reader does. The old step 3 (`refresh`) is now
    step 3b, described as the manual path rather than the default one.
  - A new **step 3a** documents what `setup` genuinely requires — a local path
    that is a git repository, checked before any side effect — versus what it
    degrades around: `entire enable`, captured sessions, the `entire graph`
    provider, a service manager, an agent CLI. It states the real order
    (`entire enable` then `setup`) and that the order is a quality decision, not
    a correctness one, and it names what a repository new to Entire actually
    produces: an all-green run, with `Brain ready (degraded)` explained as
    exit-0 information and each remaining cause — an uncommitted worktree, a
    missing `entire graph` provider, an unreadable checkpoint inventory — given
    with its fix.
  - Step 3 says plainly that the watcher is installed as a **persistent
    launchd/systemd service, by default, with no prompt**, names the
    `RunAtLoad`/`KeepAlive` and `Restart=always` that make it survive reboot,
    and gives `--no-daemon` and `entire brain setup --uninstall-daemon`.
  - `docs/getting-started.md` gains "Onboard a repository: `entire brain setup`"
    in place of "First run", with the phase table, the spend labels, the
    prerequisite/ordering section, and `refresh` kept as the by-hand path.
  - `docs/operations.md` gains an "After the install: onboard a repository"
    section, because the installer it documents is not the last command a user
    runs.
  - `scripts/install.sh`'s closing banner said `Next: build a brain: entire
    brain refresh --agent none` — the same truncation in the terminal. It now
    says the machine is set up, no repository has a brain yet, and gives
    `cd /path/to/your/repo && entire brain setup` with its token-spend caveat.
- Every command `setup` and `status` print back is now spelled the way the
  reader reached this binary. The brain ships as a kubectl-style external
  command of the Entire CLI, so a reader who types `entire brain setup` never
  types the binary's own name — and on a managed install they cannot: the
  binary lives in `<xdg_data>/entire/plugins/bin`, a directory the Entire CLI
  prepends to `PATH` inside its own process and nowhere else. Everything was
  printed as `entire-brain …` regardless, so the closing **Next** block handed a
  plugin reader three commands their shell cannot resolve. The signal is the
  host's: its plugin dispatcher sets `ENTIRE_CLI_VERSION` unconditionally on
  every plugin launch (`os.Args[0]` is no signal — the dispatcher execs the
  resolved path). Absent it the standalone name stays, which is the honest
  answer for a reader who may not have the host CLI at all. The prefix is
  resolved once per run and threaded to every printer, so the summary's Next
  block, every skip and failure line, all three hints, the `status` verdict and
  `setup --help` move together.
- `setup` says what it will register with the machine **before** it does it. A
  run that will install the watcher now opens, ahead of any work, with one line
  naming the unit and its path, saying plainly that it is a persistent service
  that starts again at every login, and giving both `--no-daemon` and
  `entire brain setup --uninstall-daemon` on the same screen. Previously the
  only mention arrived mid-summary, after a persistent launchd agent had been
  registered in the user's real `~/Library/LaunchAgents` and started, and
  `--uninstall-daemon` appeared only in `setup --help`. The default is
  deliberately unchanged — whether the watcher installs unasked is a product
  decision — but the consequence is now stated first. A re-run that finds the
  service already there says it *keeps* it instead of claiming a second
  install; `--no-daemon` announces nothing it will not do; a platform with no
  service manager has nothing to announce.
- Installing from git is one command that works with nothing arranged in
  advance. `scripts/install.sh` no longer requires `entire-graph` to be a
  sibling checkout with that exact name — the documented constraint that made
  the install path fail for anyone who cloned one repository, cloned under a
  different directory name, or ran from a worktree. It now resolves the provider
  by three routes and prints the one it took: `$ENTIRE_GRAPH_DIR` when set (an
  override that is not an `entire-graph` checkout is a hard error, not a silent
  fallback); any checkout already on the machine — siblings of this checkout and
  of the main worktree when this is a linked one, plus the usual source
  directories under `$HOME`, accepted only when `cmd/entire-graph` is really
  there rather than only the directory name; otherwise a shallow clone of the
  public `entireio/entire-graph` into
  `${XDG_CACHE_HOME:-~/.cache}/entire-brain/entire-graph`, reused and refreshed
  by later runs. When no route can work it fails naming all three and how to
  satisfy each. `ENTIRE_INSTALL_OFFLINE=1` disables the clone for an air-gapped
  machine, and `ENTIRE_GRAPH_REPO`/`ENTIRE_GRAPH_CACHE` redirect it.
- `scripts/install.sh` checks the prerequisites before it builds anything and
  reports all the missing ones at once with the fix for each — `git`, the
  `entire` CLI, a Go toolchain at least as new as the `go` directive in `go.mod`
  (tolerating an older `go` when `GOTOOLCHAIN` may fetch the newer one), and a C
  compiler for `entire-graph`'s tree-sitter cgo bindings. Previously the first
  two were separate late failures and a missing C compiler surfaced minutes into
  a build.

### Fixed

- First-run onboarding. Every item below made a brand-new user's very first
  `entire-brain setup` report a failure it did not have to:
  - `session export failed (... parse checkpoint list json: invalid character
    'U' after top-level value)`. The `U` is the host `entire` CLI's
    `Update available!` banner, which released versions print on the SAME stream
    as `--json` output. The whole-buffer `json.Unmarshal` is now a decode of the
    first JSON value that tolerates trailing output. Because the host caches its
    version check for 24h, this failed on the first-ever run and silently healed
    on the second.
  - A missing `entire-graph` plugin reported only
    `provider_doctor_failed: semantic provider no-egress status is not
    verified`. The provider doctor's actual error is now surfaced, shortened to
    one line, and names the install step when the plugin is simply absent.
  - `entire-brain doctor` — the command `setup` tells you to run when a
    component fails — printed nothing about the repository unless
    `ENTIRE_REPO_ROOT` was set, which only the host sets. It now infers the
    repository from the working directory, and says so when it cannot.
  - A pristine clone graded itself `freshness: degraded` because the host CLI's
    own `.entire/logs/entire.log` made the live-state check see a dirty tree.
    That check now applies the same ignore policy every other reader already
    applied.
  - `setup` in a directory that is not a git repository failed four components
    with a raw `fatal: not a git repository`, registered a workspace, installed
    the watcher, and exited 0. It now refuses up front, before any side effect.
  - `--uninstall-daemon` appeared only in `setup --help`. `setup` and `status`
    now name it, and `setup` says plainly that a persistent service was
    installed and where its unit lives.
  - The watcher logged `budget=0` — the value a setup-installed watcher always
    has — while `--max-sessions`, the cap that actually binds it, was not logged
    at all.
  - `status` hard-coded five component names, so a component `setup` reported as
    FAILED (`entities`, say) was missing from `status` entirely.
  - `x semantic index: repo key mismatch` on **every** repository created with
    `git init` — and, less visibly, on every non-GitHub origin. `entire-graph`
    recognises `github.com` remotes and otherwise falls back to
    `local/<basename>`; the brain recognises many hosts by slug and, with no
    usable remote, derives `local/<basename>-<sha256(abs path)[:12]>`. So the
    two tools spelled the same repository differently, and the hint blamed the
    reader's repository ("this repo has no git remote; add one … or upgrade the
    entire CLI") for a disagreement between two of ours — advice that fired on
    repositories which already had the remote it asked for, and that no upgrade
    of either tool would have satisfied. The brain now recognises the provider's
    own spelling of the repository it just asked the provider to index and
    stores the snapshot under its own key. **A fresh `git init` repository
    reaches an all-green `setup` with no user action.** This is not a weaker
    crossover guard: the snapshot's commit and tree are still validated against
    this repository's HEAD, and a snapshot naming a genuinely different
    repository is still refused — with a hint that now says to rebuild the index
    (`refresh index --force`) rather than to change the repository. Bundle
    import and stored-snapshot read-back still compare keys exactly.
  - A dirty worktree had no remedy. `entire enable` writes `.entire/settings.json`
    and the agent's `.claude/settings.json` and does not commit them, so the very
    next `setup` — the documented next step — found a dirty worktree and refused
    to seed or index it, naming `--worktree`, a flag `setup` does not accept.
    Both refusals now share one error code and `setup` attaches the remedy:
    commit or stash, and why the tree is dirty when the reader edited nothing.
  - A repository with no sessions yet read as a fault: "Entire returned no
    readable checkpoint IDs from an incomplete persistent-store inventory".
    True, and useless. The detail survives for anyone debugging a real fault; the
    hint now says what the state means and points at `entire checkpoint list`.
    A routed discovery that genuinely failed keeps its own detail.
  - `setup` did not build the durable history projection and then told the user
    to run `brief`, so the first `brief` after a first-ever `setup` dropped its
    transcript half and printed "history index missing; run `entire brain
    refresh`" — setup's own recommended next command reporting a gap in setup's
    own output. `setup` and a watch tick now say which behaviour each wants, and
    `refresh` skips the projection when its target directory does not exist
    (the state a run where every deterministic source failed used to leave,
    surfacing as a raw `lstat <brainDir>: no such file or directory`).

### Added

- `scripts/bootstrap.sh`: the one command for a machine with nothing on it. It
  uses the checkout it was run from when there is one, otherwise clones
  `entire-brain` (falling back to `gh repo clone` for the private-repo
  credentials), then execs `scripts/install.sh`. There is deliberately no
  `curl | sh` form: `entireio/entire-brain` is a private repository, so
  `raw.githubusercontent.com` answers 404 without a token; the install is a
  source build, so the clone has to happen either way and a pipe removes no
  step; and cloning first puts the script that builds and registers the plugins
  on disk, at a reviewable commit, before any of it runs.
- `ENTIRE_BRAIN_DAEMON_NO_REGISTER`: writes the launchd/systemd unit file but
  never calls `launchctl`/`systemctl`. `ENTIRE_BRAIN_DAEMON_DIR` redirects the
  unit FILE only — `launchctl load -w` acts on the caller's live session
  whatever directory the file came from — so a CI job or smoke test that set
  only the directory still registered a real KeepAlive agent.
- `scripts/trial-setup.sh`: one command that runs the whole first-run experience
  against a throwaway repository in a fully redirected sandbox, exercises the
  failure modes, and proves on teardown that nothing leaked into the machine's
  launchd/systemd session.
- `entire brain setup`: one command that builds the deterministic core (free,
  blocking, seconds), starts a detached fact backfill over past sessions
  (newest first, cheap model), and installs a single machine-wide watcher
  service (launchd agent on macOS, systemd user unit on Linux) so the brain
  stays fresh without anyone remembering to run anything. Re-running it is
  idempotent: one daemon, one workspace membership, one backfill.
- `entire brain status` gained an **Onboarding** section: fact-backfill
  progress (`facts: N/M sessions distilled`), whether a backfill process is
  actually alive, the watcher's installed/current/running state, the last
  watcher tick, and which instant-phase components exist.
- `entire brain distill` gained `--newest-first` and `--max-sessions`, so a
  bounded pass can prioritise the sessions whose facts are most likely to
  matter.
- The entity index refresh is one of the components the instant phase reports,
  so `setup` names it alongside sessions, seed, docs and the semantic index and
  `doctor` can print why it failed — instead of the reason going to a stderr
  line that a `--json` run discards.
- `setup` renders progress: one in-place line per phase carrying a spinner, a
  colour-ramped bar where a real count exists (checkpoint export, history
  index, semantic files) and a per-component tick row, phase-coded colours
  (instant, backfill, daemon, done, skipped, failed), and a closing summary
  block with per-phase timings. All of it is gated on the destination stream —
  a pipe, a CI log, a hook and `--json` get plain, byte-stable, ASCII lines
  with no escape sequences, `NO_COLOR` is honoured, and a terminal whose locale
  is not UTF-8 gets an ASCII glyph set.
- `entire brain status --verbose` prints the full report (coverage histograms,
  freshness axes, blind spots, live state). The default report is now short.
- `entire brain doctor` lists the semantic blind spots in full, grouped by
  reason, which is where the short `status` now points for the detail.

### Fixed

- `setup` printed every phase line twice — once bare from the progress update
  and once with a " done" suffix from the same task finishing. A task now emits
  exactly one line per distinct phase, and the final label is printed once.
- `setup` and the refresh it calls painted competing in-place lines on the same
  terminal row from two different streams, so neither erased the other and a
  long line wrapped into a visible duplicate. In-place rendering is now owned
  by one process-wide line: only the innermost task paints, and every live line
  is truncated to the terminal width so it can never wrap.
- The semantic phase's progress flooded and flickered: its label changes on
  every few hundred records and neither the repaint nor the plain-mode line was
  rate limited. Repaints are capped at 10/s and plain-mode labels that differ
  only in their counters are coalesced.
- Stray replacement glyphs ("□") on terminals whose locale is not UTF-8: the
  spinner, marks, bars, em dashes and separators are gated on the locale, with
  an ASCII fallback.
- `entire brain status` printed the same skipped files twice — once as semantic
  partial failures and again as blind spots — one line each, which on a repo
  that vendors JSON corpora meant 88 lines of the same fact. Repeated warnings
  are collapsed to one line per reason, obvious data files are grouped as "N
  data files skipped", and no record is listed twice across sections.

### Changed — token spend

**Read this before upgrading: two code paths that spent nothing now spend.**

`watch --distill` and the session-end hook's distill both constructed their
options in Go, and both left `concurrency` at zero. `runDistill` rejects that
before making a single agent call, so every gated distill either of them ever
attempted failed instantly and silently. Setting the field fixed the bug — and
in doing so turned two dead paths into live, recurring token spend. Nothing
about the gating changed; what changed is that the gates are now reached.

Concretely, after this release:

- an installed watcher calls an agent at most once per `--distill-every`
  (default 24h) **per repo**, on `--model`/`--effort`;
- a wired `SessionEnd` hook distills the session that just ended;
- `setup` additionally runs one detached backfill pass at install time.

What bounds it: `--backfill-budget` sessions per background pass;
`--distill-every` plus each repo's persisted watch cursor (which survives
restarts); the distill cache, so no session is ever distilled twice by any entry
point; and a cross-process distill lock, so two passes over one brain can never
both spend. `entire brain setup --no-backfill --no-daemon` spends nothing at
all, `entire brain setup --uninstall-daemon` removes the watcher, and
`entire brain status` shows what has been done so far.

### Fixed

- **The daemon distilled once, ever.** `setup` installed the watcher with
  `--budget 1`, but `--budget` counts gated agent runs for the life of the
  process and never resets, and the installed unit is a KeepAlive service that
  never exits. One machine therefore distilled exactly once, forever, across
  every repo — while reporting itself healthy. The daemon now relies on
  `--distill-every` plus the per-repo watch cursor, the durable guard that
  bounds spend per repo per window without latching off.
- **`setup` could double-distill its own sessions.** It spawned the detached
  backfill and installed a watcher whose first tick distilled immediately; the
  brain write lock only wraps the flush, so both reached the agent first. A
  try-only distill lock, held for the whole pass, now lets exactly one spend and
  makes the second skip cleanly.
- **Re-running `setup` mid-backfill started a second backfill** over the same
  pending sessions. It now detects the live pass, reports its progress, and
  skips.
- **A bare `setup` distilled the entire corpus.** `--backfill-budget` now
  defaults to 25 sessions per pass (newest first) and reports what the cap did
  and how to lift it; `--backfill-budget 0` is the explicit "whole corpus".
- **Setting up a second repo restarted the daemon.** The machine-wide unit
  embedded the calling repo's log path, so every new repo rendered different
  bytes, which `status` read as drift and "repaired" by unloading and reloading
  the running watcher. The daemon log now lives at a machine-level path and the
  unit is byte-identical regardless of which repo ran setup.
- **Concurrent `setup` runs lost workspace registrations.** The workspace
  manifest was read-modify-written without a lock, so two repos registering at
  once left only one member. All manifest mutations now go through one locked
  path.
- **`status` claimed the session-end hook was wired when it belonged to another
  tool.** Any non-empty `SessionEnd` command satisfied the check. It now
  verifies the command invokes the Entire CLI's hook, reports which command
  matched, and separately reports whether `entire` is on `PATH` — a hook naming
  a binary this machine does not have is worse than no hook.
- **A re-run silently reverted daemon customisations.** "Did the user pass this
  flag?" was answered by comparing values against defaults, which cannot
  distinguish an explicit default from silence. It now reads
  `Flags().Changed`, and `--interval`, `--distill-every`, `--model` and
  `--effort` are remembered per repo alongside the workspace and daemon name.
- **Renaming the daemon left the old one running** under a label no later
  `status` or `--uninstall-daemon` could name. The previous unit is now
  unloaded before the new one is written.
- **Two daemon names could collide on one launchd label.** The label dropped an
  `entire-` prefix, mapping `entire-watch` and `watch` onto the same job and
  plist. Labels now carry a short digest of the full name.
- Systemd units escape `%` in `WorkingDirectory=`, `StandardOutput=`,
  `StandardError=` and `Environment=` (an unescaped `%` is a specifier, so
  `%h` silently expanded to the home directory), and any value containing a
  newline is rejected rather than rendered.

### Security

- The daemon's unit path now honours `ENTIRE_BRAIN_DAEMON_DIR`, so a sandboxed
  or test run cannot install a live launchd agent or systemd unit into a real
  user's directories even when it can see the real `$HOME`.

### Security — 0.3.0 release notes

- **A repository's git hooks were a fifth execution vector, undefended.**
  `git_harden.go` states the model in its own header — "A repository is data,
  not a trust boundary" — and defended four vectors. Git hooks need no config
  keys at all, just an executable file, so they are strictly easier to arm than
  the four that were covered; arbitrary code ran as the user while the tool
  printed `+ healthy`. The security suite could never have caught it because its
  own fixture disarmed hooks before every test. Suppression is
  `core.hooksPath=/dev/null/entire-brain-hooks-disabled`: absolute, because git
  resolves a relative hooksPath against the repository's own worktree, and
  `/dev/null/…` rather than a merely-nonexistent directory, because `/dev/null`
  is a character device so the path is ENOTDIR by construction. Executions per
  invocation went 6→0 (`refresh --agent none`), 3→0 (`refresh --worktree
  --agent none`) and 1→0 (`status`, `status --verbose`, `overview`). (#241)
- **The MCP surface advertised a limit it could not answer.** Every size
  argument declares `"maximum": 10000`; against a real index (48,275 symbols,
  155,298 relations) eight tools hard-failed at their own stated ceiling and
  five more returned unflagged multi-megabyte documents. `brain_impact` built
  33.8 MB and died; `brain_brief` spent 14.3s to return nothing. Responses are
  now bounded to a 128 KiB budget with an explicit truncation marker, using one
  shared row cap so an impact answer cannot come back containing no impact.
  Every default-limit call is byte-identical. (#240)
- Earlier in the cycle: a git-config RCE path (#210), an HTTPS floor (#211), and
  MCP framing and recoverability fixes (#214, #215, #234).

### Fixed — durable memory

- **Facts could vanish while three health surfaces reported them present.**
  Replacing one of five lines in `facts.ndjson` with valid non-fact JSON had
  `status` say 5, `doctor` say 5, and `verify` — whose entire job is fact
  integrity — see 4 and report `0 orphaned`, exit 0. Nothing cross-checked the
  two numbers. With all five replaced, the retrieval note volunteered a false
  explanation: "the answer may genuinely not be in the brain." The cross-check
  now covers `status`, `doctor`, `verify`, `facts map` and the retrieval note,
  keeping four failure modes in their own words — missing, unreadable, lossy,
  stale — and naming which branch's store will not parse. In `unreadable` mode
  it reports "store unreadable", never "0 readable": zero was a measurement
  nobody took. (#242, #239)
- **`privacy purge` deleted facts without rebuilding `sources.facts`**, so a
  sanctioned purge left the manifest overstating — on disk indistinguishable
  from the corruption above. Found while fixing it; without this, the new check
  would have reported every legitimate purge as data loss.

### Fixed — diagnostics

- **`doctor` printed `error` and exited 0**, so it was unusable in CI or an
  agent loop. It now takes `--fail-on {error|warn|none}`, defaulting to `error`,
  with findings scoped so a missing host CLI is reported but does not fail a
  gate about the brain's own store. It also stopped crying wolf: six warnings on
  a pristine brain became two. Three of those could never pass by construction,
  including `memory_reconciliation`, which printed with no reason at all because
  a named string type was read with a bare `.(string)` assertion that failed for
  every value but one. (#239)
- Other surfaces that reported success while wrong: `status` marked a shredded
  semantic index as built; `workspace add /etc/passwd` succeeded; `get` and
  `multi-get` exited 0 on a miss while sibling `show` exited 1; `{}` and
  `schema_version: 0` were accepted as "manifest current"; unparseable MCP lines
  were silently dropped depending on their first character; and degenerate repos
  leaked raw git text including a hardening flag the user never typed.
  (#243, #236, #237, #238)

### Changed — release engineering

- All eight `release-evidence` checks pass against this tag, with the Radar
  tool-contract lane re-measured, not re-pinned (#245). The gate runs at release
  — a `v*` tag or `workflow_dispatch` — rather than on every push to main
  (#202), and the README's examples execute in CI (#203).

### Known — 0.3.0

- Both repositories are private and there is no published binary, so the
  documented `git clone` install cannot work for anyone outside the org. That is
  a visibility decision, not a code fix.
- A repository reached through a symlinked path (macOS `/tmp` → `/private/tmp`)
  can produce a `repo_identity_conflict` between the canonical and pre-upgrade
  alias keys. It fails closed and names both keys, both paths and the remedy;
  normal paths are unaffected.
- The git-hooks fix is reasoned rather than executed on Windows — the ENOTDIR
  guarantee is POSIX-only and degrades there to ordinary non-existence — and its
  tests skip rather than fail on a coarse-timestamp filesystem. The MCP
  truncation bounds the response, not the work: `brain_impact` still builds its
  33 MB before discarding it.

## [0.2.0] - 2026-09-12

First release since `v0.1.0` (2026-07-02), 514 commits later. Cut on the first
`main` that satisfies the release gates end to end: CI green (28/28 on this
tag), every `release-evidence` lane passing, and the four known path/identity
escapes closed. Each defect below was verified by reproducing it on unpatched
`main` first, then proving the fix closes it.

### Security

- **Path guards accepted a bare `..`** — `filepath.Clean("..")` is `".."`,
  neither `"."` nor `"../"`-prefixed, so it fell through both shared guards.
  `brain_delete_project` passed the repo key straight to `os.RemoveAll`: the
  whole plugin data root, every project's brain included. (#204)
- **Skill writes escaped the skills directory**, two ways. `path.Join`
  *collapses* `".."` rather than rejecting it, and the skill name is parsed from
  agent frontmatter — text an untrusted repo reaches. Separately the overwrite
  guard used `os.Stat`, which reports a dangling symlink as absent, so the write
  then created the file the link pointed at. A `SKILL.md` is an
  agent-instruction file. (#96)
- **Repo-key guards were missing** at several store-path sites, and
  `repoKeyFromRemote` could mint a reserved key (`workspaces/...`). (#153)
- **The repo id went unescaped into the hosted brain MCP request path.** That
  request carries a bearer token, so a `/`, `?` or `#` in the id sent the token
  to an endpoint nobody asked for. `publish.go` had escaped its own id since it
  was written; this was the one site that did not. (#205)

### Changed

- `release-evidence` runs at release — a `v*` tag or `workflow_dispatch` —
  rather than on every push to `main`. It pins six source files by content hash,
  so any edit marked the evidence stale; the run that had main red since
  2026-09-07 was tripped by an import-grouping commit, and the lanes had been
  re-recorded eight times since June for the same reason. Nothing was weakened
  (the audits still run with `--fail-on-flags`), and a hole closed: the workflow
  previously had no tag trigger at all, so a release could be published without
  its proof ever being checked. This tag is the first where it ran. (#202)
- Both distill scheduler lanes and the Radar tool-contract lane were re-measured,
  not re-pinned, against this tree, and came back identical to the retained
  workloads: current-repo 206 sessions / 246 chunks, 1.25x gate, 2.9851x; and
  large-repo 2,375 sessions / 2,435 chunks, 1.50x gate, 1.7931x. (#206, #207)
- The README's own examples now execute in CI. Eleven documented commands had no
  test behind them; all eleven are covered, so nothing is announced that is not
  tested. (#203)

### Known — 0.2.0

- The README correction landing in #208 — `refresh --worktree` does not update
  the semantic index, and the "no released product version" line — merged to
  `main` after this tag was cut, so it ships in the next release rather than
  this one.
