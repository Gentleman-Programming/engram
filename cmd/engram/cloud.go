package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/cloud"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/auth"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudserver"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/cloudstore"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/constants"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/dashboard"
	"github.com/Gentleman-Programming/engram/v3/internal/cloud/remote"
	"github.com/Gentleman-Programming/engram/v3/internal/cloudconfig"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
	engramsync "github.com/Gentleman-Programming/engram/v3/internal/sync"
)

type cloudManifestReader interface {
	ReadManifest(ctx context.Context, project string) (*engramsync.Manifest, error)
}

type cloudDashboardStatusProvider struct {
	store    cloudManifestReader
	projects []string
}

func (p cloudDashboardStatusProvider) Status() dashboard.SyncStatus {
	if len(p.projects) == 0 {
		return dashboard.SyncStatus{
			Phase:         "degraded",
			ReasonCode:    constants.ReasonBlockedUnenrolled,
			ReasonMessage: "cloud project allowlist is empty",
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	totalChunks := 0
	for _, project := range p.projects {
		manifest, err := p.store.ReadManifest(ctx, project)
		if err != nil {
			log.Printf("[engram] cloud dashboard status manifest read failed for project %q: %v", project, err)
			return dashboard.SyncStatus{
				Phase:         "degraded",
				ReasonCode:    constants.ReasonTransportFailed,
				ReasonMessage: "cloud sync status is temporarily unavailable",
			}
		}
		totalChunks += len(manifest.Chunks)
	}

	return dashboard.SyncStatus{
		Phase:         "healthy",
		ReasonMessage: fmt.Sprintf("cloud chunks available across %d project(s): %d", len(p.projects), totalChunks),
	}
}

type cloudServerRuntime interface {
	Start(*cloudserver.StartupListener) error
}

type defaultCloudRuntime struct {
	server *cloudserver.CloudServer
	store  *cloudstore.CloudStore
}

func (r *defaultCloudRuntime) Start(startup *cloudserver.StartupListener) error {
	defer r.store.Close()
	return r.server.Start(startup)
}

var newCloudRuntime = func(ctx context.Context, cfg cloud.Config) (cloudServerRuntime, error) {
	return newCloudRuntimeWithReceipt(ctx, cfg, cloudstore.NewProtectedStartupReceiptVerifier(cfg.StartupReceiptDir))
}

func newCloudRuntimeWithReceipt(ctx context.Context, cfg cloud.Config, verifier *cloudstore.StartupReceiptVerifier) (cloudServerRuntime, error) {
	started := time.Now()
	fmt.Fprintln(os.Stderr, "engram cloud startup: initializing PostgreSQL store and session index")
	allowedProjects := normalizeAllowedProjects(cfg.AllowedProjects)
	cs, covered, err := cloudstore.NewRuntimeContext(ctx, cfg, allowedProjects, verifier)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(os.Stderr, "engram cloud startup: PostgreSQL store and session index initialized elapsed=%s\n", time.Since(started).Round(time.Millisecond))
	if !covered {
		if err := backfillAllowedProjectMutationChunks(ctx, cs, allowedProjects); err != nil {
			_ = cs.Close()
			return nil, err
		}
	}
	token := strings.TrimSpace(os.Getenv("ENGRAM_CLOUD_TOKEN"))
	cs.SetDashboardAllowedProjects(allowedProjects)
	insecureNoAuth := token == "" && envBool("ENGRAM_CLOUD_INSECURE_NO_AUTH")
	authenticator, managedHasher, err := buildRuntimeAuthenticator(cfg, cs, allowedProjects, token, insecureNoAuth)
	if err != nil {
		_ = cs.Close()
		return nil, err
	}
	return &defaultCloudRuntime{
		server: cloudserver.New(
			cs,
			authenticator,
			cfg.Port,
			cloudRuntimeServerOptions(cfg, cs, allowedProjects, authenticator, managedHasher, cs)...,
		),
		store: cs,
	}, nil
}

func cloudRuntimeServerOptions(cfg cloud.Config, cs *cloudstore.CloudStore, allowedProjects []string, authenticator cloudserver.Authenticator, managedHasher *auth.ManagedTokenHasher, grantStore cloudProjectGrantStore) []cloudserver.Option {
	options := []cloudserver.Option{
		cloudserver.WithHost(cfg.BindHost),
		cloudserver.WithProjectAuthorizer(auth.NewProjectScopeAuthorizer(allowedProjects)),
		cloudserver.WithAdminIdentityStore(cs),
		cloudserver.WithManagedTokenHasher(managedHasher),
		cloudserver.WithPrincipalStateStore(cs),
		cloudserver.WithDashboardAdminToken(cfg.AdminToken),
		cloudserver.WithMaxPushBodyBytes(cfg.MaxPushBodyBytes),
		cloudserver.WithSyncStatusProvider(cloudDashboardStatusProvider{store: cs, projects: allowedProjects}),
		cloudserver.WithVersion(version),
	}
	if authenticator != nil {
		options = append(options, cloudserver.WithPrincipalProjectAuthorizer(cloudPrincipalProjectAuthorizer{store: grantStore}))
	}
	return options
}

// buildRuntimeAuthenticator constructs the cloudserver.Authenticator and
// managed-token hasher newCloudRuntime wires into cloudserver.New. It is
// extracted as its own function (rather than inlined in newCloudRuntime) so
// its three startup-decision branches — insecureNoAuth, an invalid/too-short
// dedicated token pepper, and no pepper configured at all (graceful
// degradation) — can be unit-tested without a live Postgres connection: cs
// may be nil here (auth.NewService accepts a nil *cloudstore.CloudStore, and
// cloudstoreManagedTokenLookup{store: cs} is only ever invoked later, at
// request time, not during construction), so tests can exercise this
// function directly instead of only through the Postgres-gated
// newCloudRuntime end-to-end test.
//
// Order note (deliberate deviation from design.md migration step 3's
// "managed-first" wording): this function wires
// auth.PrincipalResolver.ResolveBearerToken to check managed token storage
// in addition to the legacy ENGRAM_CLOUD_TOKEN/ENGRAM_CLOUD_ADMIN env
// credentials, but PrincipalResolver.ResolveBearerToken (foundation.go)
// actually checks the legacy credentials FIRST, then falls back to managed
// token storage — not "managed-first" as design.md's migration step 3
// describes. This is safe today: legacy secrets are single, operator-chosen
// strings and managed secrets are 32 bytes of crypto/rand, so a collision
// between the two credential spaces is not practically possible. Checking
// legacy first is also intentional, not an oversight: it avoids a
// hash-and-DB-lookup round trip for every legacy sync request (the
// hot path for existing deployments that have not opted into managed
// tokens), deferring that cost only to bearer tokens that are not the
// legacy secret. Do not reorder resolveLegacy after the managed-token check
// in foundation.go without re-evaluating this hot-path tradeoff.
func buildRuntimeAuthenticator(cfg cloud.Config, cs *cloudstore.CloudStore, allowedProjects []string, token string, insecureNoAuth bool) (cloudserver.Authenticator, *auth.ManagedTokenHasher, error) {
	if insecureNoAuth {
		return nil, nil, nil
	}
	authSvc, err := auth.NewService(cs, cfg.JWTSecret)
	if err != nil {
		return nil, nil, err
	}
	authSvc.SetBearerToken(token)
	authSvc.SetAllowedProjects(allowedProjects)
	authSvc.SetDashboardSessionTokens([]string{cfg.AdminToken})

	resolverConfig := auth.ResolverConfig{
		Legacy: auth.LegacyCredentials{SyncToken: token, AdminToken: cfg.AdminToken},
	}
	var managedHasher *auth.ManagedTokenHasher
	pepper := strings.TrimSpace(cfg.TokenPepper)
	if pepper != "" {
		hasher, err := auth.NewManagedTokenHasher([]byte(pepper))
		if err != nil {
			return nil, nil, fmt.Errorf("cloud serve: invalid ENGRAM_CLOUD_TOKEN_PEPPER: %w", err)
		}
		managedHasher = hasher
		resolverConfig.Hasher = hasher
		resolverConfig.ManagedTokens = cloudstoreManagedTokenLookup{store: cs}
	}
	authenticator := &cloudRuntimeAuthenticator{
		Service:  authSvc,
		resolver: auth.NewPrincipalResolver(resolverConfig),
	}
	return authenticator, managedHasher, nil
}

func backfillAllowedProjectMutationChunks(ctx context.Context, cs *cloudstore.CloudStore, projects []string) error {
	for i, project := range projects {
		started := time.Now()
		lastReport := started
		fmt.Fprintf(os.Stderr, "engram cloud startup: checking mutation chunks for project=%q (%d/%d)\n", project, i+1, len(projects))
		report, err := cs.BackfillMutationChunksWithProgress(ctx, project, true, func(phase string, rows int) {
			now := time.Now()
			if now.Sub(lastReport) < 5*time.Second {
				return
			}
			lastReport = now
			fmt.Fprintf(os.Stderr, "engram cloud startup: checking mutation chunks for project=%q (%d/%d) phase=%s rows_scanned=%d elapsed=%s\n",
				project, i+1, len(projects), phase, rows, now.Sub(started).Round(time.Millisecond))
		})
		if err != nil {
			return fmt.Errorf("cloud repair materialize-mutations for project %q: %w", project, err)
		}
		fmt.Fprintf(os.Stderr,
			"engram cloud repair materialize-mutations: project=%q candidates=%d already_materialized=%d chunks_planned=%d chunks_inserted=%d elapsed=%s invalid_mutations=%d\n",
			report.Project, report.CandidateMutations, report.AlreadyMaterialized, report.ChunksPlanned, report.ChunksInserted, time.Since(started).Round(time.Millisecond), report.InvalidMutations,
		)
	}
	return nil
}

var runUpgradeBootstrap = func(s *store.Store, project string, cc *cloudconfig.Config) (*engramsync.UpgradeBootstrapResult, error) {
	transport, err := remote.NewRemoteTransport(cc.ServerURL, cc.Token, project)
	if err != nil {
		return nil, err
	}
	return engramsync.BootstrapProject(s, transport, engramsync.UpgradeBootstrapOptions{Project: project, CreatedBy: "engram-cloud-upgrade"})
}

var runUpgradeRemirror = func(s *store.Store, project string, cc *cloudconfig.Config) (*engramsync.SyncResult, error) {
	transport, err := remote.NewRemoteTransport(cc.ServerURL, cc.Token, project)
	if err != nil {
		return nil, err
	}
	if err := s.RemirrorProject(project); err != nil {
		return nil, err
	}
	return engramsync.NewCloudWithTransport(s, transport, project).Export("engram-cloud-remirror", project)
}

func cmdCloud(cfg store.Config) {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: engram cloud <subcommand> [options]")
		fmt.Fprintln(os.Stderr, "supported subcommands: status, enroll, unenroll, config, serve, upgrade, repair, bootstrap, attest-prompt-source")
		exitFunc(1)
	}
	if os.Args[2] == "--help" || os.Args[2] == "-h" || os.Args[2] == "help" {
		fmt.Println("usage: engram cloud <subcommand> [options]")
		fmt.Println("supported subcommands: status, enroll, unenroll, config, serve, upgrade, repair, bootstrap, attest-prompt-source")
		return
	}

	switch os.Args[2] {
	case "status":
		cmdCloudStatus(cfg)
	case "enroll":
		cmdCloudEnroll(cfg)
	case "unenroll":
		cmdCloudUnenroll(cfg)
	case "config":
		cmdCloudConfig(cfg)
	case "serve":
		cmdCloudServe()
	case "upgrade":
		cmdCloudUpgrade(cfg)
	case "repair":
		cmdCloudRepair(cfg)
	case "bootstrap":
		cmdCloudBootstrap()
	case "attest-prompt-source":
		cmdCloudAttestPromptSource(cfg)
	default:
		fmt.Fprintf(os.Stderr, "unknown cloud command: %s\n", os.Args[2])
		fmt.Fprintln(os.Stderr, "supported subcommands: status, enroll, unenroll, config, serve, upgrade, repair, bootstrap, attest-prompt-source")
		exitFunc(1)
	}
}

func cmdCloudRepair(cfg store.Config) {
	if len(os.Args) < 4 || os.Args[3] == "--help" || os.Args[3] == "-h" || os.Args[3] == "help" {
		fmt.Println("usage: engram cloud repair materialize-mutations --project <name> (--dry-run|--apply)")
		fmt.Println("       engram cloud repair drop-unenrolled-mutations [--project <name>] (--dry-run|--apply)")
		fmt.Println("       engram cloud repair prepare-startup-receipt")
		fmt.Println("repairs existing cloud_mutations into compatible cloud_chunks without deleting remote data")
		return
	}
	command := strings.TrimSpace(strings.ToLower(os.Args[3]))
	if command == "prepare-startup-receipt" {
		cmdCloudPrepareStartupReceipt(os.Args[4:])
		return
	}
	if command == "drop-unenrolled-mutations" {
		cmdCloudRepairDropUnenrolled(cfg, os.Args[4:])
		return
	}
	if command != "materialize-mutations" {
		fmt.Fprintf(os.Stderr, "unknown cloud repair command: %s\n", command)
		fmt.Fprintln(os.Stderr, "supported cloud repair commands: materialize-mutations, drop-unenrolled-mutations, prepare-startup-receipt")
		exitFunc(1)
		return
	}
	project := parseCloudUpgradeProjectArg(os.Args[4:])
	if project == "" {
		fmt.Fprintln(os.Stderr, "usage: engram cloud repair materialize-mutations --project <name> (--dry-run|--apply)")
		fmt.Fprintln(os.Stderr, "error: --project is required")
		exitFunc(1)
		return
	}
	dryRun := hasCloudUpgradeFlag(os.Args[4:], "--dry-run")
	apply := hasCloudUpgradeFlag(os.Args[4:], "--apply")
	if dryRun == apply {
		fmt.Fprintln(os.Stderr, "usage: engram cloud repair materialize-mutations --project <name> (--dry-run|--apply)")
		fmt.Fprintln(os.Stderr, "error: exactly one of --dry-run or --apply is required")
		exitFunc(1)
		return
	}

	cs, err := cloudstore.New(cloud.ConfigFromEnv())
	if err != nil {
		fatal(err)
		return
	}
	defer cs.Close()
	report, err := cs.BackfillMutationChunks(context.Background(), project, apply)
	if err != nil {
		fatal(err)
		return
	}
	encoded, err := jsonMarshalIndent(report, "", "  ")
	if err != nil {
		fatal(err)
		return
	}
	fmt.Println(string(encoded))
}

// cmdCloudRepairDropUnenrolled implements the explicit drop operation from the
// approved cloud-inbox design (issue #1013): pending mutations recorded for
// foreign (unenrolled) sync targets are acknowledged as discarded with an
// audit reason and their sync_state rows are removed once nothing pending
// remains. Journal rows are never deleted; mutations whose project is
// enrolled are left for CleanupForeignSyncTargets to retarget. Run --dry-run
// first: --apply is final for the affected backlog.
func cmdCloudRepairDropUnenrolled(cfg store.Config, args []string) {
	usage := "usage: engram cloud repair drop-unenrolled-mutations [--project <name>|--project=<name>] (--dry-run|--apply)"
	project := ""
	mode := ""
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--help" || arg == "-h" || arg == "help":
			fmt.Println(usage)
			fmt.Println("Pending mutations attributed to foreign (unenrolled) sync targets move to the")
			fmt.Println("reserved cloud inbox target acknowledged as discarded; journal rows are never")
			fmt.Println("deleted. Unknown arguments are rejected.")
			return
		case arg == "--project":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, usage)
				fmt.Fprintln(os.Stderr, "error: --project requires a value")
				exitFunc(1)
				return
			}
			i++
			normalized, warning := store.NormalizeProject(args[i])
			if warning != "" {
				fmt.Fprintln(os.Stderr, warning)
			}
			project = strings.TrimSpace(normalized)
		case strings.HasPrefix(arg, "--project="):
			value := strings.TrimPrefix(arg, "--project=")
			if strings.TrimSpace(value) == "" {
				fmt.Fprintln(os.Stderr, usage)
				fmt.Fprintln(os.Stderr, "error: --project requires a value")
				exitFunc(1)
				return
			}
			normalized, warning := store.NormalizeProject(value)
			if warning != "" {
				fmt.Fprintln(os.Stderr, warning)
			}
			project = strings.TrimSpace(normalized)
		case arg == "--dry-run", arg == "--apply":
			if mode != "" {
				fmt.Fprintln(os.Stderr, usage)
				fmt.Fprintf(os.Stderr, "error: duplicate mode %q (exactly one of --dry-run or --apply is required)\n", arg)
				exitFunc(1)
				return
			}
			mode = strings.TrimPrefix(arg, "--")
		default:
			fmt.Fprintln(os.Stderr, usage)
			fmt.Fprintf(os.Stderr, "error: unknown argument %q\n", arg)
			exitFunc(1)
			return
		}
	}
	if mode == "" {
		fmt.Fprintln(os.Stderr, usage)
		fmt.Fprintln(os.Stderr, "error: exactly one of --dry-run or --apply is required")
		exitFunc(1)
		return
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer func() { _ = s.Close() }()

	report, err := s.DropForeignSyncTargetMutations(mode == "apply", project)
	if err != nil {
		fatal(err)
		return
	}
	encoded, err := jsonMarshalIndent(report, "", "  ")
	if err != nil {
		fatal(err)
		return
	}
	fmt.Println(string(encoded))
}

