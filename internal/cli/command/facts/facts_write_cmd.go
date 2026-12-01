package facts

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/entireio/entire-brain/factmerge"
	"github.com/entireio/entire-brain/internal/cli/command/webhook"
	"github.com/entireio/entire-brain/internal/cli/internal/base"
	"github.com/entireio/entire-brain/internal/cli/internal/brainstore"
	"github.com/entireio/entire-brain/internal/cli/internal/cmdutil"
	"github.com/entireio/entire-brain/internal/cli/internal/factstore"
	"github.com/spf13/cobra"
)

type RememberCommandOptions struct {
	Path         string
	Kind         string
	Branch       string
	Session      string
	Agent        string
	Model        string
	AgentCommand []string
	JSON         bool
	Global       bool
	Run          base.DistillAgentRunner
}

func NewRemember(cfg Config) *cobra.Command {
	rememberOpts := RememberCommandOptions{Agent: "auto"}
	cmd := &cobra.Command{
		Use:   "remember <memory>",
		Short: "Record a durable memory about this repository",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return RunRemember(cmd.Context(), cmd, cfg, rememberOpts, args[0])
		},
	}
	cmd.Flags().StringVar(&rememberOpts.Path, "path", "", "Taxonomy path(s), comma-separated, at most 2. Each is "+factmerge.PathRule+", e.g. preferences.coding.style. If omitted, the agent classifies the memory")
	cmd.Flags().StringVar(&rememberOpts.Kind, "kind", "", "Memory kind: decision|invariant|gotcha|preference|convention. If omitted, it is inferred")
	cmd.Flags().StringVar(&rememberOpts.Branch, "branch", "", "Branch to store the memory on (default: current branch)")
	cmd.Flags().StringVar(&rememberOpts.Session, "session", "", "Session id the memory was authored in (default: $"+RememberSessionEnv+"); otherwise uses the host caller-session resolver")
	cmd.Flags().StringVar(&rememberOpts.Agent, "agent", "auto", "Agent used to classify when --path is omitted: auto, codex, claude-code, ollama, command, or none")
	cmd.Flags().StringVar(&rememberOpts.Model, "model", "", "Model for codex/claude-code/ollama classification")
	cmd.Flags().StringArrayVar(&rememberOpts.AgentCommand, "agent-command", nil, "Agent command argv for --agent command")
	cmd.Flags().BoolVar(&rememberOpts.JSON, "json", false, "Emit the created memory as JSON")
	cmd.Flags().BoolVar(&rememberOpts.Global, "global", false, "Record the memory globally, so every repository on this machine recalls it (global memories are not synced)")
	return cmd
}

// RememberSessionEnv lets agent/hook callers pass the session id through
// the environment when the --session flag is not plumbable.
const RememberSessionEnv = "ENTIRE_BRAIN_SESSION_ID"

// rememberSessionID resolves the session an authored fact was created in:
// --session, then $ENTIRE_BRAIN_SESSION_ID. A human running `remember` in a
// terminal legitimately has neither; an absent SessionID stays valid.
func rememberSessionID(rememberOpts RememberCommandOptions) string {
	if session := strings.TrimSpace(rememberOpts.Session); session != "" {
		return session
	}
	return strings.TrimSpace(os.Getenv(RememberSessionEnv))
}

// resolveRememberSession reuses the host's caller identity. Worktree recency
// is useful for display, but cannot establish who authored a memory.
func resolveRememberSession(ctx context.Context, opts base.Options, repoDir string, rememberOpts RememberCommandOptions) string {
	if session := rememberSessionID(rememberOpts); session != "" {
		return session
	}
	if opts.Runner == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	data, _, err := opts.Runner.Run(ctx, repoDir, base.HostEntireBinary, "session", "current", "--json")
	if err != nil {
		return ""
	}
	var result struct {
		SessionID  string `json:"session_id"`
		Resolution string `json:"resolution"`
	}
	if json.Unmarshal(data, &result) != nil {
		return ""
	}
	switch result.Resolution {
	case "caller-env", "ancestry":
		return strings.TrimSpace(result.SessionID)
	default:
		return ""
	}
}

