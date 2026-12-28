package cli

import (
	"context"
	"io"

	"github.com/spf13/cobra"
)

// Mirror failures belong to the facts component even though the export lock
// must cover both catalog publication and removal of deleted sources.
type mirrorResult struct {
	counts mirrorCounts
	err    error
}

// Phase adapters return operation errors. Rendering and failure policy stay in runRefresh.
func runRefreshExportPhase(ctx context.Context, opts Options, refresh refreshCommandOptions, outputExplicit bool, progress func(exportProgress)) (*mirrorResult, error) {
	cmd := &cobra.Command{Use: "export"}
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	exportOpts := exportCommandOptions{outputDir: defaultExportDir, outputExplicit: outputExplicit, checkpointLimit: refresh.checkpointLimit, entireBinary: refresh.entireBinary, rawTranscript: refresh.rawTranscript, scope: refresh.scope, progress: progress, skipTranscriptSweep: refresh.skipTranscriptSweep,
		// Unattended exactly when the sweep is skipped: the watch tick.
		skipKnownUnreadable: refresh.skipTranscriptSweep}
	var mirror *mirrorResult
	if outputExplicit {
		exportOpts.outputDir = refresh.outputDir
	} else if refresh.scope == exportScopeAll && refresh.checkpointLimit == 0 {
		exportOpts.onCompleteInventory = func(brainDir string, ids map[string]bool) {
			counts, err := mirrorBrainToCheckpointCatalog(ctx, brainDir, ids, opts.Now().UTC())
			mirror = &mirrorResult{counts: counts, err: err}
		}
	}
	err := runExport(ctx, cmd, opts, exportOpts)
	return mirror, err
}

func runRefreshSeedPhase(ctx context.Context, opts Options, seed seedCommandOptions, repoDir, brainDir string, outputExplicit bool, progress func(string)) error {
	cmd := &cobra.Command{Use: "seed"}
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	seed.update = true
	seed.outputExplicit = outputExplicit
	seed.progress = progress
	if outputExplicit {
		seed.outputDir = brainDir
	}
	return runSeed(ctx, cmd, opts, seed, repoDir)
}

func runRefreshSemanticPhase(ctx context.Context, opts Options, index semanticIndexOptions, repoDir string) error {
	cmd := &cobra.Command{Use: "index"}
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	return runSemanticIndex(ctx, cmd, opts, index, repoDir)
}
