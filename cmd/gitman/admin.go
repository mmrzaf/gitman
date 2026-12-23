package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/mmrzaf/gitman/internal/auth"
	"github.com/mmrzaf/gitman/internal/ci"
	"github.com/mmrzaf/gitman/internal/config"
	"github.com/mmrzaf/gitman/internal/git"
	"github.com/mmrzaf/gitman/internal/postgres"
	"github.com/mmrzaf/gitman/internal/push"
	reposvc "github.com/mmrzaf/gitman/internal/repo"
	"github.com/mmrzaf/gitman/internal/worker"
)

// adminEnv is what every admin action works with.
type adminEnv struct {
	cfg    *config.Config
	db     *postgres.DB
	people *auth.Service
	repos  *reposvc.Service
	ci     *ci.Service
	out    io.Writer
	// dockerBinary is the docker client "worker cleanup" runs.
	dockerBinary string
	// imageOperationWait is how long an images command waits for a queued
	// operation to finish before reporting it as pending.
	imageOperationWait time.Duration
}

type adminAction struct {
	usage string
	about string
	run   func(ctx context.Context, env *adminEnv, args []string) error
}

const ruleSetUsage = "[--replace] [--push everyone|admins|people] [--people a,b] [--force] [--delete] [--run] [--docker] [--secrets] [--deploy] <repo> branch|tag <pattern>"

const defaultPushUsage = "[--push everyone|admins|people] [--people a,b] <name>"

// adminGroups maps "admin <group> <action>" to its implementation.
var adminGroups = map[string]map[string]adminAction{
	"maintenance": {
		"enable":  {"", "Stop taking pushes and starting runs, so a consistent backup can be made.", adminMaintenanceEnable},
		"disable": {"", "Take pushes and start runs again.", adminMaintenanceDisable},
		"status":  {"[--require-ready]", "Say whether maintenance is on and a backup can be taken; --require-ready fails until one can.", adminMaintenanceStatus},
		"backup":  {"<destination-directory>", "Write a snapshot of the database and the repositories into a new directory.", adminBackup},
	},
	"operation": {
		"list":    {"", "List repository operations that have not finished.", adminOperationList},
		"recover": {"", "Try to finish every pending repository operation.", adminOperationRecover},
		"abandon": {"--reason TEXT <id>", "Release a repository whose operation cannot be recovered, without changing Git.", adminOperationAbandon},
	},
	"person": {
		"add":            {"[--admin] <username>", "Create an account and print its temporary password.", adminPersonAdd},
		"list":           {"", "List every account.", adminPersonList},
		"disable":        {"<username>", "Stop an account from signing in and revoke its sessions and tokens.", adminPersonDisable},
		"enable":         {"<username>", "Let a disabled account sign in again, with a new temporary password.", adminPersonEnable},
		"role":           {"<username> admin|member", "Make a person an admin or a member.", adminPersonRole},
		"reset-password": {"<username>", "Replace a password with a temporary one and print it.", adminPersonResetPassword},
		"revoke-all":     {"<username>", "End every session and revoke every token of a person.", adminPersonRevokeAll},
	},
	"token": {
		"create": {"[--write] [--days N] [--repos name[,name]] <username> <name>", "Create an access token and print it, once. It lasts 30 days unless --days says otherwise.", adminTokenCreate},
		"list":   {"<username>", "List a person's tokens, never their values.", adminTokenList},
	},
	"session": {
		"list":   {"[username]", "List signed-in browsers, of everyone or of one person.", adminSessionList},
		"revoke": {"<id>", "Sign one browser out.", adminSessionRevoke},
	},
	"run": {
		"cancel": {"<repo> <number>", "Cancel a queued or running run.", adminRunCancel},
	},
	"repo": {
		"create":         {"[--description TEXT] [--default-branch NAME] <name>", "Create an empty repository.", adminRepoCreate},
		"list":           {"", "List every repository.", adminRepoList},
		"delete":         {"[--confirm] <name>", "Delete a repository with its runs, deployments and rules; does nothing without --confirm.", adminRepoDelete},
		"size":           {"<name>", "Measure a repository's disk usage.", adminRepoSize},
		"gc":             {"<name>", "Run git gc on a repository.", adminRepoGC},
		"sync":           {"<name>", "Rebuild a repository's ref index from Git.", adminRepoSync},
		"visibility":     {"<name> everyone|restricted", "Set who may read a repository: everyone, or only its readers and admins.", adminRepoVisibility},
		"default-branch": {"<name> <branch>", "Move the default branch to a branch the repository has.", adminRepoDefaultBranch},
		"default-push":   {defaultPushUsage, "Set who may push to a branch or tag no rule matches.", adminRepoDefaultPush},
	},
	"rule": {
		"list":   {"<repo>", "List a repository's ref rules.", adminRuleList},
		"set":    {ruleSetUsage, "Create a rule or change the given parts of one; --replace resets the rest.", adminRuleSet},
		"delete": {"<repo> branch|tag <pattern>", "Delete a rule.", adminRuleDelete},
	},
	"reader": {
		"add":    {"<repo> <username>", "Let a person read a restricted repository.", adminReaderAdd},
		"remove": {"<repo> <username>", "Stop a person reading a restricted repository.", adminReaderRemove},
		"list":   {"<repo>", "List a restricted repository's readers.", adminReaderList},
	},
	"variable": {
		"list":  {"", "List the variables every pipeline gets.", adminVariableList},
		"set":   {"<name> <value>", "Set a variable every pipeline gets. It is not secret.", adminVariableSet},
		"unset": {"<name>", "Remove a variable.", adminVariableUnset},
	},
	"worker": {
		"cleanup": {"", "Fail the runs of lost workers and remove what they left on this host.", adminWorkerCleanup},
		"release": {"--confirm [--run ID] <worker-id>", "Give up a worker whose host is gone for good: fail its runs and free its targets.", adminWorkerRelease},
	},
	"images": {
		"list":    {"[--worker ID] [--class required|built|other] [--json]", "List each Docker host's images and why each is kept.", adminImagesList},
		"missing": {"", "List required images no ready worker has; fails when there are any.", adminImagesMissing},
		"prune":   {"[--worker ID] [--confirm] [--cache] [--keep-storage GiB] [--older-than HOURS]", "Show which images, or with --cache which build cache, would be removed; --confirm removes them.", adminImagesPrune},
		"remove":  {"[--confirm] <worker-id> <image>", "Remove one image; does nothing without --confirm.", adminImagesRemove},
	},
}

