package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

const (
	listDefaultLimit = 30
	// listTypeScanLimit bounds the rows read when --type filters in memory,
	// because RecentObservations has no type filter of its own.
	listTypeScanLimit = 100000
)

// stdinReader is where `update --content -` reads the new content; tests replace it.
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

// observationIDArg reads the observation id at os.Args[2], or prints usage and exits.
func observationIDArg(usage string) (int64, bool) {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: "+usage)
		exitFunc(1)
		return 0, false
	}
	id, err := strconv.ParseInt(os.Args[2], 10, 64)
	if err != nil || id <= 0 {
		fmt.Fprintf(os.Stderr, "error: invalid observation id %q\n", os.Args[2])
		exitFunc(1)
		return 0, false
	}
	return id, true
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

func cmdGet(cfg store.Config) {
	const usage = "engram get <observation_id> [--json]"
	id, ok := observationIDArg(usage)
	if !ok {
		return
	}
	asJSON := false
	for _, arg := range os.Args[3:] {
		if arg != "--json" {
			fmt.Fprintf(os.Stderr, "error: unknown flag %s\nusage: %s\n", arg, usage)
			exitFunc(1)
			return
		}
		asJSON = true
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()

	obs, err := s.GetObservation(id)
	if err != nil {
		fatal(notFoundAware(id, err))
		return
	}
	if asJSON {
		printJSON(newObservationView(obs))
		return
	}
	printObservation(obs)
}

func printObservation(o *store.Observation) {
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
	fmt.Println(o.Content)
}

func derefOr(p *string, fallback string) string {
	if p == nil || *p == "" {
		return fallback
	}
	return *p
}

func cmdUpdate(cfg store.Config) {
	const usage = "engram update <observation_id> [--title T] [--content TEXT|-] [--type T] [--topic KEY] [--project P] [--find OLD --replace NEW]"
	id, ok := observationIDArg(usage)
	if !ok {
		return
	}

	var p store.UpdateObservationParams
	targets := map[string]**string{
		"--title": &p.Title, "--content": &p.Content, "--type": &p.Type, "--topic": &p.TopicKey,
		"--project": &p.Project, "--find": &p.Find, "--replace": &p.Replace,
	}
	args := os.Args[3:]
	for i := 0; i < len(args); i++ {
		target, known := targets[args[i]]
		if !known {
			fmt.Fprintf(os.Stderr, "error: unknown flag %s\nusage: %s\n", args[i], usage)
			exitFunc(1)
			return
		}
		if i+1 >= len(args) {
			fmt.Fprintf(os.Stderr, "error: flag %s needs a value\n", args[i])
			exitFunc(1)
			return
		}
		value := args[i+1]
		if args[i] == "--content" && value == "-" {
			raw, err := io.ReadAll(stdinReader())
			if err != nil {
				fatal(fmt.Errorf("read content from stdin: %w", err))
				return
			}
			value = string(raw)
		}
		*target = &value
		i++
	}
	if p == (store.UpdateObservationParams{}) {
		fmt.Fprintf(os.Stderr, "error: nothing to update: pass --title, --content, --type, --topic, --project or --find/--replace\nusage: %s\n", usage)
		exitFunc(1)
		return
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()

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
				fmt.Fprintf(os.Stderr, "error: flag %s needs a value\n", args[i])
				exitFunc(1)
				return
			}
			if args[i] == "--type" {
				typ = args[i+1]
			} else {
				n, err := strconv.Atoi(args[i+1])
				if err != nil || n <= 0 {
					fmt.Fprintf(os.Stderr, "error: --limit needs a positive number, got %q\n", args[i+1])
					exitFunc(1)
					return
				}
				limit = n
			}
			i++
		default:
			fmt.Fprintf(os.Stderr, "error: unknown flag %s\nusage: %s\n", args[i], usage)
			exitFunc(1)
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
		fatal(err)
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
	id, ok := observationIDArg("engram " + verb + " <observation_id>")
	if !ok {
		return
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()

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