func cmdCloudPrepareStartupReceipt(args []string) {
	const usage = "usage: engram cloud repair prepare-startup-receipt"
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Println(usage)
		fmt.Println("Set ENGRAM_DATABASE_URL, ENGRAM_CLOUD_ALLOWED_PROJECTS and ENGRAM_CLOUD_STARTUP_RECEIPT_DIR.")
		return
	}
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, usage)
		exitFunc(1)
		return
	}
	if strings.TrimSpace(os.Getenv("ENGRAM_DATABASE_URL")) == "" {
		fatal(fmt.Errorf("cloud startup receipt requires ENGRAM_DATABASE_URL"))
		return
	}
	cfg := cloud.ConfigFromEnv()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := cloudstore.PrepareProtectedStartupReceipt(ctx, cfg, normalizeAllowedProjects(cfg.AllowedProjects)); err != nil {
		fatal(err)
	}
}

func cmdCloudUpgrade(cfg store.Config) {
	if len(os.Args) < 4 {
		fmt.Fprintln(os.Stderr, "usage: engram cloud upgrade <doctor|repair|bootstrap|remirror|status|rollback> --project <name>")
		exitFunc(1)
		return
	}
	command := strings.TrimSpace(strings.ToLower(os.Args[3]))
	if command == "--help" || command == "-h" || command == "help" {
		fmt.Println("engram cloud upgrade")
		fmt.Println("workflow: doctor -> repair -> bootstrap -> status/rollback")
		fmt.Println("recovery: use remirror only to rebuild cloud state from authoritative local data")
		fmt.Println("cloud is opt-in replication/shared access; local SQLite remains source of truth")
		fmt.Println("usage: engram cloud upgrade <doctor|repair|bootstrap|remirror|status|rollback> --project <name>")
		return
	}
	switch command {
	case "doctor":
		cmdCloudUpgradeDoctor(cfg)
	case "repair":
		cmdCloudUpgradeRepair(cfg)
	case "bootstrap":
		cmdCloudUpgradeBootstrap(cfg)
	case "remirror":
		cmdCloudUpgradeRemirror(cfg)
	case "status":
		cmdCloudUpgradeStatus(cfg)
	case "rollback":
		cmdCloudUpgradeRollback(cfg)
	default:
		fmt.Fprintf(os.Stderr, "unknown cloud upgrade command: %s\n", command)
		fmt.Fprintln(os.Stderr, "supported cloud upgrade commands: doctor, repair, bootstrap, remirror, status, rollback")
		exitFunc(1)
	}
}

