package cli

import "context"

// The selection pass as most tests read it: a failed detail read is one more
// way for the selection to be incomplete. Production uses
// selectRoutedCheckpointSessionsReporting, which keeps the failures apart.
func selectRoutedCheckpointSessions(ctx context.Context, runner CommandRunner, repoDir, entireBinary string, checkpoints []checkpointListEntry, branchDestinations checkpointBranchDestinations, progress func(exportProgress), local *localCheckpointMetadata) (map[string]selectedSession, []string, bool, error) {
	return selectRoutedCheckpointSessionsWithBreaker(ctx, runner, repoDir, entireBinary, checkpoints, branchDestinations, progress, local, newCheckpointDetailBreaker())
}

// selectRoutedCheckpointSessionsWithBreaker is the seam tests inject a
// fake-clock breaker through.
func selectRoutedCheckpointSessionsWithBreaker(ctx context.Context, runner CommandRunner, repoDir, entireBinary string, checkpoints []checkpointListEntry, branchDestinations checkpointBranchDestinations, progress func(exportProgress), local *localCheckpointMetadata, breaker *checkpointDetailBreaker) (map[string]selectedSession, []string, bool, error) {
	selected, warnings, complete, failures, err := selectRoutedCheckpointSessionsReporting(ctx, runner, repoDir, entireBinary, checkpoints, branchDestinations, progress, local, breaker)
	return selected, warnings, complete && len(failures) == 0, err
}
