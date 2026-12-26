package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/entireio/entire-brain/internal/cli/internal/semstore"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/entireio/entire-brain/internal/cli/command/webhook"
	"github.com/entireio/entire-brain/internal/cli/internal/base"
	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
	"github.com/entireio/entire-brain/internal/cli/internal/historystore"
	bmanifest "github.com/entireio/entire-brain/internal/cli/internal/manifest"
	"github.com/spf13/cobra"
)

type refreshCommandOptions struct {
	outputDir        string
	checkpointLimit  int
	entireBinary     string
	rawTranscript    bool
	scope            string
	force            bool
	skipSessions     bool
	semantic         bool
	semanticWorktree bool
	allBranches      bool
	forceAllBranches bool
	historyIndex     bool
	graphBinary      string
	statusAfter      bool
	seed             seedCommandOptions
	// semanticWorktreeSkip records that --worktree, not the user, turned the
	// semantic stage off. The decision is correct and stays; what was missing is
	// that anyone could tell. See refreshWorktreeSemanticSkipNote.
	semanticWorktreeSkip bool
	// bestEffort controls whether component failures abort the orchestration.
	bestEffort bool
	// component observes outcomes without changing failure policy.
	component func(name string, err error)
	// skipTranscriptSweep keeps the destructive transcript cache sweep out of
	// unattended orchestration (the watch daemon's tick, the session-end
	// hook): nobody is watching those paths' stderr to learn
	// that files were deleted. User-invoked `entire brain refresh` and `entire
	// brain path --ensure` leave this false and still sweep.
	skipTranscriptSweep bool
}

func newRefreshCommand(opts Options) *cobra.Command {
	refreshOpts := defaultRefreshCommandOptions()
	cmd := &cobra.Command{
		Use:   "refresh",
		Short: "Create or refresh the repository brain",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			// --worktree belongs to seed/docs. A dirty semantic snapshot must be
			// an explicit `refresh index --worktree` operation (or the deprecated
			// --semantic-worktree compatibility flag), so the ordinary
			// `refresh --worktree` path must not accidentally attempt and fail a
			// committed-tree semantic rebuild.
			if refreshOpts.seed.worktree && !refreshOpts.semanticWorktree && !cmd.Flags().Changed("semantic") {
				refreshOpts.semantic = false
				refreshOpts.semanticWorktreeSkip = true
			}
			return runRefresh(cmd.Context(), cmd, opts, refreshOpts)
		},
	}
	cmd.Flags().StringVarP(&refreshOpts.outputDir, "output", "o", defaultExportDir, "Output directory for the brain (default: persistent brain directory)")
	cmd.Flags().BoolVar(&refreshOpts.force, "force", false, "Force a full refresh; overwrite explicit output when used with --output")
	cmd.Flags().StringVar(&refreshOpts.seed.agent, "agent", refreshOpts.seed.agent, "Opt-in repository summaries (spends tokens): auto, none, codex, claude-code, or command")
	cmd.Flags().IntVar(&refreshOpts.checkpointLimit, "checkpoint-limit", defaultCheckpointLimit, "Maximum checkpoints to inspect")
	cmd.Flags().StringVar(&refreshOpts.entireBinary, "entire-binary", "entire", "Entire CLI binary to invoke")
	cmd.Flags().BoolVar(&refreshOpts.rawTranscript, "raw", false, "Export raw agent transcripts instead of normalized compact transcripts")
	cmd.Flags().StringVar(&refreshOpts.scope, "scope", exportScopeAll, "Checkpoint discovery scope: all or branch")
	cmd.Flags().BoolVar(&refreshOpts.seed.force, "force-seed", false, "Force seed refresh")
	cmd.Flags().BoolVar(&refreshOpts.seed.worktree, "worktree", false, "Refresh repository context and docs from the current worktree")
	cmd.Flags().StringArrayVar(&refreshOpts.seed.agentCommand, "agent-command", nil, "Agent command argv for --agent command")
	cmd.Flags().StringVar(&refreshOpts.seed.model, "seed-model", "", "Override the agent model for seed synthesis (e.g. a fast/cheap model)")
	cmd.Flags().StringVar(&refreshOpts.seed.effort, "seed-effort", "", "Override the reasoning effort for seed synthesis (e.g. low)")
	cmd.Flags().BoolVar(&refreshOpts.semantic, "semantic", true, "Refresh the local code index after session and seed refresh")
	cmd.Flags().BoolVar(&refreshOpts.semanticWorktree, "semantic-worktree", false, "Deprecated: persistent worktree code indexing is unsupported")
	// The deprecation notice is the last thing a user of the old flag reads, so
	// it has to name a command that runs. It named "entire brain index", which
	// never existed in either spelling.
	_ = cmd.Flags().MarkDeprecated("semantic-worktree",
		fmt.Sprintf("use `%s --worktree` for an explicit worktree code index", base.BrainInvocation(os.LookupEnv, base.SemanticIndexVerb)))
	cmd.Flags().BoolVar(&refreshOpts.historyIndex, "history-index", true, "Build a decision/rationale index from exported sessions")
	cmd.Flags().StringVar(&refreshOpts.graphBinary, "graph-binary", "entire", "Entire CLI binary that exposes `graph` provider commands")
	cmd.Flags().BoolVar(&refreshOpts.allBranches, "all-branches", false, "Refresh recent local branch overlays without fetching remotes")
	cmd.Flags().BoolVar(&refreshOpts.forceAllBranches, "force-all-branches", false, "Allow all local branches instead of the bounded recent-branch default")
	for _, name := range []string{"agent", "checkpoint-limit", "entire-binary", "raw", "scope", "force-seed", "agent-command", "seed-model", "seed-effort", "semantic", "semantic-worktree", "history-index", "graph-binary", "all-branches", "force-all-branches"} {
		_ = cmd.Flags().MarkHidden(name)
	}
	// Individual refresh stages, runnable on their own: `refresh` does all of
	// them. Each stage is named after the brain source it refreshes (the same
	// vocabulary as the status sources line).
	cmd.AddCommand(newExportCommand(opts))        // refresh sessions: export transcripts from checkpoints
	cmd.AddCommand(newHistoryIndexCommand(opts))  // refresh history: decision index from exported transcripts
	cmd.AddCommand(newDeltaCommand(opts))         // refresh delta: short-term memory (changed transcripts only)
	cmd.AddCommand(newSemanticIndexCommand(opts)) // refresh index: semantic symbol graph
	cmd.AddCommand(newSeedCommand(opts))          // refresh seed
	return cmd
}

