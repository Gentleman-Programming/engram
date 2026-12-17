package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/Gentleman-Programming/engram/v3/internal/project"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

const (
	listDefaultLimit = 30
	// listTypeScanLimit bounds the rows read when --type filters in memory,
	// because RecentObservations has no type filter of its own.
	listTypeScanLimit = 100000
	topicRefPrefix    = "topic:"
)

// storeNeedingReview lists observations whose review date has passed; tests replace it,
// because only the store sets review dates and a new memory is never due yet.
var storeNeedingReview = func(s *store.Store, project string, limit int) ([]store.Observation, error) {
	return s.ObservationsNeedingReview(project, limit)
}

// stdinReader is where `--content -` and `--append -` read from; tests replace it.
var stdinReader = func() io.Reader { return os.Stdin }

// observationView is an observation as get and list print it in JSON. Store
// hides Pinned from JSON; the CLI shows it because pin and unpin change it.
type observationView struct {
	*store.Observation
	Pinned bool `json:"pinned"`
}

func newObservationView(o *store.Observation) observationView {
	return observationView{Observation: o, Pinned: o.Pinned}
}

func usageExit(usage, format string, args ...any) {
	fmt.Fprintf(os.Stderr, "error: "+format+"\nusage: %s\n", append(args, usage)...)
	exitFunc(1)
}

// validRef reports whether ref names an observation: a positive id or topic:<key>[@project].
func validRef(ref string) bool {
	if strings.HasPrefix(ref, topicRefPrefix) {
		return strings.TrimSpace(strings.TrimPrefix(ref, topicRefPrefix)) != ""
	}
	id, err := strconv.ParseInt(ref, 10, 64)
	return err == nil && id > 0
}

// resolveRef turns a reference into an observation id. A topic reference uses
// its @project suffix, else defaultProject, else the project the CLI resolves
// from ENGRAM_PROJECT or the current directory.
func resolveRef(s *store.Store, ref, defaultProject string) (int64, error) {
	if !strings.HasPrefix(ref, topicRefPrefix) {
		return strconv.ParseInt(ref, 10, 64)
	}
	topic, projectName, _ := strings.Cut(strings.TrimPrefix(ref, topicRefPrefix), "@")
	if projectName == "" {
		projectName = defaultProject
	}
	resolved, err := resolveCLIProjectScope(s, projectName, false, true)
	if err != nil {
		return 0, withProjectHint(s, err)
	}
	matches, err := s.ObservationsByTopicKey(resolved, topic)
	if err != nil {
		return 0, fmt.Errorf("look up topic %q: %w", topic, err)
	}
	switch len(matches) {
	case 0:
		return 0, fmt.Errorf("no memory with topic %q in project %s", topic, resolved)
	case 1:
		return matches[0].ID, nil
	}
	scopes := make([]string, 0, len(matches))
	for _, m := range matches {
		scopes = append(scopes, fmt.Sprintf("#%d (%s)", m.ID, m.Scope))
	}
	return 0, fmt.Errorf("topic %q has one memory per scope in project %s: %s; pass the id", topic, resolved, strings.Join(scopes, ", "))
}

// notFoundAware turns the store's two "no such row" errors into one message that names the id.
func notFoundAware(id int64, err error) error {
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, store.ErrObservationNotFound) {
		return fmt.Errorf("observation #%d not found", id)
	}
	return err
}

func printJSON(v any) {
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		fatal(fmt.Errorf("encode json: %w", err))
		return
	}
	fmt.Println(string(out))
}

func readStdinIfDash(value string) (string, error) {
	if value != "-" {
		return value, nil
	}
	raw, err := io.ReadAll(stdinReader())
	if err != nil {
		return "", fmt.Errorf("read from stdin: %w", err)
	}
	return string(raw), nil
}

