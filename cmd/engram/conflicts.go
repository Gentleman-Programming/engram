package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/llm"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

// cmdConflicts is the top-level dispatcher for `engram conflicts <subcommand>`.
// Mirrors the cloud.go pattern: switch on os.Args[2] → delegate to sub-command function.
func cmdConflicts(cfg store.Config) {
	if len(os.Args) < 3 {
		printConflictsUsage()
		exitFunc(1)
		return
	}
	switch os.Args[2] {
	case "list":
		cmdConflictsList(cfg)
	case "show":
		cmdConflictsShow(cfg)
	case "stats":
		cmdConflictsStats(cfg)
	case "scan":
		cmdConflictsScan(cfg)
	case "deferred":
		cmdConflictsDeferred(cfg)
	case "prune":
		cmdConflictsPrune(cfg)
	default:
		fmt.Fprintf(os.Stderr, "unknown conflicts subcommand: %s\n", os.Args[2])
		printConflictsUsage()
		exitFunc(1)
	}
}

func printConflictsUsage() {
	fmt.Fprintln(os.Stderr, "usage: engram conflicts <subcommand> [options]")
	fmt.Fprintln(os.Stderr, "subcommands: list, show, stats, scan, deferred, prune")
	fmt.Fprintln(os.Stderr)
	fmt.Fprintln(os.Stderr, "  list       [--project P|--all]  [--status S]  [--since RFC3339]  [--limit N]")
	fmt.Fprintln(os.Stderr, "  show       <relation_id>")
	fmt.Fprintln(os.Stderr, "  stats      [--project P|--all]")
	fmt.Fprintln(os.Stderr, "             list/stats omit known cross-project pending pairs; show retains evidence.")
	fmt.Fprintln(os.Stderr, "  scan       [--project P|--all]  [--since RFC3339]  [--limit N]  [--cursor ID]  [--dry-run]  [--apply]  [--max-insert N]")
	fmt.Fprintln(os.Stderr, "             [--semantic]  [--concurrency N]  [--timeout-per-call SECONDS]")
	fmt.Fprintln(os.Stderr, "             [--max-semantic N]  [--yes]")
	fmt.Fprintln(os.Stderr, "  deferred   [--status S]  [--limit N]  [--inspect SYNC_ID]  [--replay]")
	fmt.Fprintln(os.Stderr, "  prune      [--max-age-days N]  [--max-per-scope N]  [--dry-run]  [--apply]")
	fmt.Fprintln(os.Stderr, "             Unknown arguments are rejected; use space-separated option values.")
	fmt.Fprintln(os.Stderr, "             Potentially recoverable retry-cap relations are preserved.")
}

func resolveConflictsProject(s *store.Store, explicit string, all bool) string {
	project, err := resolveCLIProjectScope(s, explicit, all, true)
	if err != nil {
		fatal(err)
		return ""
	}
	return project
}

// ─── list ─────────────────────────────────────────────────────────────────────

func cmdConflictsList(cfg store.Config) {
	args := os.Args[3:]

	var projectFlag, statusFlag, sinceFlag string
	allProjects := false
	limit := 50

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--project":
			if i+1 < len(args) {
				projectFlag = args[i+1]
				i++
			}
		case "--all":
			allProjects = true
		case "--status":
			if i+1 < len(args) {
				statusFlag = args[i+1]
				i++
			}
		case "--since":
			if i+1 < len(args) {
				sinceFlag = args[i+1]
				i++
			}
		case "--limit":
			if i+1 < len(args) {
				if n, err := strconv.Atoi(args[i+1]); err == nil {
					limit = n
				}
				i++
			}
		}
	}

	var sinceTime time.Time
	if sinceFlag != "" {
		t, err := time.Parse(time.RFC3339, sinceFlag)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: --since must be RFC3339 format: %v\n", err)
			exitFunc(1)
			return
		}
		sinceTime = t
	}

	if limit > 500 {
		fmt.Fprintln(os.Stderr, "error: --limit cannot exceed 500")
		exitFunc(1)
		return
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()
	proj := resolveConflictsProject(s, projectFlag, allProjects)

	opts := store.ListRelationsOptions{
		Project:            proj,
		Status:             statusFlag,
		SinceTime:          sinceTime,
		Limit:              limit,
		ExcludeNotConflict: true,
		ActionableOnly:     true,
	}

	items, err := s.ListRelations(opts)
	if err != nil {
		fatal(err)
		return
	}

	total, err := s.CountRelations(opts)
	if err != nil {
		fatal(err)
		return
	}

	fmt.Printf("Conflicts List (project: %s)\n", proj)
	fmt.Printf("  Total:  %d\n", total)
	fmt.Printf("  Showing: %d\n", len(items))
	if len(items) == 0 {
		fmt.Println("  No relations found.")
		return
	}
	fmt.Println()
	for _, item := range items {
		fmt.Printf("  id:             %d\n", item.ID)
		fmt.Printf("  sync_id:        %s\n", item.SyncID)
		fmt.Printf("  relation:       %s\n", item.Relation)
		fmt.Printf("  judgment_status: %s\n", item.JudgmentStatus)
		fmt.Printf("  source:         %s — %s\n", item.SourceID, truncate(item.SourceTitle, 60))
		fmt.Printf("  target:         %s — %s\n", item.TargetID, truncate(item.TargetTitle, 60))
		fmt.Printf("  created_at:     %s\n", item.CreatedAt)
		fmt.Println()
	}
}

