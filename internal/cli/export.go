package cli

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	clibase "github.com/entireio/entire-brain/internal/cli/internal/base"
	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
	"github.com/spf13/cobra"
)

const (
	defaultExportDir = ""
	// Unlimited by default: the brain's value is recovering old decisions, and a
	// cap silently truncates exactly the history that makes it useful. 0 means
	// all; --checkpoint-limit stays available for callers who want a bound.
	defaultCheckpointLimit = 0
	// routedCheckpointListUnlimited is how "no cap" is spelled to the host CLI,
	// which has no sentinel for it: --limit defaults to 100 and must be
	// positive. Measured against the host: --limit 0 and -1 are rejected,
	// while both math.MaxInt32 and math.MaxInt return the whole catalog.
	// int32's maximum is the smaller of the two that still sits far beyond any
	// real catalog, so it does not depend on the host's int being 64-bit.
	routedCheckpointListUnlimited = math.MaxInt32
	exportReadmeFileName          = "README.md"
	exportBranchesDirectory       = "branches"
	exportUnknownDirectory        = "unknown"

	exportScopeAll    = "all"
	exportScopeBranch = "branch"

	v1MainRef           = "refs/heads/entire/checkpoints/v1"
	v1OriginRef         = "refs/remotes/origin/entire/checkpoints/v1"
	v1RemoteFetchRef    = "refs/heads/entire/checkpoints/v1"
	v1RemoteRef         = v1RemoteFetchRef
	checkpointRefPrefix = "refs/entire/checkpoints/"

	checkpointBackendGitBranch = "git-branch"
	checkpointBackendGitRefs   = "git-refs"
	checkpointPrimaryEnv       = "ENTIRE_CHECKPOINTS_PRIMARY"
	checkpointMirrorsEnv       = "ENTIRE_CHECKPOINTS_MIRRORS"
	gitNoLazyFetchEnv          = "GIT_NO_LAZY_FETCH"

	// checkpointSyncRemotesFileName is the CLI's captured checkpoint-sync
	// election, written into the git common dir by a past push
	// (cmd/entire/cli/strategy/checkpoint_sync_capture.go).
	checkpointSyncRemotesFileName = "entire-checkpoint-sync-remotes.json"

	checkpointRemoteProviderGitHub = "github"
	checkpointRemoteBlobFilter     = "blob:limit=128k"

	checkpointStorageV1 = 1

	v1TranscriptFileName = "full.jsonl"
	// v1CompactTranscriptFileName is the normalized transcript the CLI writes
	// into the session directory next to full.jsonl, pointed at by the root
	// summary's sessions[].compact_transcript.
	v1CompactTranscriptFileName = "transcript.jsonl"

	gitLogRecordSeparator = "\x1e"
	gitLogFieldSeparator  = "\x00"
)

type exportCommandOptions struct {
	outputDir       string
	outputExplicit  bool
	checkpointLimit int
	entireBinary    string
	rawTranscript   bool
	scope           string
	historyIndex    bool
	debug           bool
	progress        func(exportProgress)
	// Run the refresh mirror before releasing the export lock. No later
	// export can replace the catalog that confirmed these deletions.
	onCompleteInventory func(brainDir string, deletedIDs map[string]bool)
	// Unattended exports index only local checkpoints. They never wait for
	// another writer, sweep cached transcripts, or confirm deletions.
	unattended bool
}

type exportProgress struct {
	Status            string
	Current           int
	Total             int
	Unit              string
	CurrentCheckpoint int
	TotalCheckpoints  int
	Sessions          int
}