func cmdGet(cfg store.Config) {
	const usage = "engram get <id|topic:KEY[@PROJECT]>... [--project P] [--max-chars N] [--json]"
	var refs []string
	projectName, asJSON, maxChars := "", false, 0
	args := os.Args[2:]
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; arg {
		case "--json":
			asJSON = true
		case "--project", "--max-chars":
			if i+1 >= len(args) {
				usageExit(usage, "flag %s needs a value", arg)
				return
			}
			if arg == "--project" {
				projectName = args[i+1]
			} else {
				n, err := strconv.Atoi(args[i+1])
				if err != nil || n <= 0 {
					usageExit(usage, "--max-chars needs a positive number, got %q", args[i+1])
					return
				}
				maxChars = n
			}
			i++
		default:
			if strings.HasPrefix(arg, "-") {
				usageExit(usage, "unknown flag %s", arg)
				return
			}
			if !validRef(arg) {
				usageExit(usage, "invalid observation id %q (use an id or topic:<key>)", arg)
				return
			}
			refs = append(refs, arg)
		}
	}
	if len(refs) == 0 {
		fmt.Fprintln(os.Stderr, "usage: "+usage)
		exitFunc(1)
		return
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()

	views := make([]observationView, 0, len(refs))
	for _, ref := range refs {
		id, err := resolveRef(s, ref, projectName)
		if err != nil {
			fatal(err)
			return
		}
		obs, err := s.GetObservation(id)
		if err != nil {
			fatal(notFoundAware(id, err))
			return
		}
		views = append(views, newObservationView(obs))
	}

	if asJSON {
		if len(views) == 1 {
			printJSON(views[0])
		} else {
			printJSON(views)
		}
		return
	}
	for i, v := range views {
		if i > 0 {
			fmt.Println()
		}
		printObservation(v.Observation, maxChars)
	}
}

func printObservation(o *store.Observation, maxChars int) {
	fmt.Printf("#%d [%s] %s\n", o.ID, o.Type, o.Title)
	meta := []string{"project: " + derefOr(o.Project, "—"), "scope: " + o.Scope}
	if o.TopicKey != nil && *o.TopicKey != "" {
		meta = append(meta, "topic: "+*o.TopicKey)
	}
	if o.Pinned {
		meta = append(meta, "pinned")
	}
	fmt.Println(strings.Join(meta, " · "))
	fmt.Printf("created: %s · updated: %s · revisions: %d\n", o.CreatedAt, o.UpdatedAt, o.RevisionCount)
	fmt.Println(strings.Repeat("─", 40))
	fmt.Println(cutContent(o.Content, maxChars))
}

// cutContent keeps the first maxChars characters and says how many were left out; 0 keeps everything.
func cutContent(content string, maxChars int) string {
	runes := []rune(content)
	if maxChars <= 0 || len(runes) <= maxChars {
		return content
	}
	return fmt.Sprintf("%s… (+%d chars)", string(runes[:maxChars]), len(runes)-maxChars)
}

func derefOr(p *string, fallback string) string {
	if p == nil || *p == "" {
		return fallback
	}
	return *p
}

func cmdUpdate(cfg store.Config) {
	const usage = "engram update <id|topic:KEY[@PROJECT]> [--title T] [--content TEXT|-] [--append TEXT|-] [--type T] [--topic KEY] [--project P] [--find OLD --replace NEW]"
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: "+usage)
		exitFunc(1)
		return
	}
	ref := os.Args[2]
	if !validRef(ref) {
		usageExit(usage, "invalid observation id %q (use an id or topic:<key>)", ref)
		return
	}

	var p store.UpdateObservationParams
	var appendText *string
	targets := map[string]**string{
		"--title": &p.Title, "--content": &p.Content, "--append": &appendText, "--type": &p.Type,
		"--topic": &p.TopicKey, "--project": &p.Project, "--find": &p.Find, "--replace": &p.Replace,
	}
	args := os.Args[3:]
	for i := 0; i < len(args); i++ {
		target, known := targets[args[i]]
		if !known {
			usageExit(usage, "unknown flag %s", args[i])
			return
		}
		if i+1 >= len(args) {
			usageExit(usage, "flag %s needs a value", args[i])
			return
		}
		value := args[i+1]
		if args[i] == "--content" || args[i] == "--append" {
			var err error
			if value, err = readStdinIfDash(value); err != nil {
				fatal(err)
				return
			}
		}
		*target = &value
		i++
	}
	if appendText != nil && (p.Content != nil || p.Find != nil || p.Replace != nil) {
		usageExit(usage, "--append cannot be combined with --content or --find/--replace")
		return
	}
	if p == (store.UpdateObservationParams{}) && appendText == nil {
		usageExit(usage, "nothing to update: pass --title, --content, --append, --type, --topic, --project or --find/--replace")
		return
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()

	id, err := resolveRef(s, ref, "")
	if err != nil {
		fatal(err)
		return
	}
	if appendText != nil {
		current, err := s.GetObservation(id)
		if err != nil {
			fatal(notFoundAware(id, err))
			return
		}
		joined := strings.TrimRight(current.Content, "\n") + "\n" + *appendText
		p.Content = &joined
	}
	obs, err := s.UpdateObservation(id, p)
	if err != nil {
		fatal(notFoundAware(id, err))
		return
	}
	fmt.Printf("Observation #%d updated (revision %d)\n", obs.ID, obs.RevisionCount)
}

