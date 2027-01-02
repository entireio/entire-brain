package cli

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/entireio/entire-brain/factmerge"
	"github.com/entireio/entire-brain/internal/cli/internal/base"
	"github.com/entireio/entire-brain/internal/cli/internal/cmdutil"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	"github.com/spf13/cobra"
)

// factTreeNode groups a branch's facts into a navigable hierarchy keyed by
// taxonomy path. category nodes hold subcategory.type leaves; each leaf holds
// the facts at that exact path. Counts roll up so a caller can read the top of
// the tree (categories) and drill into only the subtree it needs — progressive
// disclosure that keeps both an agent's token load and a human's reading bounded.
type factTreeNode struct {
	Label    string          `json:"label"`
	Count    int             `json:"count"`
	Children []*factTreeNode `json:"children,omitempty"`
	Facts    []factRecord    `json:"facts,omitempty"`
}

// buildFactTree organizes active facts into a two-level outline: top-level
// category (the first path segment) → full taxonomy path (the leaf). Only active
// facts are included unless includeAll. A fact under two paths appears under
// both. Nodes and leaves are ordered by descending count, then label, so the
// densest, most load-bearing areas surface first.
func buildFactTree(facts []factRecord, includeAll bool) *factTreeNode {
	type leaf struct {
		records []factRecord
	}
	cats := map[string]map[string]*leaf{}
	for _, f := range facts {
		if !includeAll && f.Status != factStatusActive {
			continue
		}
		for _, path := range f.Paths {
			cat := factstore.TopLevel(path)
			if cats[cat] == nil {
				cats[cat] = map[string]*leaf{}
			}
			if cats[cat][path] == nil {
				cats[cat][path] = &leaf{}
			}
			cats[cat][path].records = append(cats[cat][path].records, f)
		}
	}

	root := &factTreeNode{Label: "memories"}
	for cat, leaves := range cats {
		catNode := &factTreeNode{Label: cat}
		for path, l := range leaves {
			records := append([]factRecord(nil), l.records...)
			sortFactsByImportance(records)
			catNode.Children = append(catNode.Children, &factTreeNode{Label: path, Count: len(records), Facts: records})
			catNode.Count += len(records)
		}
		sortTreeChildren(catNode.Children)
		root.Children = append(root.Children, catNode)
		root.Count += catNode.Count
	}
	sortTreeChildren(root.Children)
	return root
}

// distinctFactCount returns the number of distinct facts under a tree. Node
// Count fields total path occurrences (so a path-dense area reads as dense),
// which double-counts a fact carried under two paths; the "N facts" header must
// use this distinct count instead.
func distinctFactCount(root *factTreeNode) int {
	seen := map[string]struct{}{}
	for _, cat := range root.Children {
		for _, leaf := range cat.Children {
			for _, f := range leaf.Facts {
				seen[f.ID] = struct{}{}
			}
		}
	}
	return len(seen)
}

// sortFactsByImportance orders facts within a leaf by a crude importance proxy:
// more provenance anchors first (corroborated by more sessions), then most
// recently updated. This surfaces the load-bearing facts as a leaf's
// representatives.
func sortFactsByImportance(records []factRecord) {
	sort.SliceStable(records, func(i, j int) bool {
		if len(records[i].Provenance) != len(records[j].Provenance) {
			return len(records[i].Provenance) > len(records[j].Provenance)
		}
		return records[i].UpdatedAt.After(records[j].UpdatedAt)
	})
}

func sortTreeChildren(children []*factTreeNode) {
	sort.SliceStable(children, func(i, j int) bool {
		if children[i].Count != children[j].Count {
			return children[i].Count > children[j].Count
		}
		return children[i].Label < children[j].Label
	})
}