func newExportCommand(opts Options) *cobra.Command {
	exportOpts := exportCommandOptions{
		outputDir:       defaultExportDir,
		checkpointLimit: defaultCheckpointLimit,
		entireBinary:    "entire",
		scope:           exportScopeAll,
	}

	cmd := &cobra.Command{
		Use:   "sessions",
		Short: "Export latest known transcript for each Entire session",
		Long: `Export writes an agent-reviewable snapshot of Entire session history.

The persistent brain records session metadata and reads transcripts from local
Git checkpoint refs on demand. --output writes a standalone bundle containing
one transcript file per session. The newest checkpoint for each session wins.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runExport(cmd.Context(), cmd, opts, exportOpts)
		},
	}

	cmd.Flags().StringVarP(&exportOpts.outputDir, "output", "o", defaultExportDir, "Output directory for the export (default: plugin data brain directory)")
	cmd.Flags().IntVar(&exportOpts.checkpointLimit, "checkpoint-limit", defaultCheckpointLimit, "Maximum checkpoints to inspect (0 means all)")
	cmd.Flags().StringVar(&exportOpts.entireBinary, "entire-binary", "entire", "Entire CLI binary to invoke")
	cmd.Flags().BoolVar(&exportOpts.rawTranscript, "raw", false, "Export raw agent transcripts instead of normalized compact transcripts")
	cmd.Flags().StringVar(&exportOpts.scope, "scope", exportScopeAll, "Checkpoint discovery scope: all or branch")
	cmd.Flags().BoolVar(&exportOpts.historyIndex, "history-index", false, "Build a decision/rationale index from exported sessions")
	cmd.Flags().BoolVar(&exportOpts.debug, "debug", false, "Show diagnostic warnings for successful fallbacks")

	return cmd
}

func runExport(ctx context.Context, cmd *cobra.Command, opts Options, exportOpts exportCommandOptions) error {
	if exportOpts.checkpointLimit < 0 {
		return errors.New("--checkpoint-limit must be greater than or equal to zero")
	}
	outputExplicit := exportOpts.outputExplicit || cmd.Flags().Changed("output")
	if outputExplicit && strings.TrimSpace(exportOpts.outputDir) == "" {
		return errors.New("--output must not be empty")
	}
	if strings.TrimSpace(exportOpts.entireBinary) == "" {
		return errors.New("--entire-binary must not be empty")
	}
	if exportOpts.scope != exportScopeAll && exportOpts.scope != exportScopeBranch {
		return errors.New("--scope must be either all or branch")
	}

	repoDir, err := exportRepoDir(opts.Env)
	if err != nil {
		return err
	}
	if outputExplicit {
		if _, err := validateExportDirAvailable(exportOpts.outputDir); err != nil {
			return err
		}
		return runExportPass(ctx, cmd, opts, exportOpts, repoDir, outputExplicit)
	}
	storage, err := repoStoragePaths(ctx, opts.Runner, opts.Env, repoDir)
	if err != nil {
		return err
	}
	wait := exportPassLockWait
	if exportOpts.unattended {
		wait = 0
	}
	return brainstore.WithExportPassLock(ctx, storage.BrainDir, wait, func() {
		if wait <= 0 {
			reportExportStatus(exportOpts.progress, "another session export is running; skipped this one")
		} else if exportOpts.progress != nil {
			reportExportStatus(exportOpts.progress, exportWaitStatus)
		} else {
			fmt.Fprintln(cmd.ErrOrStderr(), exportWaitStatus)
		}
	}, func() error {
		return runExportPass(ctx, cmd, opts, exportOpts, repoDir, outputExplicit)
	})
}

const exportWaitStatus = "waiting for another session export to finish"

// exportPassLockWait is how long an export someone asked for waits for a
// running one before it gives up.
var exportPassLockWait = 10 * time.Minute

func runExportPass(ctx context.Context, cmd *cobra.Command, opts Options, exportOpts exportCommandOptions, repoDir string, outputExplicit bool) error {
	var err error
	var warnings []string
	var selected map[string]selectedSession
	var checkpointsScanned int
	var snapshot *checkpointSnapshot
	var deletedIDs map[string]bool
	if !exportOpts.unattended && exportOpts.onCompleteInventory != nil {
		// Snapshot deletion evidence before discovery, while holding the pass lock.
		deletedIDs = deletedCheckpointIDs(ctx, opts.Runner, repoDir)
	}
	// catalogProvenEmpty records that the local enumeration completed and found
	// no checkpoints at all, as opposed to failing to read them.
	var catalogProvenEmpty bool

	reportExportStatus(exportOpts.progress, "detecting default branch")
	defaultBranch, defaultBranchWarnings := detectDefaultBranch(ctx, opts.Runner, repoDir)
	warnings = append(warnings, defaultBranchWarnings...)
	reportExportStatus(exportOpts.progress, "mapping checkpoint branches")
	localOnly := exportOpts.unattended || clibase.BrainNoEgressMode()
	branchDestinations, branchDestinationWarnings := buildCheckpointBranchDestinations(ctx, opts.Runner, repoDir, defaultBranch, localOnly)
	warnings = append(warnings, branchDestinationWarnings...)
	reportExportStatus(exportOpts.progress, "reading checkpoint authors")
	authorIndex, authorWarnings := buildCheckpointAuthorIndex(ctx, opts.Runner, repoDir, localOnly)
	warnings = append(warnings, authorWarnings...)

	// The persistent brain caches checkpoint metadata blobs by git object id so
	// repeated refreshes do not re-run `git cat-file` over the whole history.
	// An explicit --output target writes a throwaway brain, so caching is skipped.
	var metadataCache *checkpointMetadataCache
	var metadataCachePath string
	var metadataCacheBrainDir string
	if !outputExplicit {
		if storage, storageErr := repoStoragePaths(ctx, opts.Runner, opts.Env, repoDir); storageErr == nil {
			metadataCacheBrainDir = storage.BrainDir
			metadataCachePath = filepath.Join(storage.BrainDir, filepath.FromSlash(checkpointMetadataCachePath))
			metadataCache = loadCheckpointMetadataCache(metadataCachePath)
		}
	}

	if exportOpts.unattended && (outputExplicit || exportOpts.scope != exportScopeAll || exportOpts.checkpointLimit != 0) {
		return errors.New("background indexing requires an unlimited local session export")
	}
	if exportOpts.scope == exportScopeAll {
		var loadedSnapshot *checkpointSnapshot
		var snapshotWarnings []string
		var snapshotErr error
		if exportOpts.unattended {
			loadedSnapshot, snapshotWarnings, snapshotErr = loadLocalCheckpointSnapshotLocalOnly(ctx, opts.Runner, repoDir, exportOpts.rawTranscript, branchDestinations, metadataCache)
		} else {
			loadedSnapshot, snapshotWarnings, snapshotErr = loadConfiguredCheckpointSnapshot(ctx, opts.Runner, repoDir, exportOpts.rawTranscript, exportOpts.checkpointLimit, branchDestinations, exportOpts.progress, metadataCache)
		}
		warnings = append(warnings, snapshotWarnings...)
		if snapshotErr == nil {
			snapshot = loadedSnapshot
			defer snapshot.Cleanup()
			selected = loadedSnapshot.Selected
			checkpointsScanned = loadedSnapshot.CheckpointCount
			reportExportProgress(exportOpts.progress, checkpointsScanned, checkpointsScanned, len(selected))
			if metadataCachePath != "" && metadataCacheBrainDir != "" {
				_ = brainstore.WithBrainWriteLockContext(ctx, metadataCacheBrainDir, func() error {
					saveCheckpointMetadataCache(metadataCachePath, metadataCache)
					return nil
				})
			}
		} else if errors.Is(snapshotErr, errCheckpointCatalogEmpty) {
			catalogProvenEmpty = true
		} else if exportOpts.unattended {
			// If the local refs list checkpoints but none can be read,
			// preserve the old index and withhold its memories. A failure
			// to list refs says nothing about individual sources.
			if !errors.Is(snapshotErr, errLocalCheckpointsUnreadable) {
				return snapshotErr
			}
			selected = map[string]selectedSession{}
		} else if !errors.Is(snapshotErr, errCheckpointSnapshotUnavailable) {
			warnings = append(warnings, "direct checkpoint export unavailable: "+snapshotErr.Error())
		}
	}

	// An empty local catalog is sufficient for a local pass. A manual
	// export with network access still needs to check remote membership.
	if selected == nil && catalogProvenEmpty && localOnly {
		// A repository between `entire enable` and its first finished agent
		// session. Exporting zero sessions is the correct answer here. The
		// empty-export refusal below still protects a brain that already holds
		// sessions.
		warnings = append(warnings, errCheckpointCatalogEmpty.Error())
		selected = map[string]selectedSession{}
	}
	// carriedUnavailable are published sessions the record of unreadable
	// checkpoints still ties to a checkpoint; routedDiscovery says whether the record of those
	// checkpoints is this export's to keep.
	var carriedUnavailable []bmanifest.UnavailableSession
	// transcriptUnavailable are the sessions this export publishes only as
	// unavailable for want of transcript bytes, by the checkpoint that names
	// them, so the record can still tie them to it if it turns unreadable.
	transcriptUnavailable := map[string][]bmanifest.UnavailableSession{}
	var unreadable *unreadableCheckpointState
	routedDiscovery := selected == nil
	// Only a list of the whole catalog can show that a recorded checkpoint
	// is gone; a branch-scoped or limited export must leave the record alone.
	completeInventory := !exportOpts.unattended && exportOpts.scope == exportScopeAll && exportOpts.checkpointLimit == 0 &&
		(routedDiscovery || !hasCheckpointScopeIncompleteWarning(warnings))
	if selected == nil {
		if exportOpts.unattended {
			return errCheckpointSnapshotUnavailable
		}
		if clibase.BrainNoEgressMode() {
			if exportOpts.scope == exportScopeBranch {
				return errors.New("no_egress: branch-scoped checkpoint visibility requires routed discovery; refusing a false-empty export — unset " + clibase.NoEgressToggleName() + " to allow it")
			}
			return errors.New("no_egress: a complete readable local checkpoint catalog could not be established; refusing routed checkpoint discovery — unset " + clibase.NoEgressToggleName() + " to allow it")
		}
		checkpoints, discoverWarnings, err := discoverCheckpoints(ctx, opts.Runner, repoDir, exportOpts.entireBinary, exportOpts.scope, exportOpts.checkpointLimit)
		if err != nil {
			return err
		}
		warnings = append(warnings, discoverWarnings...)
		checkpointsScanned = len(checkpoints)
		// A list Entire could not finish, or the local refs standing in for
		// it, is not the whole catalog either.
		if hasCheckpointScopeIncompleteWarning(discoverWarnings) {
			completeInventory = false
		}

		// Discovery has settled membership. The metadata for the checkpoints
		// whose bytes are already here does not need a child process each, so
		// read the local store once and ask Entire only about the remainder.
		// A failure here is not fatal: it only means every checkpoint is asked
		// about, which is what happened before this existed.
		var localMetadata *localCheckpointMetadata
		if localSnapshot, localSnapshotWarnings, localErr := loadLocalCheckpointSnapshotLocalOnly(ctx, opts.Runner, repoDir, exportOpts.rawTranscript, branchDestinations, metadataCache); localErr == nil {
			var localWarnings []string
			localMetadata, localWarnings = newLocalCheckpointMetadata(localSnapshot, checkpoints)
			if localMetadata != nil {
				// Only when the shortcut is actually used. These are the
				// snapshot's own diagnostics — sessions it skipped for absent
				// transcript bytes, metadata it could not parse — and once its
				// reading stands in for a detail read, those skips are part of
				// what this export did. Dropping them would hide them, exactly
				// as the direct snapshot path above does not.
				warnings = append(warnings, localSnapshotWarnings...)
			}
			warnings = append(warnings, localWarnings...)
			// Deliberately not kept as THE snapshot. That variable decides
			// the manifest's transcript mode and which transcript writer a
			// standalone --output bundle uses, and this shortcut is about
			// metadata only. The write phase below loads its own snapshot as
			// it always did; one extra 3.6s read is nothing against the hours
			// of child processes this removes.
			localSnapshot.Cleanup()
		}

		// Only a persistent brain keeps the record of unreadable checkpoints;
		// a one-shot --output export neither reads nor writes it.
		if !outputExplicit {
			if storage, storageErr := repoStoragePaths(ctx, opts.Runner, opts.Env, repoDir); storageErr == nil {
				unreadable = loadUnreadableCheckpointState(storage.BrainDir, completeInventory)
			}
		}

		breaker := newCheckpointDetailBreaker()
		routedSelected, routedWarnings, metadataComplete, failures, selectErr := selectRoutedCheckpointSessionsReporting(ctx, opts.Runner, repoDir, exportOpts.entireBinary, checkpoints, branchDestinations, exportOpts.progress, localMetadata, breaker)
		warnings = append(warnings, routedWarnings...)
		// The record is the only place a skipped checkpoint's published
		// sessions are kept by checkpoint. Publishing them as unavailable
		// without it would leave the next export unable to find them, and
		// their facts would read as deleted.
		if saveErr := unreadable.save(ctx, checkpoints, failures, opts.Now().UTC()); saveErr != nil {
			return fmt.Errorf("%s: could not record unreadable checkpoints, so the persistent brain is unchanged: %w", checkpointScopeIncompleteCode, saveErr)
		}
		// A credential denial stopped the pass, so whatever else it reports
		// is a consequence; name the cause.
		if !outputExplicit && breaker.authDenied() {
			return routedAuthRefusal(routedWarnings)
		}
		onlyUnreadable := errors.Is(selectErr, errCheckpointsUnreadable)
		if selectErr != nil && (!onlyUnreadable || outputExplicit) {
			return selectErr
		}
		retryable := !allCheckpointFailuresUnreadable(failures) && len(failures) > 0
		// An incomplete catalog cannot replace durable history: even skipping
		// cleanup would hide retained sessions from the manifest and index.
		// Explicit one-shot exports may still publish the readable subset.
		//
		// Publish the readable subset for known checkpoint failures. Keep
		// the affected sessions as unavailable until their sources return.
		if !outputExplicit && (retryable || !metadataComplete) {
			return routedMetadataRefusal(breaker.opened(), routedWarnings)
		}
		if ids := unreadable.ids(); !outputExplicit && len(ids) > 0 {
			if len(routedSelected) == 0 {
				return fmt.Errorf("%w: %s: none of the %d checkpoints Entire listed could be read, so the persistent brain is unchanged; see why with `%s checkpoint explain %s`", errCheckpointsUnreadable, checkpointScopeIncompleteCode, len(ids), entireBinaryName, ids[0])
			}
			held := unreadable.skippedSessions()
			warnings = append(warnings, fmt.Sprintf("skipped %d %s Entire could not read; %d published %s from them stay listed as unavailable", len(ids), plural(len(ids), "checkpoint"), len(held), plural(len(held), "session")))
		}
		if !outputExplicit {
			carriedUnavailable = unreadable.unavailableSessions()
		}
		selected = routedSelected
	}

	manifest := exportManifest{
		SchemaVersion:      1,
		GeneratedAt:        opts.Now().UTC(),
		RepoRoot:           repoDir,
		EntireCLIVersion:   opts.Env.CLIVersion,
		DefaultBranch:      defaultBranch,
		TranscriptMode:     actualTranscriptMode(exportOpts.rawTranscript, snapshot),
		Scope:              exportOpts.scope,
		CheckpointLimit:    exportOpts.checkpointLimit,
		CheckpointsScanned: checkpointsScanned,
		Warnings:           warnings,
	}

	sessions := flattenSessions(selected)
	applySessionAuthors(sessions, authorIndex)
	branchDirs := buildBranchDirectories(sessions, defaultBranch)
	outputDir := exportOpts.outputDir
	persistentBrain := !outputExplicit
	var cursorFile string
	var repoKey string
	if persistentBrain {
		storage, err := repoStoragePaths(ctx, opts.Runner, opts.Env, repoDir)
		if err != nil {
			return err
		}
		repoKey = storage.Key
		outputDir = storage.BrainDir
		cursorFile = storage.HeadPath

		if exportOpts.unattended {
			// The local inventory establishes which sessions we can serve,
			// never which checkpoints were deleted. Keep missing identities
			// even if a previous partial export omitted them.
			previous, err := bmanifest.Load(outputDir)
			if err != nil {
				return err
			}
			carriedUnavailable = localUnavailableSessions(outputDir, previous, sessions, transcriptUnavailable)
			if len(sessions) == 0 && len(previous.Sessions) > 0 {
				// Retain the last index, but hold memories until a local read
				// or an explicit refresh confirms their sources again.
				return brainstore.WithBrainWriteLockContext(ctx, outputDir, func() error {
					return recordTranscriptUnavailableLocked(outputDir, transcriptUnavailable, false, opts.Now().UTC())
				})
			}
		}

		// An export that discovers nothing is ambiguous: the repository may
		// genuinely have no checkpoints yet, or the source may have become
		// unreachable (ref not fetched into a fresh clone, checkpoint remote
		// down, wrong branch checked out). Those look identical here, and the
		// write phase below treats every transcript already on disk as stale,
		// so continuing would erase an entire indexed corpus and republish an
		// empty history index. Refuse instead: a loud failure is recoverable,
		// a silently emptied brain is not. A repository with no exported
		// sessions yet has nothing to lose and still proceeds.
		if !exportOpts.unattended && len(sessions) == 0 {
			if existing, err := bmanifest.Load(outputDir); err == nil && existing != nil && len(existing.Sessions) > 0 {
				return errors.New(emptyExportRefusalMessage(len(existing.Sessions)))
			}
		}
	}

	// rawWarningTotal is every warning this export produced, before the reader-facing filter.
	// The printed count must come from here, not from the filtered list.
	var rawWarningTotal int
	if persistentBrain {
		// Discovery controls membership; it does not establish where bytes live.
		// Routed and branch-scoped catalogs may already be fully available locally.
		if snapshot == nil && len(sessions) > 0 {
			local, _, err := loadLocalCheckpointSnapshotLocalOnly(ctx, opts.Runner, repoDir, exportOpts.rawTranscript, branchDestinations, metadataCache)
			if err != nil {
				return fmt.Errorf("persistent transcript storage requires local checkpoint refs; sync checkpoints and retry, or use --output for a standalone bundle: %w", err)
			}
			defer local.Cleanup()
			snapshot = local
			manifest.TranscriptMode = actualTranscriptMode(exportOpts.rawTranscript, local)
		}
		if len(sessions) > 0 {
			// Sessions are partitioned rather than refused on the first miss.
			// A manual-commit checkpoint names a commit on a feature branch,
			// and deleting that branch destroys the commit, so on a
			// squash-merging repository such a checkpoint names bytes that
			// exist nowhere: no fetch recovers them, so refusing preserved
			// nothing and additionally discarded every available session.
			//
			// Refusing when NOTHING is servable is kept: that is the
			// source-went-unreadable case, where republishing would erase an
			// indexed corpus.
			//
			// Strict mirror: a dropped session's cached transcript is NOT
			// retained; the sweep removes it as a stale export. The brain only
			// serves what the checkpoint refs can back.
			usable, unavailable, validateErr := partitionExportTranscripts(ctx, opts.Runner, snapshot, sessions, manifest.TranscriptMode, exportOpts.unattended)
			if validateErr != nil {
				return validateErr
			}
			if len(unavailable) > 0 {
				warnings = append(warnings, fmt.Sprintf("skipped %d session(s) whose transcript bytes are not available locally; the first was: %v", len(unavailable), unavailable[0]))
				// Record the dropped identities: they are still checkpoint-
				// catalog members, so the mirror must not treat their derived
				// facts as deleted.
				type sessionKey struct {
					id, branch, checkpoint string
					index                  int
				}
				usableKeys := make(map[sessionKey]struct{}, len(usable))
				for _, session := range usable {
					usableKeys[sessionKey{session.SessionID, session.Branch, session.LatestCheckpoint, session.SessionIndex}] = struct{}{}
				}
				seenUnavailable := map[bmanifest.UnavailableSession]bool{}
				for _, session := range sessions {
					if _, ok := usableKeys[sessionKey{session.SessionID, session.Branch, session.LatestCheckpoint, session.SessionIndex}]; ok {
						continue
					}
					entry := bmanifest.UnavailableSession{SessionID: session.SessionID, Branch: session.Branch}
					transcriptUnavailable[session.LatestCheckpoint] = append(transcriptUnavailable[session.LatestCheckpoint], entry)
					if !seenUnavailable[entry] {
						seenUnavailable[entry] = true
						manifest.UnavailableSessions = append(manifest.UnavailableSessions, entry)
					}
				}
				if unavailableSessionsAreFatal(len(usable), len(unavailable)) {
					// Keep the old index, but do not let that stale snapshot
					// authorize reads or uploads of the missing transcripts.
					if err := brainstore.WithBrainWriteLockContext(ctx, outputDir, func() error {
						return recordTranscriptUnavailableLocked(outputDir, transcriptUnavailable, false, opts.Now().UTC())
					}); err != nil {
						return errors.Join(unavailable[0], err)
					}
					if exportOpts.unattended {
						return nil
					}
					return unavailable[0]
				}
				sessions = usable
				manifest.Sessions = sessions
				branchDirs = buildBranchDirectories(sessions, defaultBranch)
			}
		}
		// Store the shared Git directory while this worktree still exists. It
		// remains usable for local object reads after linked worktree removal.
		if data, _, err := runCheckpointGitWithPolicy(ctx, opts.Runner, repoDir, true, "rev-parse", "--git-common-dir"); err == nil {
			common := strings.TrimSpace(string(data))
			if common != "" {
				if !filepath.IsAbs(common) {
					common = filepath.Join(repoDir, common)
				}
				manifest.CheckpointGitDir = filepath.Clean(common)
			}
		}
		settings, _ := readEntireSettings(repoDir)
		manifest.CheckpointPrimary, _, err = configuredCheckpointPrimary(repoDir, settings)
		if err != nil {
			return err
		}
		var migration *historySessionInventory
		if !exportOpts.unattended {
			migration, err = planTranscriptCacheSweep(ctx, opts.Runner, outputDir, repoDir)
			if err != nil {
				return err
			}
			if migration != nil {
				defer migration.Close()
			}
		}
		served := servedSessionIDs(sessions)
		if len(carriedUnavailable) > 0 {
			carriedUnavailable = slices.DeleteFunc(carriedUnavailable, func(entry bmanifest.UnavailableSession) bool {
				return served[entry.SessionID]
			})
			manifest.UnavailableSessions = mergeUnavailableSessions(manifest.UnavailableSessions, carriedUnavailable)
		}
		manifest.TranscriptStorage = transcriptStorageCheckpoint
		for i := range sessions {
			session := &sessions[i]
			// Kept as a virtual evidence address, never a materialized path.
			session.TranscriptPath = sessionTranscriptRel(*session, branchDirs)
		}
		if err := brainstore.WithBrainWriteLockContext(ctx, outputDir, func() error {
			var err error
			outputDir, err = prepareExportDir(outputDir, true)
			if err != nil {
				return err
			}
			manifest.Warnings, manifest.SuppressedWarnings, rawWarningTotal = usefulExportWarningsDetailed(manifest.Warnings, exportOpts.debug)
			manifest.Sessions = sessions
			manifest.Branches = summarizeBranchExports(sessions, branchDirs, defaultBranch)
			// Before the manifest, not after it: these sessions leave the
			// served set with this write, and the record is then all that
			// ties them to their checkpoints.
			if !outputExplicit {
				if err := recordTranscriptUnavailableLocked(outputDir, transcriptUnavailable, false, opts.Now().UTC()); err != nil {
					return err
				}
			}
			if err := writeBrainSessionSourceLocked(outputDir, repoKey, manifest); err != nil {
				return err
			}
			if err := writeExportCursor(cursorFile, manifest); err != nil {
				return err
			}
			// Only routed discovery keeps the rest of the record; once the
			// brain exports without it, nothing would ever update those
			// entries, so a complete direct export starts the record over.
			if !outputExplicit && !routedDiscovery && completeInventory {
				if err := recordTranscriptUnavailableLocked(outputDir, transcriptUnavailable, true, opts.Now().UTC()); err != nil {
					return err
				}
			}
			if !outputExplicit && !routedDiscovery && !completeInventory {
				if err := clearPublishedFailuresLocked(outputDir, nil, manifest.Sessions); err != nil {
					return err
				}
			}
			// The sweep is a no-op without a migration plan.
			return sweepTranscriptCache(ctx, migration)
		}); err != nil {
			return err
		}
		// After the manifest is committed, never before: a record removed
		// ahead of a failed write would lose its sessions. A failure here
		// only leaves Retry records, which the next pass asks about anyway.
		if err := unreadable.commit(ctx); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not update the record of unreadable checkpoints: %v\n", err)
		}
		// History scans checkpoint payloads before taking its own short publish
		// lock, then revalidates the session and privacy identities at commit.
		if exportOpts.historyIndex {
			if _, err := writeBrainHistoryIndexAndSourceContext(ctx, outputDir, opts.Now().UTC(), nil); err != nil {
				return err
			}
		}
	} else {
		outputDir, err = prepareExportDir(outputDir, false)
		if err != nil {
			return err
		}
		if err := ensureExportDirectories(outputDir, branchDirs); err != nil {
			return err
		}
		var transcriptWarnings []string
		if snapshot != nil {
			sessions, transcriptWarnings, _, err = writeSnapshotSessionTranscripts(ctx, opts.Runner, snapshot, outputDir, sessions, branchDirs)
			if err != nil {
				return err
			}
		} else {
			transcriptWarnings, err = writeSessionTranscripts(ctx, opts.Runner, repoDir, outputDir, exportOpts.entireBinary, exportOpts.rawTranscript, sessions, branchDirs)
			if err != nil {
				return err
			}
		}
		manifest.Warnings, manifest.SuppressedWarnings, rawWarningTotal = usefulExportWarningsDetailed(append(manifest.Warnings, transcriptWarnings...), exportOpts.debug)
		manifest.Sessions = sessions
		manifest.Branches = summarizeBranchExports(sessions, branchDirs, defaultBranch)
		if err := writeBrainManifestAndReadme(outputDir, manifest); err != nil {
			return err
		}
		if exportOpts.historyIndex {
			if _, err := writeBrainHistoryIndexAndSourceLocked(outputDir, opts.Now().UTC(), nil); err != nil {
				return err
			}
		}
	}

	if persistentBrain && completeInventory && len(deletedIDs) > 0 && exportOpts.onCompleteInventory != nil {
		exportOpts.onCompleteInventory(outputDir, deletedIDs)
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "exported %d sessions from %d checkpoints\n", len(manifest.Sessions), checkpointsScanned)
	fmt.Fprintf(out, "output: %s\n", outputDir)
	for _, line := range exportWarningSummaryLines(manifest.Warnings, manifest.SuppressedWarnings, rawWarningTotal) {
		fmt.Fprintln(out, line)
	}
	return nil
}

func reportExportProgress(progress func(exportProgress), current, total, sessions int) {
	reportExportItemProgress(progress, "", current, total, "checkpoint", sessions)
}

func reportExportStatus(progress func(exportProgress), status string) {
	if progress == nil {
		return
	}
	progress(exportProgress{
		Status: status,
	})
}

func reportExportItemProgress(progress func(exportProgress), status string, current, total int, unit string, sessions int) {
	if progress == nil {
		return
	}
	progress(exportProgress{
		Status:            status,
		Current:           current,
		Total:             total,
		Unit:              unit,
		CurrentCheckpoint: current,
		TotalCheckpoints:  total,
		Sessions:          sessions,
	})
}

func exportRepoDir(env EntireEnv) (string, error) {
	if env.RepoRoot != "" {
		return env.RepoRoot, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("get current directory: %w", err)
	}
	return wd, nil
}

func prepareExportDir(path string, allowExisting bool) (string, error) {
	var abs string
	var err error
	if allowExisting {
		abs, err = filepath.Abs(path)
		if err != nil {
			return "", fmt.Errorf("resolve output directory: %w", err)
		}
		info, statErr := os.Lstat(abs)
		if statErr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("output directory must not be a symlink: %s", abs)
			}
			if !info.IsDir() {
				return "", fmt.Errorf("output path exists and is not a directory: %s", abs)
			}
		}
		if statErr != nil && !os.IsNotExist(statErr) {
			return "", fmt.Errorf("stat output directory: %w", statErr)
		}
	} else {
		abs, err = validateExportDirAvailable(path)
		if err != nil {
			return "", err
		}
	}

	if err := os.MkdirAll(abs, 0o700); err != nil {
		return "", fmt.Errorf("create output directory: %w", err)
	}

	sessionsDir := filepath.Join(abs, brainstore.SessionsDirName)
	if err := os.MkdirAll(sessionsDir, 0o700); err != nil {
		return "", fmt.Errorf("create sessions directory: %w", err)
	}
	return abs, nil
}

func validateExportDirAvailable(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve output directory: %w", err)
	}
	info, err := os.Lstat(abs)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("output directory must not be a symlink: %s", abs)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("output path exists and is not a directory: %s", abs)
		}
		entries, readErr := os.ReadDir(abs)
		if readErr != nil {
			return "", fmt.Errorf("read output directory: %w", readErr)
		}
		if len(entries) > 0 {
			return "", fmt.Errorf("output directory is not empty: %s", abs)
		}
	case os.IsNotExist(err):
		return abs, nil
	default:
		return "", fmt.Errorf("stat output directory: %w", err)
	}
	return abs, nil
}

func removeForcedOutputDir(path, repoDir string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolve forced output directory: %w", err)
	}
	info, err := os.Lstat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat forced output directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("forced output directory must not be a symlink: %s", abs)
	}
	if !info.IsDir() {
		return fmt.Errorf("forced output path exists and is not a directory: %s", abs)
	}
	if err := rejectDangerousForcedOutputDir(abs, repoDir); err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return fmt.Errorf("resolve forced output symlinks: %w", err)
	}
	if !sameCleanPath(abs, resolved) {
		if err := rejectDangerousForcedOutputDir(resolved, repoDir); err != nil {
			return err
		}
	}
	manifestPath := filepath.Join(abs, bmanifest.FileName)
	manifestInfo, err := os.Lstat(manifestPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("--force refuses to remove %s: missing %s", abs, bmanifest.FileName)
		}
		return fmt.Errorf("stat forced output manifest: %w", err)
	}
	if manifestInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("--force refuses to remove %s: %s must not be a symlink", abs, bmanifest.FileName)
	}
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return fmt.Errorf("read forced output manifest: %w", err)
	}
	if err := validateForcedOutputManifest(data); err != nil {
		return fmt.Errorf("--force refuses to remove %s: invalid %s: %w", abs, bmanifest.FileName, err)
	}
	if err := removeAllWithRetry(abs); err != nil {
		return fmt.Errorf("remove forced output directory: %w", err)
	}
	return nil
}

func validateForcedOutputManifest(data []byte) error {
	var manifest exportManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return err
	}
	bmanifest.Normalize(&manifest)
	// A floor, not a range. This explicit-output --force path exists only to
	// confirm the target directory holds a genuine prior brain/export before
	// wiping it, not to gate on whether THIS build can read everything the
	// manifest contains. A manifest from a NEWER build still proves that: it
	// is a real manifest this build cannot parse further, and --force is the
	// deliberate destructive discard-and-rebuild escape hatch -- the only
	// recovery available for exactly that case. Rejecting it here, the way
	// equality once did, would make --force refuse the one case it exists for.
	// Only a version below the oldest this build ever reads fails the "is this
	// a brain store" check.
	if manifest.SchemaVersion < bmanifest.MinSchemaVersion {
		return fmt.Errorf("schema_version %d is older than the first supported version %d", manifest.SchemaVersion, bmanifest.MinSchemaVersion)
	}
	if manifest.Sources == nil {
		return errors.New("missing sources")
	}
	if manifest.Sources.Sessions != nil ||
		manifest.Sources.Seed != nil ||
		manifest.Sources.Semantic != nil ||
		manifest.Sources.History != nil ||
		manifest.Sources.Facts != nil ||
		manifest.Sources.Docs != nil {
		return nil
	}
	return errors.New("missing recognized brain sources")
}

func removeAllWithRetry(path string) error {
	var lastErr error
	for i := 0; i < 5; i++ {
		if err := os.RemoveAll(path); err != nil {
			lastErr = err
			time.Sleep(time.Duration(i+1) * 25 * time.Millisecond)
			continue
		}
		return nil
	}
	return lastErr
}

func rejectDangerousForcedOutputDir(abs, repoDir string) error {
	clean := filepath.Clean(abs)
	if isFilesystemRoot(clean) {
		return fmt.Errorf("--force refuses to remove filesystem root: %s", abs)
	}
	if home, err := os.UserHomeDir(); err == nil && sameCleanPath(clean, home) {
		return fmt.Errorf("--force refuses to remove home directory: %s", abs)
	}
	if cwd, err := os.Getwd(); err == nil && sameCleanPath(clean, cwd) {
		return fmt.Errorf("--force refuses to remove current working directory: %s", abs)
	}
	if strings.TrimSpace(repoDir) != "" {
		repoAbs, err := filepath.Abs(repoDir)
		if err == nil {
			repoCandidates := []string{filepath.Clean(repoAbs)}
			if repoResolved, resolveErr := filepath.EvalSymlinks(repoAbs); resolveErr == nil {
				repoCandidates = append(repoCandidates, filepath.Clean(repoResolved))
			}
			for _, repoCandidate := range uniqueCleanPaths(repoCandidates) {
				if clibase.PathInside(clean, repoCandidate) {
					return fmt.Errorf("--force refuses to remove a directory containing the repository: %s", abs)
				}
				if clibase.PathInside(repoCandidate, clean) {
					return fmt.Errorf("--force refuses to remove a directory inside the repository: %s", abs)
				}
			}
		}
	}
	return nil
}

func uniqueCleanPaths(paths []string) []string {
	seen := map[string]struct{}{}
	var result []string
	for _, path := range paths {
		clean := filepath.Clean(path)
		if _, ok := seen[clean]; ok {
			continue
		}
		seen[clean] = struct{}{}
		result = append(result, clean)
	}
	return result
}

func isFilesystemRoot(path string) bool {
	return filepath.Dir(path) == path
}

func sameCleanPath(a, b string) bool {
	absB, err := filepath.Abs(b)
	if err != nil {
		return false
	}
	return filepath.Clean(a) == filepath.Clean(absB)
}

func detectDefaultBranch(ctx context.Context, runner CommandRunner, repoDir string) (string, []string) {
	if branch, ok := parseOriginHeadBranch(clibase.GitOutput(ctx, runner, repoDir, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD")); ok {
		return branch, nil
	}

	for _, branch := range []string{"main", "master"} {
		if gitRefExists(ctx, runner, repoDir, "refs/heads/"+branch) || gitRefExists(ctx, runner, repoDir, "refs/remotes/origin/"+branch) {
			return branch, nil
		}
	}

	current := strings.TrimSpace(string(clibase.GitOutput(ctx, runner, repoDir, "branch", "--show-current")))
	if current != "" {
		return current, []string{"default branch not found; using current branch " + current}
	}

	return "main", []string{"default branch not found; using main"}
}

// runCheckpointGitLocal reads local Git state with lazy promisor-object fetches
// disabled. That environment bit is the process boundary behind no-egress
// checkpoint reads: invoking a nominally read-only `git cat-file` in a partial
// clone can otherwise contact a promisor remote. A custom runner must explicitly
// implement the environment capability; silently dropping the override would
// turn a local-only promise into best effort.
func runCheckpointGitLocal(ctx context.Context, runner CommandRunner, repoDir string, args ...string) ([]byte, []byte, error) {
	if len(args) == 0 {
		return nil, nil, errors.New("local checkpoint git command is empty")
	}
	switch args[0] {
	case "fetch", "pull", "push", "ls-remote":
		return nil, nil, fmt.Errorf("local checkpoint git command refuses network-capable subcommand %q", args[0])
	}
	envRunner, ok := runner.(EnvironmentCommandRunner)
	if !ok {
		return nil, nil, errors.New("no_egress: command runner cannot enforce GIT_NO_LAZY_FETCH=1")
	}
	return envRunner.RunWithEnv(ctx, repoDir, localOnlyGitEnv(), "git", args...)
}

// localOnlyGitEnv is the environment half of the local-only read policy; the
// refusal half lives in runCheckpointGitLocal. The cat-file batch child
// consumes the same value, so a new policy bit cannot cover one path only.
func localOnlyGitEnv() map[string]string {
	return map[string]string{gitNoLazyFetchEnv: "1"}
}

func gitRefExists(ctx context.Context, runner CommandRunner, repoDir, ref string) bool {
	_, _, err := runner.Run(ctx, repoDir, "git", "show-ref", "--verify", "--quiet", ref)
	return err == nil
}

func parseOriginHeadBranch(data []byte) (string, bool) {
	ref := strings.TrimSpace(string(data))
	if ref == "" {
		return "", false
	}
	if branch, ok := strings.CutPrefix(ref, "origin/"); ok && branch != "" {
		return branch, true
	}
	parts := strings.Split(ref, "/")
	branch := parts[len(parts)-1]
	return branch, branch != ""
}

func buildCheckpointBranchDestinations(ctx context.Context, runner CommandRunner, repoDir, defaultBranch string, localOnly bool) (checkpointBranchDestinations, []string) {
	destinations := checkpointBranchDestinations{
		DefaultBranch:        defaultBranch,
		DefaultCheckpointIDs: make(map[string]struct{}),
	}
	if defaultBranch == "" {
		return destinations, nil
	}

	defaultRef, ok := resolveDefaultBranchRef(ctx, runner, repoDir, defaultBranch)
	if !ok {
		return destinations, []string{"default branch checkpoint reachability unavailable: could not resolve " + defaultBranch}
	}

	stdout, stderr, err := runCheckpointGitWithPolicy(ctx, runner, repoDir, localOnly, "log", "--format=%B", "--grep", clibase.CheckpointTrailerKey+":", defaultRef)
	warnings := warningLines("default branch checkpoint reachability", stderr)
	if err != nil {
		warnings = append(warnings, "default branch checkpoint reachability unavailable: "+err.Error())
		return destinations, warnings
	}
	destinations.DefaultCheckpointIDs = checkpointIDsFromCommitMessages(stdout)
	return destinations, warnings
}

func resolveDefaultBranchRef(ctx context.Context, runner CommandRunner, repoDir, defaultBranch string) (string, bool) {
	localRef := "refs/heads/" + defaultBranch
	if gitRefExists(ctx, runner, repoDir, localRef) {
		return localRef, true
	}
	remoteRef := "refs/remotes/origin/" + defaultBranch
	if gitRefExists(ctx, runner, repoDir, remoteRef) {
		return remoteRef, true
	}
	return "", false
}

func checkpointIDsFromCommitMessages(data []byte) map[string]struct{} {
	ids := make(map[string]struct{})
	for _, checkpointID := range clibase.CheckpointIDsFromCommitMessageText(string(data)) {
		ids[checkpointID] = struct{}{}
	}
	return ids
}

func buildCheckpointAuthorIndex(ctx context.Context, runner CommandRunner, repoDir string, localOnly bool) (checkpointAuthorIndex, []string) {
	stdout, stderr, err := runCheckpointGitWithPolicy(ctx, runner, repoDir, localOnly, "log", "--all", "--format=%H%x00%an%x00%ae%x00%aI%x00%B%x1e", "--grep", clibase.CheckpointTrailerKey+":")
	warnings := warningLines("checkpoint author index", stderr)
	if err != nil {
		warnings = append(warnings, "checkpoint author index unavailable: "+err.Error())
		return checkpointAuthorIndex{}, warnings
	}
	return checkpointAuthorsFromGitLog(stdout), warnings
}

func checkpointAuthorsFromGitLog(data []byte) checkpointAuthorIndex {
	accumulators := make(map[string]map[string]*checkpointAuthorAccumulator)

	for _, record := range strings.Split(string(data), gitLogRecordSeparator) {
		record = strings.TrimSpace(record)
		if record == "" {
			continue
		}

		parts := strings.SplitN(record, gitLogFieldSeparator, 5)
		if len(parts) != 5 {
			continue
		}

		commitSHA := strings.TrimSpace(parts[0])
		author := exportAuthor{
			Name:  strings.TrimSpace(parts[1]),
			Email: strings.TrimSpace(parts[2]),
		}
		authoredAt, _ := time.Parse(time.RFC3339, strings.TrimSpace(parts[3])) //nolint:errcheck // Timestamp is optional metadata.
		checkpointIDs := clibase.CheckpointIDsFromCommitMessageText(parts[4])
		if commitSHA == "" || len(checkpointIDs) == 0 {
			continue
		}

		authorKey := exportAuthorKey(author)
		for _, checkpointID := range checkpointIDs {
			if accumulators[checkpointID] == nil {
				accumulators[checkpointID] = make(map[string]*checkpointAuthorAccumulator)
			}
			acc := accumulators[checkpointID][authorKey]
			if acc == nil {
				acc = &checkpointAuthorAccumulator{
					Author:  author,
					Commits: make(map[string]struct{}),
				}
				accumulators[checkpointID][authorKey] = acc
			}
			if _, ok := acc.Commits[commitSHA]; !ok {
				acc.Commits[commitSHA] = struct{}{}
				acc.Author.Commits++
			}
			if authoredAt.After(acc.LastCommitAt) {
				acc.LastCommitAt = authoredAt.UTC()
			}
		}
	}

	index := checkpointAuthorIndex{AuthorsByCheckpoint: make(map[string][]exportAuthor, len(accumulators))}
	for checkpointID, byAuthor := range accumulators {
		authors := make([]exportAuthor, 0, len(byAuthor))
		for _, acc := range byAuthor {
			author := acc.Author
			if !acc.LastCommitAt.IsZero() {
				lastCommitAt := acc.LastCommitAt
				author.LastCommitAt = &lastCommitAt
			}
			authors = append(authors, author)
		}
		sort.Slice(authors, func(i, j int) bool {
			if authors[i].Commits != authors[j].Commits {
				return authors[i].Commits > authors[j].Commits
			}
			if authorLastCommitAt(authors[i]).Equal(authorLastCommitAt(authors[j])) {
				return exportAuthorKey(authors[i]) < exportAuthorKey(authors[j])
			}
			return authorLastCommitAt(authors[i]).After(authorLastCommitAt(authors[j]))
		})
		index.AuthorsByCheckpoint[checkpointID] = authors
	}
	return index
}

func exportAuthorKey(author exportAuthor) string {
	email := strings.ToLower(strings.TrimSpace(author.Email))
	if email != "" {
		return email
	}
	return strings.ToLower(strings.TrimSpace(author.Name))
}

func authorLastCommitAt(author exportAuthor) time.Time {
	if author.LastCommitAt == nil {
		return time.Time{}
	}
	return *author.LastCommitAt
}

func discoverCheckpoints(ctx context.Context, runner CommandRunner, repoDir, entireBinary, scope string, limit int) ([]checkpointListEntry, []string, error) {
	if scope == exportScopeBranch {
		if clibase.BrainNoEgressMode() {
			return nil, []string{"no_egress: branch checkpoint fallback skipped — checkpoints not already local are left out while " + clibase.NoEgressToggleName() + " is set"}, nil
		}
		return listBranchCheckpoints(ctx, runner, repoDir, entireBinary, limit)
	}

	checkpoints, warnings, err := listAllCheckpointRefs(ctx, runner, repoDir, limit)
	if err != nil {
		return nil, nil, err
	}
	if clibase.BrainNoEgressMode() {
		warnings = append(warnings, "no_egress: branch checkpoint fallback skipped — checkpoints not already local are left out while "+clibase.NoEgressToggleName()+" is set")
		return checkpoints, warnings, nil
	}

	fallback, fallbackWarnings, fallbackErr := listAllRoutedCheckpoints(ctx, runner, repoDir, entireBinary, limit)
	warnings = append(warnings, fallbackWarnings...)
	scopeIncomplete := hasCheckpointScopeIncompleteWarning(fallbackWarnings)
	if fallbackErr != nil {
		if len(checkpoints) > 0 {
			if scopeIncomplete {
				warnings = append(warnings, checkpointScopeIncompleteCode+": routed checkpoint discovery failed after reporting partial scope; using locally enumerated ref names only")
			} else {
				warnings = append(warnings, "checkpoint_scope_incomplete: complete --search-all checkpoint discovery unavailable; using locally enumerated refs only: "+fallbackErr.Error())
			}
			return checkpoints, warnings, nil
		}
		if scopeIncomplete {
			return nil, warnings, fmt.Errorf("%s: Entire could not list this repository's checkpoints and no checkpoint refs are readable locally; run `entire checkpoint list` to see what Entire can see, fix what it reports, then re-run", checkpointScopeIncompleteCode)
		}
		return nil, warnings, fmt.Errorf("complete routed checkpoint discovery failed: %w", fallbackErr)
	}
	if scopeIncomplete && len(checkpoints) == 0 && len(fallback) == 0 {
		// Zero readable IDs from an incomplete inventory is the state every
		// repository is in between `entire enable` and its first finished agent
		// session — the same state the no-egress path reports as a friendly
		// empty export. Succeed the same way here: runExport's empty-export
		// refusal still protects a brain that already holds sessions, so the
		// only brain this can leave empty is one with nothing to lose.
		warnings = append(warnings, errCheckpointCatalogEmpty.Error())
		return nil, warnings, nil
	}
	if !scopeIncomplete && len(checkpoints) == 0 {
		warnings = append(warnings, "used Entire's complete routed checkpoint list because no local metadata refs were enumerable")
	} else if !scopeIncomplete {
		warnings = append(warnings, "combined locally enumerated checkpoint refs with Entire's complete routed checkpoint list")
	}
	return mergeCheckpointListEntries(fallback, checkpoints, limit), warnings, nil
}

func hasCheckpointScopeIncompleteWarning(warnings []string) bool {
	for _, warning := range warnings {
		if strings.HasPrefix(strings.TrimSpace(warning), checkpointScopeIncompleteCode+":") {
			return true
		}
	}
	return false
}

func mergeCheckpointListEntries(preferred, additional []checkpointListEntry, limit int) []checkpointListEntry {
	merged := make([]checkpointListEntry, 0, len(preferred)+len(additional))
	seen := make(map[string]struct{}, len(preferred)+len(additional))
	for _, entries := range [][]checkpointListEntry{preferred, additional} {
		for _, entry := range entries {
			if entry.CheckpointID == "" {
				continue
			}
			if _, ok := seen[entry.CheckpointID]; ok {
				continue
			}
			seen[entry.CheckpointID] = struct{}{}
			merged = append(merged, entry)
		}
	}
	if limit > 0 && len(merged) > limit {
		merged = merged[:limit]
	}
	return merged
}

func listBranchCheckpoints(ctx context.Context, runner CommandRunner, repoDir, entireBinary string, limit int) ([]checkpointListEntry, []string, error) {
	return listRoutedCheckpoints(ctx, runner, repoDir, entireBinary, limit, false)
}

func listAllRoutedCheckpoints(ctx context.Context, runner CommandRunner, repoDir, entireBinary string, limit int) ([]checkpointListEntry, []string, error) {
	return listRoutedCheckpoints(ctx, runner, repoDir, entireBinary, limit, true)
}

const (
	checkpointScopeIncompleteCode = "checkpoint_scope_incomplete"
	entireCheckpointScopePrefix   = "ENTIRE_CHECKPOINT_SCOPE_V1 "
)

type routedCheckpointScopeStatus struct {
	SchemaVersion int                          `json:"schema_version"`
	Code          string                       `json:"code"`
	Complete      bool                         `json:"complete"`
	Issues        []routedCheckpointScopeIssue `json:"issues"`
}

type routedCheckpointScopeIssue struct {
	Code  string `json:"code"`
	Count int    `json:"count"`
}

func listRoutedCheckpoints(ctx context.Context, runner CommandRunner, repoDir, entireBinary string, limit int, searchAll bool) ([]checkpointListEntry, []string, error) {
	args := []string{"checkpoint", "explain", "--json"}
	if searchAll {
		args = append(args, "--search-all")
	}
	// "All" has to be spelled out. The host CLI's --limit defaults to 100 and
	// it rejects a non-positive value ("--limit must be positive"), so omitting
	// the flag does not mean "no cap" — it asks for the first hundred. This
	// function used to omit it for limit <= 0, which silently truncated every
	// catalog larger than that while defaultCheckpointLimit's own comment
	// promised the opposite. Measured on a repository with 499 routed
	// checkpoints: no flag returned 100, --limit 2147483647 returned all 499.
	effective := limit
	if effective <= 0 {
		effective = routedCheckpointListUnlimited
	}
	args = append(args, "--limit", strconv.Itoa(effective))
	stdout, stderr, err := runner.Run(ctx, repoDir, entireBinary, args...)
	warnings := routedCheckpointWarnings(stderr)
	if err != nil {
		return nil, warnings, fmt.Errorf("list checkpoints: %w", err)
	}

	var checkpoints []checkpointListEntry
	if err := clibase.DecodeHostCLIJSON(stdout, &checkpoints); err != nil {
		return nil, nil, fmt.Errorf("parse checkpoint list json: %w", err)
	}
	// Marked at the source, not at the merge: branch scope returns this list
	// directly without ever being merged, and an unmarked routed entry would
	// be mistaken for one only the local refs know about — which would hand
	// authority over its session list to the local store.
	for i := range checkpoints {
		checkpoints[i].RoutedOrigin = true
	}
	return checkpoints, warnings, nil
}

// routedCheckpointWarnings preserves ordinary stderr diagnostics while
// recognizing Entire's additive complete-scope status line. The checkpoint
// array on stdout intentionally remains backward-compatible; this stable
// stderr record is what prevents an empty or partial array from being mistaken
// for a complete inventory. Its payload contains codes and counts only.
func routedCheckpointWarnings(data []byte) []string {
	text := strings.TrimSpace(string(data))
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	warnings := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if payload, ok := strings.CutPrefix(line, entireCheckpointScopePrefix); ok {
			warnings = append(warnings, checkpointScopeWarning(payload))
			continue
		}
		// Older Entire versions exposed remote discovery degradation as a human
		// warning only. Classify that legacy line conservatively too, so upgrading
		// Brain before Entire cannot reintroduce a false-complete manifest.
		if strings.Contains(line, "could not reach checkpoint remote; showing local checkpoints only") {
			warnings = append(warnings, checkpointScopeIncompleteCode+": Entire could not enumerate the configured checkpoint remote")
			continue
		}
		// A cap the host applied is a truncated inventory, and the host reports
		// it in prose only — there is no scope record for it. Asking for an
		// explicit unlimited --limit above should mean this never fires, but if
		// the host caps the list anyway, the catalog MUST NOT then be described
		// as complete: discoverCheckpoints reads this classification to decide
		// whether to call the routed list complete, and selectRoutedCheckpoint-
		// Sessions' verdict gates replacing the persistent brain. Matching the
		// host's prose is fragile, which is why it is the second line of
		// defence rather than the first.
		if strings.Contains(line, "capped at") && strings.Contains(line, "checkpoint") {
			warnings = append(warnings, checkpointScopeIncompleteCode+": Entire capped the checkpoint list, so this inventory is truncated: "+line)
			continue
		}
		warnings = append(warnings, "checkpoint list: "+line)
	}
	return warnings
}

func checkpointScopeWarning(payload string) string {
	var status routedCheckpointScopeStatus
	if err := json.Unmarshal([]byte(payload), &status); err != nil || status.SchemaVersion != 1 || status.Code != checkpointScopeIncompleteCode || status.Complete {
		return checkpointScopeIncompleteCode + ": Entire emitted an invalid or contradictory checkpoint scope status"
	}
	parts := make([]string, 0, len(status.Issues))
	for _, issue := range status.Issues {
		code := strings.TrimSpace(issue.Code)
		if code == "" {
			continue
		}
		count := issue.Count
		if count <= 0 {
			count = 1
		}
		parts = append(parts, fmt.Sprintf("%s=%d", code, count))
	}
	sort.Strings(parts)
	if len(parts) == 0 {
		return checkpointScopeIncompleteCode + ": Entire reported incomplete checkpoint enumeration"
	}
	return checkpointScopeIncompleteCode + ": Entire reported incomplete checkpoint enumeration (" + strings.Join(parts, ", ") + ")"
}

func listAllCheckpointRefs(ctx context.Context, runner CommandRunner, repoDir string, limit int) ([]checkpointListEntry, []string, error) {
	ids, warnings := listLocalCheckpointRefIDs(ctx, runner, repoDir, localCheckpointRefs(ctx, runner, repoDir))
	refIDs, refWarnings := listLocalPerCheckpointRefIDs(ctx, runner, repoDir)
	for id := range refIDs {
		ids[id] = struct{}{}
	}
	warnings = append(warnings, refWarnings...)
	if len(ids) == 0 && clibase.BrainNoEgressMode() {
		warnings = append(warnings, "no_egress: checkpoint remote discovery skipped — no checkpoints are visible without local refs while "+clibase.NoEgressToggleName()+" is set")
	}

	return checkpointEntriesFromIDs(ids, limit), warningsFromLimit(ids, limit, warnings), nil
}

// listLocalPerCheckpointRefIDs enumerates the current git-refs checkpoint
// backend without reading checkpoint payloads. The ref name is an untrusted
// boundary: accept only Entire's documented two-component layout and require
// the shard to match the checkpoint ID before passing an ID to the CLI.
func listLocalPerCheckpointRefIDs(ctx context.Context, runner CommandRunner, repoDir string) (map[string]struct{}, []string) {
	ids := make(map[string]struct{})
	stdout, stderr, err := runCheckpointGitWithPolicy(ctx, runner, repoDir, clibase.BrainNoEgressMode(), "for-each-ref", "--format=%(refname)", checkpointRefPrefix)
	warnings := warningLines("checkpoint refs", stderr)
	if err != nil {
		warnings = append(warnings, "checkpoint ref namespace unavailable: "+err.Error())
		return ids, warnings
	}
	for _, line := range strings.Split(string(stdout), "\n") {
		if id, ok := checkpointIDFromRefName(strings.TrimSpace(line)); ok {
			ids[id] = struct{}{}
		}
	}
	return ids, warnings
}

func checkpointIDFromRefName(ref string) (string, bool) {
	relative, ok := strings.CutPrefix(ref, checkpointRefPrefix)
	if !ok {
		return "", false
	}
	parts := strings.Split(relative, "/")
	if len(parts) != 2 || len(parts[0]) != 2 {
		return "", false
	}
	id := parts[1]
	if !isCheckpointRefID(id) || parts[0] != id[len(id)-2:] {
		return "", false
	}
	return id, true
}

func isCheckpointRefID(value string) bool {
	if clibase.IsCheckpointID(value) {
		return true
	}
	if len(value) != 26 || value[0] < '0' || value[0] > '7' {
		return false
	}
	for _, r := range value {
		if !strings.ContainsRune("0123456789ABCDEFGHJKMNPQRSTVWXYZ", r) {
			return false
		}
	}
	return true
}

func checkpointULIDTime(value string) (time.Time, bool) {
	if len(value) != 26 || !isCheckpointRefID(value) || clibase.IsCheckpointID(value) {
		return time.Time{}, false
	}
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	var millis uint64
	for _, r := range value[:10] {
		index := strings.IndexRune(alphabet, r)
		if index < 0 {
			return time.Time{}, false
		}
		millis = millis<<5 | uint64(index)
	}
	return time.UnixMilli(int64(millis)).UTC(), true
}

// localCheckpointRefs lists the aggregate git-branch checkpoint refs a clone
// can hold. entire/checkpoints/v1 is the only aggregate layout any released CLI
// writes; the git-refs backend uses one ref per checkpoint under
// checkpointRefPrefix and is enumerated separately.
//
// Which remote-tracking refs those are is not fixed: see aggregateCheckpointRefs.
func localCheckpointRefs(ctx context.Context, runner CommandRunner, repoDir string) []string {
	return aggregateCheckpointRefs(ctx, runner, repoDir, clibase.BrainNoEgressMode())
}

// aggregateCheckpointRefs is the ordered set of git-branch checkpoint refs this
// clone may hold: the local branch, then one remote-tracking ref per remote the
// CLI's checkpoint READS consult.
//
// Checkpoints do not necessarily sync to a remote named "origin". The CLI
// elects exactly one remote to carry them, and its read paths consult the
// elected remote first with "origin" behind it as a legacy tier
// (cmd/entire/cli/strategy/checkpoint_read_remotes.go CheckpointReadRemotes).
// Hardcoding [local, origin] meant a clone whose elected remote is named
// anything else — a fork workflow, a `git clone -o base`, an explicit
// checkpoint_push_remote — had checkpoints the brain could never see, and
// reported a complete export while missing them.
func aggregateCheckpointRefs(ctx context.Context, runner CommandRunner, repoDir string, localOnly bool) []string {
	refs := []string{v1MainRef}
	seen := map[string]struct{}{v1MainRef: {}}
	for _, remote := range checkpointReadRemotes(ctx, runner, repoDir, localOnly) {
		ref := checkpointRemoteTrackingRef(remote)
		if _, ok := seen[ref]; ok {
			continue
		}
		seen[ref] = struct{}{}
		refs = append(refs, ref)
	}
	return refs
}

func checkpointRemoteTrackingRef(remote string) string {
	return "refs/remotes/" + remote + "/entire/checkpoints/v1"
}

// checkpointReadRemotes mirrors the CLI's read-candidate chain: the elected
// checkpoint sync remote first, then "origin" as the legacy tier.
//
// Like the CLI's read side — and unlike its write side — this fails OPEN. A
// broken election (an unreadable settings file, a checkpoint_push_remote naming
// a remote that does not exist) yields ["origin"] when origin is configured.
// Failing a read closed would only prevent FINDING checkpoints, with no
// privacy benefit; failing it open at worst reads a tracking ref that is not
// there, which is already an ordinary outcome here.
func checkpointReadRemotes(ctx context.Context, runner CommandRunner, repoDir string, localOnly bool) []string {
	remotes, remotesErr := configuredGitRemotes(ctx, runner, repoDir, localOnly)
	var candidates []string
	if elected, err := electCheckpointSyncRemote(ctx, runner, repoDir, localOnly, remotes, remotesErr); err == nil && elected != "" {
		candidates = append(candidates, elected)
	}
	// Origin stays a candidate even when it is not configured (or the remote
	// listing failed): reading a ref that is absent is free, and dropping it
	// would be a regression against the previous unconditional origin read.
	if len(candidates) == 0 || candidates[0] != "origin" {
		candidates = append(candidates, "origin")
	}
	return candidates
}

// electCheckpointSyncRemote mirrors strategy.ResolveCheckpointSyncRemote:
// strategy_options.checkpoint_push_remote (fail-closed when it names a remote
// that does not exist), then a remote a past push captured (fail-soft), then
// "origin", then the sole/first remote in .git/config order.
func electCheckpointSyncRemote(ctx context.Context, runner CommandRunner, repoDir string, localOnly bool, remotes []string, remotesErr error) (string, error) {
	configured, err := configuredCheckpointPushRemote(repoDir)
	if err != nil {
		return "", err
	}
	if configured != "" {
		if remotesErr != nil {
			return "", fmt.Errorf("cannot confirm checkpoint_push_remote %q is configured: %w", configured, remotesErr)
		}
		if !slices.Contains(remotes, configured) {
			return "", fmt.Errorf("checkpoint_push_remote %q is not a configured git remote", configured)
		}
		return configured, nil
	}
	if remotesErr != nil {
		return "", remotesErr
	}
	for _, name := range capturedCheckpointSyncRemotes(ctx, runner, repoDir, localOnly) {
		if slices.Contains(remotes, name) {
			return name, nil
		}
	}
	switch {
	case len(remotes) == 0:
		return "", nil
	case slices.Contains(remotes, "origin"):
		return "origin", nil
	default:
		// Sole and first collapse: the CLI distinguishes them only to label
		// which rule fired, and both answer with the first configured remote.
		return remotes[0], nil
	}
}

// configuredCheckpointPushRemote reads strategy_options.checkpoint_push_remote,
// with .entire/settings.local.json overriding .entire/settings.json — a remote
// name is a per-clone fact, which is why the CLI documents the local file as
// its home. A malformed file is an error so the caller can fail open
// deliberately rather than mistake it for "unset".
func configuredCheckpointPushRemote(repoDir string) (string, error) {
	name := ""
	for _, file := range []string{"settings.json", "settings.local.json"} {
		data, err := readSettingsFileConfined(filepath.Join(repoDir, ".entire", file))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return "", fmt.Errorf("read .entire/%s: %w", file, err)
		}
		var envelope struct {
			StrategyOptions struct {
				CheckpointPushRemote *string `json:"checkpoint_push_remote"`
			} `json:"strategy_options"`
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			return "", fmt.Errorf("parse .entire/%s: %w", file, err)
		}
		if envelope.StrategyOptions.CheckpointPushRemote != nil {
			name = strings.TrimSpace(*envelope.StrategyOptions.CheckpointPushRemote)
		}
	}
	if name != "" && !isSafeGitRemoteName(name) {
		return "", fmt.Errorf("checkpoint_push_remote %q is not a usable git remote name", name)
	}
	return name, nil
}

// capturedCheckpointSyncRemotes reads the election a past push recorded.
// Fail-soft, exactly as the CLI treats it: capture is automatic state, so a
// missing, unreadable, or corrupt file reads as "nothing captured".
func capturedCheckpointSyncRemotes(ctx context.Context, runner CommandRunner, repoDir string, localOnly bool) []string {
	stdout, _, err := runCheckpointGitWithPolicy(ctx, runner, repoDir, localOnly, "rev-parse", "--git-common-dir")
	if err != nil {
		return nil
	}
	commonDir := strings.TrimSpace(string(stdout))
	if commonDir == "" {
		return nil
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(repoDir, commonDir)
	}
	data, err := readSettingsFileConfined(filepath.Join(commonDir, checkpointSyncRemotesFileName))
	if err != nil {
		return nil
	}
	var file struct {
		Remotes []string `json:"remotes"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil
	}
	names := make([]string, 0, len(file.Remotes))
	for _, name := range file.Remotes {
		if name = strings.TrimSpace(name); isSafeGitRemoteName(name) {
			names = append(names, name)
		}
	}
	return names
}