// rememberAnchorCommit resolves the commit an authored fact should cite.
//
// `remember --branch <other>` files the fact on ANOTHER branch without moving
// the working tree, so HEAD is the wrong evidence: it is the CURRENT branch's
// tip, and it may not be on <other> at all. The stored fact then reads "on
// <other>, evidenced by <a commit that branch never had>" — and verification
// launders it, because verifyCommitUncached accepts reachability from ANY local
// ref rather than from the fact's branch.
//
// With an explicit override the named branch's tip is the only honest answer,
// and a branch git cannot resolve yields NO commit: an absent anchor is honest
// (verify reports it as unverifiable), a wrong one is not. Without an override
// the branch was derived from HEAD in the first place, so HEAD stays the
// answer — which also keeps a detached HEAD, where there is no branch to
// resolve, citing the commit actually checked out.
func rememberAnchorCommit(ctx context.Context, opts base.Options, repoDir, branch string, explicit bool) (string, bool) {
	args := []string{"rev-parse", "HEAD"}
	if explicit {
		args = []string{"rev-parse", "--verify", branch + "^{commit}"}
	}
	commit, err := base.GitScalar(ctx, opts.Runner, repoDir, args...)
	if err != nil {
		return "", false
	}
	commit = strings.TrimSpace(commit)
	return commit, commit != ""
}

// globalFactNotice is what the user sees when a fact was filed globally without
// them asking. Silence here would be the worst option: the fact is recorded
// somewhere they did not choose, and they would only find out by missing it.
func globalFactNotice(explicit bool) string {
	if explicit {
		return ""
	}
	return "not in a repository, so this was remembered globally; it will be recalled from every repo on this machine"
}