// filterTreeByPath prunes the tree to the subtree under the given path prefix
// (a category like "constraints" or a full path). Returns nil if nothing
// matches.
func filterTreeByPath(root *factTreeNode, prefix string) *factTreeNode {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return root
	}
	out := &factTreeNode{Label: root.Label}
	for _, cat := range root.Children {
		if cat.Label == prefix {
			out.Children = append(out.Children, cat)
			out.Count += cat.Count
			continue
		}
		kept := &factTreeNode{Label: cat.Label}
		for _, leaf := range cat.Children {
			if leaf.Label == prefix || strings.HasPrefix(leaf.Label, prefix+".") {
				kept.Children = append(kept.Children, leaf)
				kept.Count += leaf.Count
			}
		}
		if len(kept.Children) > 0 {
			out.Children = append(out.Children, kept)
			out.Count += kept.Count
		}
	}
	if len(out.Children) == 0 {
		return nil
	}
	return out
}

// kindBreakdownHint renders a leaf's KIND histogram as a narrowing offer,
// densest first, or "" when the leaf is all one kind and narrowing would not
// divide it. KindOrInferred, not Record.Kind: a record whose stored kind is
// absent or outside the closed set is filtered under its inferred one, so
// offering the raw field would advertise a --kind value that then matches
// nothing.
func kindBreakdownHint(records []factRecord) string {
	counts := map[string]int{}
	for _, f := range records {
		counts[factstore.KindOrInferred(f)]++
	}
	if len(counts) < 2 {
		return ""
	}
	kinds := make([]string, 0, len(counts))
	for kind := range counts {
		kinds = append(kinds, kind)
	}
	sort.Slice(kinds, func(i, j int) bool {
		if counts[kinds[i]] != counts[kinds[j]] {
			return counts[kinds[i]] > counts[kinds[j]]
		}
		return kinds[i] < kinds[j]
	})
	parts := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		parts = append(parts, fmt.Sprintf("%s (%d)", kind, counts[kind]))
	}
	return strings.Join(parts, ", ")
}

// leafNavigationHint is the pointer printed under a sampled leaf, or "" when
// nothing was held back.
//
// It used to be "drill with --path <leaf>" unconditionally. That advances
// while you are reading the whole tree, and is the identity the moment you are
// already standing on that leaf: `memories tree --path constraints.invariants.general`
// ends in "(+876 more — drill with --path constraints.invariants.general)",
// which is the command that produced it. Progressive disclosure is the stated
// reason this command exists, and a move that returns you to where you are
// discloses nothing.
//
// The store's shape makes that the common case rather than an edge. Measured
// on this repository's own brain: 595 taxonomy paths over 3,950 memories, of
// which 5 paths hold 67% and 469 paths hold exactly one memory each. The
// buckets a reader actually opens are precisely the oversized ones whose only
// offered move was the identity.
//
// What advances from a terminal leaf is a different axis. KIND is the one that
// exists, is closed (so it cannot sprawl the way the free-text taxonomy did),
// and already composes with --path because FilterByKind runs before the tree is
// built. It also genuinely divides: that same 879-memory bucket is gotcha 477,
// invariant 306, closed-negative 57, decision 38, convention 1. Once --kind is
// spent too, --leaves is the honest last move, and recall is named because at
// that point the question is a query, not a walk.
func leafNavigationHint(leaf *factTreeNode, rest int, drilledPath, drilledKind string) string {
	if rest <= 0 {
		return ""
	}
	if !strings.EqualFold(leaf.Label, strings.TrimSpace(drilledPath)) {
		return fmt.Sprintf("(+%d more — drill with --path %s)", rest, leaf.Label)
	}
	if strings.TrimSpace(drilledKind) == "" {
		if breakdown := kindBreakdownHint(leaf.Facts); breakdown != "" {
			return fmt.Sprintf("(+%d more — narrow with --kind: %s)", rest, breakdown)
		}
	}
	return fmt.Sprintf("(+%d more — raise --leaves, or query with `%s`)",
		rest, base.BrainInvocation(os.LookupEnv, "recall"))
}