// configuredGitRemotes lists remote names in .git/config section order, which
// is what the CLI's "first remote" tier means (`git remote` sorts
// alphabetically and would elect a different remote).
func configuredGitRemotes(ctx context.Context, runner CommandRunner, repoDir string, localOnly bool) ([]string, error) {
	stdout, _, err := runCheckpointGitWithPolicy(ctx, runner, repoDir, localOnly, "config", "--local", "--get-regexp", `^remote\..*\.url$`)
	if err != nil {
		// `git config --get-regexp` exits non-zero for "no match" as well as
		// for a real failure, and the two are indistinguishable here. Report
		// the error and let the caller fail open; an empty list would be a
		// claim this cannot support.
		return nil, fmt.Errorf("list configured git remotes: %w", err)
	}
	var names []string
	seen := map[string]struct{}{}
	for _, line := range strings.Split(strings.TrimSpace(string(stdout)), "\n") {
		key, _, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		// The name may itself contain dots, so trim the fixed affixes rather
		// than splitting on ".".
		name, ok := strings.CutPrefix(key, "remote.")
		if !ok {
			continue
		}
		name, ok = strings.CutSuffix(name, ".url")
		if !ok || !isSafeGitRemoteName(name) {
			continue
		}
		if _, duplicate := seen[name]; duplicate {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	return names, nil
}

// isSafeGitRemoteName rejects anything that would not survive being spliced
// into a ref path. Remote names reach here from git's own config listing and
// from settings files, and only the first source is trusted to be well formed.
func isSafeGitRemoteName(name string) bool {
	if name == "" || name == "." || name == ".." || len(name) > 255 {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

func listLocalCheckpointRefIDs(ctx context.Context, runner CommandRunner, repoDir string, refs []string) (map[string]struct{}, []string) {
	ids := make(map[string]struct{})
	var refErrors []string
	var warnings []string

	for _, ref := range refs {
		stdout, stderr, err := runCheckpointGitWithPolicy(ctx, runner, repoDir, clibase.BrainNoEgressMode(), "ls-tree", "-r", "--name-only", ref)
		if err != nil {
			refErrors = append(refErrors, fmt.Sprintf("checkpoint ref %s unavailable: %v", ref, err))
			continue
		}
		warnings = append(warnings, warningLines("checkpoint ref "+ref, stderr)...)
		for _, id := range checkpointIDsFromTreeListing(stdout) {
			ids[id] = struct{}{}
		}
	}
	if len(ids) == 0 {
		warnings = append(warnings, refErrors...)
	}
	return ids, warnings
}

// checkpointEntriesFromIDs orders discovered checkpoint IDs newest-first and
// applies the limit, which the caller documents as "inspect the most recent N".
//
// The two ID formats do not share an ordering. A ULID encodes a millisecond
// timestamp in its leading characters, so it IS time-sortable; a legacy 12-hex
// ID is random throughout and carries no time at all. Sorting the mixed set as
// plain reversed strings therefore did not order by recency: hex IDs are
// lowercase and ULIDs are uppercase Crockford base32, so in descending byte
// order every hex ID beginning a-f outranks every ULID. Under a limit that
// systematically discarded the newest checkpoints — the ULIDs the git-refs
// backend mints — in favour of the oldest ones from the pre-migration branch.
//
// Order by the time the ID actually carries, then fall back to descending ID
// for the legacy IDs that carry none. This is the same rule
// loadLocalCheckpointUnionSnapshot already applies to the same two formats.
func checkpointEntriesFromIDs(ids map[string]struct{}, limit int) []checkpointListEntry {
	sorted := make([]string, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		iTime, iTimed := checkpointULIDTime(sorted[i])
		jTime, jTimed := checkpointULIDTime(sorted[j])
		switch {
		case iTimed && jTimed:
			if !iTime.Equal(jTime) {
				return iTime.After(jTime)
			}
		case iTimed != jTimed:
			// An ID whose creation time is recoverable outranks one whose is
			// not; a legacy hex ID could be from any era and guessing places it
			// above checkpoints known to be newer.
			return iTimed
		}
		return sorted[i] > sorted[j]
	})
	if limit > 0 && len(sorted) > limit {
		sorted = sorted[:limit]
	}

	checkpoints := make([]checkpointListEntry, 0, len(sorted))
	for _, id := range sorted {
		checkpoints = append(checkpoints, checkpointListEntry{
			CheckpointID: id,
			IsLogsOnly:   true,
		})
	}
	return checkpoints
}

func warningsFromLimit(ids map[string]struct{}, limit int, warnings []string) []string {
	if limit > 0 && len(ids) > limit {
		warnings = append(warnings, fmt.Sprintf("checkpoint ref discovery capped at %d checkpoints; rerun with --checkpoint-limit <N> to inspect more", limit))
	}
	return warnings
}

func readEntireSettings(repoDir string) (entireSettingsFile, error) {
	data, err := readSettingsFileConfined(filepath.Join(repoDir, ".entire", "settings.json"))
	if err != nil {
		return entireSettingsFile{}, fmt.Errorf("read .entire/settings.json: %w", err)
	}

	var settings entireSettingsFile
	if err := json.Unmarshal(data, &settings); err != nil {
		return entireSettingsFile{}, fmt.Errorf("parse .entire/settings.json: %w", err)
	}
	return settings, nil
}

func (s entireSettingsFile) CheckpointRemoteFetchURL() (string, error) {
	remote := s.StrategyOptions.CheckpointRemote
	if remote == nil || remote.Provider == "" || remote.Repo == "" {
		return "", errors.New("strategy_options.checkpoint_remote is not configured")
	}

	switch strings.ToLower(strings.TrimSpace(remote.Provider)) {
	case checkpointRemoteProviderGitHub:
		repo := strings.Trim(strings.TrimSpace(remote.Repo), "/")
		if err := validateGitHubRepoSlug(repo); err != nil {
			return "", fmt.Errorf("invalid checkpoint_remote repo %q: %w", remote.Repo, err)
		}
		return "https://github.com/" + repo + ".git", nil
	default:
		return "", fmt.Errorf("unsupported checkpoint_remote provider %q", remote.Provider)
	}
}

var githubRepoComponent = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// validateGitHubRepoSlug ensures a checkpoint_remote repo from .entire/settings.json
// is a plain "owner/name" slug. The fetch host is already hardcoded to github.com,
// but an unvalidated repo string could otherwise smuggle path traversal, extra
// path segments, or query/fragment junk into the fetch URL; constraining it to two
// clean components removes that ambiguity.
func validateGitHubRepoSlug(repo string) error {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 {
		return errors.New("must be of the form owner/name")
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." || !githubRepoComponent.MatchString(p) {
			return fmt.Errorf("invalid path component %q", p)
		}
	}
	return nil
}

var errCheckpointSnapshotUnavailable = errors.New("checkpoint snapshot unavailable")
var errLocalCheckpointsUnreadable = errors.New("none of the local checkpoints were readable")

// errCheckpointCatalogEmpty separates the two states that reaching zero
// checkpoints collapses into one.
//
// "Nothing was ever captured" is where EVERY repository sits between `entire
// enable` and its first finished agent session; "the catalog could not be
// read" is a fault. Both used to surface as the same refusal, so a brand-new
// repo was told its checkpoint catalog could not be established and sent to a
// command that re-ran the identical export and failed identically.
//
// It is only ever returned when both local enumerations SUCCEEDED and found
// nothing: a ref namespace that could not be listed, or a ref that exists and
// will not open, stays errCheckpointSnapshotUnavailable on its own.
var errCheckpointCatalogEmpty = errors.New("no checkpoints have been captured in this repository yet")

func loadConfiguredCheckpointSnapshot(ctx context.Context, runner CommandRunner, repoDir string, raw bool, limit int, branchDestinations checkpointBranchDestinations, progress func(exportProgress), cache *checkpointMetadataCache) (*checkpointSnapshot, []string, error) {
	settings, settingsErr := readEntireSettings(repoDir)
	primary, configured, primaryErr := configuredCheckpointPrimary(repoDir, settings)
	if primaryErr != nil {
		warning := "direct checkpoint snapshot skipped: " + primaryErr.Error()
		return nil, []string{warning}, fmt.Errorf("%w: %s", errCheckpointSnapshotUnavailable, warning)
	}
	if !configured {
		primary = checkpointBackendGitBranch
	}
	if settingsErr != nil && !errors.Is(settingsErr, os.ErrNotExist) && !configured {
		warning := "direct checkpoint snapshot skipped because base settings are malformed or unreadable: " + settingsErr.Error()
		return nil, []string{warning}, fmt.Errorf("%w: %s", errCheckpointSnapshotUnavailable, warning)
	}

	// A configured remote can contain names that do not exist in the local ref
	// namespace. The routed --search-all list is the only complete inventory for
	// that topology, so do not let a locally readable fast path hide remote-only
	// checkpoints. No-egress mode intentionally reads the local catalog only.
	if !clibase.BrainNoEgressMode() && checkpointRemoteMayExtendCatalog(repoDir, settings, settingsErr) {
		return nil, nil, fmt.Errorf("%w: configured checkpoint remote requires complete routed discovery", errCheckpointSnapshotUnavailable)
	}

	snapshot, warnings, err := loadLocalCheckpointUnionSnapshot(ctx, runner, repoDir, primary, raw, limit, branchDestinations, progress, cache, clibase.BrainNoEgressMode())
	if err == nil {
		if snapshot.TranscriptMode == "raw" {
			warnings = append(warnings, "exporting raw transcripts directly from complete local checkpoint store union")
		}
		return snapshot, warnings, nil
	}
	if clibase.BrainNoEgressMode() {
		// In no-egress mode the local catalog IS the catalog, so a clean empty
		// enumeration proves emptiness — unless a configured checkpoint remote
		// could hold checkpoints this mode deliberately refuses to fetch, in
		// which case local-empty is not catalog-empty and must stay a refusal.
		if errors.Is(err, errCheckpointCatalogEmpty) && !checkpointRemoteMayExtendCatalog(repoDir, settings, settingsErr) {
			return nil, warnings, err
		}
		warnings = append(warnings, "no_egress: checkpoint remote snapshot fetch skipped while "+clibase.NoEgressToggleName()+" is set")
		return nil, warnings, fmt.Errorf("%w: local checkpoint refs unavailable and checkpoint remote disabled by no-egress mode", errCheckpointSnapshotUnavailable)
	}
	return nil, warnings, err
}

func checkpointRemoteMayExtendCatalog(repoDir string, base entireSettingsFile, baseErr error) bool {
	if baseErr == nil && base.StrategyOptions.CheckpointRemote != nil {
		return true
	}
	localPath := filepath.Join(repoDir, ".entire", "settings.local.json")
	data, err := readSettingsFileConfined(localPath)
	if err != nil {
		return !errors.Is(err, os.ErrNotExist)
	}
	var envelope struct {
		StrategyOptions map[string]json.RawMessage `json:"strategy_options"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		// Entire's merged settings cannot be established either. Route through
		// the CLI so a direct local snapshot cannot turn ambiguity into omission.
		return true
	}
	_, present := envelope.StrategyOptions["checkpoint_remote"]
	return present
}

// configuredCheckpointPrimary resolves just the checkpoint selection needed to
// decide whether the aggregate-branch snapshot is authoritative. It mirrors the
// public precedence contract (environment, then local settings, then base
// settings) without interpreting any backend-specific configuration.
func configuredCheckpointPrimary(repoDir string, base entireSettingsFile) (string, bool, error) {
	if value := strings.TrimSpace(os.Getenv(checkpointPrimaryEnv)); value != "" {
		selected := entireCheckpointsSettings{Primary: entireCheckpointBackendSettings{Type: value}}
		for _, mirror := range strings.Split(os.Getenv(checkpointMirrorsEnv), ",") {
			if mirror = strings.TrimSpace(mirror); mirror != "" {
				selected.Mirrors = append(selected.Mirrors, entireCheckpointBackendSettings{Type: mirror})
			}
		}
		if err := validateDirectCheckpointTopology(selected); err != nil {
			return "", true, err
		}
		return value, true, nil
	}

	basePath := filepath.Join(repoDir, ".entire", "settings.json")
	localPath := filepath.Join(repoDir, ".entire", "settings.local.json")
	raw, source, ok := rawCheckpointSettingsBlock(localPath)
	if !ok {
		raw, source, ok = rawCheckpointSettingsBlock(basePath)
	}
	if !ok {
		// Retain the in-memory fallback for focused callers that do not create a
		// settings file. Production callers resolve from the raw file so strict
		// unknown-field handling stays identical to Entire's loader.
		if base.Checkpoints == nil {
			return "", false, nil
		}
		if err := validateDirectCheckpointTopology(*base.Checkpoints); err != nil {
			return "", true, err
		}
		return base.Checkpoints.Primary.Type, true, nil
	}

	// Deliberately strict, unlike the brain's own persisted state: this is a
	// hand-edited settings file, where an unknown key is far more often the
	// reader's typo than producer skew, and silently ignoring it would apply a
	// checkpoint topology they did not ask for.
	var selected entireCheckpointsSettings
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&selected); err != nil {
		return "", true, fmt.Errorf("parse %s checkpoints: %w", source, err)
	}
	if err := validateDirectCheckpointTopology(selected); err != nil {
		return "", true, fmt.Errorf("%s: %w", source, err)
	}
	return selected.Primary.Type, true, nil
}

// rawCheckpointSettingsBlock deliberately mirrors Entire's fail-soft envelope
// extraction: an absent/unreadable/syntactically-invalid whole file contributes
// no checkpoint selection, while a present checkpoints block is decoded
// strictly by configuredCheckpointPrimary.
func rawCheckpointSettingsBlock(filePath string) (json.RawMessage, string, bool) {
	data, err := readSettingsFileConfined(filePath)
	if err != nil {
		return nil, filePath, false
	}
	var envelope struct {
		Checkpoints json.RawMessage `json:"checkpoints"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil || len(envelope.Checkpoints) == 0 {
		return nil, filePath, false
	}
	return envelope.Checkpoints, filePath, true
}

func readSettingsFileConfined(filePath string) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(filePath))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(filepath.Base(filePath))
}

func validateDirectCheckpointTopology(selected entireCheckpointsSettings) error {
	if selected.Primary.Type == "" {
		return errors.New("checkpoints.primary.type is required")
	}
	if selected.Primary.Type != checkpointBackendGitBranch && selected.Primary.Type != checkpointBackendGitRefs {
		return fmt.Errorf("checkpoint primary backend %q is not supported by direct local reads", selected.Primary.Type)
	}
	seen := map[string]struct{}{selected.Primary.Type: {}}
	for i, mirror := range selected.Mirrors {
		if mirror.Type == "" {
			return fmt.Errorf("checkpoints.mirrors[%d].type is required", i)
		}
		if mirror.Type != checkpointBackendGitBranch && mirror.Type != checkpointBackendGitRefs {
			return fmt.Errorf("checkpoint mirror backend %q is not supported by direct local reads", mirror.Type)
		}
		if _, exists := seen[mirror.Type]; exists {
			return fmt.Errorf("checkpoint backend %q is configured more than once", mirror.Type)
		}
		seen[mirror.Type] = struct{}{}
	}
	return nil
}

type loadedLocalCheckpoint struct {
	id        string
	sourceKey string
	source    checkpointSnapshotSource
	selected  map[string]selectedSession
	members   []sessionCheckpoint
	createdAt time.Time
}

// loadLocalCheckpointUnionSnapshot reads the same local persistent-store view
// as Entire's kind-routing store without invoking Entire or fetching objects.
// The aggregate git-branch tree and each git-refs checkpoint use different tree
// roots, so every selected session retains a source key for later transcript
// reads. This also prevents equal virtual paths from colliding during migration.
func loadLocalCheckpointUnionSnapshot(ctx context.Context, runner CommandRunner, repoDir, primary string, raw bool, limit int, branchDestinations checkpointBranchDestinations, progress func(exportProgress), cache *checkpointMetadataCache, localOnly bool) (*checkpointSnapshot, []string, error) {
	if primary == "" {
		primary = checkpointBackendGitBranch
	}
	if primary != checkpointBackendGitBranch && primary != checkpointBackendGitRefs {
		return nil, nil, fmt.Errorf("%w: unsupported local checkpoint primary %q", errCheckpointSnapshotUnavailable, primary)
	}
	reportExportStatus(progress, "reading local checkpoint stores")

	branchSources, branchWarnings, branchEnumerated := loadAggregateCheckpointSources(ctx, runner, repoDir, localOnly, cache)
	refSources, refWarnings, refEnumerated := loadPerCheckpointSources(ctx, runner, repoDir, localOnly, cache)
	warnings := append(branchWarnings, refWarnings...)

	ids := make(map[string]struct{}, len(branchSources)+len(refSources))
	for id := range branchSources {
		ids[id] = struct{}{}
	}
	for id := range refSources {
		ids[id] = struct{}{}
	}
	if len(ids) == 0 {
		if branchEnumerated && refEnumerated {
			// Both namespaces listed and both are empty. Nothing has been
			// captured here yet; that is a state, not a fault.
			return nil, warnings, fmt.Errorf("%w: %w", errCheckpointSnapshotUnavailable, errCheckpointCatalogEmpty)
		}
		return nil, warnings, fmt.Errorf("%w: no local checkpoint refs readable", errCheckpointSnapshotUnavailable)
	}

	sortedIDs := make([]string, 0, len(ids))
	for id := range ids {
		sortedIDs = append(sortedIDs, id)
	}
	sort.Strings(sortedIDs)
	loaded := make([]loadedLocalCheckpoint, 0, len(sortedIDs))
	unreadable := make(map[string]struct{})
	for _, id := range sortedIDs {
		var candidates []checkpointSnapshotSource
		if clibase.IsCheckpointID(id) {
			if primary == checkpointBackendGitRefs {
				if source, ok := refSources[id]; ok {
					candidates = append(candidates, source)
				}
				if source, ok := branchSources[id]; ok {
					candidates = append(candidates, source)
				}
			} else if source, ok := branchSources[id]; ok {
				// Legacy IDs are authoritative on git-branch when it is primary.
				candidates = append(candidates, source)
			}
		} else if source, ok := refSources[id]; ok {
			// ULIDs are kind-routed exclusively to git-refs under either primary.
			candidates = append(candidates, source)
		}
		if len(candidates) == 0 {
			unreadable[id] = struct{}{}
			warnings = append(warnings, fmt.Sprintf("%s: skipped checkpoint %s because no configured local backend could read it", checkpointScopeIncompleteCode, id))
			continue
		}

		var candidateWarnings []string
		resolved := false
		for _, source := range candidates {
			reader := &checkpointBlobReader{
				runner:      runner,
				gitDir:      source.GitDir,
				ref:         source.Ref,
				virtualRoot: source.VirtualRoot,
				actualRoot:  source.ActualRoot,
				localOnly:   source.LocalOnly,
				oids:        source.OIDs,
				cache:       cache,
			}
			if cache != nil && len(source.OIDs) > 0 {
				cache.active = true
			}
			selected, members, _, sourceWarnings, err := readCheckpointSnapshotMetadata(ctx, reader, v1TranscriptFileName, source.TreePaths, 0, branchDestinations, nil)
			candidateWarnings = append(candidateWarnings, sourceWarnings...)
			if err != nil {
				candidateWarnings = append(candidateWarnings, fmt.Sprintf("checkpoint ref %s unreadable for %s: %v", source.Ref, id, err))
				continue
			}

			sourceKey := source.Ref + "\x00" + id
			var createdAt time.Time
			for key, session := range selected {
				if session.CheckpointID != id {
					delete(selected, key)
					continue
				}
				session.SourceKey = sourceKey
				selected[key] = session
				if session.CreatedAt.After(createdAt) {
					createdAt = session.CreatedAt
				}
			}
			if createdAt.IsZero() {
				if ulidTime, ok := checkpointULIDTime(id); ok {
					createdAt = ulidTime
				}
			}
			if len(selected) == 0 {
				candidateWarnings = append(candidateWarnings, fmt.Sprintf("checkpoint ref %s contained no matching sessions for %s", source.Ref, id))
				continue
			}
			kept := members[:0]
			for _, member := range members {
				if member.CheckpointID != id {
					continue
				}
				member.SourceKey = sourceKey
				kept = append(kept, member)
			}
			loaded = append(loaded, loadedLocalCheckpoint{id: id, sourceKey: sourceKey, source: source, selected: selected, members: kept, createdAt: createdAt})
			resolved = true
			break
		}
		if !resolved {
			unreadable[id] = struct{}{}
			warnings = append(warnings, fmt.Sprintf("%s: skipped unreadable local checkpoint %s", checkpointScopeIncompleteCode, id))
		}
		warnings = append(warnings, candidateWarnings...)
	}
	if len(loaded) == 0 {
		if len(unreadable) > 0 {
			return nil, warnings, fmt.Errorf("%w: %s: %w (%d requested)", errCheckpointSnapshotUnavailable, checkpointScopeIncompleteCode, errLocalCheckpointsUnreadable, len(unreadable))
		}
		return nil, warnings, fmt.Errorf("%w: local checkpoint stores contained no readable sessions", errCheckpointSnapshotUnavailable)
	}

	sort.SliceStable(loaded, func(i, j int) bool {
		if !loaded[i].createdAt.Equal(loaded[j].createdAt) {
			return loaded[i].createdAt.After(loaded[j].createdAt)
		}
		return loaded[i].id > loaded[j].id
	})
	if limit > 0 && len(loaded) > limit {
		loaded = loaded[:limit]
		warnings = append(warnings, fmt.Sprintf("checkpoint ref discovery capped at %d checkpoints; rerun with --checkpoint-limit <N> to inspect more", limit))
	}

	selected := make(map[string]selectedSession)
	sources := make(map[string]checkpointSnapshotSource, len(loaded))
	treePaths := make(map[string]struct{})
	var members []sessionCheckpoint
	for _, checkpoint := range loaded {
		sources[checkpoint.sourceKey] = checkpoint.source
		for path := range checkpoint.source.TreePaths {
			treePaths[path] = struct{}{}
		}
		members = append(members, checkpoint.members...)
		for key, candidate := range checkpoint.selected {
			current, exists := selected[key]
			if !exists || shouldReplaceSession(current, candidate) {
				selected[key] = candidate
			}
		}
	}
	transcriptFileName := v1TranscriptFileName
	transcriptMode := "raw"
	if !raw {
		var compactWarnings []string
		transcriptMode, compactWarnings = useCompactTranscripts(selected, members)
		warnings = append(warnings, compactWarnings...)
		if transcriptMode == "compact" {
			transcriptFileName = v1CompactTranscriptFileName
		}
	}

	first := loaded[0].source
	return &checkpointSnapshot{
		GitDir:                first.GitDir,
		Ref:                   first.Ref,
		Version:               checkpointStorageV1,
		TranscriptMode:        transcriptMode,
		TranscriptFileName:    transcriptFileName,
		Selected:              selected,
		SessionCheckpoints:    members,
		CheckpointCount:       len(loaded),
		TreePaths:             treePaths,
		Sources:               sources,
		UnreadableCheckpoints: unreadable,
	}, warnings, nil
}

// useCompactTranscripts points a snapshot at the compact transcripts the CLI
// stored, when it can do so for EVERY session, and reports the resulting
// transcript mode plus any warning the caller should carry.
//
// v1 checkpoints do carry a compact transcript: the CLI writes transcript.jsonl
// into the session directory beside full.jsonl and records the pointer in the
// root summary's sessions[].compact_transcript. It is not universal, though —
// compaction is best-effort, so a non-compactable, empty, or oversized
// transcript has no pointer, and neither does anything written by a CLI that
// predates it.
//
// The switch is all-or-nothing because one export manifest carries ONE
// transcript_mode: mixing compact and raw transcripts under a single label
// would misdescribe every file on the losing side. When any session is missing
// its compact transcript the whole export stays raw and says so, rather than
// silently handing back raw bytes under a "compact" label — which is exactly
// what the reader used to do, unconditionally, for every v1 checkpoint.
func useCompactTranscripts(selected map[string]selectedSession, members []sessionCheckpoint) (string, []string) {
	total := 0
	missing := 0
	for _, session := range selected {
		total++
		if session.CompactTranscriptPath == "" {
			missing++
		}
	}
	for _, member := range members {
		if member.CompactTranscriptPath == "" {
			missing++
		}
	}
	if total == 0 {
		return "raw", nil
	}
	if missing > 0 {
		return "raw", []string{fmt.Sprintf("compact transcripts unavailable for %d of %d exported v1 sessions; exported raw full.jsonl logs", missing, total)}
	}
	for key, session := range selected {
		session.SourceTranscriptPath = session.CompactTranscriptPath
		selected[key] = session
	}
	for i := range members {
		members[i].TranscriptPath = members[i].CompactTranscriptPath
	}
	return "compact", []string{"exporting compact transcripts directly from complete local checkpoint store union"}
}

// loadAggregateCheckpointSources reads the git-branch backend's aggregate
// checkpoint refs and returns one source per checkpoint ID found.
//
// It reads EVERY candidate ref and unions the results, first ref wins per
// checkpoint ID. entire/checkpoints/v1 is an ordinary branch, so the local ref
// and origin's tracking ref diverge in both directions: the CLI advances the
// local ref only under its own confinement rules, and checkpoints pushed from
// another clone reach origin's tracking ref without ever touching this one.
// Stopping at the first ref that yielded anything therefore hid every
// origin-only checkpoint behind a single stale local one, and reported success
// while doing it — the caller's contract is a complete union of the local
// stores, and the export manifest says so.
// loadAggregateCheckpointSources also reports whether the aggregate namespace
// was ENUMERATED: the ref list resolved and every ref that exists was readable.
// A repository that simply has no aggregate checkpoint ref enumerates cleanly
// with no sources, which is the difference between "nothing captured yet" and
// "the catalog is broken".
func loadAggregateCheckpointSources(ctx context.Context, runner CommandRunner, repoDir string, localOnly bool, cache *checkpointMetadataCache) (map[string]checkpointSnapshotSource, []string, bool) {
	sources := make(map[string]checkpointSnapshotSource)
	var deferredErrors []string
	var warnings []string
	candidates := aggregateCheckpointRefs(ctx, runner, repoDir, localOnly)
	present, enumerated := existingAggregateCheckpointRefs(ctx, runner, repoDir, localOnly, candidates)
	for _, ref := range candidates {
		if enumerated {
			if _, ok := present[ref]; !ok {
				// The ref does not exist. That is the ordinary shape of a repo
				// with no checkpoints and must not be charged as a read fault.
				continue
			}
		}
		pathsOut, oids, stderr, err := listCheckpointTree(ctx, runner, repoDir, localOnly, ref, cache != nil)
		if err != nil {
			enumerated = false
			deferredErrors = append(deferredErrors, fmt.Sprintf("checkpoint ref %s unavailable: %v", ref, err))
			continue
		}
		paths := treePathSet(pathsOut)
		for _, id := range checkpointIDsFromTreeListing(pathsOut) {
			// First ref wins: the local ref keeps precedence for a checkpoint
			// both refs carry, as before.
			if _, seen := sources[id]; seen {
				continue
			}
			root := checkpointPath(id)
			sourcePaths := pathsUnderCheckpointRoot(paths, root)
			if len(sourcePaths) == 0 {
				continue
			}
			sources[id] = checkpointSnapshotSource{
				GitDir:      repoDir,
				Ref:         ref,
				VirtualRoot: root,
				ActualRoot:  root,
				TreePaths:   sourcePaths,
				OIDs:        oidsUnderCheckpointRoot(oids, root),
				LocalOnly:   localOnly,
			}
		}
		warnings = append(warnings, warningLines("checkpoint ref "+ref, stderr)...)
	}
	if len(sources) > 0 {
		return sources, warnings, enumerated
	}
	return sources, append(warnings, deferredErrors...), enumerated
}

// existingAggregateCheckpointRefs resolves which of the candidate aggregate
// refs actually exist, in one call. It answers the question `ls-tree` cannot:
// ls-tree fails the same way for "this ref is not here" and "this ref is
// corrupt", and telling a first-run repository its catalog is unreadable
// because a ref it never had is missing is the whole defect. The second return
// is false when existence itself could not be established, which keeps every
// caller on the conservative path.
func existingAggregateCheckpointRefs(ctx context.Context, runner CommandRunner, repoDir string, localOnly bool, candidates []string) (map[string]struct{}, bool) {
	if len(candidates) == 0 {
		return map[string]struct{}{}, true
	}
	args := append([]string{"for-each-ref", "--format=%(refname)"}, candidates...)
	stdout, _, err := runCheckpointGitWithPolicy(ctx, runner, repoDir, localOnly, args...)
	if err != nil {
		return nil, false
	}
	present := make(map[string]struct{}, len(candidates))
	for _, line := range strings.Split(string(stdout), "\n") {
		if ref := strings.TrimSpace(line); ref != "" {
			present[ref] = struct{}{}
		}
	}
	return present, true
}

// loadPerCheckpointSources also reports whether the per-checkpoint ref
// namespace was enumerable at all. An empty namespace that listed cleanly is
// a repository with no checkpoints; a namespace that would not list is a fault.
func loadPerCheckpointSources(ctx context.Context, runner CommandRunner, repoDir string, localOnly bool, cache *checkpointMetadataCache) (map[string]checkpointSnapshotSource, []string, bool) {
	sources := make(map[string]checkpointSnapshotSource)
	refs, warnings, err := probeLocalPerCheckpointRefs(ctx, runner, repoDir, localOnly)
	if err != nil {
		return sources, warnings, false
	}
	ids := make([]string, 0, len(refs))
	for id := range refs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		ref := refs[id]
		pathsOut, oids, treeStderr, treeErr := listCheckpointTree(ctx, runner, repoDir, localOnly, ref, cache != nil)
		if treeErr != nil {
			warnings = append(warnings, fmt.Sprintf("checkpoint ref %s unreadable: %v", ref, treeErr))
			sources[id] = checkpointSnapshotSource{
				GitDir:      repoDir,
				Ref:         ref,
				VirtualRoot: checkpointPath(id),
				TreePaths:   map[string]struct{}{},
				LocalOnly:   localOnly,
			}
			continue
		}
		warnings = append(warnings, warningLines("checkpoint ref "+ref, treeStderr)...)
		root := checkpointPath(id)
		virtualPaths := virtualizePerCheckpointTree(treePathSet(pathsOut), root)
		var virtualOIDs map[string]string
		if len(oids) > 0 {
			virtualOIDs = virtualizePerCheckpointOIDs(oids, root)
		}
		sources[id] = checkpointSnapshotSource{
			GitDir:      repoDir,
			Ref:         ref,
			VirtualRoot: root,
			TreePaths:   virtualPaths,
			OIDs:        virtualOIDs,
			LocalOnly:   localOnly,
		}
	}
	return sources, warnings, true
}