func cmdCloudUpgradeDoctor(cfg store.Config) {
	project := parseCloudUpgradeProjectArg(os.Args[4:])
	if project == "" {
		fmt.Fprintln(os.Stderr, "usage: engram cloud upgrade doctor --project <name>")
		fmt.Fprintln(os.Stderr, "error: --project is required")
		exitFunc(1)
		return
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()

	cloudConfigured := false
	if cc, cfgErr := resolveCloudRuntimeConfig(cfg); cfgErr == nil {
		if cc != nil {
			if validated, err := cloudconfig.ValidateServerURL(cc.ServerURL); err == nil && strings.TrimSpace(validated) != "" {
				cloudConfigured = true
			}
		}
	}
	enrolled, err := s.IsProjectEnrolled(project)
	if err != nil {
		fatal(fmt.Errorf("cloud upgrade doctor enrollment check: %w", err))
		return
	}
	policyDenied, err := cloudUpgradePolicyDenied(s, project)
	if err != nil {
		fatal(fmt.Errorf("cloud upgrade doctor policy check: %w", err))
		return
	}

	report, err := engramsync.DiagnoseCloudUpgrade(engramsync.UpgradeDiagnosisInput{
		Project:         project,
		CloudConfigured: cloudConfigured,
		ProjectEnrolled: enrolled,
		PolicyDenied:    policyDenied,
	})
	if err != nil {
		fatal(err)
		return
	}

	legacyReport, err := s.DiagnoseCloudUpgradeLegacyMutations(project)
	if err != nil {
		fatal(fmt.Errorf("cloud upgrade doctor legacy mutation diagnosis: %w", err))
		return
	}
	if legacyReport.BlockedCount > 0 {
		first := legacyReport.Findings[0]
		report = engramsync.UpgradeDiagnosisReport{
			Status:  engramsync.UpgradeStatusBlocked,
			Class:   engramsync.UpgradeReasonClassBlocked,
			Code:    store.UpgradeReasonBlockedLegacyMutationManual,
			Message: fmt.Sprintf("manual-action-required: %s (seq=%d entity=%s op=%s)", first.Message, first.Seq, first.Entity, first.Op),
		}
	} else if legacyReport.RepairableCount > 0 {
		report = engramsync.UpgradeDiagnosisReport{
			Status:  engramsync.UpgradeStatusBlocked,
			Class:   engramsync.UpgradeReasonClassRepairable,
			Code:    store.UpgradeReasonRepairableLegacyMutationPayload,
			Message: fmt.Sprintf("project %q has %d repairable legacy mutation payload issue(s); run `engram cloud upgrade repair --project %s --apply`", project, legacyReport.RepairableCount, project),
		}
	}

	stage := store.UpgradeStageDoctorBlocked
	if report.Status == engramsync.UpgradeStatusReady {
		stage = store.UpgradeStageDoctorReady
	}
	_ = s.SaveCloudUpgradeState(store.CloudUpgradeState{
		Project:          project,
		Stage:            stage,
		RepairClass:      report.Class,
		LastErrorCode:    report.Code,
		LastErrorMessage: report.Message,
	})

	fmt.Printf("project: %s\n", project)
	fmt.Printf("status: %s\n", report.Status)
	fmt.Printf("class: %s\n", report.Class)
	fmt.Printf("reason_code: %s\n", report.Code)
	fmt.Printf("message: %s\n", report.Message)
}

func cloudUpgradePolicyDenied(s *store.Store, project string) (bool, error) {
	state, err := s.GetSyncState(cloudTargetKeyForProject(project))
	if err != nil {
		return false, err
	}
	if state == nil {
		return false, nil
	}
	return strings.TrimSpace(derefString(state.ReasonCode)) == constants.ReasonPolicyForbidden, nil
}

func parseCloudUpgradeProjectArg(args []string) string {
	for i := 0; i < len(args); i++ {
		if strings.TrimSpace(args[i]) != "--project" {
			continue
		}
		if i+1 >= len(args) {
			return ""
		}
		project, _ := store.NormalizeProject(args[i+1])
		return strings.TrimSpace(project)
	}
	return ""
}

func cmdCloudUpgradeRepair(cfg store.Config) {
	project := parseCloudUpgradeProjectArg(os.Args[4:])
	if project == "" {
		fmt.Fprintln(os.Stderr, "usage: engram cloud upgrade repair --project <name> [--dry-run|--apply]")
		fmt.Fprintln(os.Stderr, "error: --project is required")
		exitFunc(1)
		return
	}
	apply := hasCloudUpgradeFlag(os.Args[4:], "--apply")
	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()
	report, err := s.RepairCloudUpgrade(project, apply)
	if err != nil {
		fatal(err)
		return
	}
	fmt.Printf("project: %s\n", project)
	fmt.Printf("class: %s\n", report.Class)
	fmt.Printf("reason_code: %s\n", report.ReasonCode)
	fmt.Printf("message: %s\n", report.Message)
	fmt.Printf("applied: %t\n", report.Applied)
}

func cmdCloudUpgradeBootstrap(cfg store.Config) {
	project := parseCloudUpgradeProjectArg(os.Args[4:])
	if project == "" {
		fmt.Fprintln(os.Stderr, "usage: engram cloud upgrade bootstrap --project <name> [--resume]")
		fmt.Fprintln(os.Stderr, "error: --project is required")
		exitFunc(1)
		return
	}
	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()

	cc, err := resolveCloudRuntimeConfig(cfg)
	if err != nil {
		fatal(err)
		return
	}
	if cc == nil || strings.TrimSpace(cc.ServerURL) == "" {
		fatal(fmt.Errorf("cloud upgrade bootstrap requires configured cloud server"))
		return
	}
	validatedURL, err := cloudconfig.ValidateServerURL(cc.ServerURL)
	if err != nil {
		fatal(fmt.Errorf("invalid cloud runtime server URL: %w", err))
		return
	}
	cc.ServerURL = validatedURL
	project, _, err = engramsync.CaptureUpgradeSnapshotBeforeBootstrap(s, project)
	if err != nil {
		fatal(err)
		return
	}
	legacyReport, err := s.DiagnoseCloudUpgradeLegacyMutations(project)
	if err != nil {
		fatal(fmt.Errorf("cloud upgrade bootstrap legacy mutation diagnosis: %w", err))
		return
	}
	if legacyReport.BlockedCount > 0 {
		first := legacyReport.Findings[0]
		fatal(fmt.Errorf("legacy mutation payloads require manual action before bootstrap (seq=%d entity=%s op=%s): %s", first.Seq, first.Entity, first.Op, first.Message))
		return
	}
	if legacyReport.RepairableCount > 0 {
		fatal(fmt.Errorf("legacy mutation payloads require repair before bootstrap: run `engram cloud upgrade repair --project %s --apply`", project))
		return
	}

	result, err := runUpgradeBootstrap(s, project, cc)
	if err != nil {
		fatal(fmt.Errorf("%s", cloudSyncFailureMessage(project, err)))
		return
	}
	fmt.Printf("project: %s\n", project)
	fmt.Printf("stage: %s\n", result.Stage)
	fmt.Printf("resumed: %t\n", result.Resumed)
	fmt.Printf("noop: %t\n", result.NoOp)
}

func cmdCloudUpgradeRemirror(cfg store.Config) {
	project := parseCloudUpgradeProjectArg(os.Args[4:])
	if project == "" {
		fmt.Fprintln(os.Stderr, "usage: engram cloud upgrade remirror --project <name>")
		fmt.Fprintln(os.Stderr, "error: --project is required")
		exitFunc(1)
		return
	}
	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()
	cc, err := resolveCloudRuntimeConfig(cfg)
	if err != nil {
		fatal(err)
		return
	}
	if cc == nil || strings.TrimSpace(cc.ServerURL) == "" {
		fatal(fmt.Errorf("cloud upgrade remirror requires configured cloud server"))
		return
	}
	validatedURL, err := cloudconfig.ValidateServerURL(cc.ServerURL)
	if err != nil {
		fatal(fmt.Errorf("invalid cloud runtime server URL: %w", err))
		return
	}
	cc.ServerURL = validatedURL
	result, err := runUpgradeRemirror(s, project, cc)
	if err != nil {
		fatal(fmt.Errorf("cloud remirror: %w", err))
		return
	}
	fmt.Printf("project: %s\n", project)
	fmt.Printf("chunks_exported: %d\n", result.ChunksExported)
	fmt.Printf("mutations_exported: %d\n", result.MutationsExported)
}

func cmdCloudUpgradeStatus(cfg store.Config) {
	project := parseCloudUpgradeProjectArg(os.Args[4:])
	if project == "" {
		fmt.Fprintln(os.Stderr, "usage: engram cloud upgrade status --project <name>")
		fmt.Fprintln(os.Stderr, "error: --project is required")
		exitFunc(1)
		return
	}
	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()
	state, err := s.GetCloudUpgradeState(project)
	if err != nil {
		fatal(err)
		return
	}
	if state == nil {
		fmt.Printf("project: %s\n", project)
		fmt.Printf("stage: %s\n", store.UpgradeStagePlanned)
		return
	}
	fmt.Printf("project: %s\n", project)
	fmt.Printf("stage: %s\n", state.Stage)
	fmt.Printf("class: %s\n", state.RepairClass)
	fmt.Printf("reason_code: %s\n", strings.TrimSpace(state.LastErrorCode))
	fmt.Printf("reason_message: %s\n", strings.TrimSpace(state.LastErrorMessage))
}

func cmdCloudUpgradeRollback(cfg store.Config) {
	project := parseCloudUpgradeProjectArg(os.Args[4:])
	if project == "" {
		fmt.Fprintln(os.Stderr, "usage: engram cloud upgrade rollback --project <name>")
		fmt.Fprintln(os.Stderr, "error: --project is required")
		exitFunc(1)
		return
	}
	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()
	state, err := s.GetCloudUpgradeState(project)
	if err != nil {
		fatal(err)
		return
	}
	if state == nil {
		fatal(fmt.Errorf("rollback requires existing upgrade checkpoint state"))
		return
	}
	canRollback, err := s.CanRollbackCloudUpgrade(project)
	if err != nil {
		fatal(err)
		return
	}
	if !canRollback {
		fmt.Fprintln(os.Stderr, "rollback is unavailable post-bootstrap; use explicit disconnect/unenroll flows")
		exitFunc(1)
		return
	}
	rolledBack, err := engramsync.RollbackProject(s, engramsync.UpgradeRollbackOptions{Project: project})
	if err != nil {
		fatal(err)
		return
	}
	fmt.Printf("project: %s\n", project)
	fmt.Printf("stage: %s\n", rolledBack.Stage)
}

func hasCloudUpgradeFlag(args []string, flag string) bool {
	for _, arg := range args {
		if strings.TrimSpace(arg) == flag {
			return true
		}
	}
	return false
}

func cmdCloudStatus(cfg store.Config) {
	project, err := parseCloudStatusProjectArg(os.Args[3:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "usage: engram cloud status [--project <name>]")
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		exitFunc(1)
		return
	}
	cc, err := resolveCloudRuntimeConfig(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: unable to read cloud runtime config: %v\n", err)
		exitFunc(1)
		return
	}
	if cc == nil {
		cc = &cloudconfig.Config{}
	}
	token := strings.TrimSpace(cc.Token)
	_, tokenSource := cloudconfig.EffectiveToken(cfg.DataDir)
	if cc.ServerURL == "" {
		fmt.Println("Cloud status: not configured (no effective server URL)")
		printCloudStatusAuth(token, tokenSource, false, false)
		printCloudStatusProjectEnrollment(cfg, project)
		printCloudStatusSyncDiagnostic(cfg, project)
		return
	}
	validatedURL, err := cloudconfig.ValidateServerURL(cc.ServerURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: invalid cloud runtime server URL: %v\n", err)
		exitFunc(1)
		return
	}
	cc.ServerURL = validatedURL
	insecureNoAuth := envBool("ENGRAM_CLOUD_INSECURE_NO_AUTH")
	fmt.Printf("Cloud status: configured (target=%s)\n", constants.TargetKeyCloud)
	fmt.Printf("Server: %s\n", cc.ServerURL)
	if strings.TrimSpace(os.Getenv(cloudconfig.EnvCloudServer)) != "" {
		fmt.Printf("Server source: %s\n", cloudconfig.EnvCloudServer)
	} else {
		fmt.Println("Server source: cloud.json")
	}
	printCloudStatusAuth(token, tokenSource, insecureNoAuth, true)
	if insecureNoAuth {
		fmt.Println("Warning: bearer auth is disabled in insecure mode; do not use in production")
	}
	if token == "" && !insecureNoAuth {
		fmt.Println("Hint: if the remote server enforces bearer auth, set ENGRAM_CLOUD_TOKEN")
	}
	printCloudStatusProjectEnrollment(cfg, project)
	printCloudStatusDaemonProbe()
	printCloudStatusSyncDiagnostic(cfg, project)
}

func parseCloudStatusProjectArg(args []string) (string, error) {
	if len(args) == 0 {
		return "", nil
	}
	if len(args) != 2 || strings.TrimSpace(args[0]) != "--project" {
		return "", fmt.Errorf("--project <name> is the only supported status option")
	}
	project, warning := store.NormalizeProject(args[1])
	if warning != "" {
		fmt.Fprintln(os.Stderr, warning)
	}
	if strings.TrimSpace(project) == "" {
		return "", fmt.Errorf("--project is required")
	}
	return project, nil
}

func printCloudStatusAuth(token string, source cloudconfig.Source, insecureNoAuth, serverConfigured bool) {
	if token == "" {
		if insecureNoAuth {
			fmt.Println("Auth status: ready (insecure local-dev mode: ENGRAM_CLOUD_INSECURE_NO_AUTH=1)")
		} else {
			fmt.Println("Auth status: token not configured (client token is optional at preflight)")
		}
	} else if source == cloudconfig.SourceEnv {
		fmt.Printf("Auth status: ready (token provided via %s)\n", cloudconfig.EnvCloudToken)
	} else {
		fmt.Println("Auth status: ready (token read from cloud.json)")
	}
	if !serverConfigured {
		fmt.Println("Sync readiness: blocked (no effective server URL)")
		return
	}
	if token == "" && !insecureNoAuth {
		fmt.Println("Sync readiness: ready to attempt explicit --project sync (project must be enrolled)")
		return
	}
	fmt.Println("Sync readiness: ready for explicit --project sync (project must be enrolled)")
}

func printCloudStatusProjectEnrollment(cfg store.Config, project string) {
	if project == "" {
		fmt.Println("Project enrollment: not checked (use --project <name>)")
		return
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "engram.db")); err != nil {
		if os.IsNotExist(err) {
			fmt.Printf("Project enrollment: unavailable (%s has not been initialized)\n", cfg.DataDir)
			return
		}
		fmt.Printf("Project enrollment: unavailable (%v)\n", err)
		return
	}
	s, err := storeNew(cfg)
	if err != nil {
		fmt.Printf("Project enrollment: unavailable (%v)\n", err)
		return
	}
	defer func() { _ = s.Close() }()
	enrolled, err := s.IsProjectEnrolled(project)
	if err != nil {
		fmt.Printf("Project enrollment: unavailable (%v)\n", err)
		return
	}
	if enrolled {
		fmt.Printf("Project enrollment: enrolled (%s)\n", project)
		return
	}
	fmt.Printf("Project enrollment: not enrolled (%s)\n", project)
}