// ─── show ─────────────────────────────────────────────────────────────────────

func cmdConflictsShow(cfg store.Config) {
	if len(os.Args) < 4 {
		fmt.Fprintln(os.Stderr, "usage: engram conflicts show <relation_id>")
		exitFunc(1)
		return
	}

	idStr := strings.TrimSpace(os.Args[3])
	relID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: relation_id must be an integer: %v\n", err)
		exitFunc(1)
		return
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()

	// Scan via ListRelations (no filter, no limit) and find by integer ID.
	// Phase 4 hook: add GetRelationByID to store for O(log N) lookup.
	items, err := s.ListRelations(store.ListRelationsOptions{Limit: 0})
	if err != nil {
		fatal(err)
		return
	}

	var found *store.RelationListItem
	for i := range items {
		if items[i].ID == relID {
			found = &items[i]
			break
		}
	}

	if found == nil {
		fmt.Fprintf(os.Stderr, "error: relation %d not found\n", relID)
		exitFunc(1)
		return
	}

	fmt.Printf("Conflict Detail\n")
	fmt.Printf("  relation_id:     %d\n", found.ID)
	fmt.Printf("  sync_id:         %s\n", found.SyncID)
	fmt.Printf("  relation:        %s\n", found.Relation)
	fmt.Printf("  judgment_status: %s\n", found.JudgmentStatus)
	fmt.Printf("  created_at:      %s\n", found.CreatedAt)
	fmt.Printf("  updated_at:      %s\n", found.UpdatedAt)
	fmt.Println()
	fmt.Printf("  source_id:       %s\n", found.SourceID)
	fmt.Printf("  source_title:    %s\n", found.SourceTitle)
	fmt.Println()
	fmt.Printf("  target_id:       %s\n", found.TargetID)
	fmt.Printf("  target_title:    %s\n", found.TargetTitle)
}

// ─── stats ────────────────────────────────────────────────────────────────────

func cmdConflictsStats(cfg store.Config) {
	args := os.Args[3:]

	var projectFlag string
	allProjects := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--project":
			if i+1 < len(args) {
				projectFlag = args[i+1]
				i++
			}
		case "--all":
			allProjects = true
		}
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()
	proj := resolveConflictsProject(s, projectFlag, allProjects)

	stats, err := s.GetActionableRelationStats(proj)
	if err != nil {
		fatal(err)
		return
	}

	fmt.Printf("Conflicts Stats (project: %s)\n", proj)
	fmt.Println()

	if len(stats.ByJudgmentStatus) == 0 {
		fmt.Println("  No relations found.")
	} else {
		fmt.Println("  By judgment_status:")
		// Print in a stable order: pending, accepted, rejected, orphaned, then
		// others. Orphaned gets an explicit label so the audited disposition is
		// visible deterministically when > 0.
		for _, status := range []string{"pending", "accepted", "rejected", "orphaned"} {
			if n, ok := stats.ByJudgmentStatus[status]; ok {
				fmt.Printf("    %-12s %d\n", status+":", n)
			}
		}
		for status, n := range stats.ByJudgmentStatus {
			if status != "pending" && status != "accepted" && status != "rejected" && status != "orphaned" {
				fmt.Printf("    %-12s %d\n", status+":", n)
			}
		}
	}

	if len(stats.ByRelation) > 0 {
		fmt.Println()
		fmt.Println("  By relation type:")
		for rel, n := range stats.ByRelation {
			fmt.Printf("    %-20s %d\n", rel+":", n)
		}
	}

	fmt.Println()
	fmt.Printf("  Deferred:    %d\n", stats.DeferredCount)
	fmt.Printf("  Dead:        %d\n", stats.DeadCount)
}