func probeLocalPerCheckpointRefs(ctx context.Context, runner CommandRunner, repoDir string, localOnly bool) (map[string]string, []string, error) {
	refs := make(map[string]string)
	stdout, stderr, err := runCheckpointGitWithPolicy(ctx, runner, repoDir, localOnly, "for-each-ref", "--format=%(refname)", checkpointRefPrefix)
	warnings := warningLines("checkpoint refs", stderr)
	if err != nil {
		warnings = append(warnings, "checkpoint ref namespace unavailable: "+err.Error())
		return refs, warnings, err
	}
	for _, line := range strings.Split(string(stdout), "\n") {
		ref := strings.TrimSpace(line)
		id, ok := checkpointIDFromRefName(ref)
		if !ok {
			continue
		}
		refs[id] = ref
	}
	return refs, warnings, nil
}

// listCheckpointTree lists ref once. When object ids are wanted, the names come
// from that same listing, because a second call could straddle a ref move and
// leave a path with no consistent answer. If ids cannot be read, the names-only
// listing still serves and the source simply goes uncached and unpinned.
func listCheckpointTree(ctx context.Context, runner CommandRunner, repoDir string, localOnly bool, ref string, wantOIDs bool) (names []byte, oids map[string]string, stderr []byte, err error) {
	if wantOIDs {
		out, outStderr, oidErr := runCheckpointGitWithPolicy(ctx, runner, repoDir, localOnly, "ls-tree", "-r", ref)
		if oidErr == nil && len(bytes.TrimSpace(out)) == 0 {
			return nil, nil, outStderr, nil // an empty tree, which is an answer
		}
		if oidErr == nil {
			if oids = treePathOIDs(out); len(oids) > 0 {
				paths := make([]string, 0, len(oids))
				for path := range oids {
					paths = append(paths, path)
				}
				sort.Strings(paths)
				return []byte(strings.Join(paths, "\n") + "\n"), oids, outStderr, nil
			}
		}
	}
	names, stderr, err = runCheckpointGitWithPolicy(ctx, runner, repoDir, localOnly, "ls-tree", "-r", "--name-only", ref)
	return names, nil, stderr, err
}