func defaultRefreshCommandOptions() refreshCommandOptions {
	return refreshCommandOptions{
		checkpointLimit: 0,
		entireBinary:    "entire",
		graphBinary:     "entire",
		scope:           exportScopeAll,
		historyIndex:    true,
		semantic:        true,
		statusAfter:     true,
		seed: seedCommandOptions{
			includeTests:       true,
			maxFileBytes:       defaultSeedMaxFileBytes,
			maxFiles:           defaultSeedMaxFiles,
			format:             "markdown+json",
			agent:              "none",
			agentQuickTimeout:  2 * time.Minute,
			agentDeepTimeout:   10 * time.Minute,
			agentTimeoutAction: "keep-quick",
			agentMaxInputBytes: defaultAgentMaxInput,
		},
	}
}

func runRefresh(ctx context.Context, cmd *cobra.Command, opts Options, refreshOpts refreshCommandOptions) error {
	if refreshOpts.semanticWorktree {
		return errors.New("Graph store indexes committed HEAD; use graph queries for working-tree inspection")
	}
	if refreshOpts.allBranches && !refreshOpts.semantic {
		return errors.New("--all-branches requires --semantic")
	}
	outputExplicit := cmd.Flags().Changed("output")
	if outputExplicit && strings.TrimSpace(refreshOpts.outputDir) == "" {
		return errors.New("--output must not be empty")
	}
	repoDir, err := exportRepoDir(opts.Env)
	if err != nil {
		return err
	}
	if refreshOpts.force {
		refreshOpts.seed.force = true
	}
	if outputExplicit {
		outputDir, err := filepath.Abs(refreshOpts.outputDir)
		if err != nil {
			return fmt.Errorf("resolve output directory: %w", err)
		}
		manifest, _ := bmanifest.Load(outputDir)
		if err := checkLegacyBrainLayout(outputDir, manifest); err != nil {
			return err
		}
		if refreshOpts.force {
			if err := removeForcedOutputDir(refreshOpts.outputDir, repoDir); err != nil {
				return err
			}
		} else if _, err := validateExportDirAvailable(refreshOpts.outputDir); err != nil {
			return err
		}
	}
	if refreshOpts.seed.agent == "auto" {
		refreshOpts.seed.agent = resolveRefreshAgentAnnounced(ctx, opts.Runner, repoDir, refreshOpts.seed.model, cmd.ErrOrStderr())
	}
	progress := newRefreshProgress(cmd.ErrOrStderr())
	reportStageAndShouldAbort := func(name string, err error) bool {
		if refreshOpts.component != nil {
			refreshOpts.component(name, err)
		}
		return err != nil && !refreshOpts.bestEffort
	}
	storageTask := progress.Begin("locate brain")
	storage, storageErr := repoStoragePaths(ctx, opts.Runner, opts.Env, repoDir)
	if storageErr != nil {
		storageTask.Finish(storageErr)
		return storageErr
	}
	storageTask.Update("locate brain: " + storage.Key)
	storageTask.Finish(nil)
	brainDir := storage.BrainDir
	warnLegacyTombstones(cmd.ErrOrStderr(), brainDir)
	if outputExplicit {
		finishOutput := progress.Step("resolve output path")
		brainDir, err = filepath.Abs(refreshOpts.outputDir)
		if err != nil {
			finishOutput(err)
			return fmt.Errorf("resolve output directory: %w", err)
		}
		finishOutput(nil)
	}
	// Check before --force can discard the manifest. Explicit output was
	// checked before its early validation and removal above.
	// An old code store may hold authored traces that cannot be rebuilt.
	// Manifest parse errors retain their existing handling below (including
	// --force repair); leftover directories still identify an old layout.
	if !outputExplicit {
		manifestBeforeRefresh, _ := bmanifest.Load(brainDir)
		if err := checkLegacyBrainLayout(brainDir, manifestBeforeRefresh); err != nil {
			return err
		}
	}
	// Before any stage writes, not after: a manifest carrying another build's
	// fields is readable but no writer will replace it, and the session export
	// below is a writer. Discarding it afterwards let the export fail first, and
	// refresh then reported "unavailable, using repository context" -- masking the
	// real cause and throwing away the sessions it had just gathered. An
	// explicit --force is the operator asking for the rebuild, so clear the way
	// for it here. An explicit --output has already had its directory removed.
	if refreshOpts.force && !outputExplicit {
		discarded, derr := discardManifestThisBuildCannotRewrite(brainDir)
		if derr != nil {
			return derr
		}
		if discarded {
			fmt.Fprintln(cmd.ErrOrStderr(), "refresh: discarded a manifest written by a different build; rebuilding it")
		}
	}
	var exportErr error
	finishExportTask := func(error) {}
	updateExportTask := func(string) {}
	if !refreshOpts.skipSessions {
		exportTask := progress.Begin("export sessions")
		exportProgress := func(p exportProgress) {
			// The bar is fed from the SAME numbers the label prints, so the two
			// can never disagree; refreshExportProgressCounts picks whichever
			// pair the exporter is currently counting (items, else checkpoints).
			done, total := refreshExportProgressCounts(p)
			exportTask.SetProgress(done, total)
			exportTask.Update(refreshExportProgressLabel(p))
		}
		exportErr = runRefreshExportPhase(ctx, opts, refreshOpts, outputExplicit, exportProgress)
		exportTaskFinished := false
		finishExportTask = func(err error) {
			if exportTaskFinished {
				return
			}
			exportTask.Finish(err)
			exportTaskFinished = true
		}
		updateExportTask = exportTask.Update
		if exportErr == nil {
			finishExportTask(nil)
		}
	} else {
		progress.Skip("export sessions")
	}

	manifest, _ := bmanifest.Load(brainDir)
	needSeed := outputExplicit || refreshOpts.seed.force
	// A failed freshness probe is a seed-stage failure, not permission to rebuild.
	var seedProbeErr error
	if !needSeed {
		needSeed, seedProbeErr = seedRefreshNeeded(ctx, opts, repoDir, manifest, refreshOpts.seed.worktree)
		if seedProbeErr != nil {
			// Freshness unknown: leave the existing seed alone rather than
			// rebuilding one on the strength of a check that did not run.
			needSeed = false
		}
	}
	if exportErr != nil && (manifest == nil || manifest.Sources == nil) && seedProbeErr == nil {
		needSeed = true
	}
	// A missing host CLI degrades sessions on every run; an executed export failure remains fatal.
	hostCLIAbsent := hostCLIMissing(exportErr, refreshOpts.entireBinary)
	if hostCLIAbsent {
		exportErr = hostCLIMissingExportError(exportErr, refreshOpts.entireBinary)
	}
	// The sessions component is reported exactly once, here, where the export
	// outcome and the seed fallback are both known: a failed export that a seed
	// baseline papers over is still a failed sessions source, and saying so is
	// the whole point of a per-component report.
	var degradedSessions error
	if !refreshOpts.skipSessions {
		if exportErr != nil && !needSeed && !hostCLIAbsent {
			finishExportTask(exportErr)
			if reportStageAndShouldAbort(brainComponentSessions, exportErr) {
				return exportErr
			}
		} else if reportStageAndShouldAbort(brainComponentSessions, exportErr) {
			degradedSessions = exportErr
		}
	}
	if exportErr == nil || needSeed || hostCLIAbsent {
		if exportErr != nil {
			updateExportTask(refreshExportDegradedLabel(hostCLIAbsent, needSeed))
		}
		finishExportTask(nil)
	}
	// After the stage's own terminal line, not before it: the progress reporter
	// holds one buffered line per phase, so a note emitted at the decision point
	// lands in the middle of the stage it is explaining.
	noteDegradedStage(cmd.ErrOrStderr(), brainComponentSessions, degradedSessions)
	switch {
	case seedProbeErr != nil:
		// One line: this is a parenthesised progress note, and a named repository
		// condition carries its remedy on the lines after the first, which the
		// terminal error still prints in full.
		progress.Skip(setupComponentLabel(brainComponentSeed) + ": freshness unknown (" + firstErrorLine(seedProbeErr) + ")")
		if reportStageAndShouldAbort(brainComponentSeed, seedProbeErr) {
			return seedProbeErr
		}
	case needSeed:
		seedTask := progress.Begin(setupComponentLabel(brainComponentSeed))
		seedErr := runRefreshSeedPhase(ctx, opts, refreshOpts.seed, repoDir, brainDir, outputExplicit, func(phase string) {
			seedTask.Update(setupComponentLabel(brainComponentSeed) + ": " + phase)
		})
		// Seed may have updated the manifest before a later best-effort step
		// failed. History freshness must use the state now on disk in either
		// outcome, not the snapshot loaded before seed ran.
		manifest, _ = bmanifest.Load(brainDir)
		if seedErr != nil {
			seedTask.Finish(seedErr)
			if reportStageAndShouldAbort(brainComponentSeed, seedErr) {
				return seedErr
			}
		} else {
			seedTask.Update(refreshSeedLabel(manifest))
			seedTask.Finish(nil)
			reportStageAndShouldAbort(brainComponentSeed, nil)
		}
	default:
		progress.Skip(refreshSeedLabel(manifest))
		reportStageAndShouldAbort(brainComponentSeed, nil)
	}
	// No source built means there is no history target to project.
	if refreshOpts.historyIndex && !historyProjectionTargetExists(brainDir) {
		progress.Skip("history index: skipped, no brain directory was built")
	} else if refreshOpts.historyIndex && (refreshOpts.force || !historyIndexCurrent(brainDir, manifest)) {
		historyTask := progress.Begin("history index")
		historyProgress := func(done, total int) {
			if total <= 0 {
				return
			}
			historyTask.SetProgress(done, total)
			historyTask.Update(fmt.Sprintf("history index: %d/%d %s scanned", done, total, pluralUnit("session", total)))
		}
		historySource, err := writeBrainHistoryIndexAndSourceContext(ctx, brainDir, opts.Now().UTC(), historyProgress)
		if err != nil {
			historyTask.Finish(err)
			if reportStageAndShouldAbort(brainComponentHistory, err) {
				return err
			}
		} else {
			historyTask.Update(refreshHistoryLabel(historySource))
			historyTask.Finish(nil)
			manifest, _ = bmanifest.Load(brainDir)
			reportStageAndShouldAbort(brainComponentHistory, nil)
		}
	} else if refreshOpts.historyIndex {
		progress.Skip(refreshHistoryLabel(existingHistorySource(manifest)))
		reportStageAndShouldAbort(brainComponentHistory, nil)
	}
	// Doc index: retrievable chunks of the brain's own markdown (seed summaries
	// + copied repo docs). It derives from seed, not history, so gate it on its own
	// inputs — rebuild when seed ran, when the docs source is missing, on --force,
	// or alongside a history-index build — never silently skip it just because
	// --history-index=false.
	docsMissing := manifest == nil || manifest.Sources == nil || manifest.Sources.Docs == nil
	if refreshOpts.historyIndex || needSeed || docsMissing || refreshOpts.force {
		docTask := progress.Begin("doc index")
		// A doc-index write failure (permissions, disk full, corrupt manifest) is a
		// real error: fail the refresh like the history index does, so automation
		// relying on the exit status isn't told success on an incomplete brain.
		// (A missing seed is not an error — writeDocIndexAndSource writes an empty
		// index in that case.)
		docSource, derr := writeDocIndexAndSourceContext(ctx, brainDir, opts.Now().UTC())
		if derr != nil {
			docTask.Finish(derr)
			if reportStageAndShouldAbort(brainComponentDocs, derr) {
				return derr
			}
		} else {
			docLabel := fmt.Sprintf("doc index: %d chunks / %d files", docSource.Records, docSource.Files)
			if n := len(docSource.Warnings); n > 0 {
				docLabel += fmt.Sprintf(" (%d %s)", n, pluralUnit("warning", n))
			}
			docTask.Update(docLabel)
			docTask.Finish(nil)
			manifest, _ = bmanifest.Load(brainDir)
			reportStageAndShouldAbort(brainComponentDocs, nil)
		}
	} else {
		reportStageAndShouldAbort(brainComponentDocs, nil)
	}
	if refreshOpts.semantic {
		semanticCheckTask := progress.Begin(refreshSemanticCheckLabel(manifest))
		semanticWorktree := refreshOpts.semanticWorktree
		// Both semantic failure paths below are forgiven for exactly one
		// reason: the graph provider is ABSENT — the host CLI itself is not
		// installed (probed once here, so the two stages cannot disagree
		// about the machine they are running on), or the failure is
		// recognisably "provider not installed" (typed as
		// errSemanticProviderAbsent). Graph is encouraged, never required;
		// every other brain source builds without it. A provider that is
		// present and breaks stays fatal.
		semanticHostAbsent := hostCLISemanticProviderAbsent(refreshOpts.graphBinary)
		semanticForgiven := func(err error) bool {
			return semanticHostAbsent || errors.Is(err, errSemanticProviderAbsent) || errors.Is(err, errGraphStoreUnsupported)
		}
		needSemantic, identityWarning, err := semanticRefreshNeeded(ctx, opts, brainDir, repoDir, manifest, semanticWorktree, refreshOpts.graphBinary)
		switch {
		case err != nil:
			semanticCheckTask.Finish(err)
			if reportStageAndShouldAbort(brainComponentSemantic, err) {
				if !semanticForgiven(err) {
					return err
				}
				noteDegradedStage(cmd.ErrOrStderr(), brainComponentSemantic, err)
			}
		default:
			if identityWarning != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", identityWarning)
			}
			if !needSemantic {
				label := ": current"
				if identityWarning != "" {
					// identityWarning today only ever carries the schema
					// minor-skew detail (semanticRefreshNeeded), not an
					// identity mismatch, so the label must not claim one.
					label = ": source unchanged; see warning above"
				}
				semanticCheckTask.Update(refreshSemanticCheckLabel(manifest) + label)
			}
			semanticCheckTask.Finish(nil)
			if refreshOpts.force {
				needSemantic = true
			}
			if needSemantic {
				semanticTask := progress.Begin("code index")
				semanticProgress := func(phase string) {
					semanticTask.Update("code index: " + phase)
				}
				// The provider does not announce how many files it is about to
				// emit, so the bar is scaled by the PREVIOUS generation's file
				// count. That is an estimate and is treated as one: a repo that
				// grew simply pins the bar at full for the tail of the run, and
				// a first-ever index (no previous count) gets an honest
				// indeterminate spinner instead of a fabricated fraction.
				expectedFiles := 0
				if previous := existingSemanticSource(manifest); previous != nil {
					expectedFiles = previous.Files
				}
				semanticCounts := func(files, _, _ int) {
					semanticTask.SetProgress(files, expectedFiles)
				}
				if err := runRefreshSemanticPhase(ctx, opts, semanticIndexOptions{force: refreshOpts.force, graphBinary: refreshOpts.graphBinary, worktree: semanticWorktree, outputDir: brainDir, outputExplicit: outputExplicit, progress: semanticProgress, progressCounts: semanticCounts}, repoDir); err != nil {
					semanticTask.Finish(err)
					if reportStageAndShouldAbort(brainComponentSemantic, err) {
						if !semanticForgiven(err) {
							return err
						}
						noteDegradedStage(cmd.ErrOrStderr(), brainComponentSemantic, err)
					}
				} else {
					manifest, _ = bmanifest.Load(brainDir)
					semanticTask.Update(refreshSemanticLabel(existingSemanticSource(manifest)))
					semanticTask.Finish(nil)
					reportStageAndShouldAbort(brainComponentSemantic, nil)
				}
			} else {
				progress.Skip(refreshSemanticLabel(existingSemanticSource(manifest)))
				reportStageAndShouldAbort(brainComponentSemantic, nil)
			}
		}
	} else if refreshOpts.semanticWorktreeSkip {
		progress.Skip("code index: skipped, --worktree refreshes repository context and docs only")
	} else {
		progress.Skip("code index")
	}
	if refreshOpts.allBranches {
		finishBranches := progress.Step("branch overlays")
		if err := runSemanticRefreshAllBranches(ctx, opts, refreshOpts, repoDir); err != nil {
			finishBranches(err)
			if reportStageAndShouldAbort(brainComponentBranches, err) {
				return err
			}
		} else {
			finishBranches(nil)
			reportStageAndShouldAbort(brainComponentBranches, nil)
		}
	}
	// Strict mirror: drop fact provenance citing sessions gone from the
	// checkpoint catalog; distilled facts left with no provenance are deleted.
	// A partial catalog (branch scope or a checkpoint limit) makes this a
	// no-op.
	manifest, _ = bmanifest.Load(brainDir)
	if manifest != nil && manifest.Sources != nil && manifest.Sources.Sessions != nil {
		finishMirror := progress.Step("mirror checkpoint catalog")
		if counts, err := mirrorBrainToCheckpointCatalogContext(ctx, brainDir, opts.Now().UTC()); err != nil {
			finishMirror(err)
			if reportStageAndShouldAbort(brainComponentFacts, err) {
				return err
			}
		} else {
			finishMirror(nil)
			if !counts.empty() {
				fmt.Fprintf(cmd.ErrOrStderr(), "mirror: removed %d memory(ies), %d anchor(s) for sessions no longer in the checkpoint catalog\n",
					counts.FactsDeleted, counts.AnchorsStripped)
			}
		}
	}
	// Backfill deterministic fact kinds/locus when a fact store exists, so a kind
	// distilled before kind-storage (or otherwise left empty) is repaired here
	// rather than needing a manual `facts reclassify`. No agent, no tokens.
	if manifest != nil && manifest.Sources != nil && manifest.Sources.Facts != nil {
		finishReclass := progress.Step("reclassify facts")
		if _, err := reclassifyAllFactsContext(ctx, brainDir, opts.Now().UTC()); err != nil {
			finishReclass(err)
			if reportStageAndShouldAbort(brainComponentFacts, err) {
				return err
			}
		} else {
			finishReclass(nil)
			reportStageAndShouldAbort(brainComponentFacts, nil)
		}
	}
	// Pattern layer (episodes -> tasks/procedures/practices). Deterministic and
	// token-free, so it is part of the normal refresh — the user never has to
	// discover a second build command. Rebuilt when sessions changed or --force.
	manifest, _ = bmanifest.Load(brainDir)
	if !refreshOpts.skipSessions && manifest != nil && manifest.Sources != nil && manifest.Sources.Sessions != nil {
		finishPatterns := progress.Step("pattern layer")
		if _, err := refreshPatternLayerContext(ctx, brainDir, refreshOpts.force, opts.Now().UTC()); err != nil {
			finishPatterns(err)
			if reportStageAndShouldAbort(brainComponentPatterns, err) {
				return err
			}
		} else {
			// The internal pattern corpus is a rebuildable cache; a corpus failure must
			// not break the rest of the brain, so it is a warning here (the explicit
			// `patterns refresh` is the stricter surface that fails on corpus errors).
			if cerr := buildPatternCorpus(brainDir, opts.Now().UTC(), patternCorpusGraphContext{Context: ctx, Options: opts, RepoDir: repoDir, Binary: refreshOpts.graphBinary}); cerr != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: pattern corpus: %v\n", cerr)
			}
			finishPatterns(nil)
			reportStageAndShouldAbort(brainComponentPatterns, nil)
		}
	}
	// Include the intentional semantic skip beside the success line.
	if refreshOpts.semanticWorktreeSkip {
		printAroundLiveLine(cmd.OutOrStdout(), "%s\n", refreshWorktreeSemanticSkipNote(base.SetupCommandPrefix(os.LookupEnv)))
	}
	if !refreshOpts.skipTranscriptSweep {
		maintainFactsStorage(ctx, cmd.ErrOrStderr(), opts, brainDir)
	}
	// The refresh completed; anything watching this brain can now re-read it.
	webhook.NotifyBrainWebhook(ctx, cmd.ErrOrStderr(), opts, webhook.WebhookBrainRefreshed, opts.Now())
	printAroundLiveLine(cmd.OutOrStdout(), "refreshed brain: %s\n", brainDir)
	if refreshOpts.statusAfter && !outputExplicit {
		statusCmd := &cobra.Command{Use: "status"}
		statusCmd.SetOut(cmd.OutOrStdout())
		statusCmd.SetErr(cmd.ErrOrStderr())
		if err := runAgentStatus(ctx, statusCmd, opts, agentStatusOptions{}, repoDir); err != nil {
			return fmt.Errorf("status after refresh: %w", err)
		}
	}
	return nil
}

