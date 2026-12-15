package cli

import (
	"fmt"
	"github.com/entireio/entire-brain/internal/cli/internal/cmdutil"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/entireio/entire-brain/internal/cli/internal/base"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	"github.com/spf13/cobra"
)

// factsVitalityReport is the JSON contract of `facts vitality`: the branch's
// serve receipts, joined against the fact store so departed facts are visible
// as such. Inspection only — it changes no read behavior.
type factsVitalityReport struct {
	SchemaVersion int                   `json:"schema_version"`
	GeneratedAt   time.Time             `json:"generated_at"`
	Branch        string                `json:"branch"`
	Facts         []factsVitalityEntry  `json:"facts"`
	Log           factsVitalityLogState `json:"log"`
	// Reach inverts the join: the whole active store measured against the
	// receipts, so the memories NO surface has ever emitted are countable.
	// Nil when the ledger could not be read — absent receipts would otherwise
	// render as "never served" and indict the corpus for a broken sidecar.
	Reach *memoryReachSummary `json:"reach,omitempty"`
	// NeverServed is populated only by --never-served; the list can be
	// thousands of rows and nobody wants it by default.
	NeverServed []neverServedEntry `json:"never_served,omitempty"`
	Warnings    []string           `json:"warnings,omitempty"`
}

// reachRequest carries the --never-served narrowing into the report builder.
// Reach itself is always computed when the ledger reads: it is one pass over
// memories already loaded for the join.
type reachRequest struct {
	list     bool
	kind     string
	category string
	limit    int
}

type factsVitalityEntry struct {
	ID          string         `json:"id"`
	Served      int            `json:"served"`
	FirstServed time.Time      `json:"first_served"`
	LastServed  time.Time      `json:"last_served"`
	LastSurface string         `json:"last_surface,omitempty"`
	LastHead    string         `json:"last_head,omitempty"`
	LastTaskSHA string         `json:"last_task_sha256,omitempty"`
	Surfaces    map[string]int `json:"surfaces,omitempty"`
	// Missing marks receipts whose fact has since left the store (retracted +
	// gc'd, or rewritten under a new id). Receipts are evidence, so they are
	// reported rather than silently dropped.
	Missing bool   `json:"missing,omitempty"`
	Status  string `json:"status,omitempty"`
	Text    string `json:"text,omitempty"`
}

type factsVitalityLogState struct {
	PendingEvents  int   `json:"pending_events"`
	MalformedLines int   `json:"malformed_lines,omitempty"`
	Bytes          int64 `json:"bytes"`
}

func newFactsVitalityCommand(opts Options) *cobra.Command {
	var (
		branch      string
		factID      string
		limit       int
		compact     bool
		jsonOut     bool
		neverServed bool
		kind        string
		category    string
	)
	cmd := &cobra.Command{
		Use:   "vitality",
		Short: "Show serve receipts per memory (which memories the read surfaces actually emitted)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if limit <= 0 {
				return fmt.Errorf("--limit must be greater than 0")
			}
			if !neverServed && (kind != "" || category != "") {
				return fmt.Errorf("--kind and --category narrow the --never-served listing; pass --never-served")
			}
			_, brainDir, resolvedBranch, err := resolveFactsTarget(cmd.Context(), opts, agentSurfaceTarget(opts, nil), branch)
			if err != nil {
				return err
			}
			report, err := buildFactsVitalityReport(brainDir, resolvedBranch, compact, opts.Now().UTC(), reachRequest{
				list:     neverServed,
				kind:     kind,
				category: category,
				limit:    limit,
			})
			if err != nil {
				return err
			}
			if factID != "" {
				filtered := report.Facts[:0]
				for _, entry := range report.Facts {
					if entry.ID == factID {
						filtered = append(filtered, entry)
					}
				}
				report.Facts = filtered
			}
			if len(report.Facts) > limit {
				report.Facts = report.Facts[:limit]
			}
			if neverServed {
				// The caller asked the opposite question; the receipt list is
				// the answer to the other one and would bury the listing.
				report.Facts = []factsVitalityEntry{}
			}
			if jsonOut {
				return cmdutil.WriteJSON(cmd, report)
			}
			printFactsVitality(cmd, report, factID, neverServed)
			return nil
		},
	}
	cmd.Flags().StringVar(&branch, "branch", "", "Branch whose receipts to show (default: current branch)")
	cmd.Flags().StringVar(&factID, "memory", "", "Show only this memory id")
	cmd.Flags().IntVar(&limit, "limit", 20, "Maximum memories to list (most recently served first)")
	cmd.Flags().BoolVar(&compact, "compact", false, "Fold the append log into the compacted rollup before reporting")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Emit machine-readable JSON")
	cmd.Flags().BoolVar(&neverServed, "never-served", false, "List the active memories no read surface has ever emitted")
	cmd.Flags().StringVar(&kind, "kind", "", "With --never-served, list only this kind")
	cmd.Flags().StringVar(&category, "category", "", "With --never-served, list only this taxonomy category")
	// --fact predates the facts→memories rename; keep it working.
	legacyFlagAlias(cmd.Flags(), "fact", "memory")
	return cmd
}