func runCheckpointGitWithPolicy(ctx context.Context, runner CommandRunner, repoDir string, localOnly bool, args ...string) ([]byte, []byte, error) {
	if localOnly {
		return runCheckpointGitLocal(ctx, runner, repoDir, args...)
	}
	return runner.Run(ctx, repoDir, "git", args...)
}

func pathsUnderCheckpointRoot(paths map[string]struct{}, root string) map[string]struct{} {
	subset := make(map[string]struct{})
	prefix := strings.Trim(root, "/") + "/"
	for candidate := range paths {
		if strings.HasPrefix(candidate, prefix) {
			subset[candidate] = struct{}{}
		}
	}
	return subset
}

func oidsUnderCheckpointRoot(oids map[string]string, root string) map[string]string {
	subset := make(map[string]string)
	prefix := strings.Trim(root, "/") + "/"
	for candidate, oid := range oids {
		if strings.HasPrefix(candidate, prefix) {
			subset[candidate] = oid
		}
	}
	return subset
}

func virtualizePerCheckpointTree(paths map[string]struct{}, root string) map[string]struct{} {
	virtual := make(map[string]struct{}, len(paths))
	for candidate := range paths {
		candidate = strings.Trim(candidate, "/")
		if candidate == "" || candidate == "." || candidate == ".." || strings.HasPrefix(candidate, "../") {
			continue
		}
		virtual[path.Join(root, candidate)] = struct{}{}
	}
	return virtual
}

func virtualizePerCheckpointOIDs(oids map[string]string, root string) map[string]string {
	virtual := make(map[string]string, len(oids))
	for candidate, oid := range oids {
		candidate = strings.Trim(candidate, "/")
		if candidate == "" || candidate == "." || candidate == ".." || strings.HasPrefix(candidate, "../") {
			continue
		}
		virtual[path.Join(root, candidate)] = oid
	}
	return virtual
}

func loadCheckpointSnapshotFromGitDirPolicy(ctx context.Context, runner CommandRunner, gitDir, ref string, version int, transcriptFileName, mode string, limit int, branchDestinations checkpointBranchDestinations, progress func(exportProgress), cache *checkpointMetadataCache, localOnly bool) (*checkpointSnapshot, []string, error) {
	reportExportStatus(progress, "reading checkpoint tree")
	var stdout, stderr []byte
	var err error
	if localOnly {
		stdout, stderr, err = runCheckpointGitLocal(ctx, runner, gitDir, "ls-tree", "-r", "--name-only", ref)
	} else {
		stdout, stderr, err = runner.Run(ctx, gitDir, "git", "ls-tree", "-r", "--name-only", ref)
	}
	if err != nil {
		warnings := warningLines("checkpoint ref "+ref, stderr)
		return nil, warnings, fmt.Errorf("%w: read checkpoint ref %s: %v", errCheckpointSnapshotUnavailable, ref, err)
	}
	treePaths := treePathSet(stdout)
	reader := &checkpointBlobReader{runner: runner, gitDir: gitDir, ref: ref, localOnly: localOnly}
	if cache != nil {
		// One extra ls-tree resolves the object id for each metadata path,
		// keying the cache. Negligible next to the thousands of cat-file calls
		// it lets us skip. Failure to read object ids just disables caching.
		var oidOut []byte
		var oidErr error
		if localOnly {
			oidOut, _, oidErr = runCheckpointGitLocal(ctx, runner, gitDir, "ls-tree", "-r", ref)
		} else {
			oidOut, _, oidErr = runner.Run(ctx, gitDir, "git", "ls-tree", "-r", ref)
		}
		if oidErr == nil {
			reader.oids = treePathOIDs(oidOut)
			reader.cache = cache
			cache.active = true // caching genuinely ran this pass; safe to persist
		}
	}
	selected, members, checkpointCount, warnings, err := readCheckpointSnapshotMetadata(ctx, reader, transcriptFileName, treePaths, limit, branchDestinations, progress)
	if err != nil {
		return nil, append(warnings, warningLines("checkpoint ref "+ref, stderr)...), err
	}
	warnings = append(warnings, warningLines("checkpoint ref "+ref, stderr)...)
	sourceKey := ref + "\x00aggregate"
	for key, session := range selected {
		session.SourceKey = sourceKey
		selected[key] = session
	}
	for i := range members {
		members[i].SourceKey = sourceKey
	}
	source := checkpointSnapshotSource{
		GitDir:    gitDir,
		Ref:       ref,
		TreePaths: treePaths,
		OIDs:      reader.oids,
		LocalOnly: localOnly,
	}
	return &checkpointSnapshot{
		GitDir:             gitDir,
		Ref:                ref,
		Version:            version,
		TranscriptMode:     mode,
		TranscriptFileName: transcriptFileName,
		Selected:           selected,
		SessionCheckpoints: members,
		CheckpointCount:    checkpointCount,
		TreePaths:          treePaths,
		Sources:            map[string]checkpointSnapshotSource{sourceKey: source},
	}, warnings, nil
}

func readCheckpointSnapshotMetadata(ctx context.Context, reader *checkpointBlobReader, transcriptFileName string, treePaths map[string]struct{}, limit int, branchDestinations checkpointBranchDestinations, progress func(exportProgress)) (map[string]selectedSession, []sessionCheckpoint, int, []string, error) {
	checkpointIDs := make(map[string]struct{})
	sessionMetadataPaths := make([]string, 0)
	rootMetadataPaths := make([]string, 0)
	var warnings []string

	for path := range treePaths {
		if checkpointID, ok := checkpointIDFromRootMetadataPath(path); ok {
			checkpointIDs[checkpointID] = struct{}{}
			rootMetadataPaths = append(rootMetadataPaths, path)
			continue
		}

		checkpointID, _, ok := sessionMetadataPathParts(path)
		if !ok {
			continue
		}
		checkpointIDs[checkpointID] = struct{}{}
		sessionMetadataPaths = append(sessionMetadataPaths, path)
	}
	sort.Strings(sessionMetadataPaths)
	sort.Strings(rootMetadataPaths)

	allowed := limitedCheckpointSet(checkpointIDs, limit)
	metadataProgressTotal := countAllowedSnapshotMetadataPaths(rootMetadataPaths, sessionMetadataPaths, allowed)
	metadataProgressCurrent := 0
	reportMetadataProgress := func(sessions int) {
		if metadataProgressTotal <= 0 {
			return
		}
		reportExportItemProgress(progress, "reading checkpoint metadata", metadataProgressCurrent, metadataProgressTotal, "metadata file", sessions)
	}
	advanceMetadataProgress := func(sessions int) {
		metadataProgressCurrent++
		reportMetadataProgress(sessions)
	}
	reportMetadataProgress(0)

	rootMetadataByCheckpoint, transcriptPathsByMetadata, compactPathsByMetadata, branchByCheckpoint, unsafeCheckpointIDs, rootWarnings := readRootMetadataForSnapshot(ctx, reader, rootMetadataPaths, allowed, func() {
		advanceMetadataProgress(0)
	})
	warnings = append(warnings, rootWarnings...)

	selected := make(map[string]selectedSession)
	var members []sessionCheckpoint
	checkpointsWithSessionMetadata := make(map[string]struct{})
	missingTranscriptCount := 0

	for _, path := range sessionMetadataPaths {
		checkpointID, sessionIndex, _ := sessionMetadataPathParts(path)
		if _, ok := allowed[checkpointID]; !ok {
			continue
		}
		if _, unsafe := unsafeCheckpointIDs[checkpointID]; unsafe {
			advanceMetadataProgress(len(selected))
			continue
		}
		checkpointsWithSessionMetadata[checkpointID] = struct{}{}
		progressed := false
		deferProgress := func() {
			if !progressed {
				progressed = true
				advanceMetadataProgress(len(selected))
			}
		}

		transcriptPath := transcriptPathsByMetadata[path]
		if transcriptPath == "" {
			transcriptPath = snapshotTranscriptPath(checkpointID, sessionIndex, transcriptFileName)
		}
		if !hasSnapshotTranscript(transcriptPath, treePaths) {
			missingTranscriptCount++
			deferProgress()
			continue
		}

		data, err := reader.read(ctx, path)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("skipped checkpoint %s session %d: read metadata: %v", checkpointID, sessionIndex, err))
			deferProgress()
			continue
		}
		var meta checkpointExportSession
		if err := json.Unmarshal(data, &meta); err != nil {
			warnings = append(warnings, fmt.Sprintf("skipped checkpoint %s session %d: parse metadata: %v", checkpointID, sessionIndex, err))
			deferProgress()
			continue
		}
		compactPath := compactPathsByMetadata[path]
		if compactPath != "" && !hasSnapshotTranscript(compactPath, treePaths) {
			// The summary points at a compact transcript this ref does not
			// carry. Treat it as absent rather than exporting a dangling path.
			compactPath = ""
		}
		if candidate, ok := addSnapshotSession(selected, checkpointID, sessionIndex, transcriptPath, compactPath, meta, branchByCheckpoint[checkpointID], branchDestinations); ok {
			members = append(members, sessionCheckpointOf(candidate))
		}
		deferProgress()
	}

	for _, path := range rootMetadataPaths {
		checkpointID, ok := checkpointIDFromRootMetadataPath(path)
		if !ok {
			continue
		}
		if _, ok := allowed[checkpointID]; !ok {
			continue
		}
		if _, unsafe := unsafeCheckpointIDs[checkpointID]; unsafe {
			continue
		}
		if _, ok := checkpointsWithSessionMetadata[checkpointID]; ok {
			continue
		}

		transcriptPath := snapshotRootTranscriptPath(checkpointID, transcriptFileName)
		if !hasSnapshotTranscript(transcriptPath, treePaths) {
			missingTranscriptCount++
			continue
		}

		data := rootMetadataByCheckpoint[checkpointID]
		if data == nil {
			continue
		}
		var meta checkpointExportSession
		if err := json.Unmarshal(data, &meta); err != nil {
			warnings = append(warnings, fmt.Sprintf("skipped checkpoint %s root metadata: parse metadata: %v", checkpointID, err))
			continue
		}
		if candidate, ok := addSnapshotSession(selected, checkpointID, 0, transcriptPath, "", meta, branchByCheckpoint[checkpointID], branchDestinations); ok {
			members = append(members, sessionCheckpointOf(candidate))
		}
		reportMetadataProgress(len(selected))
	}

	if missingTranscriptCount > 0 {
		warnings = append(warnings, fmt.Sprintf("skipped %d session metadata entries with no transcript bytes in %s", missingTranscriptCount, reader.ref))
	}

	if len(selected) == 0 {
		return nil, nil, limitedCheckpointCount(len(checkpointIDs), limit), warnings, fmt.Errorf("%w: checkpoint ref %s contained no readable sessions", errCheckpointSnapshotUnavailable, reader.ref)
	}

	if limit > 0 && len(checkpointIDs) > limit {
		warnings = append(warnings, fmt.Sprintf("checkpoint ref discovery capped at %d checkpoints; rerun with --checkpoint-limit <N> to inspect more", limit))
	}
	return selected, members, limitedCheckpointCount(len(checkpointIDs), limit), warnings, nil
}

// sessionCheckpointOf projects a read session onto its membership record.
func sessionCheckpointOf(candidate selectedSession) sessionCheckpoint {
	return sessionCheckpoint{
		CheckpointID:          candidate.CheckpointID,
		SessionID:             candidate.SessionID,
		SessionIndex:          candidate.SessionIndex,
		Branch:                candidate.Branch,
		TranscriptPath:        candidate.SourceTranscriptPath,
		CompactTranscriptPath: candidate.CompactTranscriptPath,
	}
}

func limitedCheckpointCount(count, limit int) int {
	if limit > 0 && count > limit {
		return limit
	}
	return count
}

func countAllowedSnapshotMetadataPaths(rootMetadataPaths, sessionMetadataPaths []string, allowed map[string]struct{}) int {
	total := 0
	for _, path := range rootMetadataPaths {
		checkpointID, ok := checkpointIDFromRootMetadataPath(path)
		if !ok {
			continue
		}
		if _, ok := allowed[checkpointID]; ok {
			total++
		}
	}
	for _, path := range sessionMetadataPaths {
		checkpointID, _, ok := sessionMetadataPathParts(path)
		if !ok {
			continue
		}
		if _, ok := allowed[checkpointID]; ok {
			total++
		}
	}
	return total
}

