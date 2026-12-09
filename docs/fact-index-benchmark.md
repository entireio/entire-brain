# Reproducing fact-index process measurements

`TestFactIndexProcessBenchmark` is an opt-in developer experiment. Normal tests
skip it. It invokes existing `workspace query` commands against independent local
fixtures; it does not contact a model, install a plugin, change a real repository,
or write global memories. The workspace name `enh004-benchmark` is an arbitrary
fixture identifier, not a product feature or an existing user workspace.

Build each comparison executable with the same Go version, build flags and
architecture from the exact source tree being reviewed. Keep those binaries
outside the checkout. Record full revisions and any local patch identity in the
configuration. The runner also records executable SHA-256 digests. Build a
separate executable for a combination with an outstanding retrieval optimization
when testing that integration; preserve the original branch and its executable.

Create an experiment configuration outside the checkout:

```json
{
  "output_dir": "/tmp/brain-fact-index-results",
  "binaries": [
    {"label": "main", "path": "/tmp/brain-main", "revision": "FULL_MAIN_REVISION"},
    {"label": "pr644", "path": "/tmp/brain-pr644", "revision": "FULL_PR_REVISION"},
    {"label": "candidate", "path": "/tmp/brain-candidate", "revision": "BASE_PLUS_REVIEWED_PATCH_HASH", "expect_index": true}
  ],
  "samples": 7,
  "counts": [1000, 10000, 50000],
  "queries": ["checkpoint retry", "4321", "absentzzzz"],
  "exercise_rebuild": true,
  "exercise_corruption": true
}
```

Run only this experiment on an otherwise idle machine, with no concurrent test,
build or benchmark workers:

```sh
ENTIRE_FACT_INDEX_BENCH_CONFIG=/tmp/brain-fact-index-config.json \
  go test ./internal/cli -run '^TestFactIndexProcessBenchmark$' \
  -count=1 -parallel=1 -timeout=30m -v
```

Use an empty output directory for every experiment. The runner refuses a
nonempty destination and destinations lexically inside the current checkout.
It retains canonical fixtures and isolated HOME, XDG, plugin configuration,
data, state, cache, temporary and file-backed authentication paths per binary.
Inherited Git selectors and Entire/XDG overrides are removed. Child commands set
the existing no-egress and no-global-facts controls. No shell evaluates queries.

The synthetic corpus contains distinct component statements with fixed dates,
IDs and taxonomy paths. It is a scaling fixture, not usage telemetry. The broad,
numeric and missing queries exercise different posting cardinalities. Empty
queries are excluded because the workspace command rejects them. Test ranking,
filtering, Unicode, cancellation and concurrency with the correctness tests;
timing an invalid request is not a retrieval performance measurement.

## Optional public import workload