func buildFactsVitalityReport(brainDir, branch string, compact bool, now time.Time, req reachRequest) (factsVitalityReport, error) {
	report := factsVitalityReport{
		SchemaVersion: factsVitalitySchemaVersion,
		GeneratedAt:   now,
		Branch:        branch,
		Facts:         []factsVitalityEntry{},
	}
	if compact {
		if _, stats, err := compactVitality(brainDir, branch); err != nil {
			report.Warnings = append(report.Warnings, "compaction failed: "+err.Error())
		} else if stats.RollupReset {
			report.Warnings = append(report.Warnings, "compacted rollup was corrupt and has been rebuilt from the remaining log")
		}
	}
	ledgerReadable := true
	rollup, stats, err := loadVitalityView(brainDir, branch)
	if err != nil {
		// The view is inspection over best-effort telemetry: report the problem
		// instead of failing the command.
		report.Warnings = append(report.Warnings, "vitality ledger unreadable: "+err.Error())
		rollup = newVitalityRollup()
		ledgerReadable = false
	}
	if stats.RollupCorrupt {
		report.Warnings = append(report.Warnings, "compacted rollup is corrupt; showing pending log events only (run --compact to rebuild)")
	}
	report.Log = factsVitalityLogState{
		PendingEvents:  stats.PendingEvents,
		MalformedLines: stats.MalformedLines,
		Bytes:          stats.LogBytes,
	}

	// Join against the fact store so missing facts are visible. A broken fact
	// store degrades the join, never the receipts.
	factsByID := map[string]factRecord{}
	storeLoaded := false
	var storeFacts []factRecord
	if facts, factsErr := factstore.Load(brainDir); factsErr != nil {
		report.Warnings = append(report.Warnings, "memory store unavailable for join: "+factsErr.Error())
	} else {
		storeLoaded = true
		storeFacts = facts
		for _, f := range facts {
			factsByID[f.ID] = f
		}
	}
	for id, entry := range rollup.Facts {
		out := factsVitalityEntry{
			ID:          id,
			Served:      entry.Served,
			FirstServed: entry.FirstServed,
			LastServed:  entry.LastServed,
			LastSurface: entry.LastSurface,
			LastHead:    entry.LastHead,
			LastTaskSHA: entry.LastTaskSHA,
			Surfaces:    entry.Surfaces,
		}
		if f, ok := factsByID[id]; ok {
			out.Status = f.Status
			out.Text = f.Text
		} else if storeLoaded {
			out.Missing = true
		}
		report.Facts = append(report.Facts, out)
	}
	sort.Slice(report.Facts, func(a, b int) bool {
		if !report.Facts[a].LastServed.Equal(report.Facts[b].LastServed) {
			return report.Facts[a].LastServed.After(report.Facts[b].LastServed)
		}
		return report.Facts[a].ID < report.Facts[b].ID
	})

	// Reach needs BOTH halves to mean anything: a readable ledger (or every
	// memory looks unserved) and a readable store (or there is no denominator).
	// A corrupt rollup leaves only the pending log, which is a fraction of the
	// receipts, so it counts as unreadable here even though the entry list
	// above can still be shown.
	switch {
	case !storeLoaded:
		report.Warnings = append(report.Warnings, "reach not computed: the memory store did not load, so there is no corpus to measure against")
	case !ledgerReadable || stats.RollupCorrupt:
		report.Warnings = append(report.Warnings, "reach not computed: the receipt ledger did not read, and absent receipts would misreport every memory as never served")
	default:
		servedIDs := map[string]struct{}{}
		for id, entry := range rollup.Facts {
			if entry != nil && entry.Served > 0 {
				servedIDs[id] = struct{}{}
			}
		}
		receipts := 0
		for _, entry := range rollup.Facts {
			if entry != nil {
				receipts += entry.Served
			}
		}
		atCap := len(rollup.Facts) >= factsVitalityRollupMaxFacts
		reach := buildMemoryReach(storeFacts, servedIDs, atCap, receipts)
		report.Reach = &reach
		switch {
		case reach.Unmeasured:
			// An empty ledger is not a verdict on the corpus. The flat-store
			// migration is the common cause: receipts moved to the facts/ root
			// and the per-branch copies are deleted as legacy orphans, so a
			// freshly migrated store reads as if nothing was ever served.
			report.Warnings = append(report.Warnings, "no serve receipts on this branch, so reach is unmeasured rather than zero: a branch nobody has read and a ledger reset by the flat-store migration look identical here")
		case atCap:
			report.Warnings = append(report.Warnings, "the receipt rollup is at its eviction cap, so a memory with no receipt may simply have aged out: never-served is an upper bound")
		}
		if req.list && !reach.Unmeasured {
			report.NeverServed = neverServedMemories(storeFacts, servedIDs, req.kind, req.category, req.limit)
		}
	}
	return report, nil
}