func readRootMetadataForSnapshot(ctx context.Context, reader *checkpointBlobReader, rootMetadataPaths []string, allowed map[string]struct{}, progress func()) (map[string][]byte, map[string]string, map[string]string, map[string]string, map[string]struct{}, []string) {
	rootMetadataByCheckpoint := make(map[string][]byte)
	transcriptPathsByMetadata := make(map[string]string)
	compactPathsByMetadata := make(map[string]string)
	branchByCheckpoint := make(map[string]string)
	unsafeCheckpointIDs := make(map[string]struct{})
	metadataOwners := make(map[string]string)
	transcriptOwners := make(map[string]string)
	var warnings []string

	for _, path := range rootMetadataPaths {
		checkpointID, ok := checkpointIDFromRootMetadataPath(path)
		if !ok {
			continue
		}
		if _, ok := allowed[checkpointID]; !ok {
			continue
		}
		if progress != nil {
			progress()
		}
		data, err := reader.read(ctx, path)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("skipped checkpoint %s root metadata: read metadata: %v", checkpointID, err))
			continue
		}
		rootMetadataByCheckpoint[checkpointID] = data

		var summary checkpointSummaryPaths
		if err := json.Unmarshal(data, &summary); err != nil {
			continue
		}
		if summary.Branch != "" {
			branchByCheckpoint[checkpointID] = summary.Branch
		}
		for sessionIndex, session := range summary.Sessions {
			metadataPath, metadataOK := reader.virtualizePointer(checkpointID, session.Metadata)
			if !metadataOK {
				warnings = append(warnings, fmt.Sprintf("skipped unsafe checkpoint %s session file pointer", checkpointID))
				continue
			}
			transcriptPath := ""
			if strings.TrimSpace(session.Transcript) != "" {
				var transcriptOK bool
				transcriptPath, transcriptOK = reader.virtualizePointer(checkpointID, session.Transcript)
				if !transcriptOK {
					warnings = append(warnings, fmt.Sprintf("skipped unsafe checkpoint %s session file pointer", checkpointID))
					continue
				}
			}
			compactPath := ""
			if strings.TrimSpace(session.CompactTranscript) != "" {
				var compactOK bool
				compactPath, compactOK = reader.virtualizePointer(checkpointID, session.CompactTranscript)
				if !compactOK {
					warnings = append(warnings, fmt.Sprintf("skipped unsafe checkpoint %s session file pointer", checkpointID))
					continue
				}
			}
			owner := fmt.Sprintf("%s/%d", checkpointID, sessionIndex)
			if metadataPath != "" {
				if previous, duplicate := metadataOwners[metadataPath]; duplicate && previous != owner {
					unsafeCheckpointIDs[checkpointID] = struct{}{}
				}
				metadataOwners[metadataPath] = owner
			}
			for _, path := range []string{transcriptPath, compactPath} {
				if path == "" {
					continue
				}
				if previous, duplicate := transcriptOwners[path]; duplicate && previous != owner {
					unsafeCheckpointIDs[checkpointID] = struct{}{}
				}
				transcriptOwners[path] = owner
			}
			if metadataPath != "" && transcriptPath != "" {
				transcriptPathsByMetadata[metadataPath] = transcriptPath
			}
			if metadataPath != "" && compactPath != "" {
				compactPathsByMetadata[metadataPath] = compactPath
			}
		}
		if _, unsafe := unsafeCheckpointIDs[checkpointID]; unsafe {
			warnings = append(warnings, fmt.Sprintf("%s: skipped checkpoint %s because its root summary assigns a retained path to multiple sessions", checkpointScopeIncompleteCode, checkpointID))
		}
	}

	return rootMetadataByCheckpoint, transcriptPathsByMetadata, compactPathsByMetadata, branchByCheckpoint, unsafeCheckpointIDs, warnings
}

func (r *checkpointBlobReader) virtualizePointer(checkpointID, storedPath string) (string, bool) {
	storedPath = strings.TrimSpace(filepath.ToSlash(storedPath))
	storedPath = strings.TrimPrefix(storedPath, "/")
	if storedPath == "" {
		return "", false
	}
	clean := path.Clean(storedPath)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || clean != storedPath {
		return "", false
	}
	checkpointRoot := checkpointPath(checkpointID)
	if r.virtualRoot != "" {
		root := strings.Trim(r.virtualRoot, "/")
		if clean == root || strings.HasPrefix(clean, root+"/") {
			return clean, true
		}
		parts := strings.Split(clean, "/")
		if len(parts) >= 2 && isCheckpointRefID(parts[0]+parts[1]) {
			// A per-checkpoint ref stores paths relative to its own root. An
			// aggregate-shaped pointer naming another checkpoint is not relative;
			// reject it instead of accidentally rebasing B beneath A.
			return "", false
		}
		return path.Join(root, clean), true
	}
	if clean == checkpointRoot || strings.HasPrefix(clean, checkpointRoot+"/") {
		return clean, true
	}
	return "", false
}

// addSnapshotSession folds one read (checkpoint, session) pair into the
// per-session selection and returns the candidate it built, so the caller can
// also record the membership that the selection discards.
func addSnapshotSession(selected map[string]selectedSession, checkpointID string, sessionIndex int, transcriptPath, compactTranscriptPath string, meta checkpointExportSession, checkpointBranch string, branchDestinations checkpointBranchDestinations) (selectedSession, bool) {
	if meta.SessionID == "" {
		return selectedSession{}, false
	}
	if meta.CheckpointID != "" && meta.CheckpointID != checkpointID {
		return selectedSession{}, false
	}

	var createdAt time.Time
	if meta.CreatedAt != nil {
		createdAt = *meta.CreatedAt
	}
	sourceBranch := sessionBranch(meta.Branch, checkpointBranch)
	candidate := selectedSession{
		CheckpointID:         checkpointID,
		SessionIndex:         sessionIndex,
		SessionID:            meta.SessionID,
		Branch:               sourceBranch,
		SourceBranch:         sourceBranch,
		Agent:                meta.Agent,
		Model:                meta.Model,
		Kind:                 meta.Kind,
		ReviewSkills:         meta.ReviewSkills,
		CreatedAt:            createdAt,
		TurnID:               meta.TurnID,
		IsTask:               meta.IsTask,
		ToolUseID:            meta.ToolUseID,
		FilesTouched:         meta.FilesTouched,
		TokenUsage:           meta.TokenUsage,
		Summary:              meta.Summary,
		CheckpointsCount:     meta.CheckpointsCount,
		SourceTranscriptPath: transcriptPath,

		CompactTranscriptPath: compactTranscriptPath,
	}

	addSelectedSession(selected, candidate, branchDestinations)
	return candidate, true
}

func addSelectedSession(selected map[string]selectedSession, candidate selectedSession, branchDestinations checkpointBranchDestinations) {
	sourceBranch := candidate.Branch
	candidate.SourceBranch = sourceBranch
	for _, branch := range branchDestinations.BranchesFor(candidate.CheckpointID, sourceBranch) {
		scoped := candidate
		scoped.Branch = branch
		scoped.SourceBranch = sourceBranch

		key := selectedSessionKey(scoped.Branch, scoped.SessionID)
		current, ok := selected[key]
		if !ok || shouldReplaceSession(current, scoped) {
			selected[key] = scoped
		}
	}
}

func (d checkpointBranchDestinations) BranchesFor(checkpointID, metadataBranch string) []string {
	if d.DefaultBranch != "" && len(d.DefaultCheckpointIDs) > 0 {
		if _, ok := d.DefaultCheckpointIDs[checkpointID]; ok {
			return []string{d.DefaultBranch}
		}
	}
	branch := strings.TrimSpace(metadataBranch)
	if branch == "" {
		return []string{""}
	}
	return []string{branch}
}

// limitedCheckpointSet honours the documented "0 means all" contract. Every
// other cap site guards on limit > 0; this one truncated unconditionally, so a
// zero limit selected nothing instead of everything and the export silently
// produced an empty corpus.
func limitedCheckpointSet(ids map[string]struct{}, limit int) map[string]struct{} {
	if limit <= 0 {
		return ids
	}
	sorted := make([]string, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	sort.Strings(sorted)
	if limit > 0 && len(sorted) > limit {
		sorted = sorted[:limit]
	}
	allowed := make(map[string]struct{}, len(sorted))
	for _, id := range sorted {
		allowed[id] = struct{}{}
	}
	return allowed
}

func checkpointIDFromRootMetadataPath(path string) (string, bool) {
	parts := strings.Split(path, "/")
	if len(parts) != 3 || parts[2] != "metadata.json" {
		return "", false
	}
	checkpointID := parts[0] + parts[1]
	return checkpointID, isCheckpointRefID(checkpointID)
}

func sessionMetadataPathParts(path string) (string, int, bool) {
	parts := strings.Split(path, "/")
	if len(parts) != 4 || parts[3] != "metadata.json" {
		return "", 0, false
	}
	checkpointID := parts[0] + parts[1]
	if !isCheckpointRefID(checkpointID) {
		return "", 0, false
	}
	sessionIndex, err := strconv.Atoi(parts[2])
	if err != nil || sessionIndex < 0 {
		return "", 0, false
	}
	return checkpointID, sessionIndex, true
}

func checkpointIDsFromTreeListing(data []byte) []string {
	var ids []string
	for _, line := range strings.Split(string(data), "\n") {
		path := strings.TrimSpace(line)
		parts := strings.Split(path, "/")
		if len(parts) != 3 || parts[2] != "metadata.json" {
			continue
		}
		id := parts[0] + parts[1]
		if isCheckpointRefID(id) {
			ids = append(ids, id)
		}
	}
	return ids
}

func treePathSet(data []byte) map[string]struct{} {
	paths := make(map[string]struct{})
	for _, line := range strings.Split(string(data), "\n") {
		path := strings.TrimSpace(filepath.ToSlash(line))
		if path != "" {
			paths[path] = struct{}{}
		}
	}
	return paths
}

// treePathOIDs parses `git ls-tree -r <ref>` output (mode, type, object-id,
// then a tab and the path) into a path -> object-id map. Lines that do not
// match the expected shape are skipped.
func treePathOIDs(data []byte) map[string]string {
	oids := make(map[string]string)
	for _, line := range strings.Split(string(data), "\n") {
		tab := strings.IndexByte(line, '\t')
		if tab < 0 {
			continue
		}
		fields := strings.Fields(line[:tab])
		if len(fields) < 3 {
			continue
		}
		// Exact names: pinned reads choose blobs from this map, so a file named
		// with a trailing space must not replace the one it resembles.
		path := filepath.ToSlash(line[tab+1:])
		if path != "" {
			oids[path] = fields[2]
		}
	}
	return oids
}

// Version 2 discards entries from the reader that fetched through the moving ref,
// which could record one blob's bytes under another blob's id.
const checkpointMetadataCacheVersion = 2
const checkpointMetadataCachePath = "export/checkpoint-metadata-cache.json.gz"

// checkpointMetadataCache memoizes checkpoint metadata blobs by their git
// object id so a refresh does not re-run `git cat-file` for every checkpoint
// and session on every export. Checkpoint history is append-only and
// content-addressed, so an object id present from a previous run is guaranteed
// to carry identical bytes — making the cache safe by construction. prev holds
// entries loaded from disk; next accumulates the entries actually seen this
// run and is what gets persisted (so blobs for dropped checkpoints age out).
type checkpointMetadataCache struct {
	prev   map[string][]byte
	next   map[string][]byte
	active bool // true once a reader actually populated `next` this run
}

type checkpointMetadataCacheFile struct {
	Version int               `json:"version"`
	Blobs   map[string][]byte `json:"blobs"`
}

func newCheckpointMetadataCache(prev map[string][]byte) *checkpointMetadataCache {
	if prev == nil {
		prev = map[string][]byte{}
	}
	return &checkpointMetadataCache{prev: prev, next: make(map[string][]byte, len(prev))}
}

// The cache holds the raw bytes of every checkpoint metadata blob, which for a
// large history is hundreds of megabytes of JSON. It is gzip-compressed on disk
// (the content compresses heavily) to keep the footprint reasonable.
func loadCheckpointMetadataCache(path string) *checkpointMetadataCache {
	data, err := os.ReadFile(path)
	if err != nil {
		return newCheckpointMetadataCache(nil)
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return newCheckpointMetadataCache(nil)
	}
	defer gz.Close()
	// Bound the decompressed stream: a gzip decompression bomb (a few KB on disk
	// expanding to terabytes) would otherwise drive the JSON decoder out of memory.
	// Exceeding the cap makes Decode fail, which falls through to rebuilding the
	// cache — the same graceful degradation as any other corrupt-cache case.
	limited := io.LimitReader(gz, clibase.SemanticSnapshotMaxBytes())
	var file checkpointMetadataCacheFile
	if err := json.NewDecoder(limited).Decode(&file); err != nil || file.Version != checkpointMetadataCacheVersion || file.Blobs == nil {
		return newCheckpointMetadataCache(nil)
	}
	return newCheckpointMetadataCache(file.Blobs)
}

func saveCheckpointMetadataCache(path string, cache *checkpointMetadataCache) {
	if cache == nil {
		return
	}
	// If caching never actually ran this pass (e.g. object-id resolution failed),
	// do not clobber a good on-disk cache with an empty blob map — that would
	// silently defeat the cache on the next refresh. The `active` flag cleanly
	// distinguishes "caching disabled" from "legitimately zero blobs".
	if !cache.active {
		return
	}
	file := checkpointMetadataCacheFile{Version: checkpointMetadataCacheVersion, Blobs: cache.next}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if err := json.NewEncoder(gz).Encode(file); err != nil {
		return
	}
	if err := gz.Close(); err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	_ = brainstore.WriteFileAtomic(path, buf.Bytes(), 0o600)
}

// checkpointBlobReader reads checkpoint metadata blobs, consulting an optional
// object-id-keyed cache. When cache is nil it is a thin wrapper over catFile
// and preserves the previous behavior exactly (no extra git calls, no caching).
type checkpointBlobReader struct {
	runner      CommandRunner
	gitDir      string
	ref         string
	virtualRoot string
	actualRoot  string
	localOnly   bool
	oids        map[string]string
	cache       *checkpointMetadataCache
}

func (r *checkpointBlobReader) read(ctx context.Context, virtualPath string) ([]byte, error) {
	actualPath, err := (checkpointSnapshotSource{VirtualRoot: r.virtualRoot, ActualRoot: r.actualRoot}).actualPath(virtualPath)
	if err != nil {
		return nil, err
	}
	if r.cache == nil {
		return catFileWithPolicy(ctx, r.runner, r.gitDir, r.ref, actualPath, r.localOnly)
	}
	oid := r.oids[virtualPath]
	if oid != "" {
		if data, ok := r.cache.prev[oid]; ok {
			r.cache.next[oid] = data
			return data, nil
		}
	}
	// Read the blob the listing named, not whatever the ref holds now: metadata
	// and the transcripts it points at must describe the same tree. A path the
	// listing does not name is absent from that tree, whatever the ref holds now.
	spec := r.ref + ":" + actualPath
	if oid != "" {
		spec = oid
	} else if len(r.oids) > 0 {
		return nil, fmt.Errorf("checkpoint path %s is not in the listing of %s", virtualPath, r.ref)
	}
	data, err := catFileSpecWithPolicy(ctx, r.runner, r.gitDir, spec, r.localOnly)
	if err != nil {
		return nil, err
	}
	if oid != "" {
		r.cache.next[oid] = data
	}
	return data, nil
}

func checkpointPath(checkpointID string) string {
	if len(checkpointID) < 3 {
		return checkpointID
	}
	return checkpointID[:2] + "/" + checkpointID[2:]
}

func snapshotTranscriptPath(checkpointID string, sessionIndex int, transcriptFileName string) string {
	return checkpointPath(checkpointID) + "/" + strconv.Itoa(sessionIndex) + "/" + transcriptFileName
}

func snapshotRootTranscriptPath(checkpointID string, transcriptFileName string) string {
	return checkpointPath(checkpointID) + "/" + transcriptFileName
}

func hasSnapshotTranscript(basePath string, treePaths map[string]struct{}) bool {
	if _, ok := treePaths[basePath]; ok {
		return true
	}
	return len(snapshotTranscriptChunks(basePath, treePaths)) > 0
}

func catFile(ctx context.Context, runner CommandRunner, gitDir, ref, path string) ([]byte, error) {
	return catFileWithPolicy(ctx, runner, gitDir, ref, path, false)
}

func catFileWithPolicy(ctx context.Context, runner CommandRunner, gitDir, ref, filePath string, localOnly bool) ([]byte, error) {
	return catFileSpecWithPolicy(ctx, runner, gitDir, ref+":"+filePath, localOnly)
}

// catFileSpecWithPolicy reads one object named by any git object spec.
func catFileSpecWithPolicy(ctx context.Context, runner CommandRunner, gitDir, spec string, localOnly bool) ([]byte, error) {
	// Batch-capable runners read through one shared `cat-file --batch` child
	// per (gitDir, policy) instead of one exec per blob (COR-2182). "missing"
	// is git's definitive answer and must not be retried per-exec; any other
	// batch error falls back so a broken child only costs speed. Runners
	// without the capability keep the per-exec path: the batch child would
	// bypass their per-call seam.
	if runnerAllowsCatFileBatch(runner) {
		data, err := catFileBatchRead(ctx, gitDir, spec, localOnly)
		if err == nil || errors.Is(err, errGitObjectMissing) {
			return data, err
		}
	}
	var stdout []byte
	var err error
	if localOnly {
		stdout, _, err = runCheckpointGitLocal(ctx, runner, gitDir, "cat-file", "-p", spec)
	} else {
		stdout, _, err = runner.Run(ctx, gitDir, "git", "cat-file", "-p", spec)
	}
	if err != nil {
		return nil, err
	}
	return stdout, nil
}

func checkpointDetail(ctx context.Context, runner CommandRunner, repoDir, entireBinary, checkpointID string) (checkpointExportEnvelope, error) {
	stdout, _, err := runner.Run(ctx, repoDir, entireBinary, "checkpoint", "explain", "--json", checkpointID)
	if err != nil {
		if code := checkpointExplainErrorCode(stdout); code != "" {
			err = &checkpointExplainError{Code: code, err: err}
		}
		return checkpointExportEnvelope{}, fmt.Errorf("read checkpoint json: %w", err)
	}

	var detail checkpointExportEnvelope
	if err := clibase.DecodeHostCLIJSON(stdout, &detail); err != nil {
		return checkpointExportEnvelope{}, fmt.Errorf("parse checkpoint json: %w", err)
	}
	if detail.CheckpointID == "" {
		detail.CheckpointID = checkpointID
	}
	return detail, nil
}

// selectRoutedCheckpointSessionsReporting is the selection pass with each
// failed detail read returned separately, so the export can tell a checkpoint
// no retry will fix from one worth asking about again. complete covers
// everything else that can make the selection partial.
//
// When no listed checkpoint read and every failure was unreadable, the error
// wraps errCheckpointsUnreadable and the selection and failures are still
// returned: what the local store covered may be enough to publish.
func selectRoutedCheckpointSessionsReporting(ctx context.Context, runner CommandRunner, repoDir, entireBinary string, checkpoints []checkpointListEntry, branchDestinations checkpointBranchDestinations, progress func(exportProgress), local *localCheckpointMetadata, breaker *checkpointDetailBreaker) (map[string]selectedSession, []string, bool, []checkpointReadFailure, error) {
	var failures []checkpointReadFailure
	selected := make(map[string]selectedSession)
	var warnings []string
	complete := true
	requestedCheckpointDetails := 0
	readableCheckpointDetails := 0
	breakerSkipped := 0

	// Whatever the local store already accounts for is taken from it; the rest
	// is asked of Entire below, checkpoint by checkpoint as before.
	if local != nil {
		local.seed(selected)
	}

	// The detail reads are the whole cost of this pass — one `checkpoint
	// explain` child per checkpoint, seconds each, thousands of them on a
	// mature repository — and they are independent of one another. A runner
	// that allows it reads them several at a time; the pass below still walks
	// the list in order and takes every decision from it sequentially.
	details := prefetchCheckpointDetails(ctx, runner, repoDir, entireBinary, checkpoints, local, progress, breaker)
	loopProgress := progress
	if details != nil {
		// Already reported while the details were read; reporting again here
		// would walk the same bar back to the start.
		loopProgress = nil
	}

	for i, checkpoint := range checkpoints {
		reportExportProgress(loopProgress, i+1, len(checkpoints), len(selected))
		if !checkpoint.IsLogsOnly {
			warnings = append(warnings, fmt.Sprintf("skipped non-committed checkpoint list entry %s", checkpoint.CheckpointID))
			continue
		}
		if checkpoint.CheckpointID == "" {
			complete = false
			warnings = append(warnings, "skipped checkpoint list entry with no checkpoint_id")
			continue
		}

		if local.covers(checkpoint.CheckpointID) {
			// Its sessions are already in the seeded selection.
			continue
		}

		requestedCheckpointDetails++
		var detail checkpointExportEnvelope
		var detailErr error
		if i < len(details) && details[i].fetched {
			detail, detailErr = details[i].detail, details[i].err
		} else {
			detail, detailErr = breaker.do(func() (checkpointExportEnvelope, error) {
				return checkpointDetail(ctx, runner, repoDir, entireBinary, checkpoint.CheckpointID)
			})
		}
		if detailErr != nil {
			failure := checkpointReadFailure{CheckpointID: checkpoint.CheckpointID, Class: classifyCheckpointReadFailure(detailErr), Err: detailErr}
			if failure.Class == checkpointReadUnreadable {
				failure.Reason = unreadableReason(detailErr)
			}
			// One slow host is one problem: the skips fold into a single
			// counted warning after the loop, not a line per checkpoint.
			if errors.Is(detailErr, errCheckpointDetailBreakerOpen) {
				breakerSkipped++
				// After a coded denial every read would be refused the same
				// key, so the checkpoints left unasked wait with it.
				if breaker.deniedWithCode() {
					failure.Class, failure.Reason = checkpointReadUnreadable, checkpointErrorAuthDenied
				}
				failures = append(failures, failure)
				continue
			}
			failures = append(failures, failure)
			if checkpointReadRefusedCredentials(detailErr) {
				warnings = append(warnings, fmt.Sprintf("%s: skipped checkpoint %s because reading it was refused credentials", checkpointScopeIncompleteCode, checkpoint.CheckpointID))
				continue
			}
			warnings = append(warnings, fmt.Sprintf("%s: skipped checkpoint %s because its routed detail metadata was unreadable", checkpointScopeIncompleteCode, checkpoint.CheckpointID))
			continue
		}
		readableCheckpointDetails++

		for _, session := range detail.Sessions {
			if session.Error != "" {
				complete = false
				warnings = append(warnings, fmt.Sprintf("skipped checkpoint %s session %d: %s", detail.CheckpointID, session.Index, session.Error))
				continue
			}
			if session.SessionID == "" {
				complete = false
				warnings = append(warnings, fmt.Sprintf("skipped checkpoint %s session %d: missing session_id", detail.CheckpointID, session.Index))
				continue
			}

			createdAt := checkpoint.Date
			if session.CreatedAt != nil && !session.CreatedAt.IsZero() {
				createdAt = *session.CreatedAt
			}
			candidate := selectedSession{
				CheckpointID:     detail.CheckpointID,
				SessionIndex:     session.Index,
				SessionID:        session.SessionID,
				Branch:           sessionBranch(session.Branch, detail.Branch),
				Agent:            session.Agent,
				Model:            session.Model,
				Kind:             session.Kind,
				ReviewSkills:     session.ReviewSkills,
				CreatedAt:        createdAt,
				TurnID:           session.TurnID,
				IsTask:           session.IsTask,
				ToolUseID:        session.ToolUseID,
				FilesTouched:     session.FilesTouched,
				TokenUsage:       session.TokenUsage,
				Summary:          session.Summary,
				CheckpointsCount: detail.CheckpointsCount,
			}
			addSelectedSession(selected, candidate, branchDestinations)
		}
		reportExportProgress(loopProgress, i+1, len(checkpoints), len(selected))
	}
	if details != nil {
		reportExportProgress(progress, len(checkpoints), len(checkpoints), len(selected))
	}
	if breakerSkipped > 0 && (breaker.authDenied() || breaker.deniedWithCode()) {
		warnings = append(warnings, fmt.Sprintf(
			"%s: skipped %d checkpoints without asking: a `checkpoint explain` read was refused credentials, and every further read would ask for them again",
			checkpointScopeIncompleteCode, breakerSkipped))
	} else if breakerSkipped > 0 {
		warnings = append(warnings, fmt.Sprintf(
			"%s: skipped %d checkpoints without asking: %d consecutive `checkpoint explain` reads each ran over %s, the shape of the host CLI's remote metadata fetch timing out per checkpoint (entireio/cli#2902) — land that fetch once (the issue names the workaround), then retry",
			checkpointScopeIncompleteCode, breakerSkipped, checkpointDetailSlowTrip, checkpointDetailSlowRead))
	}
	if served := local.count(); served > 0 {
		warnings = append(warnings, fmt.Sprintf("resolved metadata for %d of %d checkpoints from the local checkpoint store; asked Entire about the remaining %d", served, len(checkpoints), requestedCheckpointDetails))
	}
	if requestedCheckpointDetails > 0 && readableCheckpointDetails == 0 {
		err := fmt.Errorf("%s: none of %d listed checkpoints had readable detail metadata", checkpointScopeIncompleteCode, requestedCheckpointDetails)
		if allCheckpointFailuresUnreadable(failures) {
			return selected, warnings, complete, failures, fmt.Errorf("%w: %w", errCheckpointsUnreadable, err)
		}
		return nil, warnings, false, failures, err
	}
	return selected, warnings, complete, failures, nil
}

func allCheckpointFailuresUnreadable(failures []checkpointReadFailure) bool {
	for _, failure := range failures {
		if failure.Class != checkpointReadUnreadable {
			return false
		}
	}
	return len(failures) > 0
}

// routedMetadataRefusal names why a persistent export was refused. The
// invariant is the caller's: an incomplete catalog cannot replace durable
// history, and the published brain stays exactly as it was. What differs is
// the remedy — unreadable metadata is repaired per checkpoint, while a tripped
// slow-host breaker has one useful next step, and "repair unreadable
// checkpoint metadata" would send the reader to hundreds of checkpoints that
// are not broken (entireio/cli#2902).
func routedMetadataRefusal(breakerOpened bool, routedWarnings []string) error {
	if breakerOpened {
		return fmt.Errorf("%s: stopped asking for routed checkpoint details after %d consecutive reads each ran over %s — the host CLI's remote metadata fetch is timing out per checkpoint (entireio/cli#2902); the persistent brain is unchanged. Land that fetch once (the issue names the workaround) and retry, or use --output with a separate directory to export the readable subset; details: %s", checkpointScopeIncompleteCode, checkpointDetailSlowTrip, checkpointDetailSlowRead, strings.Join(routedWarnings, "; "))
	}
	return fmt.Errorf("%s: routed checkpoint metadata was incomplete; refusing to replace the persistent brain; repair unreadable checkpoint metadata and retry, or use --output with a separate directory to export the readable subset; details: %s", checkpointScopeIncompleteCode, strings.Join(routedWarnings, "; "))
}

// routedAuthRefusal is the refusal for a pass the breaker stopped on a
// credential denial. It is not permanent, so the persistent brain is left as
// it is and the caller's backoff applies; the next step is the credential,
// not the checkpoints.
func routedAuthRefusal(routedWarnings []string) error {
	return fmt.Errorf("%s: stopped asking for routed checkpoint details after a read was refused credentials (SSH key, agent or token); the persistent brain is unchanged. Unlock or restore the credential Entire uses for the checkpoint remote and retry; details: %s", checkpointScopeIncompleteCode, strings.Join(routedWarnings, "; "))
}

func shouldReplaceSession(current, candidate selectedSession) bool {
	if candidate.CreatedAt.After(current.CreatedAt) {
		return true
	}
	if current.CreatedAt.Equal(candidate.CreatedAt) {
		if candidate.CheckpointID > current.CheckpointID {
			return true
		}
		if candidate.CheckpointID == current.CheckpointID && candidate.SessionIndex > current.SessionIndex {
			return true
		}
	}
	return false
}

func sessionBranch(sessionBranch, checkpointBranch string) string {
	if strings.TrimSpace(sessionBranch) != "" {
		return strings.TrimSpace(sessionBranch)
	}
	return strings.TrimSpace(checkpointBranch)
}

func selectedSessionKey(branch, sessionID string) string {
	return branch + "\x00" + sessionID
}

func flattenSessions(selected map[string]selectedSession) []exportSession {
	sessions := make([]exportSession, 0, len(selected))
	for _, session := range selected {
		sessions = append(sessions, exportSession{
			SessionID:            session.SessionID,
			Branch:               session.Branch,
			SourceBranch:         session.SourceBranch,
			Agent:                session.Agent,
			Model:                session.Model,
			Kind:                 session.Kind,
			ReviewSkills:         session.ReviewSkills,
			LatestCheckpoint:     session.CheckpointID,
			SessionIndex:         session.SessionIndex,
			CreatedAt:            session.CreatedAt.UTC(),
			TurnID:               session.TurnID,
			IsTask:               session.IsTask,
			ToolUseID:            session.ToolUseID,
			FilesTouched:         session.FilesTouched,
			TokenUsage:           session.TokenUsage,
			Summary:              session.Summary,
			CheckpointsCount:     session.CheckpointsCount,
			SourceTranscriptPath: session.SourceTranscriptPath,
			SourceKey:            session.SourceKey,
		})
	}

	sort.Slice(sessions, func(i, j int) bool {
		if !sessions[i].CreatedAt.Equal(sessions[j].CreatedAt) {
			return sessions[i].CreatedAt.Before(sessions[j].CreatedAt)
		}
		if sessions[i].Branch != sessions[j].Branch {
			return sessions[i].Branch < sessions[j].Branch
		}
		return sessions[i].SessionID < sessions[j].SessionID
	})
	return sessions
}

func applySessionAuthors(sessions []exportSession, authorIndex checkpointAuthorIndex) {
	for i := range sessions {
		sessions[i].Authors = authorIndex.AuthorsFor(sessions[i].LatestCheckpoint)
	}
}

func (i checkpointAuthorIndex) AuthorsFor(checkpointID string) []exportAuthor {
	if len(i.AuthorsByCheckpoint) == 0 {
		return nil
	}
	authors := i.AuthorsByCheckpoint[checkpointID]
	if len(authors) == 0 {
		return nil
	}
	return append([]exportAuthor(nil), authors...)
}

func writeSessionTranscripts(ctx context.Context, runner CommandRunner, repoDir, outputDir, entireBinary string, raw bool, sessions []exportSession, branchDirs map[string]string) ([]string, error) {
	transcriptFlag := "--transcript"
	extension := ".jsonl"
	if raw {
		transcriptFlag = "--raw-transcript"
	}

	var warnings []string
	for i := range sessions {
		session := &sessions[i]
		name := sessionFileName(session.CreatedAt, session.Agent, session.SessionID, session.LatestCheckpoint, extension)
		relPath := filepath.Join(branchDirs[session.Branch], name)

		stdout, stderr, err := runner.Run(ctx, repoDir, entireBinary, "checkpoint", "explain", transcriptFlag, "--session-index", strconv.Itoa(session.SessionIndex), session.LatestCheckpoint)
		if err != nil {
			return nil, fmt.Errorf("export transcript for session %s from checkpoint %s: %w", session.SessionID, session.LatestCheckpoint, err)
		}
		for _, warning := range warningLines("session "+session.SessionID, stderr) {
			warnings = append(warnings, warning)
		}

		if err := writeTranscriptFile(outputDir, relPath, stdout); err != nil {
			return nil, fmt.Errorf("write transcript for session %s: %w", session.SessionID, err)
		}
		session.TranscriptPath = filepath.ToSlash(relPath)
	}
	return warnings, nil
}

// writeSnapshotSessionTranscripts materializes standalone bundles. Unreadable
// blobs are reported as an incomplete export; persistent brains never use this
// writer and retain every session's metadata without reading transcript bytes.
func writeSnapshotSessionTranscripts(ctx context.Context, runner CommandRunner, snapshot *checkpointSnapshot, outputDir string, sessions []exportSession, branchDirs map[string]string) ([]exportSession, []string, bool, error) {
	var warnings []string
	written := make([]exportSession, 0, len(sessions))
	var firstSourceErr error
	for i := range sessions {
		session := &sessions[i]
		name := sessionFileName(session.CreatedAt, session.Agent, session.SessionID, session.LatestCheckpoint, ".jsonl")
		relPath := filepath.Join(branchDirs[session.Branch], name)

		sourcePath := session.SourceTranscriptPath
		if sourcePath == "" {
			sourcePath = snapshotTranscriptPath(session.LatestCheckpoint, session.SessionIndex, snapshot.TranscriptFileName)
		}

		transcript, err := readSnapshotTranscriptFromSource(ctx, runner, snapshot, session.SourceKey, sourcePath)
		if err != nil {
			// Skipping keeps the rest of the export usable, but it also drops
			// this session from the returned list, which is what the caller
			// hands to the stale-file sweep. Report the incompleteness so the
			// caller can hold that sweep back.
			if firstSourceErr == nil {
				firstSourceErr = err
			}
			warnings = append(warnings, fmt.Sprintf("%s: skipped unreadable local checkpoint %s session %d transcript", checkpointScopeIncompleteCode, session.LatestCheckpoint, session.SessionIndex))
			continue
		}

		if err := writeTranscriptFile(outputDir, relPath, transcript); err != nil {
			return nil, warnings, false, fmt.Errorf("write transcript for session %s: %w", session.SessionID, err)
		}
		session.TranscriptPath = filepath.ToSlash(relPath)
		written = append(written, *session)
	}
	if len(sessions) > 0 && len(written) == 0 && firstSourceErr != nil {
		return nil, warnings, false, fmt.Errorf("%w: %s: none of the requested checkpoint transcripts were readable: %v", errCheckpointSnapshotUnavailable, checkpointScopeIncompleteCode, firstSourceErr)
	}
	return written, warnings, firstSourceErr == nil, nil
}

func writeTranscriptFile(outputDir, relPath string, data []byte) error {
	clean := filepath.Clean(filepath.FromSlash(relPath))
	if filepath.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("unsafe transcript path: %s", relPath)
	}
	dir := filepath.Dir(clean)
	if dir != "." {
		if err := clibase.RejectExistingSymlinkPathComponents(outputDir, dir); err != nil {
			return fmt.Errorf("validate transcript directory %s: %w", dir, err)
		}
	}
	abs := filepath.Join(outputDir, clean)
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return fmt.Errorf("create transcript directory: %w", err)
	}
	if err := clibase.RejectExistingSymlinkPathComponents(outputDir, clean); err != nil {
		return fmt.Errorf("validate transcript path %s: %w", clean, err)
	}
	if err := brainstore.WriteFileAtomic(abs, data, 0o600); err != nil {
		return err
	}
	return nil
}