func printCloudStatusSyncDiagnostic(cfg store.Config, projects ...string) {
	project := ""
	if len(projects) > 0 {
		project = projects[0]
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "engram.db")); err != nil {
		return
	}
	s, err := storeNew(cfg)
	if err != nil {
		fmt.Printf("Sync diagnostic: unavailable (%v)\n", err)
		return
	}
	defer s.Close()
	if project != "" {
		state, err := s.GetSyncState(cloudTargetKeyForProject(project))
		if err != nil || state == nil {
			return
		}
		message := strings.TrimSpace(derefString(state.LastError))
		if message == "" {
			return
		}
		fmt.Println("Sync diagnostic: project-scoped cloud state")
		if code := strings.TrimSpace(derefString(state.ReasonCode)); code != "" {
			fmt.Printf("reason_code: %s\n", code)
		}
		fmt.Printf("reason_message: %s\n", message)
		return
	}
	summary, err := s.CloudSyncSummary()
	if err != nil {
		return
	}
	if strings.TrimSpace(summary.LastError) != "" {
		fmt.Println("Sync diagnostic: project-scoped cloud state")
		if strings.TrimSpace(summary.ReasonCode) != "" {
			fmt.Printf("reason_code: %s\n", summary.ReasonCode)
		}
		fmt.Printf("reason_message: %s\n", summary.LastError)
		return
	}
	state, err := s.GetSyncState(constants.TargetKeyCloud)
	if err != nil || state == nil {
		return
	}
	code := strings.TrimSpace(derefString(state.ReasonCode))
	if code != constants.ReasonNonEnrolledPendingMutations {
		return
	}
	message := strings.TrimSpace(derefString(state.ReasonMessage))
	fmt.Printf("Sync diagnostic: %s\n", state.Lifecycle)
	fmt.Printf("reason_code: %s\n", code)
	if message != "" {
		fmt.Printf("reason_message: %s\n", message)
	}
}