// adminUsage says how to use one action, every action of a group, or,
// with neither, all of admin.
func adminUsage(group, action string) string {
	line := func(g, a string) string {
		return strings.TrimSpace(fmt.Sprintf("gitman admin %s %s %s", g, a, adminGroups[g][a].usage))
	}
	var b strings.Builder
	switch {
	case action != "":
		fmt.Fprintf(&b, "usage: %s\n\n%s", line(group, action), adminGroups[group][action].about)
		return b.String()
	case group != "":
		fmt.Fprintf(&b, "usage: gitman admin %s <action> [arguments]\n\n", group)
		for _, a := range sortedKeys(adminGroups[group]) {
			fmt.Fprintf(&b, "  %s\n      %s\n", line(group, a), adminGroups[group][a].about)
		}
	default:
		b.WriteString("usage: gitman admin <group> <action> [arguments]\n\n  gitman admin migrate\n")
		for _, g := range sortedKeys(adminGroups) {
			for _, a := range sortedKeys(adminGroups[g]) {
				fmt.Fprintf(&b, "  %s\n", line(g, a))
			}
		}
	}
	b.WriteString("\nFlags go before the positional arguments.")
	return b.String()
}

func sortedKeys[V any](m map[string]V) []string {
	return slices.Sorted(maps.Keys(m))
}

// adminHelp answers a request for help at any level of admin; nil when
// args do not ask for it. An argument after the flags is a value, whatever
// it looks like.
func adminHelp(args []string) error {
	var group, action string
	for i, arg := range args {
		if isHelp(arg) {
			return &helpAnswer{adminUsage(group, action)}
		}
		switch {
		case i == 0 && arg == "migrate":
			if len(args) > 1 && isHelp(args[1]) {
				return &helpAnswer{"usage: gitman admin migrate\n\nApply pending database migrations, as web and worker do when they start."}
			}
			return nil
		case i == 0 && adminGroups[arg] != nil:
			group = arg
		case i == 1 && adminGroups[group][arg].run != nil:
			action = arg
		case i > 1 && strings.HasPrefix(arg, "-") && arg != "--":
		default:
			return nil
		}
	}
	return nil
}

func runAdmin(args []string) error {
	if err := adminHelp(args); err != nil {
		return err
	}
	if len(args) == 0 {
		return errors.New(adminUsage("", ""))
	}
	var action adminAction
	var rest []string
	if args[0] == "migrate" {
		if len(args) != 1 {
			return errors.New("usage: gitman admin migrate")
		}
		// Every admin action runs after the connect-then-Migrate sequence
		// below, so "migrate" needs no action of its own: reaching this
		// point has already applied any pending migration.
		action = adminAction{run: func(context.Context, *adminEnv, []string) error { return nil }}
	} else {
		group, ok := adminGroups[args[0]]
		if !ok {
			return fmt.Errorf("unknown admin group %q\n\n%s", args[0], adminUsage("", ""))
		}
		if len(args) < 2 {
			return errors.New(adminUsage(args[0], ""))
		}
		if action, ok = group[args[1]]; !ok {
			return fmt.Errorf("unknown action %q\n\n%s", args[1], adminUsage(args[0], ""))
		}
		rest = args[2:]
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signalContext()
	defer stop()

	database, err := postgres.Connect(ctx, cfg.DatabaseURL, postgres.Options{MaxConns: 4})
	if err != nil {
		return err
	}
	defer database.Close()
	root, err := filepath.Abs(cfg.ReposPath())
	if err != nil {
		return err
	}
	if err := database.MigrateAndBind(ctx, root); err != nil {
		// A beta database cannot be migrated in place, but its maintenance
		// commands only need tables the beta already has. Let an operator
		// take a consistent backup before choosing a clean install.
		allowLegacy := len(args) > 1 && args[0] == "maintenance" &&
			(args[1] == "enable" || args[1] == "status" || args[1] == "backup")
		if !allowLegacy || !errors.Is(err, postgres.ErrLegacyLedger) {
			return err
		}
	}
	store := git.NewStore(cfg.ReposPath())
	store.SetDiskReserve(uint64(cfg.Resources.DiskReserveGiB) << 30)
	defer store.Close()

	if args[0] != "maintenance" && args[0] != "operation" && args[0] != "migrate" && args[0] != "images" &&
		(args[0] != "worker" || (args[1] != "cleanup" && args[1] != "release")) {
		var release func()
		ctx, release, err = database.AdmitMutation(ctx)
		if err != nil {
			return err
		}
		defer release()
	}
	return action.run(ctx, &adminEnv{
		cfg:    cfg,
		db:     database,
		people: auth.NewService(database),
		repos:  reposvc.NewService(database, store, cfg.SecretKey),
		ci:     ci.NewService(database),
		out:    os.Stdout,

		dockerBinary:       "docker",
		imageOperationWait: 30 * time.Second,
	}, rest)
}

// parseArgs parses flags followed by exactly n positional arguments.
func parseArgs(fs *flag.FlagSet, args []string, n int, usage string) ([]string, error) {
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil, &helpAnswer{"usage: " + usage}
	} else if err != nil {
		return nil, fmt.Errorf("%v\nusage: %s", err, usage)
	}
	if fs.NArg() != n {
		return nil, fmt.Errorf("usage: %s", usage)
	}
	return fs.Args(), nil
}