// ─── scan ─────────────────────────────────────────────────────────────────────

func cmdConflictsScan(cfg store.Config) {
	args := os.Args[3:]

	var projectFlag, sinceFlag string
	allProjects := false
	dryRunFlag := false // Tracks explicit --dry-run; apply=false preserves the default.
	apply := false
	maxInsert := 100
	limit := 0
	var cursor int64

	// Phase 4 semantic flags (parsed here; wired into ScanOptions below).
	semantic := false
	concurrency := 5
	timeoutPerCall := 60
	yesFlag := false
	maxSemantic := 100

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--project":
			if i+1 < len(args) {
				projectFlag = args[i+1]
				i++
			}
		case "--all":
			allProjects = true
		case "--since":
			if i+1 < len(args) {
				sinceFlag = args[i+1]
				i++
			}
		case "--dry-run":
			dryRunFlag = true
		case "--apply":
			apply = true
		case "--max-insert":
			value, ok := parseNonNegativeIntFlag(args, i, "--max-insert")
			if !ok {
				return
			}
			maxInsert = value
			i++
		case "--limit":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "error: --limit requires a value")
				exitFunc(1)
				return
			}
			value, err := strconv.Atoi(args[i+1])
			if err != nil || value < 1 || value > store.DefaultScanLimit {
				fmt.Fprintf(os.Stderr, "error: --limit must be between 1 and %d\n", store.DefaultScanLimit)
				exitFunc(1)
				return
			}
			limit = value
			i++
		case "--cursor":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "error: --cursor requires a value")
				exitFunc(1)
				return
			}
			value, err := strconv.ParseInt(args[i+1], 10, 64)
			if err != nil || value < 0 {
				fmt.Fprintln(os.Stderr, "error: --cursor must be a non-negative observation ID")
				exitFunc(1)
				return
			}
			cursor = value
			i++
		case "--semantic":
			semantic = true
		case "--concurrency":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "error: --concurrency requires a value")
				exitFunc(1)
				return
			}
			value, err := strconv.Atoi(args[i+1])
			if err != nil {
				fmt.Fprintf(os.Stderr, "error: --concurrency must be between 1 and 20; got %s\n", args[i+1])
				exitFunc(1)
				return
			}
			concurrency = value
			i++
		case "--timeout-per-call":
			value, ok := parseNonNegativeIntFlag(args, i, "--timeout-per-call")
			if !ok {
				return
			}
			timeoutPerCall = value
			i++
		case "--yes":
			yesFlag = true
		case "--max-semantic":
			value, ok := parseNonNegativeIntFlag(args, i, "--max-semantic")
			if !ok {
				return
			}
			maxSemantic = value
			i++
		}
	}

	// Explicit mutex enforcement
	if dryRunFlag && apply {
		fmt.Fprintln(os.Stderr, "error: --dry-run and --apply are mutually exclusive")
		exitFunc(1)
		return
	}

	// Concurrency range validation (1–20).
	if concurrency < 1 || concurrency > 20 {
		fmt.Fprintf(os.Stderr, "error: --concurrency must be between 1 and 20; got %d\n", concurrency)
		exitFunc(1)
		return
	}

	var sinceTime time.Time
	if sinceFlag != "" {
		t, err := time.Parse(time.RFC3339, sinceFlag)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: --since must be RFC3339 format: %v\n", err)
			exitFunc(1)
			return
		}
		sinceTime = t
	}
	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()
	proj := resolveConflictsProject(s, projectFlag, allProjects)

	opts := store.ScanOptions{
		Project:   proj,
		Since:     sinceTime,
		Limit:     limit,
		Cursor:    cursor,
		Apply:     apply,
		MaxInsert: maxInsert,
	}

	// Wire semantic runner when --semantic is set.
	if semantic {
		runner, err := resolveAgentRunner()
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			exitFunc(1)
			return
		}

		// Cost estimate and confirmation prompt (skipped on --yes).
		if !yesFlag {
			inToks, outToks := llm.EstimateScanCost(maxSemantic)
			fmt.Printf("Semantic scan will make up to %d LLM calls (~%d input tokens, ~%d output tokens).\n",
				maxSemantic, inToks, outToks)
			fmt.Println("Subscription users: counts against your quota.")
			fmt.Print("Continue? [y/N] ")
			var answer string
			fmt.Scanln(&answer) //nolint:errcheck
			if strings.ToLower(strings.TrimSpace(answer)) != "y" {
				fmt.Println("Aborted.")
				return
			}
		}

		buildPrompt := func(a, b store.ObservationSnippet) string {
			return llm.BuildPrompt(
				llm.ObservationSnippet{ID: a.SyncID, Title: a.Title, Type: a.Type, Content: a.Content},
				llm.ObservationSnippet{ID: b.SyncID, Title: b.Title, Type: b.Type, Content: b.Content},
			)
		}

		opts.Semantic = true
		opts.Concurrency = concurrency
		opts.TimeoutPerCall = time.Duration(timeoutPerCall) * time.Second
		opts.MaxSemantic = maxSemantic
		opts.Runner = runner
		opts.BuildPrompt = buildPrompt
	}

	var result store.ScanResult
	if allProjects {
		result, err = s.ScanAllProjects(opts)
	} else {
		result, err = s.ScanProject(opts)
	}
	if err != nil {
		fatal(err)
		return
	}

	fmt.Printf("Conflicts Scan (project: %s)\n", proj)
	fmt.Printf("  inspected:        %d\n", result.Inspected)
	fmt.Printf("  ranked_queries:   %d\n", result.RankedQueries)
	fmt.Printf("  candidates_found: %d\n", result.CandidatesFound)
	fmt.Printf("  already_related:  %d\n", result.AlreadyRelated)
	fmt.Printf("  inserted:         %d\n", result.RelationsInserted)
	fmt.Printf("  dry_run:          %v\n", result.DryRun)
	if result.NextCursor != nil {
		fmt.Printf("  next_cursor:      %d\n", *result.NextCursor)
	}
	if semantic {
		fmt.Printf("  semantic_judged:  %d\n", result.SemanticJudged)
		fmt.Printf("  semantic_skipped: %d\n", result.SemanticSkipped)
		fmt.Printf("  semantic_errors:  %d\n", result.SemanticErrors)
	}

	if result.Capped {
		if semantic {
			fmt.Printf("WARNING: max-semantic cap of %d reached — this page has no continuation; re-run with --cursor %d and a higher cap.\n", maxSemantic, cursor)
		} else {
			fmt.Printf("WARNING: max-insert cap of %d reached — this page has no continuation; re-run with --cursor %d and a higher cap.\n", maxInsert, cursor)
		}
	}
}