// renderFactTree writes the outline. depth 1 prints categories only; depth 2
// adds the path leaves; depth >= 3 adds up to `leaves` sample facts per leaf
// with a "+N more" pointer so the rest is reachable, never silently hidden.
// drilledPath and drilledKind are what the caller already narrowed by, so the
// pointer can offer a move that is not the one just taken.
func renderFactTree(cmd *cobra.Command, root *factTreeNode, depth, leaves int, drilledPath, drilledKind string) {
	for _, cat := range root.Children {
		fmt.Fprintf(cmd.OutOrStdout(), "%s (%d)\n", cat.Label, cat.Count)
		if depth < 2 {
			continue
		}
		for _, leaf := range cat.Children {
			fmt.Fprintf(cmd.OutOrStdout(), "  %s (%d)\n", leaf.Label, leaf.Count)
			if depth < 3 {
				continue
			}
			shown := leaf.Facts
			if len(shown) > leaves {
				shown = shown[:leaves]
			}
			for _, f := range shown {
				fmt.Fprintf(cmd.OutOrStdout(), "    - %s\n", base.TruncateString(f.Text, 140))
			}
			if hint := leafNavigationHint(leaf, leaf.Count-len(shown), drilledPath, drilledKind); hint != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "    %s\n", hint)
			}
		}
	}
}

func newFactsTreeCommand(opts Options) *cobra.Command {
	var (
		branch     string
		path       string
		kind       string
		depth      int
		leaves     int
		includeAll bool
		scope      string
		jsonOut    bool
	)
	cmd := &cobra.Command{
		Use:   "tree",
		Short: "Show memories as a navigable hierarchy with progressive disclosure",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if leaves < 0 {
				return fmt.Errorf("--leaves must be nonnegative")
			}
			if err := factstore.ValidateScopeFlag(scope); err != nil {
				return err
			}
			if err := factstore.ValidateKindFlag(kind); err != nil {
				return err
			}
			_, brainDir, resolvedBranch, err := resolveFactsTarget(cmd.Context(), opts, agentSurfaceTarget(opts, nil), branch)
			if err != nil {
				return err
			}
			facts, err := factstore.LoadVisible(brainDir)
			if err != nil {
				return err
			}
			if branch != "" {
				subset := facts[:0]
				for _, r := range facts {
					if r.Branch == branch {
						subset = append(subset, r)
					}
				}
				facts = subset
			}
			if !includeAll && scope == "" && kind == "" && path == "" {
				facts, err = factstore.ForAgent(brainDir, facts)
				if err != nil {
					return err
				}
			}
			facts = factstore.FilterByKind(factstore.FilterByScope(facts, scope), kind)
			tree := buildFactTree(facts, includeAll)
			if path != "" {
				if pruned := filterTreeByPath(tree, path); pruned != nil {
					tree = pruned
				} else {
					tree = &factTreeNode{Label: "memories"}
				}
			}
			// "N facts on main" is a count of what the store produced. When the
			// manifest declares more, that N is survivors, not the corpus — the
			// same lie `facts map` told. Qualify it, and exit nonzero.
			integrityErr := reportFactStoreIntegrity(cmd, brainDir, jsonOut)
			if jsonOut {
				if err := cmdutil.WriteJSON(cmd, tree); err != nil {
					return err
				}
				return integrityErr
			}
			distinct := distinctFactCount(tree)
			if distinct == 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "no memories on %s%s\n", resolvedBranch, pathSuffix(path))
				return integrityErr
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%d memories on %s%s\n", distinct, resolvedBranch, pathSuffix(path))
			renderFactTree(cmd, tree, depth, leaves, path, kind)
			return integrityErr
		},
	}
	cmd.Flags().StringVar(&branch, "branch", "", "Branch to outline (default: current branch)")
	cmd.Flags().StringVar(&path, "path", "", "Drill into a category or path prefix (e.g. constraints or preferences.coding)")
	cmd.Flags().IntVar(&depth, "depth", 3, "Outline depth: 1=categories, 2=+paths, 3=+sample memories")
	cmd.Flags().IntVar(&leaves, "leaves", 3, "Sample memories to show per path at depth 3")
	cmd.Flags().BoolVar(&includeAll, "all", false, "Include superseded and retracted memories")
	cmd.Flags().StringVar(&scope, "scope", "", "Restrict to 'local' (code/subsystem) or 'cross-cutting' (preferences/workflow) memories")
	cmd.Flags().StringVar(&kind, "kind", "", "Restrict to one kind: "+factmerge.FactKindList())
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Emit the tree as JSON")
	return cmd
}

func pathSuffix(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	return " under " + path
}