func personByName(ctx context.Context, env *adminEnv, username string) (*auth.Person, error) {
	p, err := env.people.GetByUsername(ctx, username)
	if errors.Is(err, postgres.ErrNotFound) {
		return nil, fmt.Errorf("no person named %q", username)
	}
	return p, err
}

func repoByName(ctx context.Context, env *adminEnv, name string) (*reposvc.Repo, error) {
	r, err := env.repos.GetByName(ctx, name)
	if errors.Is(err, postgres.ErrNotFound) {
		return nil, fmt.Errorf("no repository named %q", name)
	}
	return r, err
}

func adminPersonAdd(ctx context.Context, env *adminEnv, args []string) error {
	fs := flag.NewFlagSet("person add", flag.ContinueOnError)
	admin := fs.Bool("admin", false, "")
	pos, err := parseArgs(fs, args, 1, "gitman admin person add [--admin] <username>")
	if err != nil {
		return err
	}
	password, err := auth.GeneratePassword()
	if err != nil {
		return err
	}
	p, err := env.people.CreateBootstrap(ctx, pos[0], password, *admin, "")
	if err != nil {
		if errors.Is(err, postgres.ErrAlreadyExists) {
			return fmt.Errorf("a person named %q already exists", pos[0])
		}
		return err
	}
	role := "member"
	if p.IsAdmin {
		role = "admin"
	}
	fmt.Fprintf(env.out, "Added %s (%s).\nPassword: %s\n", p.Username, role, password)
	return nil
}