// historyProjectionTargetExists reports whether the brain directory the history
// projector reads is actually there. See the call site in runRefresh.
func historyProjectionTargetExists(brainDir string) bool {
	if strings.TrimSpace(brainDir) == "" {
		return false
	}
	info, err := os.Stat(brainDir)
	return err == nil && info.IsDir()
}

func historyIndexCurrent(brainDir string, manifest *exportManifest) bool {
	if manifest == nil || manifest.Sources == nil || manifest.Sources.Sessions == nil || manifest.Sources.History == nil {
		return false
	}
	history := manifest.Sources.History
	if history.ExtractionVersion != historyScanCacheVersion || history.IndexPath == "" || history.SessionsFingerprint == "" || history.IndexBytes <= 0 ||
		!historystore.ValidSHA256(history.IndexSHA256) || !historystore.ValidSHA256(history.RecordsFingerprint) ||
		!historystore.ValidSHA256(history.TranscriptsFingerprint) {
		return false
	}
	if history.SessionsFingerprint != sessionSourceFingerprint(manifest.Sources.Sessions) {
		return false
	}
	clean, err := historystore.ValidateIndexPath(history.IndexPath)
	if err != nil {
		return false
	}
	if err := base.RejectSymlinkPathComponents(brainDir, clean); err != nil {
		return false
	}
	indexPath := filepath.Join(brainDir, clean)
	info, err := os.Stat(indexPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() != history.IndexBytes {
		return false
	}
	// Unsafe/unreadable entries are deliberately excluded by the same collector
	// used to build the index.
	files, err := collectHistorySessionDigests(context.Background(), brainDir)
	if err != nil {
		return false
	}
	return historyTranscriptFilesFingerprint(files) == history.TranscriptsFingerprint
}

// refreshExportProgressCounts reports the pair the exporter is currently
// counting: its own unit when it has one, checkpoints otherwise, and (0, 0) —
// indeterminate — when it has neither.
func refreshExportProgressCounts(p exportProgress) (int, int) {
	if p.Total > 0 {
		return p.Current, p.Total
	}
	if p.TotalCheckpoints > 0 {
		return p.CurrentCheckpoint, p.TotalCheckpoints
	}
	return 0, 0
}

func refreshExportProgressLabel(p exportProgress) string {
	label := "export sessions"
	if status := strings.TrimSpace(p.Status); status != "" {
		label += ": " + status
	}
	current := p.Current
	total := p.Total
	unit := strings.TrimSpace(p.Unit)
	if total <= 0 {
		current = p.CurrentCheckpoint
		total = p.TotalCheckpoints
		unit = "checkpoint"
	}
	if total <= 0 {
		return label
	}
	if unit == "" {
		unit = "item"
	}
	return fmt.Sprintf("%s: %d/%d %s, %s", label, current, total, pluralUnit(unit, total), pluralCount(p.Sessions, "session"))
}

func pluralUnit(unit string, count int) string {
	if count == 1 {
		return unit
	}
	if strings.HasSuffix(unit, "s") {
		return unit
	}
	return unit + "s"
}

// refreshWorktreeSemanticSkipNote is what `--worktree` owes the reader: the
// stage it silently declined, why, and the only action that actually clears the
// dirty-unindexed state it leaves behind. Neither `refresh --agent none` (which
// refuses to seed uncommitted content) nor `refresh --worktree` (which indexes
// the uncommitted content instead of resolving it) does, so the remedy is git's
// — the same two verbs setupDirtyWorktreeHint names on `status` and `setup`.
func refreshWorktreeSemanticSkipNote(brainCmd string) string {
	return "note: code index not rebuilt -- --worktree refreshes repository context and docs only;" +
		" commit or stash the working tree, then run `" + brainCmd + " refresh` to index it"
}

// noteDegradedStage prints the named cause of a stage this refresh chose to
// survive rather than abort on.
//
// A progress line has room for a condition ("`entire` is not on PATH"), not for
// a remedy, and when the error is no longer returned the remedy has nowhere
// else to go: a standalone `refresh` has no per-component reporter, so the
// whole sentence vanished and the run printed "semantic index ... failed" with
// no reason at all. `setup` does not use this — its component callback already
// renders detail and hint — so nothing is ever said twice.
//
// stderr, because stdout belongs to the refresh report.
func noteDegradedStage(w io.Writer, component string, err error) {
	if err == nil {
		return
	}
	fmt.Fprintf(w, "refresh: %s degraded: %s\n", setupComponentLabel(component), strings.TrimSpace(err.Error()))
}

// refreshExportDegradedLabel is the one progress line a tolerated session
// export leaves behind. "unavailable, using repository context" describes what the
// brain fell back ON, which answers nothing when the fallback did not run —
// and on a machine with no Entire CLI it never does after the first refresh.
// The absent host CLI is named instead, because that is the only one of the
// two conditions the reader can act on. The full sentence, with the install
// step, rides on the sessions component itself (hostCLIMissingExportError).
func refreshExportDegradedLabel(hostCLIAbsent, seeded bool) string {
	switch {
	case hostCLIAbsent && seeded:
		return "export sessions: skipped, `" + entireBinaryName + "` is not on PATH; using " + setupComponentLabel(brainComponentSeed)
	case hostCLIAbsent:
		return "export sessions: skipped, `" + entireBinaryName + "` is not on PATH"
	default:
		return "export sessions: unavailable, using " + setupComponentLabel(brainComponentSeed)
	}
}

func refreshSeedLabel(manifest *exportManifest) string {
	seed := existingSeedSource(manifest)
	label := setupComponentLabel(brainComponentSeed)
	if seed == nil {
		return label
	}
	return fmt.Sprintf("%s: %s, %s, %s", label,
		pluralCount(len(seed.Documents), "document"),
		pluralCount(len(seed.Entrypoints), "entrypoint"),
		pluralCount(len(seed.Commands), "command"))
}

func refreshHistoryLabel(source *historySourceManifest) string {
	if source == nil {
		return "history index"
	}
	return fmt.Sprintf("history index: %s, %s, %s",
		pluralCount(source.Records, "record"),
		pluralCount(source.Decisions, "decision"),
		pluralCount(source.ToolCalls, "tool call"))
}

func refreshSemanticCheckLabel(manifest *exportManifest) string {
	source := existingSemanticSource(manifest)
	if source == nil {
		return "check code index"
	}
	return "check code index: " + refreshSemanticCounts(source)
}

func refreshSemanticLabel(source *semanticSourceManifest) string {
	if source == nil {
		return "code index"
	}
	return "code index: " + refreshSemanticCounts(source)
}

func refreshSemanticCounts(source *semanticSourceManifest) string {
	return fmt.Sprintf("%s, %s, %s",
		pluralCount(source.Symbols, "symbol"),
		pluralCount(source.Relations, "relation"),
		pluralCount(source.Files, "file"))
}

func existingSeedSource(manifest *exportManifest) *seedSourceManifest {
	if manifest == nil || manifest.Sources == nil {
		return nil
	}
	return manifest.Sources.Seed
}

func existingHistorySource(manifest *exportManifest) *historySourceManifest {
	if manifest == nil || manifest.Sources == nil {
		return nil
	}
	return manifest.Sources.History
}

func existingSemanticSource(manifest *exportManifest) *semanticSourceManifest {
	if manifest == nil || manifest.Sources == nil {
		return nil
	}
	return manifest.Sources.Semantic
}

func pluralCount(count int, singular string) string {
	if count == 1 {
		return fmt.Sprintf("%d %s", count, singular)
	}
	return fmt.Sprintf("%d %ss", count, singular)
}

// semanticRefreshNeeded returns the rebuild decision, any non-fatal identity
// warning, and errors that prevent checking the source or honoring cancellation.
func semanticRefreshNeeded(ctx context.Context, opts Options, brainDir, repoDir string, manifest *exportManifest, worktree bool, graphBinary string) (bool, string, error) {
	if err := ctx.Err(); err != nil {
		return false, "", err
	}
	if worktree {
		return false, "", errors.New("Graph store indexes committed HEAD; use graph queries for working-tree inspection")
	}
	descriptor, err := fetchGraphStore(ctx, opts, repoDir, graphBinary, graphStoreProfile(manifest))
	if ctx.Err() != nil {
		return false, "", ctx.Err()
	}
	if err != nil {
		return true, "", nil
	}
	// fetchGraphStore already refused a major schema mismatch; a newer
	// supported-major minor is non-fatal, so it rides this identity-warning
	// return rather than aborting the refresh.
	var identityWarning string
	if skew := semstore.SchemaMinorSkewWarning(descriptor.Header.SchemaVersion); skew != nil {
		identityWarning = skew.Detail
	}
	if manifest == nil || manifest.Sources == nil || manifest.Sources.Semantic == nil || manifest.Sources.Semantic.StoreOwner != "graph" {
		return true, identityWarning, nil
	}
	source := manifest.Sources.Semantic
	// Ownership is published before migration completes. A stub or stale
	// inventory must be repaired even when Graph already has the code store.
	if source.GraphRepoRoot != repoDir || source.GeneratedAt.IsZero() || source.Commit != descriptor.Commit || source.Tree != descriptor.Tree || source.Files != descriptor.Files || source.Symbols != descriptor.Symbols || source.Relations != descriptor.Relations || source.Externals != descriptor.Externals {
		return true, identityWarning, nil
	}
	return false, identityWarning, nil
}

// defaultRefreshAgent resolves `--agent auto`.
//
// It used to be no-egress → codex → claude-code → none, which meant a user
// sitting INSIDE Claude Code, who had codex installed for some other purpose,
// had their repository's own content routed to the other vendor's agent — and
// nothing said so. The harness the user is actually running under is a stronger
// signal than PATH order, so it is consulted first.
//
// Detection is positive and verified for exactly one harness: CLAUDECODE and
// CLAUDE_CODE_ENTRYPOINT are genuinely exported by Claude Code. There is NO
// verified Codex signal — CODEX_HOME resolves a write destination and does not
// imply a running Codex — so Codex keeps the PATH probe it always had. Guessing
// one would repeat a mistake this codebase has already paid for: a guard
// written against a key the real CLI never emits.
func defaultRefreshAgent(ctx context.Context, runner CommandRunner, repoDir string) string {
	if base.BrainNoEgressMode() {
		return "none"
	}
	// Prefer the detected harness ONLY IF its binary is runnable. Detection
	// alone is not enough to return it: distillAgentCommandArgs turns
	// "claude-code" into an argv that starts with `claude` and there is no
	// fallback at exec time, so a session whose child PATH lacks `claude` would
	// have a WORKING codex run replaced by a hard exec failure. A detected but
	// unavailable harness falls through to the probe order below, unchanged.
	if harness := detectedAgentHarness(); harness != "" {
		if binary := agentProbeBinary(harness); binary != "" && commandLooksAvailable(ctx, runner, repoDir, binary) {
			return harness
		}
	}
	if commandLooksAvailable(ctx, runner, repoDir, "codex") {
		return "codex"
	}
	if commandLooksAvailable(ctx, runner, repoDir, "claude") {
		return "claude-code"
	}
	return "none"
}

// detectedAgentHarness names the agent harness THIS process is running under,
// or "" when none is recognized. Env-read style follows brainNoEgressMode /
// envBool in agent_policy.go.
//
// CLAUDE_CODE_ENTRYPOINT carries a mode ("cli", "vscode", …), not a boolean, so
// it is tested for presence; CLAUDECODE is a flag and goes through envBool, so
// an explicit CLAUDECODE=0 is honoured as "no".
func detectedAgentHarness() string {
	if base.EnvBool("CLAUDECODE") || strings.TrimSpace(os.Getenv("CLAUDE_CODE_ENTRYPOINT")) != "" {
		return "claude-code"
	}
	return ""
}

// agentProbeBinary maps an agent NAME to the executable behind it. The two
// differ for Claude Code — the agent is "claude-code", the binary is "claude" —
// and that mismatch is exactly where an unverified preference turns into an
// exec failure.
func agentProbeBinary(agent string) string {
	switch agent {
	case "claude-code":
		return "claude"
	case "codex":
		return "codex"
	case "ollama":
		return "ollama"
	default:
		return ""
	}
}

// resolveRefreshAgentAnnounced is defaultRefreshAgent plus a line saying which
// agent it picked. Auto-selection used to be silent everywhere except setup's
// backfill spend label, so on every other path a user's repository content went
// to an agent they were never told about.
//
// It is a WRAPPER on purpose. defaultRefreshAgent has 13 call sites and three
// tests calling it with its 3-arg shape; threading a writer through all of them
// would churn the lot to serve the three places a human is actually watching.
// Internal and non-interactive callers keep the pure function.
//
// A nil writer means "say nothing", which is how --json callers stay silent.
func resolveRefreshAgentAnnounced(ctx context.Context, runner CommandRunner, repoDir, model string, out io.Writer) string {
	agent := defaultRefreshAgent(ctx, runner, repoDir)
	announceResolvedAgent(out, agent, model)
	if notice := ignoredOllamaURLNotice(agent); notice != "" && out != nil {
		fmt.Fprintln(out, "agent: note: "+notice)
	}
	return agent
}

// ollamaURLEnv points `--agent ollama` at an Ollama endpoint. Nothing else
// reads it.
const ollamaURLEnv = "ENTIRE_BRAIN_OLLAMA_URL"

// ignoredOllamaURLNotice says that ollamaURLEnv is set but auto-selection
// picked a cloud agent, so the variable goes unused (issue #328). Auto never
// picks Ollama: defaultRefreshAgent tries the detected harness, codex, then
// claude. A user who set the variable expected their local model and got a
// cloud run, and the auto-selected line alone does not tell them why.
//
// The hint names distill because seed synthesis and setup's --agent do not
// take ollama. The URL itself is not printed: it may carry credentials. A URL
// that --agent ollama would refuse (anything but loopback) gets that said
// instead, so the hint never points at a flag that fails.
//
// Empty when the variable is unset or the agent is not a cloud agent.
func ignoredOllamaURLNotice(agent string) string {
	endpoint := strings.TrimSpace(os.Getenv(ollamaURLEnv))
	if endpoint == "" || agent == "" || agent == "none" || agent == "ollama" {
		return ""
	}
	notice := fmt.Sprintf("%s is set but not used: auto-selection picked %s and never picks Ollama", ollamaURLEnv, agent)
	if u, err := url.Parse(endpoint); err != nil || !isLoopbackHTTPURL(u) {
		return notice + ", and --agent ollama would refuse this URL because it only accepts Ollama on this machine (localhost or 127.0.0.1)"
	}
	return notice + " (distill uses it with --agent ollama --model <name>)"
}

// announceResolvedAgent prints the choice BEFORE anything is spent on it,
// mirroring the ordering rule the backfill cost line already documents: a user
// who did not want this has to be able to read it and Ctrl-C.
//
// It names the MODEL as well as the agent, because the report that prompted
// this was two sentences and the second one was "idk what model". An unpinned
// model is stated outright rather than omitted: silence about the model is the
// exact condition being fixed, and a line that mentions only the agent would
// leave a reader guessing in the same way for the same reason.
//
// It does NOT default the model. setupBackfillDefaultEffort's comment already
// settled that — "model ids age badly" — and hardcoding one here would be the
// codex-first mistake again, pointing the other way. The agent's own default
// applies; this just stops it being a secret.
//
// Deliberately a plain line rather than a progress task: this text is asserted
// in tests and read by users, and routing it through the spinner would make the
// bytes depend on TTY detection and on elapsed time.
func announceResolvedAgent(out io.Writer, agent, model string) {
	if out == nil || agent == "" {
		return
	}
	if agent == "none" {
		// No agent means no model to name.
		fmt.Fprintln(out, "agent: auto-selected none — no supported agent CLI found (codex, claude); deterministic steps only")
		return
	}
	if model = strings.TrimSpace(model); model != "" {
		fmt.Fprintf(out, "agent: auto-selected %s, model %s (SPENDS TOKENS) — override with --agent/--model\n", agent, model)
		return
	}
	fmt.Fprintf(out, "agent: auto-selected %s, model: the agent's own default (SPENDS TOKENS) — override with --agent, pin a model with --model\n", agent)
}

func commandLooksAvailable(ctx context.Context, runner CommandRunner, repoDir, name string) bool {
	if runner == nil {
		return false
	}
	runCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, _, err := runner.Run(runCtx, repoDir, name, "--version")
	return err == nil
}

func runSemanticRefreshAllBranches(ctx context.Context, opts Options, refreshOpts refreshCommandOptions, repoDir string) error {
	if !refreshOpts.semantic {
		return errors.New("--all-branches requires --semantic")
	}
	storage, err := repoStoragePaths(ctx, opts.Runner, opts.Env, repoDir)
	if err != nil {
		return err
	}
	unlock, err := acquireSemanticIndexLock(storage.BrainDir)
	if err != nil {
		return err
	}
	defer unlock()
	manifest, err := bmanifest.Load(storage.BrainDir)
	if err != nil {
		return err
	}
	if manifest.Sources == nil || manifest.Sources.Semantic == nil || manifest.Sources.Semantic.StoreOwner != "graph" {
		return errors.New("code index missing; run `" + base.BrainInvocation(os.LookupEnv, "refresh index") + " --force` first")
	}
	defaultBranch, _ := detectDefaultBranch(ctx, opts.Runner, repoDir)
	defaultHead := ""
	if defaultBranch != "" {
		defaultHead = strings.TrimSpace(string(base.GitOutput(ctx, opts.Runner, repoDir, "rev-parse", "refs/heads/"+defaultBranch)))
		if defaultHead == "" {
			defaultHead = strings.TrimSpace(string(base.GitOutput(ctx, opts.Runner, repoDir, "rev-parse", "refs/remotes/origin/"+defaultBranch)))
		}
	}
	stdout, _, err := opts.Runner.Run(ctx, repoDir, "git", "for-each-ref", "--format=%(refname:short)%00%(committerdate:unix)%00%(objectname)", "refs/heads")
	if err != nil {
		return fmt.Errorf("list local branches for semantic refresh: %w", err)
	}
	now := opts.Now().UTC()
	type branchRefresh struct {
		Branch      string `json:"branch"`
		State       string `json:"state"`
		Reason      string `json:"reason,omitempty"`
		OverlayPath string `json:"overlay_path,omitempty"`
	}
	report := struct {
		GeneratedAt      time.Time       `json:"generated_at"`
		RetentionDays    int             `json:"retention_days"`
		ForceAllBranches bool            `json:"force_all_branches"`
		Branches         []branchRefresh `json:"branches"`
	}{GeneratedAt: now, RetentionDays: 30, ForceAllBranches: refreshOpts.forceAllBranches}
	for _, line := range strings.Split(strings.TrimSpace(string(stdout)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.SplitN(line, "\x00", 3)
		if len(parts) != 3 {
			continue
		}
		branch := strings.TrimSpace(parts[0])
		if !refreshOpts.forceAllBranches {
			seconds, _ := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
			if seconds > 0 && now.Sub(time.Unix(seconds, 0).UTC()) > 30*24*time.Hour {
				report.Branches = append(report.Branches, branchRefresh{Branch: branch, State: "skipped", Reason: "older_than_30d"})
				continue
			}
		}
		if defaultHead == "" || branch == defaultBranch {
			report.Branches = append(report.Branches, branchRefresh{Branch: branch, State: "skipped", Reason: "no_branch_delta"})
			continue
		}
		head := strings.TrimSpace(parts[2])
		if head == "" || head == defaultHead {
			report.Branches = append(report.Branches, branchRefresh{Branch: branch, State: "skipped", Reason: "no_branch_delta"})
			continue
		}
		overlayPath, err := writeSemanticOverlayFile(storage.BrainDir, defaultHead, head, branch, now)
		if err != nil {
			return err
		}
		report.Branches = append(report.Branches, branchRefresh{Branch: branch, State: "overlay_written", OverlayPath: overlayPath})
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	rel := filepath.Join(semstore.DirName, "overlays", "all-branches.json")
	if err := base.RejectExistingSymlinkPathComponents(storage.BrainDir, rel); err != nil {
		return err
	}
	if err := brainstore.WriteFileAtomic(filepath.Join(storage.BrainDir, rel), data, 0o600); err != nil {
		return err
	}
	return nil
}

func seedNeededForBrain(manifest *exportManifest) bool {
	// Seed freshness is independent of checkpoint/session availability: a
	// refresh may intentionally omit sessions, so an empty session list is no
	// seed-missing signal (it rebuilt an otherwise current seed every time).
	return manifest == nil || manifest.Sources == nil || manifest.Sources.Seed == nil
}

func seedRefreshNeeded(ctx context.Context, opts Options, repoDir string, manifest *exportManifest, worktree bool) (bool, error) {
	if seedNeededForBrain(manifest) {
		return true, nil
	}
	seed := manifest.Sources.Seed
	head, err := base.GitScalar(ctx, opts.Runner, repoDir, "rev-parse", "HEAD")
	if err != nil {
		return false, nameDegenerateRepoFailure(ctx, opts.Runner, repoDir, fmt.Errorf("resolve HEAD for repository context refresh: %w", err))
	}
	if seed.Commit != head {
		return true, nil
	}
	if worktree {
		hash, err := worktreeFingerprint(ctx, opts.Runner, repoDir)
		if err != nil {
			return false, nameDegenerateRepoFailure(ctx, opts.Runner, repoDir, fmt.Errorf("fingerprint worktree for repository context refresh: %w", err))
		}
		return seed.WorktreeMode != "worktree" || seed.WorktreeHash != hash, nil
	}
	return seed.WorktreeMode == "worktree", nil
}