func cmdList(cfg store.Config) {
	const usage = "engram list [--project PROJECT|--all] [--type TYPE] [--limit N] [--json]"
	projectName, typ := "", ""
	allProjects, asJSON := false, false
	limit := listDefaultLimit
	args := os.Args
	for i := 2; i < len(args); i++ {
		switch args[i] {
		case "--project":
			value, err := requiredProjectValue(args, i)
			if err != nil {
				fatal(err)
				return
			}
			projectName = value
			i++
		case "--all":
			allProjects = true
		case "--json":
			asJSON = true
		case "--type", "--limit":
			if i+1 >= len(args) {
				usageExit(usage, "flag %s needs a value", args[i])
				return
			}
			if args[i] == "--type" {
				typ = args[i+1]
			} else {
				n, err := strconv.Atoi(args[i+1])
				if err != nil || n <= 0 {
					usageExit(usage, "--limit needs a positive number, got %q", args[i+1])
					return
				}
				limit = n
			}
			i++
		default:
			usageExit(usage, "unknown flag %s", args[i])
			return
		}
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()

	resolved, err := resolveCLIProjectScope(s, projectName, allProjects, true)
	if err != nil {
		fatal(withProjectHint(s, err))
		return
	}
	scan := limit
	if typ != "" {
		scan = listTypeScanLimit
	}
	recent, err := s.RecentObservations(resolved, "", scan)
	if err != nil {
		fatal(err)
		return
	}

	views := make([]observationView, 0, min(limit, len(recent)))
	for i := range recent {
		if typ != "" && !strings.EqualFold(recent[i].Type, typ) {
			continue
		}
		views = append(views, newObservationView(&recent[i]))
		if len(views) == limit {
			break
		}
	}

	if asJSON {
		printJSON(views)
		return
	}
	if len(views) == 0 {
		fmt.Println("No observations found.")
		return
	}
	for _, v := range views {
		line := fmt.Sprintf("#%-6d %s  [%s]  %s  %s", v.ID, dateOnly(v.CreatedAt), v.Type, derefOr(v.Project, "—"), v.Title)
		if v.TopicKey != nil && *v.TopicKey != "" {
			line += "  (" + *v.TopicKey + ")"
		}
		if v.Pinned {
			line += "  [pinned]"
		}
		fmt.Println(line)
	}
}

func dateOnly(timestamp string) string {
	if len(timestamp) >= 10 {
		return timestamp[:10]
	}
	return timestamp
}

func cmdPin(cfg store.Config)   { setPinned(cfg, true) }
func cmdUnpin(cfg store.Config) { setPinned(cfg, false) }

func setPinned(cfg store.Config, pinned bool) {
	verb := "pin"
	if !pinned {
		verb = "unpin"
	}
	usage := "engram " + verb + " <id|topic:KEY[@PROJECT]>"
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: "+usage)
		exitFunc(1)
		return
	}
	if !validRef(os.Args[2]) {
		usageExit(usage, "invalid observation id %q (use an id or topic:<key>)", os.Args[2])
		return
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()

	id, err := resolveRef(s, os.Args[2], "")
	if err != nil {
		fatal(err)
		return
	}
	if pinned {
		err = s.PinObservation(id)
	} else {
		err = s.UnpinObservation(id)
	}
	if err != nil {
		fatal(notFoundAware(id, err))
		return
	}
	fmt.Printf("Observation #%d %sned\n", id, verb)
}

// withProjectHint adds the known projects whose names are close to an unknown one,
// because a guessed project name is the most common reason a lookup fails.
func withProjectHint(s *store.Store, err error) error {
	var unknown *project.UnknownProjectError
	if !errors.As(err, &unknown) {
		return err
	}
	names, listErr := s.ListProjectNames()
	if listErr != nil {
		return err
	}
	if close := similarProjects(unknown.Name, names); len(close) > 0 {
		return fmt.Errorf("%w; did you mean: %s", err, strings.Join(close, ", "))
	}
	return fmt.Errorf("%w; list the known ones with: engram projects list", err)
}

// similarProjects returns up to five names equal to name once case and separators are
// ignored, or containing it (or contained in it) when it has at least three characters.
func similarProjects(name string, names []string) []string {
	key := projectKey(name)
	var close []string
	for _, n := range names {
		k := projectKey(n)
		if k == "" {
			continue
		}
		if k == key || (len(key) >= 3 && (strings.Contains(k, key) || strings.Contains(key, k))) {
			close = append(close, n)
		}
	}
	sort.Strings(close)
	return close[:min(len(close), 5)]
}

func projectKey(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, name)
}