func adminPersonList(ctx context.Context, env *adminEnv, args []string) error {
	if _, err := parseArgs(flag.NewFlagSet("person list", flag.ContinueOnError), args, 0, "gitman admin person list"); err != nil {
		return err
	}
	list, err := env.people.List(ctx)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(env.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "USERNAME\tROLE\tSTATE\tSINCE")
	for _, p := range list {
		role, state := "member", "active"
		if p.IsAdmin {
			role = "admin"
		}
		if p.Disabled() {
			state = "disabled"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", p.Username, role, state, p.CreatedAt.Format("2006-01-02"))
	}
	return tw.Flush()
}

func adminPersonDisable(ctx context.Context, env *adminEnv, args []string) error {
	pos, err := parseArgs(flag.NewFlagSet("person disable", flag.ContinueOnError), args, 1, "gitman admin person disable <username>")
	if err != nil {
		return err
	}
	p, err := personByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	if err := env.people.Disable(ctx, p.ID, ""); err != nil {
		return err
	}
	fmt.Fprintf(env.out, "Disabled %s. Their sessions and tokens no longer work.\n", p.Username)
	return nil
}

func adminPersonEnable(ctx context.Context, env *adminEnv, args []string) error {
	pos, err := parseArgs(flag.NewFlagSet("person enable", flag.ContinueOnError), args, 1, "gitman admin person enable <username>")
	if err != nil {
		return err
	}
	p, err := personByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	password, err := env.people.Enable(ctx, p.ID, "")
	if err != nil {
		return err
	}
	fmt.Fprintf(env.out, "Enabled %s. Temporary password (expires in 24 hours): %s\n", p.Username, password)
	return nil
}

func adminPersonRole(ctx context.Context, env *adminEnv, args []string) error {
	pos, err := parseArgs(flag.NewFlagSet("person role", flag.ContinueOnError), args, 2, "gitman admin person role <username> admin|member")
	if err != nil {
		return err
	}
	var isAdmin bool
	switch pos[1] {
	case "admin":
		isAdmin = true
	case "member":
	default:
		return fmt.Errorf("role must be admin or member")
	}
	p, err := personByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	if err := env.people.SetAdmin(ctx, p.ID, isAdmin, ""); err != nil {
		return err
	}
	fmt.Fprintf(env.out, "%s is now %s.\n", p.Username, map[bool]string{true: "an admin", false: "a member"}[isAdmin])
	return nil
}

func adminPersonResetPassword(ctx context.Context, env *adminEnv, args []string) error {
	pos, err := parseArgs(flag.NewFlagSet("person reset-password", flag.ContinueOnError), args, 1, "gitman admin person reset-password <username>")
	if err != nil {
		return err
	}
	p, err := personByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	password, err := auth.GeneratePassword()
	if err != nil {
		return err
	}
	if err := env.people.ResetPassword(ctx, p.ID, password, ""); err != nil {
		return err
	}
	fmt.Fprintf(env.out, "Reset the password for %s. Their existing sessions were signed out.\nPassword: %s\n", p.Username, password)
	return nil
}

func adminTokenCreate(ctx context.Context, env *adminEnv, args []string) error {
	fs := flag.NewFlagSet("token create", flag.ContinueOnError)
	write := fs.Bool("write", false, "")
	days := fs.Int("days", 30, "")
	repoNames := fs.String("repos", "", "comma-separated repository names")
	pos, err := parseArgs(fs, args, 2, "gitman admin token create [--write] [--days N] [--repos name[,name]] <username> <name>")
	if err != nil {
		return err
	}
	if *days < 0 {
		return fmt.Errorf("--days must not be negative")
	}
	p, err := personByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	scope := auth.ScopeRead
	if *write {
		scope = auth.ScopeWrite
	}
	var ttl *time.Duration
	if *days > 0 {
		d := time.Duration(*days) * 24 * time.Hour
		ttl = &d
	}
	if *days < 1 || *days > 365 {
		return fmt.Errorf("--days must be between 1 and 365")
	}

	var repositories []string
	for _, name := range strings.Split(*repoNames, ",") {
		if strings.TrimSpace(name) == "" {
			continue
		}
		r, err := env.repos.GetByName(ctx, strings.TrimSpace(name))
		if err != nil {
			return err
		}
		repositories = append(repositories, r.ID)
	}
	plain, token, err := env.people.CreateToken(ctx, p.ID, pos[1], scope, ttl, repositories)
	if err != nil {
		return err
	}
	expiry := "never expires"
	if token.ExpiresAt != nil {
		expiry = "expires " + token.ExpiresAt.Format("2006-01-02")
	}
	fmt.Fprintf(env.out, "Created %s token %q for %s (%s).\nToken: %s\n", scope, token.Name, p.Username, expiry, plain)
	fmt.Fprintf(env.out, "Use it as the password for Git over HTTP, with %s as the username.\n", p.Username)
	return nil
}

func adminTokenList(ctx context.Context, env *adminEnv, args []string) error {
	pos, err := parseArgs(flag.NewFlagSet("token list", flag.ContinueOnError), args, 1, "gitman admin token list <username>")
	if err != nil {
		return err
	}
	p, err := personByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	tokens, err := env.people.ListTokens(ctx, p.ID)
	if err != nil {
		return err
	}
	if len(tokens) == 0 {
		fmt.Fprintf(env.out, "%s has no access tokens.\n", p.Username)
		return nil
	}
	tw := tabwriter.NewWriter(env.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSCOPE\tCREATED\tEXPIRES\tLAST USED\tREPOSITORIES")
	for _, token := range tokens {
		repos := "all"
		if !token.AllRepositories {
			repos = strings.Join(token.Repositories, ",")
		}
		lastUsed := "never"
		if token.LastUsedAt != nil {
			lastUsed = token.LastUsedAt.Format("2006-01-02 15:04")
		}
		expires := "never"
		if token.ExpiresAt != nil {
			expires = token.ExpiresAt.Format("2006-01-02")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", token.Name, token.Scope,
			token.CreatedAt.Format("2006-01-02"), expires, lastUsed, repos)
	}
	return tw.Flush()
}

func adminSessionList(ctx context.Context, env *adminEnv, args []string) error {
	if len(args) > 1 {
		return fmt.Errorf("usage: gitman admin session list [username]")
	}
	var sessions []auth.Session
	var err error
	if len(args) == 0 {
		sessions, err = env.people.ListAllSessions(ctx)
	} else {
		p, personErr := personByName(ctx, env, args[0])
		if personErr != nil {
			return personErr
		}
		sessions, err = env.people.ListSessions(ctx, p.ID)
	}
	if err != nil {
		return err
	}
	if len(sessions) == 0 {
		fmt.Fprintln(env.out, "No active sessions.")
		return nil
	}
	tw := tabwriter.NewWriter(env.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tPERSON\tSIGNED IN\tLAST SEEN\tADDRESS\tEXPIRES")
	for _, s := range sessions {
		ip := s.IP
		if ip == "" {
			ip = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", s.ID, s.Username,
			s.CreatedAt.Format("2006-01-02 15:04"), s.LastSeenAt.Format("2006-01-02 15:04"), ip, s.ExpiresAt.Format("2006-01-02 15:04"))
	}
	return tw.Flush()
}

func adminSessionRevoke(ctx context.Context, env *adminEnv, args []string) error {
	pos, err := parseArgs(flag.NewFlagSet("session revoke", flag.ContinueOnError), args, 1, "gitman admin session revoke <id>")
	if err != nil {
		return err
	}
	session, err := env.people.RevokeSession(ctx, pos[0], "")
	if errors.Is(err, postgres.ErrNotFound) {
		return fmt.Errorf("no session with ID %q", pos[0])
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(env.out, "Revoked %s's session signed in %s.\n", session.Username, session.CreatedAt.Format("2006-01-02 15:04"))
	return nil
}

func adminRepoCreate(ctx context.Context, env *adminEnv, args []string) error {
	fs := flag.NewFlagSet("repo create", flag.ContinueOnError)
	description := fs.String("description", "", "")
	branch := fs.String("default-branch", "main", "")
	pos, err := parseArgs(fs, args, 1, "gitman admin repo create [--description TEXT] [--default-branch NAME] <name>")
	if err != nil {
		return err
	}
	repo, err := env.repos.Create(ctx, pos[0], *description, *branch, "")
	if err != nil {
		if errors.Is(err, postgres.ErrAlreadyExists) {
			return fmt.Errorf("a repository named %q already exists", pos[0])
		}
		return err
	}
	fmt.Fprintf(env.out, "Created %s.\nClone: %s/%s.git\n", repo.Name, env.cfg.PublicURL, repo.Name)
	return nil
}

func adminRepoList(ctx context.Context, env *adminEnv, args []string) error {
	if _, err := parseArgs(flag.NewFlagSet("repo list", flag.ContinueOnError), args, 0, "gitman admin repo list"); err != nil {
		return err
	}
	list, err := env.repos.List(ctx)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(env.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tDEFAULT BRANCH\tSIZE\tCREATED\tDESCRIPTION")
	for _, r := range list {
		size, err := env.repos.DiskUsage(ctx, r)
		if err != nil {
			return err
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.Name, r.DefaultBranch, formatSize(size), r.CreatedAt.Format("2006-01-02"), r.Description)
	}
	return tw.Flush()
}

func adminRepoSize(ctx context.Context, env *adminEnv, args []string) error {
	pos, err := parseArgs(flag.NewFlagSet("repo size", flag.ContinueOnError), args, 1, "gitman admin repo size <name>")
	if err != nil {
		return err
	}
	repo, err := repoByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	size, err := env.repos.DiskUsage(ctx, repo)
	if err != nil {
		return err
	}
	fmt.Fprintf(env.out, "%s\t%s\n", repo.Name, formatSize(size))
	return nil
}

func adminRepoGC(ctx context.Context, env *adminEnv, args []string) error {
	pos, err := parseArgs(flag.NewFlagSet("repo gc", flag.ContinueOnError), args, 1, "gitman admin repo gc <name>")
	if err != nil {
		return err
	}
	repo, err := repoByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	result, err := env.repos.Maintain(ctx, repo.ID, "")
	if err != nil {
		return err
	}
	freed := result.BeforeBytes - result.AfterBytes
	if freed < 0 {
		freed = 0
	}
	fmt.Fprintf(env.out, "Maintained %s: freed %s, now %s.\n", repo.Name, formatSize(freed), formatSize(result.AfterBytes))
	return nil
}

func formatSize(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(1024), 0
	for n >= div*1024 && exp < 5 {
		div *= 1024
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func adminRepoDelete(ctx context.Context, env *adminEnv, args []string) error {
	fs := flag.NewFlagSet("repo delete", flag.ContinueOnError)
	confirm := fs.Bool("confirm", false, "")
	pos, err := parseArgs(fs, args, 1, "gitman admin repo delete [--confirm] <name>")
	if err != nil {
		return err
	}
	repo, err := repoByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	if !*confirm {
		return fmt.Errorf("refusing to delete %s without --confirm; this removes its Git history, runs, deployments and rules. Run `gitman admin repo delete --confirm %s`", repo.Name, repo.Name)
	}
	if err := env.repos.Delete(ctx, repo.ID, ""); err != nil {
		return err
	}
	fmt.Fprintf(env.out, "Deleted %s, with its history, runs and deployments.\n", repo.Name)
	return nil
}

// adminRepoSync rebuilds a repository's ref index from Git, for a
// repository whose files were restored or changed outside Gitman.
func adminRepoSync(ctx context.Context, env *adminEnv, args []string) error {
	pos, err := parseArgs(flag.NewFlagSet("repo sync", flag.ContinueOnError), args, 1, "gitman admin repo sync <name>")
	if err != nil {
		return err
	}
	repo, err := repoByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	n, err := env.repos.SyncRefs(ctx, repo)
	if err != nil {
		return err
	}
	fmt.Fprintf(env.out, "Synced %d branches and tags of %s.\n", n, repo.Name)
	return nil
}

func adminRepoVisibility(ctx context.Context, env *adminEnv, args []string) error {
	pos, err := parseArgs(flag.NewFlagSet("repo visibility", flag.ContinueOnError), args, 2, "gitman admin repo visibility <name> everyone|restricted")
	if err != nil {
		return err
	}
	repo, err := repoByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	visibility := reposvc.Visibility(pos[1])
	if err := env.repos.SetVisibility(ctx, repo.ID, visibility, ""); err != nil {
		return err
	}
	fmt.Fprintf(env.out, "%s is now %s.\n", repo.Name, visibility)
	return nil
}

func adminRepoDefaultBranch(ctx context.Context, env *adminEnv, args []string) error {
	pos, err := parseArgs(flag.NewFlagSet("repo default-branch", flag.ContinueOnError), args, 2, "gitman admin repo default-branch <name> <branch>")
	if err != nil {
		return err
	}
	repo, err := repoByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	if err := env.repos.SetDefaultBranch(ctx, repo, pos[1], ""); err != nil {
		return err
	}
	fmt.Fprintf(env.out, "%s's default branch is now %s.\n", repo.Name, pos[1])
	return nil
}

func adminRepoDefaultPush(ctx context.Context, env *adminEnv, args []string) error {
	fs := flag.NewFlagSet("repo default-push", flag.ContinueOnError)
	push := fs.String("push", string(reposvc.PushEveryone), "")
	pushPeople := fs.String("people", "", "")
	pos, err := parseArgs(fs, args, 1, "gitman admin repo default-push "+defaultPushUsage)
	if err != nil {
		return err
	}
	repo, err := repoByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	var people []string
	if *pushPeople != "" {
		for _, username := range strings.Split(*pushPeople, ",") {
			p, err := personByName(ctx, env, strings.TrimSpace(username))
			if err != nil {
				return err
			}
			people = append(people, p.ID)
		}
	}
	policy := reposvc.PushPolicy(*push)
	if err := env.repos.SetDefaultPush(ctx, repo.ID, policy, people, ""); err != nil {
		return err
	}
	fmt.Fprintf(env.out, "Set %s's default push policy to %s.\n", repo.Name, policy)
	return nil
}

func adminReaderAdd(ctx context.Context, env *adminEnv, args []string) error {
	pos, err := parseArgs(flag.NewFlagSet("reader add", flag.ContinueOnError), args, 2, "gitman admin reader add <repo> <username>")
	if err != nil {
		return err
	}
	repo, err := repoByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	person, err := personByName(ctx, env, pos[1])
	if err != nil {
		return err
	}
	if err := env.repos.AddReader(ctx, repo.ID, person.ID, person.Username, ""); err != nil {
		return err
	}
	fmt.Fprintf(env.out, "%s can now read %s.\n", person.Username, repo.Name)
	return nil
}

func adminReaderRemove(ctx context.Context, env *adminEnv, args []string) error {
	pos, err := parseArgs(flag.NewFlagSet("reader remove", flag.ContinueOnError), args, 2, "gitman admin reader remove <repo> <username>")
	if err != nil {
		return err
	}
	repo, err := repoByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	person, err := personByName(ctx, env, pos[1])
	if err != nil {
		return err
	}
	if err := env.repos.RemoveReader(ctx, repo.ID, person.ID, person.Username, ""); err != nil {
		return err
	}
	fmt.Fprintf(env.out, "Removed %s's read access to %s.\n", person.Username, repo.Name)
	return nil
}

func adminReaderList(ctx context.Context, env *adminEnv, args []string) error {
	pos, err := parseArgs(flag.NewFlagSet("reader list", flag.ContinueOnError), args, 1, "gitman admin reader list <repo>")
	if err != nil {
		return err
	}
	repo, err := repoByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	ids, err := env.repos.ListReaders(ctx, repo.ID)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		fmt.Fprintln(env.out, "No explicit readers.")
		return nil
	}
	for _, personID := range ids {
		person, err := env.people.GetByID(ctx, personID)
		if err != nil {
			return err
		}
		fmt.Fprintln(env.out, person.Username)
	}
	return nil
}

func adminVariableList(ctx context.Context, env *adminEnv, args []string) error {
	if _, err := parseArgs(flag.NewFlagSet("variable list", flag.ContinueOnError), args, 0, "gitman admin variable list"); err != nil {
		return err
	}
	variables, err := env.ci.Variables(ctx)
	if err != nil {
		return err
	}
	if len(variables) == 0 {
		fmt.Fprintln(env.out, "No instance variables.")
		return nil
	}
	for _, v := range variables {
		fmt.Fprintf(env.out, "%s=%s\n", v.Name, v.Value)
	}
	return nil
}

func adminVariableSet(ctx context.Context, env *adminEnv, args []string) error {
	pos, err := parseArgs(flag.NewFlagSet("variable set", flag.ContinueOnError), args, 2, "gitman admin variable set <name> <value>")
	if err != nil {
		return err
	}
	if err := env.ci.SetVariable(ctx, pos[0], pos[1], ""); err != nil {
		return err
	}
	fmt.Fprintf(env.out, "Set %s. Runs created from now on get it.\n", pos[0])
	return nil
}

func adminVariableUnset(ctx context.Context, env *adminEnv, args []string) error {
	pos, err := parseArgs(flag.NewFlagSet("variable unset", flag.ContinueOnError), args, 1, "gitman admin variable unset <name>")
	if err != nil {
		return err
	}
	if err := env.ci.DeleteVariable(ctx, pos[0], ""); err != nil {
		return err
	}
	fmt.Fprintf(env.out, "Removed %s. Runs already created keep it.\n", pos[0])
	return nil
}

// adminWorkerCleanup fails the runs of any worker that has stopped
// heartbeating, then removes the step containers and workspaces this
// host's workers left behind. A worker does both periodically on its
// own, but a worker killed outright (SIGKILL, OOM) leaves nothing behind
// to run its own cleanup, and nothing else on that host runs it either
// unless another worker process happens to share it. This lets an
// operator, or a cron job, reclaim the disk and containers on a host
// like that without needing a second worker running there: a run is
// only "no longer running" once something has failed it, so failing lost
// runs first is what lets the cleanup that follows find anything to do.
func adminWorkerCleanup(ctx context.Context, env *adminEnv, args []string) error {
	if _, err := parseArgs(flag.NewFlagSet("worker cleanup", flag.ContinueOnError), args, 0, "gitman admin worker cleanup"); err != nil {
		return err
	}
	failed, err := env.ci.FailLostRuns(ctx, ci.WorkerLostAfter)
	if err != nil {
		return err
	}
	docker, err := newDocker(ctx, env.ci, env.dockerBinary)
	if err != nil {
		return err
	}
	containers, workspaces, err := worker.RemoveLeftovers(ctx, docker, env.cfg.WorkspacesPath(), env.ci.RunningRunIDs, env.ci.RecoverStepExit, env.ci.ConfirmContainersRemoved)
	if err != nil {
		return err
	}
	fmt.Fprintf(env.out, "Failed %d runs, removed %d containers and %d workspaces.\n", failed, containers, workspaces)
	return nil
}

func adminWorkerRelease(ctx context.Context, env *adminEnv, args []string) error {
	fs := flag.NewFlagSet("worker release", flag.ContinueOnError)
	confirm := fs.Bool("confirm", false, "confirm the worker's host and containers are gone")
	runID := fs.String("run", "", "release only this run")
	pos, err := parseArgs(fs, args, 1, "gitman admin worker release --confirm [--run ID] <worker-id>")
	if err != nil {
		return err
	}
	if !*confirm {
		return fmt.Errorf("refusing without --confirm: this releases deployment targets and assumes the worker's containers are stopped")
	}
	released, err := env.ci.ReleaseLostWorker(ctx, pos[0], *runID, "")
	switch {
	case errors.Is(err, postgres.ErrNotFound):
		if *runID != "" {
			return fmt.Errorf("worker %q has no releasable run %q", pos[0], *runID)
		}
		return fmt.Errorf("no worker with ID %q", pos[0])
	case errors.Is(err, ci.ErrWorkerAlive):
		return fmt.Errorf("worker %q is still heartbeating; stop it and wait %s, or pass a worker confirmed gone", pos[0], ci.WorkerLostAfter)
	case err != nil:
		return err
	}
	fmt.Fprintf(env.out, "Released %d run(s) of worker %s. Its deployment targets are free and its containers are recorded as removed.\n", released, pos[0])
	return nil
}

func adminRuleList(ctx context.Context, env *adminEnv, args []string) error {
	pos, err := parseArgs(flag.NewFlagSet("rule list", flag.ContinueOnError), args, 1, "gitman admin rule list <repo>")
	if err != nil {
		return err
	}
	repo, err := repoByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	rules, err := env.repos.ListRules(ctx, repo.ID)
	if err != nil {
		return err
	}
	if len(rules) == 0 {
		fmt.Fprintln(env.out, "No rules: every branch and tag is unprotected, and no push runs a pipeline.")
		return nil
	}
	everyone, err := env.people.List(ctx)
	if err != nil {
		return err
	}
	usernames := make(map[string]string, len(everyone))
	for _, p := range everyone {
		usernames[p.ID] = p.Username
	}
	tw := tabwriter.NewWriter(env.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "KIND\tPATTERN\tPUSH\tALLOWS")
	for _, r := range rules {
		push := string(r.PushPolicy)
		if r.PushPolicy == reposvc.PushPeople {
			listed := make([]string, len(r.PushPeople))
			for i, personID := range r.PushPeople {
				listed[i] = usernames[personID]
			}
			push = "people: " + strings.Join(listed, ", ")
		}
		var allows []string
		for _, flag := range []struct {
			on   bool
			name string
		}{{r.AllowForce, "force"}, {r.AllowDelete, "delete"}, {r.RunOnPush, "run"}, {r.AllowDocker, "docker"}, {r.AllowSecrets, "secrets"}, {r.AllowDeploy, "deploy"}} {
			if flag.on {
				allows = append(allows, flag.name)
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.Kind, r.Pattern, push, strings.Join(allows, " "))
	}
	return tw.Flush()
}

func parseKind(s string) (git.Kind, error) {
	switch git.Kind(s) {
	case git.KindBranch, git.KindTag:
		return git.Kind(s), nil
	}
	return "", fmt.Errorf("kind must be branch or tag, got %q", s)
}

func adminRuleSet(ctx context.Context, env *adminEnv, args []string) error {
	fs := flag.NewFlagSet("rule set", flag.ContinueOnError)
	replace := fs.Bool("replace", false, "")
	push := fs.String("push", string(reposvc.PushEveryone), "")
	pushPeople := fs.String("people", "", "")
	force := fs.Bool("force", false, "")
	del := fs.Bool("delete", false, "")
	runOnPush := fs.Bool("run", false, "")
	docker := fs.Bool("docker", false, "")
	secrets := fs.Bool("secrets", false, "")
	deploy := fs.Bool("deploy", false, "")
	pos, err := parseArgs(fs, args, 3, "gitman admin rule set "+ruleSetUsage)
	if err != nil {
		return err
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	repo, err := repoByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	kind, err := parseKind(pos[1])
	if err != nil {
		return err
	}
	rules, err := env.repos.ListRules(ctx, repo.ID)
	if err != nil {
		return err
	}
	rule := reposvc.Rule{Kind: kind, Pattern: pos[2], PushPolicy: reposvc.PushEveryone}
	existing := false
	for _, candidate := range rules {
		if candidate.Kind == kind && candidate.Pattern == pos[2] {
			rule = candidate
			existing = true
			break
		}
	}
	// Set is an edit by default: only the flags given change, so adding
	// --run or --docker cannot silently reopen pushes or revoke other
	// capabilities. Use --replace to reset the whole rule.
	if *replace || !existing {
		rule.Kind, rule.Pattern = kind, pos[2]
		rule.PushPolicy = reposvc.PushPolicy(*push)
		rule.PushPeople = nil
		rule.AllowForce, rule.AllowDelete = *force, *del
		rule.RunOnPush, rule.AllowDocker = *runOnPush, *docker
		rule.AllowSecrets, rule.AllowDeploy = *secrets, *deploy
	} else {
		if set["push"] {
			rule.PushPolicy = reposvc.PushPolicy(*push)
		}
		if set["force"] {
			rule.AllowForce = *force
		}
		if set["delete"] {
			rule.AllowDelete = *del
		}
		if set["run"] {
			rule.RunOnPush = *runOnPush
		}
		if set["docker"] {
			rule.AllowDocker = *docker
		}
		if set["secrets"] {
			rule.AllowSecrets = *secrets
		}
		if set["deploy"] {
			rule.AllowDeploy = *deploy
		}
	}
	if set["people"] || !existing || *replace {
		rule.PushPeople = nil
		if *pushPeople != "" {
			for _, username := range strings.Split(*pushPeople, ",") {
				p, err := personByName(ctx, env, strings.TrimSpace(username))
				if err != nil {
					return err
				}
				rule.PushPeople = append(rule.PushPeople, p.ID)
			}
		}
	}
	if rule.PushPolicy != reposvc.PushPeople {
		// Silently dropping the names would make --people look applied.
		if *pushPeople != "" {
			return fmt.Errorf("--people applies only with --push people; add --push people")
		}
		rule.PushPeople = nil
	}
	if err := env.repos.SaveRule(ctx, repo.ID, rule, ""); err != nil {
		return err
	}
	fmt.Fprintf(env.out, "Saved the rule for %s %q on %s.\n", kind, rule.Pattern, repo.Name)
	return adminRuleList(ctx, env, []string{repo.Name})
}

func adminRuleDelete(ctx context.Context, env *adminEnv, args []string) error {
	pos, err := parseArgs(flag.NewFlagSet("rule delete", flag.ContinueOnError), args, 3, "gitman admin rule delete <repo> branch|tag <pattern>")
	if err != nil {
		return err
	}
	repo, err := repoByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	kind, err := parseKind(pos[1])
	if err != nil {
		return err
	}
	if err := env.repos.DeleteRule(ctx, repo.ID, kind, pos[2], ""); err != nil {
		if errors.Is(err, postgres.ErrNotFound) {
			return fmt.Errorf("%s has no rule for %s %q", repo.Name, kind, pos[2])
		}
		return err
	}
	fmt.Fprintf(env.out, "Deleted the rule for %s %q on %s.\n", kind, pos[2], repo.Name)
	return nil
}

func adminRunCancel(ctx context.Context, env *adminEnv, args []string) error {
	pos, err := parseArgs(flag.NewFlagSet("run cancel", flag.ContinueOnError), args, 2, "gitman admin run cancel <repo> <number>")
	if err != nil {
		return err
	}
	repo, err := repoByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	number, err := strconv.ParseInt(strings.TrimPrefix(pos[1], "#"), 10, 64)
	if err != nil || number < 1 {
		return fmt.Errorf("run number must be a positive integer, got %q", pos[1])
	}
	switch err := env.ci.Cancel(ctx, repo.ID, number, ""); {
	case errors.Is(err, postgres.ErrNotFound):
		return fmt.Errorf("%s has no run #%d", repo.Name, number)
	case errors.Is(err, ci.ErrRunFinished):
		return fmt.Errorf("run #%d of %s has already finished", number, repo.Name)
	case err != nil:
		return err
	}
	fmt.Fprintf(env.out, "Cancelled run #%d of %s. A running run stops at its worker's next check, within seconds.\n", number, repo.Name)
	return nil
}

func adminPersonRevokeAll(ctx context.Context, env *adminEnv, args []string) error {
	pos, err := parseArgs(flag.NewFlagSet("person revoke-all", flag.ContinueOnError), args, 1, "gitman admin person revoke-all <username>")
	if err != nil {
		return err
	}
	p, err := personByName(ctx, env, pos[0])
	if err != nil {
		return err
	}
	if err := env.people.RevokeAll(ctx, p.ID, ""); err != nil {
		return err
	}
	fmt.Fprintf(env.out, "Revoked all sessions and access tokens for %s.\n", p.Username)
	return nil
}

func adminOperationList(ctx context.Context, env *adminEnv, args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("usage: gitman admin operation list")
	}
	ops, err := env.repos.PendingOperations(ctx)
	if err != nil {
		return err
	}
	for _, op := range ops {
		fmt.Fprintf(env.out, "%s\t%s\t%s\t%s\n", op.ID, op.Kind, op.RepoID, op.Error)
	}
	return nil
}

func adminOperationRecover(ctx context.Context, env *adminEnv, args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("usage: gitman admin operation recover")
	}
	return push.NewRefs(env.db, env.people, env.repos, env.ci).Recover(ctx)
}

func adminOperationAbandon(ctx context.Context, env *adminEnv, args []string) error {
	fs := flag.NewFlagSet("operation abandon", flag.ContinueOnError)
	reason := fs.String("reason", "", "")
	pos, err := parseArgs(fs, args, 1, "gitman admin operation abandon --reason TEXT <id>")
	if err != nil {
		return err
	}
	op, err := env.repos.AbandonOperation(ctx, pos[0], "", *reason)
	switch {
	case errors.Is(err, postgres.ErrNotFound):
		return fmt.Errorf("no pending operation with ID %q", pos[0])
	case errors.Is(err, reposvc.ErrOperationNotFailed):
		return fmt.Errorf("operation %s has not failed recovery yet; run recovery first", pos[0])
	case errors.Is(err, reposvc.ErrOperationApplied):
		return fmt.Errorf("operation %s already applied its Git change; run recovery instead of abandoning it", pos[0])
	case err != nil:
		return err
	}
	fmt.Fprintf(env.out, "Abandoned %s operation %s on repository %s. Git and database rows were left for inspection.\n", op.Kind, op.ID, op.RepoID)
	return nil
}

func adminMaintenanceEnable(ctx context.Context, env *adminEnv, args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("usage: gitman admin maintenance enable")
	}
	return env.db.SetMaintenance(ctx, true)
}

func adminMaintenanceDisable(ctx context.Context, env *adminEnv, args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("usage: gitman admin maintenance disable")
	}
	return env.db.SetMaintenance(ctx, false)
}

func adminMaintenanceStatus(ctx context.Context, env *adminEnv, args []string) error {
	fs := flag.NewFlagSet("maintenance status", flag.ContinueOnError)
	requireReady := fs.Bool("require-ready", false, "")
	if _, err := parseArgs(fs, args, 0, "gitman admin maintenance status [--require-ready]"); err != nil {
		return err
	}
	paused, err := env.db.Maintenance(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(env.out, "maintenance=%t\n", paused)
	readyErr := env.db.BackupReady(ctx)
	if readyErr == nil {
		fmt.Fprintln(env.out, "backup_ready=true")
		return nil
	}
	fmt.Fprintf(env.out, "backup_ready=false (%v)\n", readyErr)
	if *requireReady {
		return readyErr
	}
	return nil
}