// ─── deferred ─────────────────────────────────────────────────────────────────

func cmdConflictsDeferred(cfg store.Config) {
	args := os.Args[3:]

	var statusFlag, inspectFlag string
	replay := false
	limit := 50

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--status":
			if i+1 < len(args) {
				statusFlag = args[i+1]
				i++
			}
		case "--limit":
			if i+1 < len(args) {
				if n, err := strconv.Atoi(args[i+1]); err == nil {
					limit = n
				}
				i++
			}
		case "--inspect":
			if i+1 < len(args) {
				inspectFlag = args[i+1]
				i++
			}
		case "--replay":
			replay = true
		}
	}

	// Mutex: --inspect and --replay cannot be combined.
	if inspectFlag != "" && replay {
		fmt.Fprintln(os.Stderr, "error: --inspect and --replay are mutually exclusive")
		exitFunc(1)
		return
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()

	if replay {
		result, err := s.ReplayDeferred()
		if err != nil {
			fatal(err)
			return
		}
		fmt.Printf("Deferred Replay\n")
		fmt.Printf("  retried:   %d\n", result.Retried)
		fmt.Printf("  succeeded: %d\n", result.Succeeded)
		fmt.Printf("  failed:    %d\n", result.Failed)
		fmt.Printf("  dead:      %d\n", result.Dead)
		return
	}

	if inspectFlag != "" {
		row, err := s.GetDeferred(inspectFlag)
		if err != nil {
			// GetDeferred wraps sql.ErrNoRows with a "not found" message.
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			exitFunc(1)
			return
		}
		fmt.Printf("Deferred Row\n")
		fmt.Printf("  sync_id:          %s\n", row.SyncID)
		fmt.Printf("  entity:           %s\n", row.Entity)
		// A quarantined row is keyed on the discarded mutation's own material, so
		// its key does not name the mutation. Print what the mutation carried.
		fmt.Printf("  entity_key:       %s\n", row.EntityKey)
		fmt.Printf("  op:               %s\n", row.Op)
		fmt.Printf("  apply_status:     %s\n", row.ApplyStatus)
		fmt.Printf("  retry_count:      %d\n", row.RetryCount)
		fmt.Printf("  payload_valid:    %v\n", row.PayloadValid)
		if row.PayloadValid {
			fmt.Printf("  payload:          %v\n", row.Payload)
		} else {
			fmt.Printf("  payload_raw:      %s\n", row.PayloadRaw)
		}
		if row.LastError != nil {
			fmt.Printf("  last_error:       %s\n", *row.LastError)
		}
		fmt.Printf("  first_seen_at:    %s\n", row.FirstSeenAt)
		return
	}

	// Default: list deferred rows.
	opts := store.ListDeferredOptions{
		Status: statusFlag,
		Limit:  limit,
	}
	rows, err := s.ListDeferred(opts)
	if err != nil {
		fatal(err)
		return
	}

	fmt.Printf("Deferred Queue\n")
	fmt.Printf("  Showing: %d\n", len(rows))
	if len(rows) == 0 {
		fmt.Println("  Queue is empty.")
		return
	}
	fmt.Println()
	for _, row := range rows {
		fmt.Printf("  sync_id:      %s\n", row.SyncID)
		fmt.Printf("  entity_key:   %s\n", row.EntityKey)
		fmt.Printf("  apply_status: %s\n", row.ApplyStatus)
		fmt.Printf("  retry_count:  %d\n", row.RetryCount)
		fmt.Printf("  first_seen_at: %s\n", row.FirstSeenAt)
		fmt.Println()
	}
}

