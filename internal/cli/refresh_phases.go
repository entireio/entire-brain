package cli

import (
	"context"
	"io"

	"github.com/spf13/cobra"
)

// Phase adapters return operation errors. Rendering and failure policy stay in runRefresh.
func runRefreshExportPhase(ctx context.Context, opts Options, refresh refreshCommandOptions, outputExplicit bool, progress func(exportProgress)) (map[string]bool, error) {
	cmd := &cobra.Command{Use: "export"}
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	exportOpts := exportCommandOptions{outputDir: defaultExportDir, outputExplicit: outputExplicit, checkpointLimit: refresh.checkpointLimit, entireBinary: refresh.entireBinary, rawTranscript: refresh.rawTranscript, scope: refresh.scope, progress: progress, skipTranscriptSweep: refresh.skipTranscriptSweep,
		// Unattended exactly when the sweep is skipped: the watch tick.
		skipKnownUnreadable: refresh.skipTranscriptSweep}
	var deleted map[string]bool
	if outputExplicit {
		exportOpts.outputDir = refresh.outputDir
	} else if refresh.scope == exportScopeAll && refresh.checkpointLimit == 0 {
		// Do not use a deletion recorded after the inventory was taken, or
		// the previous inventory when an unattended pass skipped the lock.
		exportOpts.beforeExport = func(repoDir string) {
			deleted = deletedCheckpointIDs(ctx, opts.Runner, repoDir)
		}
	}
	err := runExport(ctx, cmd, opts, exportOpts)
	return deleted, err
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