func parseCloudProjectArgs(command string) (string, bool, bool, error) {
	for _, arg := range os.Args[3:] {
		if arg == "--" {
			break
		}
		if arg == "--help" || arg == "-h" || arg == "help" {
			fmt.Printf("usage: engram cloud %s <project> [--literal-project]\n", command)
			if command == "enroll" {
				fmt.Println("Enroll a local-first project for explicit cloud replication.")
			} else {
				fmt.Println("Stop future cloud replication for a project without deleting local or remote data.")
			}
			fmt.Println("--literal-project skips URL decoding; project normalization still applies.")
			return "", false, true, nil
		}
	}
	project, literal := "", false
	positional := false
	for _, arg := range os.Args[3:] {
		if !positional && arg == "--" {
			positional = true
			continue
		}
		if !positional && arg == "--literal-project" {
			literal = true
		} else if !positional && strings.HasPrefix(arg, "-") {
			return "", false, false, fmt.Errorf("unknown option: %s", arg)
		} else if project != "" {
			return "", false, false, fmt.Errorf("cloud %s requires exactly one project", command)
		} else {
			project = strings.TrimSpace(arg)
			if project == "" {
				return "", false, false, fmt.Errorf("cloud %s requires a non-empty project", command)
			}
		}
	}
	if project == "" {
		return "", false, false, fmt.Errorf("usage: engram cloud %s <project> [--literal-project]", command)
	}
	return project, literal, false, nil
}