func ensureExportDirectories(outputDir string, branchDirs map[string]string) error {
	for _, relPath := range branchDirs {
		clean := filepath.Clean(filepath.FromSlash(relPath))
		if filepath.IsAbs(clean) || clean == "." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("unsafe branch transcript directory: %s", relPath)
		}
		if err := clibase.RejectExistingSymlinkPathComponents(outputDir, clean); err != nil {
			return fmt.Errorf("validate branch transcript directory %s: %w", relPath, err)
		}
		if err := os.MkdirAll(filepath.Join(outputDir, clean), 0o700); err != nil {
			return fmt.Errorf("create branch transcript directory %s: %w", relPath, err)
		}
	}
	return nil
}

func readSnapshotTranscript(ctx context.Context, runner CommandRunner, snapshot *checkpointSnapshot, sourcePath string) ([]byte, error) {
	return readSnapshotTranscriptFromSource(ctx, runner, snapshot, "", sourcePath)
}

func readSnapshotTranscriptFromSource(ctx context.Context, runner CommandRunner, snapshot *checkpointSnapshot, sourceKey, sourcePath string) ([]byte, error) {
	if sourceKey != "" {
		source, ok := snapshot.Sources[sourceKey]
		if !ok {
			return nil, fmt.Errorf("checkpoint snapshot source %q not found", sourceKey)
		}
		if snapshot.ReadPinned {
			if data, ok, err := readPinnedCheckpointSourceTranscript(ctx, runner, source, sourcePath); ok {
				return data, err
			}
		}
		return readCheckpointSourceTranscript(ctx, runner, source, sourcePath)
	}
	chunks := snapshotTranscriptChunks(sourcePath, snapshot.TreePaths)
	if len(chunks) == 0 {
		return nil, fmt.Errorf("transcript path %s not found in %s", sourcePath, snapshot.Ref)
	}
	return readTranscriptChunks(chunks, func(chunk string) ([]byte, error) {
		return catFileWithPolicy(ctx, runner, snapshot.GitDir, snapshot.Ref, chunk, clibase.BrainNoEgressMode())
	})
}

// readPinnedCheckpointSourceTranscript reads the blobs this source's tree listed
// when the snapshot resolved. ok=false means object ids were unavailable, so
// there is nothing to pin to and the caller reads through the ref: a moved ref is
// then caught by the rebuild's identity check, the same as before pinning. A
// transcript the listing does not name is absent from that tree, which is an error.
func readPinnedCheckpointSourceTranscript(ctx context.Context, runner CommandRunner, source checkpointSnapshotSource, virtualPath string) (data []byte, ok bool, err error) {
	paths := make(map[string]struct{}, len(source.OIDs))
	for path := range source.OIDs {
		paths[path] = struct{}{}
	}
	if len(paths) == 0 {
		return nil, false, nil
	}
	chunks := snapshotTranscriptChunks(virtualPath, paths)
	if len(chunks) == 0 {
		return nil, true, fmt.Errorf("transcript path %s not found in the listing of %s", virtualPath, source.Ref)
	}
	data, err = readTranscriptChunks(chunks, func(chunk string) ([]byte, error) {
		return catFileSpecWithPolicy(ctx, runner, source.GitDir, source.OIDs[chunk], source.LocalOnly)
	})
	return data, true, err
}

func readCheckpointSourceTranscript(ctx context.Context, runner CommandRunner, source checkpointSnapshotSource, virtualPath string) ([]byte, error) {
	readOne := func(candidate string) ([]byte, error) {
		actualPath, err := source.actualPath(candidate)
		if err != nil {
			return nil, err
		}
		return catFileWithPolicy(ctx, runner, source.GitDir, source.Ref, actualPath, source.LocalOnly)
	}
	chunks := snapshotTranscriptChunks(virtualPath, source.TreePaths)
	if len(chunks) == 0 {
		return nil, fmt.Errorf("transcript path %s not found in %s", virtualPath, source.Ref)
	}
	return readTranscriptChunks(chunks, readOne)
}

// readTranscriptChunks reads the ordered parts of one stored transcript and
// reassembles them the way the CLI that wrote them does.
//
// The CLI splits an oversized transcript into `full.jsonl` plus numbered
// `full.jsonl.NNN` parts and reassembles them FORMAT-AWARE
// (cmd/entire/cli/agent/chunking.go ReassembleTranscript). Every part is a
// fragment, including the unsuffixed one, so a reader that returns the base
// file whenever it exists returns a truncated transcript; and Gemini — the one
// supported agent whose transcript is a standalone JSON document rather than
// JSONL — stores each part as its own complete {"messages":[...]} object, so a
// byte join with a newline produces two top-level JSON documents in one file
// and the exported transcript does not parse at all.
//
// A single unchunked part is returned verbatim, so the overwhelmingly common
// case is byte-identical to a plain read.
func readTranscriptChunks(chunks []string, readOne func(string) ([]byte, error)) ([]byte, error) {
	parts := make([][]byte, 0, len(chunks))
	// The size cap is a package invariant, applied during assembly: every
	// consumer refuses transcripts over maxDocumentTranscriptBytes, so
	// materializing a larger one in memory — to write a file nothing can read,
	// or to hand on-demand readers bytes they must refuse — is never useful.
	// The bound can overshoot by at most one chunk (git materializes each
	// cat-file fully).
	var total int64
	for _, chunk := range chunks {
		data, err := readOne(chunk)
		if err != nil {
			return nil, fmt.Errorf("read transcript chunk %s: %w", chunk, err)
		}
		total += int64(len(data))
		if total > clibase.MaxDocumentTranscriptBytes {
			return nil, &readBoundExceededError{Source: "stored transcript " + chunks[0], Max: clibase.MaxDocumentTranscriptBytes}
		}
		parts = append(parts, data)
	}
	if len(parts) == 1 {
		return parts[0], nil
	}
	if isGeminiTranscriptDocument(parts[0]) {
		return mergeGeminiTranscriptChunks(parts)
	}
	var b strings.Builder
	for i, part := range parts {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.Write(part)
	}
	return []byte(b.String()), nil
}

// geminiTranscriptDocument is the Gemini transcript envelope. Messages stay raw
// so a merge re-emits each message exactly as the CLI stored it.
type geminiTranscriptDocument struct {
	Messages []json.RawMessage `json:"messages"`
}

// isGeminiTranscriptDocument mirrors the CLI's own content sniff for a Gemini
// transcript (cmd/entire/cli/agent/chunking.go DetectAgentTypeFromContent),
// which is what the CLI itself falls back to when the agent type is not
// recorded. A JSONL part cannot match: more than one line of JSON fails to
// unmarshal as a single document.
func isGeminiTranscriptDocument(data []byte) bool {
	if !strings.HasPrefix(strings.TrimSpace(string(data)), "{") {
		return false
	}
	var doc geminiTranscriptDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return false
	}
	return len(doc.Messages) > 0
}

// mergeGeminiTranscriptChunks concatenates the parts' message arrays into one
// document, the same reassembly the CLI performs
// (cmd/entire/cli/agent/geminicli/gemini.go ReassembleTranscript).
func mergeGeminiTranscriptChunks(parts [][]byte) ([]byte, error) {
	merged := geminiTranscriptDocument{Messages: make([]json.RawMessage, 0, len(parts))}
	for i, part := range parts {
		var doc geminiTranscriptDocument
		if err := json.Unmarshal(part, &doc); err != nil {
			// The first part already parsed as a Gemini document, so a later
			// one that does not is a damaged store, not a format guess gone
			// wrong. Fail loudly rather than emit a file that does not parse.
			return nil, fmt.Errorf("reassemble Gemini transcript chunk %d: %w", i, err)
		}
		merged.Messages = append(merged.Messages, doc.Messages...)
	}
	return json.Marshal(merged)
}

func (s checkpointSnapshotSource) actualPath(virtualPath string) (string, error) {
	virtualPath = strings.TrimSpace(filepath.ToSlash(virtualPath))
	if virtualPath == "" || strings.HasPrefix(virtualPath, "/") {
		return "", fmt.Errorf("unsafe checkpoint snapshot path %q", virtualPath)
	}
	clean := path.Clean(virtualPath)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || clean != virtualPath {
		return "", fmt.Errorf("unsafe checkpoint snapshot path %q", virtualPath)
	}
	root := strings.Trim(strings.TrimSpace(filepath.ToSlash(s.VirtualRoot)), "/")
	relative := clean
	if root != "" {
		prefix := root + "/"
		if !strings.HasPrefix(clean, prefix) {
			return "", fmt.Errorf("checkpoint snapshot path %q escapes source root %q", virtualPath, root)
		}
		relative = strings.TrimPrefix(clean, prefix)
	}
	actualRoot := strings.Trim(strings.TrimSpace(filepath.ToSlash(s.ActualRoot)), "/")
	actual := relative
	if actualRoot != "" {
		actual = path.Join(actualRoot, relative)
	}
	if actual == "." || actual == ".." || strings.HasPrefix(actual, "../") {
		return "", fmt.Errorf("unsafe checkpoint snapshot source path %q", actual)
	}
	return actual, nil
}

func snapshotTranscriptChunks(basePath string, treePaths map[string]struct{}) []string {
	var chunks []string
	if _, ok := treePaths[basePath]; ok {
		chunks = append(chunks, basePath)
	}
	for path := range treePaths {
		if path == basePath {
			continue
		}
		if parseChunkIndex(path, basePath) > 0 {
			chunks = append(chunks, path)
		}
	}
	sort.Slice(chunks, func(i, j int) bool {
		return parseChunkIndex(chunks[i], basePath) < parseChunkIndex(chunks[j], basePath)
	})
	return chunks
}

func parseChunkIndex(path, basePath string) int {
	if path == basePath {
		return 0
	}
	prefix := basePath + "."
	if !strings.HasPrefix(path, prefix) {
		return -1
	}
	suffix := strings.TrimPrefix(path, prefix)
	index, err := strconv.Atoi(suffix)
	if err != nil {
		return -1
	}
	if fmt.Sprintf("%03d", index) != suffix {
		return -1
	}
	return index
}

func writeJSONFile(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", filepath.Base(path), err)
	}
	data = append(data, '\n')
	if err := brainstore.WriteFileAtomic(path, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	return nil
}