func RunRemember(ctx context.Context, cmd *cobra.Command, cfg Config, rememberOpts RememberCommandOptions, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Errorf("memory text must not be empty")
	}
	// A fact that is not about one repository has nowhere to go in a per-repo
	// store, and outside a checkout there is no store at all. Both cases file
	// globally: explicitly when asked, and automatically rather than refusing,
	// because "you are not in a repository" is a reason to pick a different
	// store, not a reason to discard what somebody just typed.
	global := rememberOpts.Global
	if !global && strings.TrimSpace(rememberOpts.Branch) == "" {
		here, err := cfg.Deps.InARepository(ctx, cfg.Options)
		if err != nil {
			// An undecidable repository identity is not an invitation to file
			// the fact somewhere else. Surfacing it is the whole point of the
			// guard that raised it.
			return err
		}
		if !here {
			global = true
			fmt.Fprintln(cmd.ErrOrStderr(), globalFactNotice(false))
		}
	}

	var (
		repoDir  string
		brainDir string
		branch   string
		err      error
	)
	if global {
		if strings.TrimSpace(rememberOpts.Branch) != "" {
			// A global fact is not on a branch, and quietly ignoring --branch
			// would file it somewhere the user did not ask for.
			return fmt.Errorf("--global and --branch cannot be combined: a global memory is not on a branch")
		}
		brainDir, err = factstore.ResolveGlobalTarget(cfg.Options.Env)
		if err != nil {
			return err
		}
		branch = factstore.GlobalBranch
		// repoDir stays empty on purpose: classification and the commit anchor
		// below both degrade to "no repository", which is the truth.
		repoDir = ""
	} else {
		repoDir, brainDir, branch, err = cfg.Deps.ResolveFactsTarget(ctx, cfg.Options, cfg.Deps.AgentSurfaceTarget(cfg.Options, nil), rememberOpts.Branch)
		if err != nil {
			return err
		}
	}
	now := cfg.Options.Now().UTC()
	taxonomy, err := factstore.LoadTaxonomy(brainDir, now)
	if err != nil {
		return err
	}

	paths, err := ResolveRememberPaths(ctx, cfg, rememberOpts, repoDir, text, taxonomy)
	if err != nil {
		return err
	}

	if err := factstore.ValidateKindFlag(rememberOpts.Kind); err != nil {
		return err
	}
	explicitKind := strings.ToLower(strings.TrimSpace(rememberOpts.Kind))
	kind := explicitKind
	if kind == "" {
		kind = factstore.InferKind(paths, text)
	}

	anchor := factmerge.Anchor{}
	// A global fact has no provenance to cite: a commit from whatever happened
	// to be checked out would be laundered by verification, and a session id is
	// repo-scoped — stamping it on a record in the cross-repo store leaks one
	// repository's session into every repository's recall.
	if !global {
		anchor.SessionID = resolveRememberSession(ctx, cfg.Options, repoDir, rememberOpts)
		if anchor.SessionID != "" {
			anchor.AddedAt = now
		}
		if commit, ok := rememberAnchorCommit(ctx, cfg.Options, repoDir, branch, strings.TrimSpace(rememberOpts.Branch) != ""); ok {
			anchor.Commit = commit
		}
	}

	record := factmerge.Record{
		ID:         factmerge.RecordID(text, paths),
		Paths:      paths,
		Kind:       kind,
		Locus:      base.FactLocus(text),
		Text:       text,
		Branch:     branch,
		Origin:     factstore.OriginAuthored,
		Status:     factmerge.StatusActive,
		Provenance: []factmerge.Anchor{anchor},
		CreatedAt:  now,
		UpdatedAt:  now,
	}

	storedKind := kind
	if err := brainstore.WithBrainWriteLockContext(ctx, brainDir, func() error {
		// A write entry point migrates first: legacy branch stores (and
		// stragglers an older binary wrote after migration) fold into the flat
		// store before this read-modify-write lands.
		summary, err := factstore.MigrateRepository(brainDir)
		if err != nil {
			return err
		}
		if summary.StragglerFiles > 0 {
			fmt.Fprintln(cmd.ErrOrStderr(), "warning: an older entire-brain wrote memories after migration; they were upgraded — update that machine")
		}
		facts, err := factstore.Load(brainDir)
		if err != nil {
			return err
		}
		facts = factmerge.Upsert(facts, record)
		if i := factmerge.IndexOf(facts, record.ID); i >= 0 {
			// Re-authoring is a deliberate human assertion that the statement is
			// true again. A fact id is content-derived, so `remember` of a
			// statement that was previously retracted (or superseded) matches the
			// retired record, and factmerge.Upsert only unions provenance — it never
			// revives a status, which is exactly right for a re-distill but wrong
			// here: without this the command prints "remembered ..." while the
			// fact stays invisible to recall, and the author's write is silently
			// lost. Reviving keeps the record and its history; it only restores
			// the status the author just asserted.
			if facts[i].Status != factmerge.StatusActive {
				facts[i].Status = factmerge.StatusActive
				facts[i].SupersededBy = ""
				facts[i].UpdatedAt = now
			}
			// An explicit --kind is a deliberate human correction and must win even
			// when the fact already exists, where factmerge.Upsert's anti-thrash rule would
			// otherwise keep the stored kind. The reported kind is then always the one
			// actually persisted, never a discarded request.
			if explicitKind != "" {
				facts[i].Kind = explicitKind
			}
			storedKind = factstore.KindOrInferred(facts[i])
			record = facts[i]
		}
		if err := factstore.Write(brainDir, facts); err != nil {
			return err
		}
		if err := factstore.WriteTaxonomy(brainDir, taxonomy); err != nil {
			return err
		}
		if cfg.Deps.UpdateFactSourceManifestRecords != nil {
			return cfg.Deps.UpdateFactSourceManifestRecords(brainDir, now, facts)
		}
		return cfg.Deps.UpdateFactSourceManifest(brainDir, now)
	}); err != nil {
		return err
	}

	// Large legacy verification must happen after the writer releases its lock.
	if cleanup, err := factstore.CleanupLegacy(brainDir); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: memory cleanup deferred: %v\n", err)
	} else if cleanup.State == "retained" && factstore.CleanupNoticeDue(brainDir, cleanup) {
		// Gated on change and summarized to one line; the full list lives in
		// facts/.cleanup-status.json and `memories storage`.
		fmt.Fprintf(cmd.ErrOrStderr(), "\nwarning: memory cleanup kept recovery data from the pre-flat memory store; run `%s memories storage` for details\n\n",
			base.SetupBrainCommand(base.SetupCommandPrefix(os.LookupEnv)))
	}
	record.Kind = storedKind // report what was actually persisted
	// After the write, never before: a subscriber must not be told about a fact
	// that failed to persist. Delivery cannot fail this command — the fact is
	// already on disk and the author's write must not be undone by an
	// unreachable endpoint.
	if global {
		webhook.NotifyGlobalFactWebhook(ctx, cmd.ErrOrStderr(), webhook.WebhookFactRecorded, record, now)
	} else {
		webhook.NotifyFactWebhook(ctx, cmd.ErrOrStderr(), cfg.Options, webhook.WebhookFactRecorded, branch, record, now)
	}
	if rememberOpts.JSON {
		return cmdutil.WriteJSON(cmd, record)
	}
	where := "on " + branch
	if global {
		where = "globally"
	}
	fmt.Fprintf(cmd.OutOrStdout(), "remembered %s [%s] %s %s\n", record.ID, storedKind, strings.Join(paths, ","), where)
	return nil
}