// ─── prune ────────────────────────────────────────────────────────────────────

// cmdConflictsPrune bounds dead sync_apply_deferred rows (issue #849). It is a
// dry run unless --apply is given, and every flag is validated before the store
// is opened so a rejected invocation never touches data.
func cmdConflictsPrune(cfg store.Config) {
	args := os.Args[3:]

	maxAgeDays := store.DefaultDeadRowMaxAgeDays
	maxPerScope := store.DefaultDeadRowMaxPerScope
	dryRunFlag := false
	apply := false
	invalid := ""

	positiveInt := func(i int) (int, bool) {
		if i+1 >= len(args) {
			return 0, false
		}
		n, err := strconv.Atoi(args[i+1])
		return n, err == nil && n > 0
	}

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--max-age-days":
			n, ok := positiveInt(i)
			if !ok && invalid == "" {
				invalid = "--max-age-days"
			}
			maxAgeDays = n
			i++
		case "--max-per-scope":
			n, ok := positiveInt(i)
			if !ok && invalid == "" {
				invalid = "--max-per-scope"
			}
			maxPerScope = n
			i++
		case "--dry-run":
			dryRunFlag = true
		case "--apply":
			apply = true
		default:
			fmt.Fprintf(os.Stderr, "error: unknown prune argument: %s\n", args[i])
			exitFunc(1)
			return
		}
	}

	if invalid != "" {
		fmt.Fprintf(os.Stderr, "error: %s must be a positive integer\n", invalid)
		exitFunc(1)
		return
	}
	if dryRunFlag && apply {
		fmt.Fprintln(os.Stderr, "error: --dry-run and --apply are mutually exclusive")
		exitFunc(1)
		return
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer func() { _ = s.Close() }()

	result, err := s.PruneDeadRows(store.PruneDeadRowsOptions{
		MaxAgeDays:  maxAgeDays,
		MaxPerScope: maxPerScope,
		Apply:       apply,
	})
	if err != nil {
		fatal(err)
		return
	}

	if apply {
		fmt.Printf("Dead Row Prune (applied)\n")
	} else {
		fmt.Printf("Dead Row Prune (dry run)\n")
	}
	fmt.Printf("  max_age_days:  %d\n", maxAgeDays)
	fmt.Printf("  max_per_scope: %d\n", maxPerScope)
	if apply {
		fmt.Printf("  evicted:       %d\n", result.Total)
	} else {
		fmt.Printf("  would_evict:   %d\n", result.Total)
	}
	if result.Total == 0 {
		fmt.Println("  Nothing to prune.")
		return
	}

	orNone := func(v string) string {
		if v == "" {
			return "(none)"
		}
		return v
	}
	fmt.Println()
	fmt.Println("  By scope:")
	for _, scope := range result.Scopes {
		fmt.Printf("    target=%s project=%s by_age=%d by_cap=%d\n", orNone(scope.TargetKey), orNone(scope.Project), scope.ByAge, scope.ByCap)
	}
	fmt.Println()
	fmt.Println("  By reason:")
	for _, reason := range result.Reasons {
		fmt.Printf("    entity=%s reason_code=%s age=%s count=%d\n", orNone(reason.Entity), orNone(reason.ReasonCode), reason.AgeBucket, reason.Count)
	}
	if !apply {
		fmt.Println()
		fmt.Println("Dry run: nothing was deleted. Re-run with --apply to delete these rows.")
	}
}
