package cli

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
	"github.com/entireio/entire-brain/internal/cli/internal/cmdutil"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	"github.com/spf13/cobra"
)

// Curation never rewrites evidence. Active is a lifecycle count. The
// collection has its own count so toggling it cannot look like data loss.
type curationReport struct {
	Action string `json:"action"`
	factstore.Collection
}

func newMemoriesCurateCommand(opts Options) *cobra.Command {
	var budget int
	var apply, reset, asJSON bool
	cmd := &cobra.Command{
		Use: "curate", Short: "Preview a smaller, topic-balanced collection of automatic memories",
		Long: "Preview the collection used by agents. --apply saves a local budget and enables selective admission during distillation. Per session pass, retain two leading suggestions plus one additional constraint if needed. Explicit memories and imports stay outside the budget. --reset restores full reads. Neither operation removes stored records.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if budget < 1 || budget > factstore.MaxBudget {
				return fmt.Errorf("budget must be between 1 and %d", factstore.MaxBudget)
			}
			_, dir, _, err := resolveFactsTarget(cmd.Context(), opts, agentSurfaceTarget(opts, nil), "")
			if err != nil {
				return err
			}
			var report curationReport
			run := func() error {
				if reset {
					report.Action = "reset"
					return brainstore.RemoveBrainRelativeFile(dir, factstore.CurationPath)
				}
				rows, err := factstore.LoadVisible(dir)
				if err != nil {
					return err
				}
				if !cmd.Flags().Changed("budget") {
					current, err := factstore.ReadBudget(dir)
					if err != nil {
						return err
					}
					if current != 0 {
						budget = current
					}
				}
				_, report.Collection = factstore.Collect(rows, budget)
				report.Action = "preview"
				if !apply {
					return nil
				}
				report.Action = "applied"
				return brainstore.WriteBrainRelativeFileAtomic(dir, factstore.CurationPath, []byte(strconv.Itoa(budget)+"\n"), 0600)
			}
			if apply || reset {
				err = brainstore.WithBrainWriteLockContext(cmd.Context(), dir, run)
			} else {
				err = run()
			}
			if err != nil {
				return err
			}
			if asJSON {
				return cmdutil.WriteJSON(cmd, report)
			}
			w := cmd.OutOrStdout()
			if reset {
				fmt.Fprintln(w, "Full reads restored. Stored memories are unchanged.")
				return nil
			}
			fmt.Fprintf(w, "%s · %d memories for agents (%d automatic, %d pinned) · %d active · %d stored\n", report.Action, report.Selected+report.Pinned, report.Selected, report.Pinned, report.Active, report.Stored)
			categories := map[string]int{}
			for path, count := range report.Topics {
				category, _, _ := strings.Cut(path, ".")
				categories[category] += count
			}
			keys := make([]string, 0, len(categories))
			for name := range categories {
				keys = append(keys, name)
			}
			sort.Strings(keys)
			for _, name := range keys {
				fmt.Fprintf(w, "  %-32s %d\n", name, categories[name])
			}
			fmt.Fprintf(w, "Outside this collection · %d activity reports and %d other automatic memories\n", report.Activity, report.Deferred)
			if apply {
				fmt.Fprintln(w, "Browse with memories tree. Use memories curate --reset for full reads.")
			} else {
				fmt.Fprintf(w, "Preview only. Enable with memories curate --budget %d --apply\n", budget)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Emit counts by topic as JSON")
	cmd.Flags().IntVar(&budget, "budget", factstore.DefaultBudget, "Target number of automatic memories (defaults to the saved budget if enabled)")
	cmd.Flags().BoolVar(&apply, "apply", false, "Enable local curation for future writes and agent reads")
	cmd.Flags().BoolVar(&reset, "reset", false, "Disable local curation without changing stored facts")
	cmd.MarkFlagsMutuallyExclusive("apply", "reset")
	cmd.MarkFlagsMutuallyExclusive("budget", "reset")
	return cmd
}