func printFactsVitality(cmd *cobra.Command, report factsVitalityReport, factID string, neverServed bool) {
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "memories vitality for %s\n", report.Branch)
	printMemoryReach(out, report.Reach)
	if neverServed {
		printNeverServed(out, report)
		for _, warning := range report.Warnings {
			fmt.Fprintf(out, "warning: %s\n", warning)
		}
		return
	}
	if len(report.Facts) == 0 {
		if factID != "" {
			fmt.Fprintf(out, "no serve receipts for %s on %s\n", factID, report.Branch)
		} else {
			fmt.Fprintf(out, "no serve receipts on %s\n", report.Branch)
		}
	}
	for _, entry := range report.Facts {
		marker := ""
		if entry.Missing {
			marker = " (missing from store)"
		} else if entry.Status != "" && entry.Status != factStatusActive {
			marker = " (" + entry.Status + ")"
		}
		fmt.Fprintf(out, "%s served=%d last=%s surface=%s%s\n",
			entry.ID, entry.Served, entry.LastServed.UTC().Format(time.RFC3339), cmdutil.ValueOrUnset(entry.LastSurface), marker)
		if text := strings.TrimSpace(entry.Text); text != "" {
			fmt.Fprintf(out, "  %s\n", base.TruncateString(text, 120))
		}
	}
	fmt.Fprintf(out, "log: pending_events=%d malformed_lines=%d bytes=%d\n",
		report.Log.PendingEvents, report.Log.MalformedLines, report.Log.Bytes)
	for _, warning := range report.Warnings {
		fmt.Fprintf(out, "warning: %s\n", warning)
	}
}

// printMemoryReach renders the inverted join: the corpus measured against the
// receipts. It prints nothing at all when reach could not be computed — a
// blank space is honest, a zero is not.
func printMemoryReach(out io.Writer, reach *memoryReachSummary) {
	if reach == nil || reach.Memories == 0 {
		return
	}
	fmt.Fprintf(out, "reach: %d memories, %d characters\n", reach.Memories, reach.Characters)
	if reach.Unmeasured {
		// Printing "0 served (0.0%)" here would be a measurement nobody made.
		fmt.Fprintf(out, "  unmeasured: no serve receipts on this branch\n")
		return
	}
	bound := ""
	if reach.Uncertain {
		bound = " — upper bound, rollup at cap"
	}
	fmt.Fprintf(out, "  served %d (%.1f%%) · never served %d (%.1f%%)%s\n",
		reach.Served, reachPercent(reach.Served, reach.Memories),
		reach.NeverServed, reachPercent(reach.NeverServed, reach.Memories), bound)
	if reach.ServedMissing > 0 {
		fmt.Fprintf(out, "  %d receipts belong to memories that are no longer active\n", reach.ServedMissing)
	}
	for _, group := range reach.ByKind {
		fmt.Fprintf(out, "  %-18s %5d memories  %5d served  %5.1f%%\n",
			group.Name, group.Memories, group.Served, reachPercent(group.Served, group.Memories))
	}
}

// printNeverServed lists the memories no surface has emitted. The count line
// is the whole population; the list is capped by --limit, so it says both.
func printNeverServed(out io.Writer, report factsVitalityReport) {
	if report.Reach == nil {
		fmt.Fprintf(out, "never-served cannot be listed: reach was not computed\n")
		return
	}
	if len(report.NeverServed) == 0 {
		fmt.Fprintf(out, "no never-served memories match\n")
		return
	}
	fmt.Fprintf(out, "never served (%d shown of %d):\n", len(report.NeverServed), report.Reach.NeverServed)
	for _, entry := range report.NeverServed {
		fmt.Fprintf(out, "%s [%s] %s\n", entry.ID, entry.Kind, cmdutil.ValueOrUnset(entry.Path))
		if text := strings.TrimSpace(entry.Text); text != "" {
			fmt.Fprintf(out, "  %s\n", base.TruncateString(text, 120))
		}
	}
}