// otherProjectMatches says which other projects hold matches for a search that found
// nothing in the resolved one: the agent rarely retries with --all on its own.
func otherProjectMatches(s *store.Store, query string, opts store.SearchOptions) string {
	current := opts.Project
	opts.Project = ""
	opts.Limit = 50
	results, err := storeSearch(s, query, opts)
	if err != nil {
		return ""
	}
	counts := map[string]int{}
	for _, r := range results {
		if name := derefOr(r.Project, ""); name != "" && !strings.EqualFold(name, current) {
			counts[name]++
		}
	}
	if len(counts) == 0 {
		return ""
	}
	names := make([]string, 0, len(counts))
	total := 0
	for name, n := range counts {
		names = append(names, name)
		total += n
	}
	sort.Slice(names, func(i, j int) bool {
		if counts[names[i]] != counts[names[j]] {
			return counts[names[i]] > counts[names[j]]
		}
		return names[i] < names[j]
	})
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, fmt.Sprintf("%s (%d)", name, counts[name]))
	}
	return fmt.Sprintf("%d in other projects: %s. Search again with --project <name> or --all.", total, strings.Join(parts, ", "))
}

// commandHelp returns the lines of the full usage that document cmd, so
// `engram <cmd> --help` works for every command; "" when cmd has none.
func commandHelp(cmd string) string {
	var block []string
	inBlock := false
	for _, line := range strings.Split(usageText(), "\n") {
		top := strings.HasPrefix(line, "  ") && len(line) > 2 && line[2] != ' '
		switch {
		case top && (line[2:] == cmd || strings.HasPrefix(line[2:], cmd+" ")):
			inBlock = true
			block = append(block, line)
		case inBlock && !top && strings.TrimSpace(line) != "" && (strings.HasPrefix(line, "   ") || strings.HasPrefix(line, "\t")):
			block = append(block, line)
		default:
			inBlock = false
		}
	}
	if len(block) == 0 {
		return ""
	}
	return "Usage: engram " + cmd + "\n\n" + strings.Join(block, "\n") + "\n"
}

func cmdReview(cfg store.Config) {
	const usage = "engram review [--project PROJECT|--all] [--limit N] [--json] | engram review mark <id|topic:KEY[@PROJECT]>..."
	if len(os.Args) > 2 && os.Args[2] == "mark" {
		markReviewed(cfg, usage)
		return
	}
	projectName, allProjects, asJSON, limit := "", false, false, listDefaultLimit
	args := os.Args
	for i := 2; i < len(args); i++ {
		switch args[i] {
		case "--project":
			value, err := requiredProjectValue(args, i)
			if err != nil {
				fatal(err)
				return
			}
			projectName = value
			i++
		case "--all":
			allProjects = true
		case "--json":
			asJSON = true
		case "--limit":
			n := 0
			if i+1 < len(args) {
				n, _ = strconv.Atoi(args[i+1])
			}
			if n <= 0 {
				usageExit(usage, "--limit needs a positive number")
				return
			}
			limit = n
			i++
		default:
			usageExit(usage, "unknown flag %s", args[i])
			return
		}
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()

	resolved, err := resolveCLIProjectScope(s, projectName, allProjects, true)
	if err != nil {
		fatal(withProjectHint(s, err))
		return
	}
	due, err := storeNeedingReview(s, resolved, limit)
	if err != nil {
		fatal(err)
		return
	}
	views := make([]observationView, 0, len(due))
	for i := range due {
		views = append(views, newObservationView(&due[i]))
	}
	if asJSON {
		printJSON(views)
		return
	}
	if len(views) == 0 {
		fmt.Println("Nothing is due for review.")
		return
	}
	for _, v := range views {
		fmt.Printf("#%-6d due %s  [%s]  %s  %s\n", v.ID, dateOnly(derefOr(v.ReviewAfter, "")), v.Type, derefOr(v.Project, "—"), v.Title)
	}
	fmt.Println("\nStill true: engram review mark <id>. Outdated: engram update <id> or engram delete <id>.")
}

func markReviewed(cfg store.Config, usage string) {
	refs := os.Args[3:]
	if len(refs) == 0 {
		fmt.Fprintln(os.Stderr, "usage: "+usage)
		exitFunc(1)
		return
	}
	for _, ref := range refs {
		if !validRef(ref) {
			usageExit(usage, "invalid observation id %q (use an id or topic:<key>)", ref)
			return
		}
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()

	for _, ref := range refs {
		id, err := resolveRef(s, ref, "")
		if err != nil {
			fatal(err)
			return
		}
		if err := s.MarkReviewed(id); err != nil {
			fatal(notFoundAware(id, err))
			return
		}
		fmt.Printf("Observation #%d marked as reviewed\n", id)
	}
}