// ResolveRememberPaths returns the taxonomy paths for an authored fact: the
// explicit --path when given, otherwise the agent's classification. Without an
// agent and without --path it errors, mirroring the plan's contract.
func ResolveRememberPaths(ctx context.Context, cfg Config, rememberOpts RememberCommandOptions, repoDir, text string, taxonomy factstore.Taxonomy) ([]string, error) {
	if strings.TrimSpace(rememberOpts.Path) != "" {
		entries := strings.Split(rememberOpts.Path, ",")
		// NormalizePaths drops malformed entries, which is right for agent
		// output but hides a typo in an explicit --path: the memory would be
		// stored under fewer paths than asked for. Name the first bad entry
		// and the rule instead, so the caller can fix it in one try.
		for _, entry := range entries {
			entry = strings.TrimSpace(entry)
			if entry != "" && !factmerge.ValidPath(strings.ToLower(entry)) {
				return nil, fmt.Errorf("--path %q is not a valid taxonomy path; use %s, e.g. preferences.coding.style", entry, factmerge.PathRule)
			}
		}
		paths := factmerge.NormalizePaths(entries)
		if len(paths) == 0 {
			return nil, fmt.Errorf("--path %q is not a valid taxonomy path; use %s, e.g. preferences.coding.style", rememberOpts.Path, factmerge.PathRule)
		}
		// Explicit paths must all sit under a known top-level category, exactly
		// like agent-classified ones — otherwise --path can mint
		// immediately-orphaned facts the rest of the system treats as invalid.
		// Unlike the agent path (where unknown categories are dropped as noise),
		// an explicit --path is deliberate, so any unknown category is a hard
		// error rather than a silent drop that would hide a typo. New
		// three-level paths under an existing category are still allowed.
		var warnings []string
		filtered := factstore.FilterPathsByTaxonomy(paths, taxonomy, &warnings)
		if len(filtered) != len(paths) {
			return nil, fmt.Errorf("--path %q is not under a known taxonomy category (%s)", rememberOpts.Path, strings.Join(factstore.SortedTaxonomyTopLevels(taxonomy), ", "))
		}
		return filtered, nil
	}

	agent := rememberOpts.Agent
	if agent == "auto" {
		agent = cfg.Deps.DefaultRefreshAgent(ctx, cfg.Options.Runner, repoDir)
	}
	if agent == "none" || agent == "" {
		return nil, fmt.Errorf("no agent available to classify; pass --path <category.subcategory.type>")
	}
	args, err := base.DistillAgentCommandArgs(agent, rememberOpts.AgentCommand, classifyPrompt(taxonomy))
	if err != nil {
		return nil, err
	}
	args = base.InjectAgentModel(args, agent, rememberOpts.Model)
	run := rememberOpts.Run
	if run == nil {
		run = cfg.Deps.DistillAgentRunner(agent)
	}
	out, err := run(ctx, repoDir, args, []byte(text), cfg.Deps.DistillTimeout)
	if err != nil {
		return nil, fmt.Errorf("classify memory: %w; pass --path to classify manually", err)
	}
	paths := parseClassifyOutput(out, taxonomy)
	if len(paths) == 0 {
		return nil, fmt.Errorf("agent did not return a valid taxonomy path; pass --path")
	}
	return paths, nil
}

// classifyPrompt instructs the agent to assign a taxonomy path to a single fact
// supplied on stdin. Like the other agent prompts it must not begin with a dash.
func classifyPrompt(taxonomy factstore.Taxonomy) string {
	return "Classify the durable repository fact on stdin into the taxonomy below. " +
		"Output exactly one line: one taxonomy path, or two comma-separated paths only if the fact genuinely spans two top-level categories. " +
		"Each path is three lowercase segments: category.subcategory.type. Invent a new three-level path only under an existing top-level category. " +
		"Output only the path line, no prose.\n\n" + factstore.TaxonomyBlock(taxonomy)
}

// parseClassifyOutput extracts taxonomy paths from the classifier's response:
// the first line containing a valid path, comma- or whitespace-separated,
// filtered to known top-level categories and capped at two.
func parseClassifyOutput(output string, taxonomy factstore.Taxonomy) []string {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.FieldsFunc(line, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
		paths := factmerge.NormalizePaths(fields)
		var warnings []string
		paths = factstore.FilterPathsByTaxonomy(paths, taxonomy, &warnings)
		if len(paths) > 0 {
			return paths
		}
	}
	return nil
}