The optional public workload uses observations and original questions from
[LoCoMo at revision 3eb6f2c585f5e1699204e3c3bdf7adc5c28cb376](https://github.com/snap-research/locomo/tree/3eb6f2c585f5e1699204e3c3bdf7adc5c28cb376).
Its [license is CC BY-NC 4.0](https://github.com/snap-research/locomo/blob/3eb6f2c585f5e1699204e3c3bdf7adc5c28cb376/LICENSE).
Keep the downloaded data, adapted export and imported canonical store outside
the patch. The benchmark does not download or redistribute the dataset.

For a deterministic adapter of `data/locomo10.json`, iterate conversations,
their `observation` sessions, people and observation entries in source order.
For each entry, create a Mem0-shaped result with `memory` equal to `entry[0]`,
`categories` equal to `["memory"]`, and `id` equal to
`locomo:<sample_id>:<session_observation_key>:<person>:<zero_based_entry_index>`.
Derive both `created_at` and `updated_at` from the corresponding conversation
`session_N_date_time`, parsed as `3:04 PM on 2 January, 2006`; pin UTC because
the source does not supply a timezone. Wrap the results in `{"results":[...]}`.
Use the existing importer in a disposable initialized repository with isolated
plugin/configuration/authentication directories:

```sh
/absolute/brain-main memories import --source mem0 \
  --file /absolute/locomo-mem0-shape.json --json
```

This is an explicit adapter into the supported importer, not a captured Mem0
export. Importing all ten conversations yields 2,541 distinct retained facts.
Combining those observations in one corpus models offline migration and
retrieval validation. It does not demonstrate one customer's production usage.
The original dataset contains 1,986 questions, making repeated retrieval an
explicit workload rather than arbitrary repeated text.

Add the imported `facts/store.json` and fixed public questions to the config:

```json
{
  "public_store": "/absolute/isolated-import/facts/store.json",
  "public_queries": [
    "When did Caroline go to the LGBTQ support group?",
    "When did John have a party with veterans?",
    "What did Nate share a photo of when mentioning unwinding at home?",
    "Why does Tim like Aragorn from Lord of the Rings?",
    "What happened to James's kitten during the recent visit to the clinic?",
    "Which two significant life events occur in Evan's life in December 2023 with his partner?"
  ]
}
```

These six questions are selected at indices `floor(i * 1986 / 6)`, for
`i = 0..5`, from the source-order question list. Preserve the source/version,
adapter description, source file hashes and imported count alongside results.
The harness loads the canonical store through `factstore.Load` and seeds each
isolated fixture with `factstore.Write`, retaining full records and IDs. It does
not create copies of observations to inflate corpus size. The workspace member
is deliberately assigned the same isolated fixture identity for every binary.
An explicit empty `counts` array runs only the public corpus.

## Reading the evidence

`environment.json` records the configuration, platform, Go version and binary
digests. Each corpus description records its count, canonical byte size, queries
and fixture directories. `measurements.jsonl` retains every sample, command,
wall time, peak RSS, stdout SHA-256, cache byte count, and cache file size,
timestamp and digest. Every command's complete stdout and stderr is retained.
`summary.json` groups measurements by corpus, binary, phase and query, reporting
sample count, median/range wall time, maximum observed RSS and cache bytes.
Seven samples support a small local comparison; they do not establish a stable
tail percentile or a platform-independent performance guarantee.

Each measurement runs a new CLI process. The wall clock surrounds only
`/usr/bin/time` and its child; it excludes Go test startup, fixture preparation,
canonical writing and inventory hashing. Peak RSS comes from Darwin
`/usr/bin/time -l` in bytes or Linux `-v` in KiB converted to bytes. It is process
resident memory, not Go allocations. The wrapper adds the same small startup
cost to all binaries. Cache inspection occurs after timing and warms filesystem
pages; these are warm-host measurements, not cold-disk tests.

The phases have distinct meanings:

- `first_build`: seven serial samples, removing only the harness-created cache
  before each command. Baselines without this cache still run the same command.
  This measures initial query cost including any required index publication.
- `warm`: seven rounds of all queries, rotating binary and corpus order. Full
  stdout must match byte for byte across binaries and samples for each query.
  Unchanged cache digests and timestamps support persistence across processes.
  They alone do not prove tokenization was avoided; use the separate poisoned
  tokenizer control for that claim.
- `canonical_write`: seven timed calls to the ordinary `factstore.Write` API
  with the unchanged canonical payload. This isolates canonical write cost in
  the current test binary. It is not a subprocess measurement or an independent
  measurement of each binary's writer. There is no RSS value for this phase.
- `source_changed`: append a unique term to one record through the canonical
  writer, then measure the next fresh query, including invalidation/rebuild cost.
  `changed_record_visible` then queries the unique term and requires it in the
  returned payload. Outputs must agree across binaries after the same edit.
- `corruption_recovery`: overwrite disposable `.lex` files and run a new
  query. Results must equal the other changed-source outputs. Binaries with no
  lexical cache serve as controls; they have no corruption injected. Correctness
  tests separately cover unreadable paths, locks, concurrent writers, symlinks,
  cancellation and source-storage errors.

Report latency, peak RSS, cache size, build/rebuild cost and canonical write
cost together. Compute incremental comparisons against both current main and
the retained optimization baseline. An index can improve repeated retrieval
while adding memory, disk and first-query cost. Source decoding remains part
of every indexed request; this experiment does not claim otherwise. Retain raw
samples and failures instead of discarding slower or mismatching measurements.

`expect_index: true` makes absent cache files, modified warm-cache files, and
unchanged cache identity after a canonical edit fail the experiment. Do not set
it for a scanner-only baseline. The original optional public store's SHA-256 is
recorded before fixture creation and checked again when the experiment exits.
Only copied fixture stores receive the deliberate canonical edit.

The runtime uses scanning for less than 64 KiB of selected fact text or when
selection excludes more than a quarter of source text. The measured small-store
crossover was between 256 and 512 synthetic records; branch-selection probes on
the public corpus also exposed the cost of verifying mostly unselected data.
Run tiny-store comparisons separately with `expect_index: false`, and verify
that their cache inventories remain empty. Set `"branch": "selected", "selected_percent": 50` in a separate config to stamp
half the fixture records with that branch and query only that selection. Use
10 and1 percent for stronger filtering, and100 percent as the matched full-selection
control. Fixture records are copied before branch changes; the public source is
untouched. Set `expect_index: false` for strong-filter scanner cases and verify
zero cache bytes in their measurements.

## Go allocation and CPU phases

These phase benchmarks deliberately force the index, including for tiny inputs,
to expose its crossover costs. Full CLI measurements include the runtime policy.

The separate phase benchmarks report Go `B/op` and `allocs/op`; those are
cumulative allocated bytes and allocation events, not live memory or peak RSS:

```sh
ENTIRE_FACT_INDEX_BENCH_PUBLIC_STORE=/absolute/import/facts/store.json \
  go test ./internal/cli -run '^$' -bench '^BenchmarkFactIndexPhases$' \
  -benchmem -benchtime=1s -count=5 -timeout=30m
```

Synthetic phase fixtures contain 44, 1,000, 10,000 and 50,000 facts. Select
`^BenchmarkFactIndexPhases/public-import/` to run only the optional public
corpus. The phase names distinguish canonical loading, lexical signatures,
packed artifact building, warm index read/revision verification, scanner ranking,
indexed ranking, and query-posting reads. `indexed_rank` reads the artifact anew
on every iteration; it includes revision verification and preparation,
and excludes canonical loading just as `scan_rank` does. The process experiment
includes both costs. `postings` retains prepared bytes solely to isolate posting decoding. Empty query index 3 is a ranker listing operation, separate from
the workspace command's rejection of empty input. Fixed time and full output
equality are checked before ranking measurements.

`index_build` prepares the source revision and record signatures outside timing,
then prepares and seals fresh packed bytes on every
iteration. It includes tokenization, exact posting creation and the checksum.
It excludes revision preparation, filesystem publication and query-side validation, which remain included in process `first_build` measurements. An
overlay comparing two builder implementations must keep every other source
file and benchmark argument identical.

Capture separate profiles per phase, for example:

```sh
ENTIRE_FACT_INDEX_BENCH_PUBLIC_STORE=/absolute/import/facts/store.json \
  go test ./internal/cli -run '^$' \
  -bench '^BenchmarkFactIndexPhases/public-import/query-0/indexed_rank$' \
  -benchmem -benchtime=5s -count=1 \
  -o /tmp/fact-index-profile.test \
  -cpuprofile=/tmp/fact-index.cpu -memprofile=/tmp/fact-index.alloc
go tool pprof -top /tmp/fact-index.cpu
go tool pprof -alloc_space -top /tmp/fact-index.alloc
```

Change the final benchmark path to `scan_rank` for the scanner profile. Profiles
include some fixture/setup work outside the timed benchmark loop; interpret
their stacks alongside timed phase results. Do not run profiling or phase
benchmarks concurrently with the process latency experiment.


## Proving reuse across CLI processes

Run the opt-in proof separately, with the source checkout and Go toolchain available:

```sh
ENTIRE_FACT_INDEX_REUSE_PROOF=1 go test ./internal/cli \
  -run '^TestFactIndexReuseAcrossCLIProcesses$' -count=1 -parallel=1 -timeout=15m -v
```

It builds normal and poisoned CLI binaries in disposable test directories. The
poisoned binary panics whenever document tokenization runs. A cold query must
trip that poison. After a normal process creates the cache, a new poisoned
process must return identical output without changing the cache. A metadata-only kind change must expose the new heading while keeping preparation
reusable. A canonical retraction must remove the payload from subsequent results;
a lexical edit must invalidate preparation and trip the poison again. This test makes no model
calls and does not install either binary.

## Removing the disposable cache

Fact retrieval can write derived preparation under the resolved plugin cache
in `fact-lexical-v2`. Canonical memory storage and its writer are unchanged.
With Brain processes stopped, deleting that namespace is safe; an eligible query
rebuilds it. Do not delete canonical `facts/store.json` or legacy fact sources.
The cache is unnecessary in backups. Missing, damaged, unavailable or busy cache
paths fall back to scanning current canonical records. Canonical read failures
and cancellation keep their existing error behavior.

The derived artifact is atomically published but does not require a durability
flush. Losing it after power loss is safe: a missing or damaged artifact is
rejected and rebuilt from current canonical facts. Canonical fact writes retain
their existing durability guarantees. Process interruption still cannot publish
a partially written artifact.