func cmdCloudEnroll(cfg store.Config) {
	input, literal, help, err := parseCloudProjectArgs("enroll")
	if err != nil {
		fatal(err)
		return
	}
	if help {
		return
	}
	projectName, warning, err := normalizeCloudCLIProjectInput(input, literal)
	if err != nil {
		fatal(err)
		return
	}
	if warning != "" {
		fmt.Fprintln(os.Stderr, warning)
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()
	if err := s.EnrollProject(projectName); err != nil {
		fatal(err)
		return
	}

	fmt.Printf("✓ Project %q enrolled for cloud sync\n", projectName)
}

func normalizeCloudCLIProjectInput(input string, literal bool) (string, string, error) {
	decoded := strings.TrimSpace(input)
	if !literal {
		var err error
		decoded, err = url.PathUnescape(decoded)
		if err != nil {
			return "", "", fmt.Errorf("invalid cloud project URL encoding %q: %w", input, err)
		}
	}
	projectName, warning := store.NormalizeProject(decoded)
	return projectName, warning, nil
}

func cmdCloudUnenroll(cfg store.Config) {
	input, literal, help, err := parseCloudProjectArgs("unenroll")
	if err != nil {
		fatal(err)
		return
	}
	if help {
		return
	}
	projectName, warning, err := normalizeCloudCLIProjectInput(input, literal)
	if err != nil {
		fatal(err)
		return
	}
	if warning != "" {
		fmt.Fprintln(os.Stderr, warning)
	}

	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer func() { _ = s.Close() }()
	if err := s.UnenrollProject(projectName); err != nil {
		fatal(err)
		return
	}

	fmt.Printf("✓ Project %q unenrolled from future cloud sync\n", projectName)
	fmt.Println("Local data, remote data, and pending journal rows were preserved.")
	fmt.Println("Note: an already in-flight push is not cancelled.")
}

func cmdCloudConfig(cfg store.Config) {
	if len(os.Args) == 4 && os.Args[3] == "--clear" {
		if err := cloudconfig.Clear(cfg.DataDir); err != nil {
			fatal(err)
			return
		}
		fmt.Println("✓ Persisted cloud server URL and token cleared")
		if strings.TrimSpace(os.Getenv(cloudconfig.EnvCloudServer)) != "" {
			fmt.Printf("Note: %s remains active and overrides the cleared persisted server URL.\n", cloudconfig.EnvCloudServer)
		}
		if strings.TrimSpace(os.Getenv(cloudconfig.EnvCloudToken)) != "" {
			fmt.Printf("Note: %s remains active and overrides the cleared persisted token.\n", cloudconfig.EnvCloudToken)
		}
		return
	}
	if len(os.Args) < 5 || os.Args[3] != "--server" {
		fmt.Fprintln(os.Stderr, "usage: engram cloud config --server <url> | --clear")
		exitFunc(1)
		return
	}
	cc, err := cloudconfig.Load(cfg.DataDir)
	if err != nil {
		fatal(err)
		return
	}
	cc.ServerURL = strings.TrimSpace(os.Args[4])
	if cc.ServerURL == "" {
		fmt.Fprintln(os.Stderr, "error: server URL is required")
		exitFunc(1)
		return
	}
	validatedURL, err := cloudconfig.ValidateServerURL(cc.ServerURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: invalid server URL: %v\n", err)
		exitFunc(1)
		return
	}
	cc.ServerURL = validatedURL
	if err := cloudconfig.Save(cfg.DataDir, cc); err != nil {
		fatal(err)
		return
	}
	fmt.Printf("✓ Cloud server set to %s\n", cc.ServerURL)
}

func cmdCloudServe() {
	runtimeCfg := cloud.ConfigFromEnv()
	if err := validateCloudServeAuthConfig(); err != nil {
		fatal(err)
		return
	}
	if err := runCloudServe(runtimeCfg); err != nil {
		fatal(err)
	}
}

var listenCloudDuringStartup = net.Listen

func runCloudServe(cfg cloud.Config) error {
	startup, err := cloudserver.ListenDuringStartup(cfg.BindHost, cfg.Port, listenCloudDuringStartup)
	if err != nil {
		return err
	}
	defer startup.Close()
	ctx := startup.InitializationContext()
	runtime, err := newCloudRuntime(ctx, cfg)
	if err != nil {
		if serveErr := context.Cause(ctx); serveErr != nil {
			return serveErr
		}
		return err
	}
	fmt.Printf("Starting Engram cloud server on port %d\n", cfg.Port)
	return runtime.Start(startup)
}

func validateCloudServeAuthConfig() error {
	token := strings.TrimSpace(os.Getenv("ENGRAM_CLOUD_TOKEN"))
	adminToken := strings.TrimSpace(os.Getenv("ENGRAM_CLOUD_ADMIN"))
	insecureNoAuth := envBool("ENGRAM_CLOUD_INSECURE_NO_AUTH")
	allowlist := normalizeAllowedProjects(cloud.ConfigFromEnv().AllowedProjects)
	jwtSecretEnv := strings.TrimSpace(os.Getenv("ENGRAM_JWT_SECRET"))
	if insecureNoAuth && token != "" {
		return fmt.Errorf("conflicting cloud auth configuration: ENGRAM_CLOUD_INSECURE_NO_AUTH=1 cannot be used together with ENGRAM_CLOUD_TOKEN")
	}
	if token != "" && len(allowlist) > 0 {
		if jwtSecretEnv == "" {
			return fmt.Errorf("authenticated cloud serve requires explicit ENGRAM_JWT_SECRET (non-default); refusing implicit default secret")
		}
		if cloud.IsDefaultJWTSecret(jwtSecretEnv) {
			return fmt.Errorf("authenticated cloud serve requires a non-default ENGRAM_JWT_SECRET; refusing development default")
		}
		return nil
	}
	if insecureNoAuth {
		if len(allowlist) == 0 {
			return fmt.Errorf("cloud project allowlist is required even in insecure mode: set ENGRAM_CLOUD_ALLOWED_PROJECTS to one or more project names")
		}
		if adminToken != "" {
			return fmt.Errorf("ENGRAM_CLOUD_ADMIN is not supported when ENGRAM_CLOUD_INSECURE_NO_AUTH=1; remove ENGRAM_CLOUD_ADMIN or enable authenticated mode")
		}
		fmt.Fprintln(os.Stderr, "warning: ENGRAM_CLOUD_INSECURE_NO_AUTH=1 disables cloud API authentication; do not use in production")
		return nil
	}
	if token == "" {
		return fmt.Errorf("cloud auth token is required: set ENGRAM_CLOUD_TOKEN (or ENGRAM_CLOUD_INSECURE_NO_AUTH=1 for local insecure development)")
	}
	return fmt.Errorf("cloud project allowlist is required: set ENGRAM_CLOUD_ALLOWED_PROJECTS to one or more project names")
}

func normalizeAllowedProjects(projects []string) []string {
	normalized := make([]string, 0, len(projects))
	seen := make(map[string]struct{})
	for _, project := range projects {
		name, _ := store.NormalizeProject(project)
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		normalized = append(normalized, name)
	}
	return normalized
}