func writeExportCursor(path string, manifest exportManifest) error {
	cursor := exportCursor{
		SchemaVersion: 1,
		UpdatedAt:     manifest.GeneratedAt,
		RepoRoot:      manifest.RepoRoot,
		Sessions:      make(map[string]exportCursorSession, len(manifest.Sessions)),
	}
	for _, session := range manifest.Sessions {
		cursor.Sessions[selectedSessionKey(session.Branch, session.SessionID)] = exportCursorSession{
			Branch:           session.Branch,
			SessionID:        session.SessionID,
			LatestCheckpoint: session.LatestCheckpoint,
			TranscriptMode:   manifest.TranscriptMode,
			TranscriptPath:   session.TranscriptPath,
			CreatedAt:        session.CreatedAt,
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create cursor directory: %w", err)
	}
	if err := writeJSONFile(path, cursor); err != nil {
		return fmt.Errorf("write export cursor: %w", err)
	}
	return nil
}

// emptyExportRefusalMessage states what is at stake and what to check, because
// the operator has to be able to tell a vanished source from a repository that
// legitimately has no checkpoints.
func emptyExportRefusalMessage(retained int) string {
	return fmt.Sprintf(
		"checkpoint export found no sessions but this brain already has %d exported %s; "+
			"refusing to erase them. Verify %s is present and fetched, then re-run",
		retained,
		pluralUnit("session", retained),
		v1MainRef,
	)
}

func isTranscriptFile(path string) bool {
	switch filepath.Ext(path) {
	case ".json", ".jsonl":
		return true
	default:
		return false
	}
}

func sessionFileName(createdAt time.Time, agent, sessionID, checkpointID, extension string) string {
	timestamp := createdAt.UTC().Format("20060102T150405Z")
	agentPart := clibase.SafePathComponent(agent, "agent", 32)
	sessionPart := clibase.SafePathComponent(sessionID, "session", 80)
	checkpointPart := clibase.SafePathComponent(checkpointID, "checkpoint", 32)
	return strings.Join([]string{timestamp, agentPart, sessionPart, checkpointPart}, "_") + extension
}

// sessionTranscriptRel is the single definition of a session's cached
// transcript address: the key the manifest records, the key
// historySessionByTranscriptPath looks sessions up by, and the Rel the cache
// inventory walks up from disk. Callers that need that address -- the manifest
// writer and the sweep's retain list -- must share it, because a key that is
// merely close retains nothing while looking correct.
func sessionTranscriptRel(session exportSession, branchDirs map[string]string) string {
	name := sessionFileName(session.CreatedAt, session.Agent, session.SessionID, session.LatestCheckpoint, ".jsonl")
	return filepath.ToSlash(filepath.Join(branchDirs[session.Branch], name))
}

func buildBranchDirectories(sessions []exportSession, defaultBranch string) map[string]string {
	branches := uniqueSessionBranches(sessions)
	if defaultBranch != "" {
		branches = append(branches, defaultBranch)
		sort.Strings(branches)
		branches = compactSortedStrings(branches)
	}
	defaultDir := filepath.Join(brainstore.SessionsDirName, clibase.SafePathComponent(defaultBranch, "main", 80))

	dirs := make(map[string]string, len(branches))
	for _, branch := range branches {
		switch {
		case branch == defaultBranch:
			dirs[branch] = defaultDir
		case branch == "":
			dirs[branch] = filepath.Join(brainstore.SessionsDirName, exportUnknownDirectory)
		default:
			dirs[branch] = filepath.Join(brainstore.SessionsDirName, exportBranchesDirectory, stableBranchDirComponent(branch))
		}
	}
	return dirs
}

func stableBranchDirComponent(branch string) string {
	slug := clibase.SafePathComponent(branch, "branch", 80)
	sum := sha256.Sum256([]byte(branch))
	return slug + "-" + hex.EncodeToString(sum[:])[:8]
}

func summarizeBranchExports(sessions []exportSession, branchDirs map[string]string, defaultBranch string) []exportBranch {
	counts := make(map[string]int)
	if defaultBranch != "" {
		counts[defaultBranch] = 0
	}
	for _, session := range sessions {
		counts[session.Branch]++
	}

	branches := make([]exportBranch, 0, len(counts))
	for _, branch := range sortedBranches(counts) {
		branches = append(branches, exportBranch{
			Branch:       branch,
			Directory:    filepath.ToSlash(branchDirs[branch]),
			SessionCount: counts[branch],
			Default:      branch != "" && branch == defaultBranch,
		})
	}
	return branches
}

func compactSortedStrings(values []string) []string {
	out := values[:0]
	for _, value := range values {
		if len(out) == 0 || out[len(out)-1] != value {
			out = append(out, value)
		}
	}
	return out
}

func uniqueSessionBranches(sessions []exportSession) []string {
	seen := make(map[string]struct{})
	for _, session := range sessions {
		seen[session.Branch] = struct{}{}
	}
	return sortedBranches(seen)
}

func sortedBranches[T any](values map[string]T) []string {
	branches := make([]string, 0, len(values))
	for branch := range values {
		branches = append(branches, branch)
	}
	sort.Slice(branches, func(i, j int) bool {
		if branches[i] == branches[j] {
			return false
		}
		if branches[i] == "" {
			return false
		}
		if branches[j] == "" {
			return true
		}
		return branches[i] < branches[j]
	})
	return branches
}

func transcriptMode(raw bool) string {
	if raw {
		return "raw"
	}
	return "compact"
}

func actualTranscriptMode(raw bool, snapshot *checkpointSnapshot) string {
	if snapshot != nil && snapshot.TranscriptMode != "" {
		return snapshot.TranscriptMode
	}
	return transcriptMode(raw)
}

func warningLines(prefix string, data []byte) []string {
	text := strings.TrimSpace(string(data))
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	warnings := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" {
			warnings = append(warnings, prefix+": "+line)
		}
	}
	return warnings
}

// usefulExportWarningsDetailed filters the raw export warnings into the reader-facing list and
// returns, separately, the raw text of every warning that list does NOT represent.
//
// Without --debug this filter hides whole classes of warning, "checkpoint snapshot unavailable:"
// among them. That one means a checkpoint's transcript could not be read, so the export is
// genuinely incomplete — and the run still printed "exported N sessions" with a warning count
// taken from the FILTERED list, i.e. a count that could not reveal its own omissions. Dropped
// warnings now travel two ways that need no flag: the raw texts, which the caller persists to the
// manifest as suppressed_warnings, and a disclosure in the printed summary.
//
// This function appends NOTHING to the list it returns. The disclosure is two lines built by
// exportWarningSummaryLines out of the total and the suppressed slice returned here, and it belongs
// there: the manifest's reader-facing list must hold warnings, not a sentence about warnings.
//
// Exact duplicates of a kept warning are still collapsed and are NOT counted as suppressed: their
// content survives in the list. The summary quotes the raw total so that collapsing is visible
// too.
// total is the number of raw non-empty warnings seen, which is what "warnings: N" must report.
func usefulExportWarningsDetailed(warnings []string, debug bool) (useful []string, suppressed []string, total int) {
	if len(warnings) == 0 {
		return nil, nil, 0
	}
	useful = make([]string, 0, len(warnings))
	seen := make(map[string]struct{}, len(warnings))
	for _, raw := range warnings {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		total++
		if !debug && exportWarningIsDebugOnly(raw) {
			suppressed = append(suppressed, raw)
			continue
		}
		text := usefulExportWarningText(raw)
		if text == "" {
			// The rewriter has no reader-facing phrasing for this one. Dropping it outright is
			// the same silent loss, so it is suppressed-but-recorded, not discarded.
			suppressed = append(suppressed, raw)
			continue
		}
		if _, ok := seen[text]; ok {
			continue
		}
		seen[text] = struct{}{}
		useful = append(useful, text)
	}
	if len(useful) == 0 {
		return nil, suppressed, total
	}
	return useful, suppressed, total
}

// exportWarningSummaryLines renders the warning tail of the export summary.
//
// The count line used to be len(shown) alone, which is a count derived from the filtered list and
// therefore structurally incapable of revealing its own omissions: an export whose every warning
// was debug-only printed no warning line at all, directly under "exported N sessions". The count
// is now the raw total, and a suppression line names how many were held back and the two ways to
// read them that need no re-run with --debug.
func exportWarningSummaryLines(shown []string, suppressed []string, total int) []string {
	if total == 0 {
		return nil
	}
	lines := make([]string, 0, len(shown)+2)
	if len(shown) != total {
		lines = append(lines, fmt.Sprintf("warnings: %d shown of %d total", len(shown), total))
	} else {
		lines = append(lines, fmt.Sprintf("warnings: %d", total))
	}
	for _, warning := range shown {
		lines = append(lines, "warning: "+warning)
	}
	if len(suppressed) > 0 {
		incomplete := ""
		for _, warning := range suppressed {
			if strings.HasPrefix(warning, "checkpoint snapshot unavailable:") {
				incomplete = " (unreadable checkpoint snapshots among them, which mean the export is INCOMPLETE)"
				break
			}
		}
		lines = append(lines, fmt.Sprintf(
			"warning: %d warning(s) suppressed as diagnostic detail%s; re-run with --debug to print them, or read \"suppressed_warnings\" in the brain manifest",
			len(suppressed), incomplete))
	}
	return lines
}

func exportWarningIsDebugOnly(warning string) bool {
	switch {
	case strings.HasPrefix(warning, "checkpoint ref "):
		return true
	case strings.HasPrefix(warning, "checkpoint snapshot unavailable:"):
		return true
	case strings.HasPrefix(warning, "exporting raw transcripts directly from "):
		return true
	case strings.HasPrefix(warning, "exporting compact transcripts directly from "):
		return true
	case warning == "discovered checkpoint refs from configured checkpoint remote":
		return true
	case warning == "used Entire's complete routed checkpoint list because no local metadata refs were enumerable":
		return true
	case warning == "combined locally enumerated checkpoint refs with Entire's complete routed checkpoint list":
		return true
	default:
		return false
	}
}

func usefulExportWarningText(warning string) string {
	switch {
	case strings.HasPrefix(warning, "default branch checkpoint reachability unavailable:"):
		return "Could not determine which checkpoints are reachable from the default branch; branch folders may be less precise: " + strings.TrimSpace(strings.TrimPrefix(warning, "default branch checkpoint reachability unavailable:"))
	case strings.HasPrefix(warning, "checkpoint author index unavailable:"):
		return "Could not build the checkpoint author index; exported sessions may omit author metadata: " + strings.TrimSpace(strings.TrimPrefix(warning, "checkpoint author index unavailable:"))
	case strings.HasPrefix(warning, "all checkpoint discovery found no metadata refs; used branch-visible checkpoint list fallback"):
		return "Could not find all checkpoint metadata refs, so export used the current branch checkpoint list; sessions from other branches may be missing."
	case warning == "discovered checkpoint refs from configured checkpoint remote":
		return "Local checkpoint refs were unavailable, so export read checkpoints from the configured checkpoint remote."
	case strings.HasPrefix(warning, "checkpoint remote unavailable:"):
		return "Could not read the configured checkpoint remote; export used local checkpoint data only: " + strings.TrimSpace(strings.TrimPrefix(warning, "checkpoint remote unavailable:"))
	case strings.HasPrefix(warning, "direct checkpoint export unavailable:"):
		return "Could not export directly from checkpoint storage; export fell back to the Entire CLI checkpoint API: " + strings.TrimSpace(strings.TrimPrefix(warning, "direct checkpoint export unavailable:"))
	case strings.HasPrefix(warning, "compact transcripts unavailable for "):
		return "Some checkpoints store no compact transcript, so the whole export used raw full.jsonl transcripts (" + strings.TrimSuffix(strings.TrimPrefix(warning, "compact transcripts unavailable for "), "; exported raw full.jsonl logs") + ")."
	default:
		return warning
	}
}

func renderExportReadme(manifest exportManifest) string {
	var b strings.Builder
	fmt.Fprintln(&b, "# Entire Brain Session Export")
	fmt.Fprintln(&b)
	fmt.Fprintf(&b, "Generated at: `%s`\n\n", manifest.GeneratedAt.Format(time.RFC3339))
	fmt.Fprintln(&b, "This directory contains the newest known checkpoint version of each unique Entire session per branch.")
	fmt.Fprintln(&b, "Read `manifest.json` first, then inspect default-branch transcripts before branch-specific transcripts.")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "## Summary")
	fmt.Fprintln(&b)
	fmt.Fprintf(&b, "- Sessions: %d\n", len(manifest.Sessions))
	fmt.Fprintf(&b, "- Checkpoints scanned: %d\n", manifest.CheckpointsScanned)
	fmt.Fprintf(&b, "- Transcript mode: %s\n", manifest.TranscriptMode)
	fmt.Fprintf(&b, "- Scope: %s\n", manifest.Scope)
	if manifest.DefaultBranch != "" {
		fmt.Fprintf(&b, "- Default branch: `%s`\n", manifest.DefaultBranch)
	}
	if manifest.RepoRoot != "" {
		fmt.Fprintf(&b, "- Repo root: `%s`\n", manifest.RepoRoot)
	}
	if manifest.EntireCLIVersion != "" {
		fmt.Fprintf(&b, "- Entire CLI version: `%s`\n", manifest.EntireCLIVersion)
	}
	fmt.Fprintln(&b)
	if len(manifest.Branches) > 0 {
		fmt.Fprintln(&b, "## Branch Folders")
		fmt.Fprintln(&b)
		fmt.Fprintln(&b, "| Branch | Sessions | Directory |")
		fmt.Fprintln(&b, "| --- | ---: | --- |")
		for _, branch := range manifest.Branches {
			label := branch.Branch
			if label == "" {
				label = "(unknown)"
			}
			if branch.Default {
				label += " (default)"
			}
			fmt.Fprintf(&b, "| %s | %d | `%s` |\n",
				escapeMarkdownTable(label),
				branch.SessionCount,
				branch.Directory,
			)
		}
		fmt.Fprintln(&b)
	}
	if manifest.TranscriptStorage == transcriptStorageCheckpoint {
		fmt.Fprintln(&b, "Transcripts are read from local Git checkpoints. The addresses below identify evidence; they are not cached files. Use --output to export standalone transcript files.")
		fmt.Fprintln(&b)
	}
	fmt.Fprintln(&b, "## Sessions")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "| Created | Branch | Authors | Agent | Model | Session | Checkpoint | Transcript |")
	fmt.Fprintln(&b, "| --- | --- | --- | --- | --- | --- | --- | --- |")
	for _, session := range manifest.Sessions {
		branch := session.Branch
		if branch == "" {
			branch = "(unknown)"
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | `%s` | `%s` | `%s` |\n",
			session.CreatedAt.Format(time.RFC3339),
			escapeMarkdownTable(branch),
			escapeMarkdownTable(formatAuthors(session.Authors)),
			escapeMarkdownTable(session.Agent),
			escapeMarkdownTable(session.Model),
			session.SessionID,
			session.LatestCheckpoint,
			session.TranscriptPath,
		)
	}
	if len(manifest.Warnings) > 0 {
		fmt.Fprintln(&b)
		fmt.Fprintln(&b, "## Warnings")
		fmt.Fprintln(&b)
		for _, warning := range manifest.Warnings {
			fmt.Fprintf(&b, "- %s\n", warning)
		}
	}
	return b.String()
}

func formatAuthors(authors []exportAuthor) string {
	if len(authors) == 0 {
		return ""
	}
	parts := make([]string, 0, len(authors))
	for _, author := range authors {
		name := strings.TrimSpace(author.Name)
		email := strings.TrimSpace(author.Email)
		switch {
		case name != "" && email != "":
			parts = append(parts, fmt.Sprintf("%s <%s>", name, email))
		case name != "":
			parts = append(parts, name)
		case email != "":
			parts = append(parts, email)
		}
	}
	return strings.Join(parts, ", ")
}

func escapeMarkdownTable(value string) string {
	if value == "" {
		return ""
	}
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, "|", `\|`)
	value = strings.ReplaceAll(value, "\n", " ")
	return value
}

type checkpointListEntry struct {
	CheckpointID     string    `json:"checkpoint_id"`
	SessionID        string    `json:"session_id,omitempty"`
	Agent            string    `json:"agent,omitempty"`
	Date             time.Time `json:"date"`
	Message          string    `json:"message,omitempty"`
	IsTaskCheckpoint bool      `json:"is_task_checkpoint,omitempty"`
	IsLogsOnly       bool      `json:"is_logs_only,omitempty"`
	SessionCount     int       `json:"session_count,omitempty"`
	SessionIDs       []string  `json:"session_ids,omitempty"`

	// RoutedOrigin records that this entry came from Entire's routed list
	// rather than from enumerating local refs. It is not part of the host's
	// JSON; listRoutedCheckpoints sets it on everything it produces.
	//
	// It matters because the two origins have different authorities over a
	// checkpoint's session list. When the routed catalog names a session, that
	// claim must be honoured or refused — it is how a session the local refs
	// cannot resolve stops an export instead of being quietly dropped. A
	// checkpoint only the local refs know about carries no routed claim at
	// all, so there the local store is the only authority there is.
	RoutedOrigin bool `json:"-"`
}

type checkpointExportEnvelope struct {
	CheckpointID     string                    `json:"checkpoint_id"`
	Strategy         string                    `json:"strategy,omitempty"`
	Branch           string                    `json:"branch,omitempty"`
	CheckpointsCount int                       `json:"checkpoints_count"`
	FilesTouched     []string                  `json:"files_touched,omitempty"`
	HasReview        bool                      `json:"has_review,omitempty"`
	SessionCount     int                       `json:"session_count"`
	Sessions         []checkpointExportSession `json:"sessions"`
	Partial          bool                      `json:"partial,omitempty"`
}

type checkpointExportSession struct {
	Index            int                   `json:"index"`
	CheckpointID     string                `json:"checkpoint_id,omitempty"`
	SessionID        string                `json:"session_id,omitempty"`
	Branch           string                `json:"branch,omitempty"`
	Agent            string                `json:"agent,omitempty"`
	Model            string                `json:"model,omitempty"`
	Kind             string                `json:"kind,omitempty"`
	ReviewSkills     []string              `json:"review_skills,omitempty"`
	CreatedAt        *time.Time            `json:"created_at,omitempty"`
	TurnID           string                `json:"turn_id,omitempty"`
	IsTask           bool                  `json:"is_task,omitempty"`
	ToolUseID        string                `json:"tool_use_id,omitempty"`
	FilesTouched     []string              `json:"files_touched,omitempty"`
	CheckpointsCount int                   `json:"checkpoints_count,omitempty"`
	TokenUsage       *checkpointTokenUsage `json:"token_usage,omitempty"`
	Summary          *checkpointSummary    `json:"summary,omitempty"`
	Error            string                `json:"error,omitempty"`
}

type checkpointSummaryPaths struct {
	Branch   string                   `json:"branch,omitempty"`
	Sessions []checkpointSessionPaths `json:"sessions,omitempty"`
}

type checkpointSessionPaths struct {
	Metadata   string `json:"metadata,omitempty"`
	Transcript string `json:"transcript,omitempty"`
	// CompactTranscript is the CLI's pointer at the normalized transcript
	// stored beside the raw one. Omitted when compaction was skipped for that
	// session (non-compactable, empty, or oversized) and by CLI versions that
	// predate it.
	CompactTranscript string `json:"compact_transcript,omitempty"`
}

type checkpointSnapshot struct {
	GitDir             string
	TempDir            string
	Ref                string
	Version            int
	TranscriptMode     string
	TranscriptFileName string
	Selected           map[string]selectedSession
	// SessionCheckpoints is EVERY (session, checkpoint) pair the snapshot read,
	// including the ones Selected discarded. Selected keeps only each session's
	// newest checkpoint, which is all an export needs; provenance sharpening
	// anchors facts to EARLIER checkpoints of the same session, and both the
	// entity-index join and verification have to be able to resolve those.
	SessionCheckpoints    []sessionCheckpoint
	CheckpointCount       int
	TreePaths             map[string]struct{}
	Sources               map[string]checkpointSnapshotSource
	UnreadableCheckpoints map[string]struct{}
	// ReadPinned makes transcript reads return the blobs listed when this
	// snapshot resolved instead of whatever the ref holds at read time.
	ReadPinned bool
}

// sessionCheckpoint is one (session, checkpoint) membership record with the
// transcript that checkpoint retained for that session.
type sessionCheckpoint struct {
	CheckpointID          string
	SessionID             string
	SessionIndex          int
	Branch                string
	TranscriptPath        string
	CompactTranscriptPath string
	SourceKey             string
}

type checkpointSnapshotSource struct {
	GitDir      string
	Ref         string
	VirtualRoot string
	ActualRoot  string
	TreePaths   map[string]struct{}
	OIDs        map[string]string
	LocalOnly   bool
}

type checkpointBranchDestinations struct {
	DefaultBranch        string
	DefaultCheckpointIDs map[string]struct{}
}

type checkpointAuthorIndex struct {
	AuthorsByCheckpoint map[string][]exportAuthor
}

type checkpointAuthorAccumulator struct {
	Author       exportAuthor
	Commits      map[string]struct{}
	LastCommitAt time.Time
}

func (s *checkpointSnapshot) Cleanup() {
	if s != nil && s.TempDir != "" {
		_ = os.RemoveAll(s.TempDir)
	}
}

type entireSettingsFile struct {
	StrategyOptions entireStrategyOptions      `json:"strategy_options,omitempty"`
	Checkpoints     *entireCheckpointsSettings `json:"checkpoints,omitempty"`
}

type entireCheckpointsSettings struct {
	Primary entireCheckpointBackendSettings   `json:"primary"`
	Mirrors []entireCheckpointBackendSettings `json:"mirrors,omitempty"`
}

type entireCheckpointBackendSettings struct {
	Type   string          `json:"type"`
	Config json.RawMessage `json:"config,omitempty"`
}

type entireStrategyOptions struct {
	CheckpointRemote *checkpointRemoteSettings `json:"checkpoint_remote,omitempty"`
}

type checkpointRemoteSettings struct {
	Provider string `json:"provider"`
	Repo     string `json:"repo"`
}

type selectedSession struct {
	CheckpointID         string
	SessionIndex         int
	SessionID            string
	Branch               string
	SourceBranch         string
	Agent                string
	Model                string
	Kind                 string
	ReviewSkills         []string
	CreatedAt            time.Time
	TurnID               string
	IsTask               bool
	ToolUseID            string
	FilesTouched         []string
	TokenUsage           *checkpointTokenUsage
	Summary              *checkpointSummary
	CheckpointsCount     int
	SourceTranscriptPath string
	// CompactTranscriptPath is the readable compact transcript this session
	// stored, or "" when it has none. The snapshot loader decides whether the
	// export reads it; until then SourceTranscriptPath stays on the raw log.
	CompactTranscriptPath string
	SourceKey             string
}

type exportCursor struct {
	SchemaVersion int                            `json:"schema_version"`
	UpdatedAt     time.Time                      `json:"updated_at"`
	RepoRoot      string                         `json:"repo_root,omitempty"`
	Sessions      map[string]exportCursorSession `json:"sessions"`
}

type exportCursorSession struct {
	Branch           string    `json:"branch,omitempty"`
	SessionID        string    `json:"session_id"`
	LatestCheckpoint string    `json:"latest_checkpoint_id"`
	TranscriptMode   string    `json:"transcript_mode"`
	TranscriptPath   string    `json:"transcript_path"`
	CreatedAt        time.Time `json:"created_at"`
}

// unavailableSessionsAreFatal is the threshold that decides whether missing
// transcript bytes stop an export or merely cost their own sessions.
//
// It is a named value rather than an inline comparison because the whole
// defect lived in this one comparison: `> 0` abandons the export over a single
// vanished checkpoint, `usable == 0` abandons it only when nothing at all can
// be served. Inline, a later simplification back to the first form reads as
// tidying and silently restores the bug; a weakening sweep showed exactly that
// change breaking no test.
//
// Fatal means: something was unavailable AND nothing was available. That is
// the source-went-unreadable case, where republishing would erase an indexed
// corpus. Anything else proceeds with what it can serve.
func unavailableSessionsAreFatal(usable, unavailable int) bool {
	return usable == 0 && unavailable > 0
}
