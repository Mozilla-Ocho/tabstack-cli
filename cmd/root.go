package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"

	"github.com/Mozilla-Ocho/tabstack-cli/internal/client"
	"github.com/Mozilla-Ocho/tabstack-cli/internal/config"
	"github.com/Mozilla-Ocho/tabstack-cli/internal/console"
	"github.com/Mozilla-Ocho/tabstack-cli/internal/ui"
)

// version is overridable at build time with -ldflags "-X ...cmd.version=...".
var version = "dev"

// Version returns the build version stamped into the binary. main uses it to
// hand the version to fang, which renders it in styled help and --version.
func Version() string { return version }

// app is the shared context every subcommand leans on. It is populated once in
// the root command's PersistentPreRunE, so leaf commands never re-resolve
// config or rebuild the client. This is the small bit of glue that keeps each
// command file focused on just its own request.
type app struct {
	store    config.CredentialStore
	cfg      *config.Config
	key      config.KeyResolution
	client   *client.Client
	renderer ui.Renderer

	// orgOverride is the organisation id resolved from --org, or from a
	// project file's active_org. Per-invocation only, never written to config.
	orgOverride string

	// project is the discovered .tabstack.toml, nil when there is none.
	project *config.ProjectConfig
}

// defaultTimeout bounds non-streaming calls so a wedged request eventually
// fails instead of hanging forever. It is deliberately generous: extract and
// generate against a heavy page are legitimately slow. Streaming calls are
// never bounded by it (see client.WithTimeout), and `--timeout 0` disables it.
const defaultTimeout = 120 * time.Second

// persistent flag values, bound on the root command.
var (
	flagAPIKey  string
	flagBaseURL string
	flagAuthURL string
	flagOrg     string
	flagOutput  string
	flagNoColor bool
	flagTimeout time.Duration
	flagDebug   bool
	flagRetries int
)

// rootApp holds the constructed context for the current invocation.
var rootApp *app

// uiRenderer is a local alias so the auth and keys commands can take a renderer
// without every helper signature reaching for the ui package.
type uiRenderer = ui.Renderer

// NewRootCmd builds the root command tree. main.go calls Execute on it.
func NewRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "tabstack",
		Short: "Command-line client for the Tabstack AI API",
		Long: "tabstack is a CLI for the Tabstack AI API: web research with cited\n" +
			"sources, structured extraction and generation from any URL, and browser\n" +
			"automation.\n" +
			"\n" +
			"New here? Run `tabstack auth login` first. AI agents: run\n" +
			"`tabstack agent-guide` for when to use each command, output shapes, and\n" +
			"exit codes.\n" +
			"\n" +
			"CREDENTIALS\n" +
			"  Two, never interchangeable. A session (`auth login`) is user scoped and\n" +
			"  goes only to the console; an API key (`keys create`) is organisation\n" +
			"  scoped and is what product commands send. A key is resolved from, in\n" +
			"  order: --api-key, TABSTACK_API_KEY, the --org override's stored key,\n" +
			"  then the active organisation's.\n" +
			"\n" +
			"ENVIRONMENT\n" +
			"  TABSTACK_API_KEY       API key for product calls; overrides stored keys\n" +
			"  TABSTACK_BASE_URL      product API host (default https://api.tabstack.ai/v1)\n" +
			"  TABSTACK_AUTH_URL      auth and management host (default https://console.tabstack.ai)\n" +
			"  TABSTACK_OAUTH_SCOPES  override the scopes requested at login\n" +
			"  NO_COLOR               disable coloured output, same as --no-color\n" +
			"  XDG_CONFIG_HOME        where config.toml and pulled schemas live\n" +
			"\n" +
			"EXIT CODES\n" +
			"  0  success\n" +
			"  1  runtime or network error\n" +
			"  2  usage error, bad input, or missing configuration\n" +
			"  3  the API rejected the request, or a streamed task failed\n" +
			"\n" +
			"OUTPUT\n" +
			"  Pretty on a terminal, JSON when piped, so `tabstack ... | jq` needs no\n" +
			"  flag. Force it with --output. Streaming commands emit NDJSON, one event\n" +
			"  per line. Results go to stdout; progress, prompts, and warnings go to\n" +
			"  stderr.\n" +
			"\n" +
			"HELP AND SUPPORT\n" +
			"  Docs          " + DocsURL + "\n" +
			"  Source        " + RepoURL + "\n" +
			"  Report a bug  " + IssuesURL + "/new\n" +
			"  Man page      tabstack man\n" +
			"  Completion    tabstack completion <bash|zsh|fish|powershell>",
		Example:       "  # Sign in once, then check it works\n  tabstack auth login\n  tabstack extract markdown https://example.com\n\n  # Extract structured data using a schema from the public library\n  tabstack schema pull job-posting\n  tabstack extract json https://example.com/jobs/1 --schema-name job-posting\n\n  # Output is JSON automatically when piped, so jq just works\n  tabstack extract markdown https://example.com | jq -r .content",
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       version,
		// Build the shared app context before any subcommand runs. We skip the
		// product client for commands that do not need one (auth, keys, schema,
		// help, version) by checking an annotation, so `auth login` works before
		// any credential exists.
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Annotations["skipClient"] == "true" || isToolingCmd(cmd) {
				return setupRendererOnly(cmd)
			}
			return setupApp(cmd)
		},
	}

	// Only the two flags every command genuinely uses live on the root. The
	// rest are registered per subtree by the addXFlags helpers below, so help
	// for `schema list` or `config show` stops advertising --api-key and
	// --timeout, which those commands never read. See addProductFlags.
	pf := root.PersistentFlags()
	pf.StringVarP(&flagOutput, "output", "o", "", "output format: pretty|json (default: pretty on a TTY, json when piped)")
	pf.BoolVar(&flagNoColor, "no-color", false, "disable coloured output")
	// --debug stays global even though only product-host calls are instrumented.
	// Cobra decides whether a flag consumes the next argument while it is still
	// looking for the subcommand, and it can only do that for flags it already
	// knows. Registering this boolean per subtree made `tabstack --debug extract
	// markdown URL` swallow "extract" as the flag's value and fail with
	// "Unknown command markdown". Valued flags such as --base-url survive that
	// position by luck; booleans cannot.
	pf.BoolVar(&flagDebug, "debug", false, "print request id, timing, and rate-limit headers to stderr for each API call")
	_ = root.RegisterFlagCompletionFunc("output", fixedCompletions("pretty", "json"))

	agent, extract, generate := newAgentCmd(), newExtractCmd(), newGenerateCmd()
	auth, keys, cfgCmd := newAuthCmd(), newKeysCmd(), newConfigCmd()

	// Product-host commands: they build a client, so they need a credential, a
	// base URL, a timeout, and can be traced. --org selects which stored key
	// goes out, which only means anything when a key is being sent.
	for _, c := range []*cobra.Command{agent, extract, generate} {
		addProductFlags(c)
		addOrgFlag(c)
	}

	// Auth-host commands talk to the console, so they take --auth-url. keys
	// also takes --org (`keys create --org acme`); under auth only login reads
	// it, so it is registered there rather than on the whole group.
	addAuthHostFlag(auth)
	addAuthHostFlag(keys)
	addOrgFlag(keys)

	// config show prints both hosts as they would resolve, so it accepts both
	// overrides to preview them. It sends nothing anywhere.
	addBaseURLFlag(cfgCmd)
	addAuthHostFlag(cfgCmd)

	// schema is deliberately absent: it talks only to raw.githubusercontent.com
	// and the local store, so none of these apply to it.
	root.AddCommand(agent, extract, generate, newSchemaCmd(), auth, keys, cfgCmd, newAgentGuideCmd())

	// Exit codes are documented public behaviour, so every usage error has to
	// carry code 2 on the error itself rather than being recognised from its
	// text later. Three routes produce one:
	//
	//   - positional arity, handled by the *ArgsNamed validators per command;
	//   - a stray argument to a grouping command, wired up here;
	//   - flag parsing, which Cobra funnels through FlagErrorFunc.
	//
	// FlagErrorFunc is inherited by the whole tree from the root, so one
	// registration covers unknown flags, unknown shorthands, and values that
	// fail to parse for their type.
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return withCode(2, err)
	})
	applyGroupBehaviour(root)

	return root
}

// addProductFlags registers the flags that only mean something when a command
// builds a product-API client.
func addProductFlags(cmd *cobra.Command) {
	pf := cmd.PersistentFlags()
	// The warning is on the flag, not only in the README: the person about to
	// paste a key into a CI script is looking at --help, not the docs.
	pf.StringVar(&flagAPIKey, "api-key", "", "key for the product API; overrides env and stored keys. Visible in shell history and ps, so prefer TABSTACK_API_KEY in CI")
	pf.StringVar(&flagAPIKey, "key", "", "alias for --api-key")
	pf.DurationVar(&flagTimeout, "timeout", defaultTimeout, "timeout per request attempt for non-streaming calls; retries each get their own; 0 disables (e.g. 30s)")
	pf.IntVar(&flagRetries, "max-retries", client.DefaultMaxRetries, "retries for a rate-limited call (429, or 503 with Retry-After), honouring the server's wait; 0 disables")
	// --key is the documented short form in the credential precedence; keep the
	// help output to one entry rather than two that mean the same thing.
	_ = pf.MarkHidden("key")
	addBaseURLFlag(cmd)
}

// addBaseURLFlag registers --base-url on its own, for config show, which
// displays the resolved product host without ever calling it.
func addBaseURLFlag(cmd *cobra.Command) {
	cmd.PersistentFlags().StringVar(&flagBaseURL, "base-url", "", "product API base URL")
}

// addAuthHostFlag registers --auth-url for commands that reach the console.
func addAuthHostFlag(cmd *cobra.Command) {
	cmd.PersistentFlags().StringVar(&flagAuthURL, "auth-url", "", "auth and management host URL")
}

// addOrgFlag registers the one-shot organisation override.
func addOrgFlag(cmd *cobra.Command) {
	cmd.PersistentFlags().StringVar(&flagOrg, "org", "", "act as this organisation for one command (id, name, or unique prefix)")
	_ = cmd.RegisterFlagCompletionFunc("org", completeOrgs)
}

// resolveMode decides the output mode. An explicit --output wins; otherwise we
// default to pretty when stdout is a terminal and json when it is piped, so
// `tabstack ... | jq` just works without a flag.
func resolveMode() (ui.OutputMode, error) {
	switch flagOutput {
	case "json":
		return ui.ModeJSON, nil
	case "pretty":
		return ui.ModePretty, nil
	case "":
		if isatty.IsTerminal(os.Stdout.Fd()) {
			return ui.ModePretty, nil
		}
		return ui.ModeJSON, nil
	default:
		return "", fmt.Errorf("invalid output format %q: must be one of: pretty, json", flagOutput)
	}
}

// JSONOutput reports whether this invocation resolved to JSON output. main uses
// it to print a failed command's error as a JSON object on stderr instead of
// fang's styled block, so agents get the documented {"error": ...} shape. It
// only reads the --output value (an invalid value counts as not JSON), so it is
// safe after any failure; after a flag-parsing error it sees -o only if pflag
// reached it before the failing flag, else it falls back to TTY detection.
func JSONOutput() bool {
	mode, err := resolveMode()
	return err == nil && mode == ui.ModeJSON
}

// PrintJSONError writes err to w as the JSON error object.
func PrintJSONError(w io.Writer, err error) {
	ui.Renderer{Err: w, Mode: ui.ModeJSON}.PrintError(err)
}

// newRenderer constructs the renderer from the resolved flags.
func newRenderer() (ui.Renderer, error) {
	mode, err := resolveMode()
	if err != nil {
		return ui.Renderer{}, err
	}
	return ui.Renderer{
		Out:    os.Stdout,
		Err:    os.Stderr,
		Mode:   mode,
		Styles: ui.NewStyles(flagNoColor),
	}, nil
}

// setupApp loads config, resolves the product credential, and builds the client.
// It is the pre-run for every command that talks to the product API.
func setupApp(cmd *cobra.Command) error {
	base, err := setupBase(cmd)
	if err != nil {
		return err
	}

	// --org wins and fails hard when it does not resolve. A project file's
	// active_org is the next rung down, above the user's own active
	// organisation. It is a selector, not a credential, so a repository can say
	// which of *your* organisations it works against. Because it arrives by git
	// clone rather than by the user's choice, it never outranks an explicit key
	// (--api-key or TABSTACK_API_KEY, the documented CI setup), and an org the
	// user does not hold is a warning, not a failure of every command.
	if flagOrg != "" {
		id, err := resolveOrgLocal(base.cfg, flagOrg)
		if err != nil {
			return withCode(2, fmt.Errorf("organisation %q, selected by --org: %w", flagOrg, err))
		}
		base.orgOverride = id
	} else if p := base.project; p != nil && p.ActiveOrg != "" && flagAPIKey == "" && os.Getenv(config.EnvAPIKey) == "" {
		id, err := resolveOrgLocal(base.cfg, p.ActiveOrg)
		if err != nil {
			printProjectOrgWarning(base.renderer, p.ActiveOrg, p.Path, err)
		} else {
			base.orgOverride = id
		}
	}

	res, err := base.cfg.ResolveAPIKey(config.KeyRequest{Flag: flagAPIKey, OrgOverride: base.orgOverride})
	if err != nil {
		// A missing or unusable credential is a configuration error, not a
		// transient one: exit 2 so agents treat it as non-retryable rather than
		// retrying with backoff (exit 1).
		if errors.Is(err, config.ErrNoAPIKey) {
			return withCode(2, fmt.Errorf("no API key found. Run `tabstack auth login`, or set %s, or pass --api-key", config.EnvAPIKey))
		}
		return withCode(2, err)
	}
	base.key = res

	base.client = client.New(res.APIKey, base.cfg.ResolveBaseURL(flagBaseURL), productClientOpts(base.renderer)...)

	// When --org is in play, say which organisation we are acting as. It goes to
	// stderr so it shows up in logs and terminals without contaminating piped
	// stdout.
	if base.orgOverride != "" {
		printActingOrg(base.renderer, base.orgOverride, base.cfg.OrgName(base.orgOverride))
	}

	rootApp = base
	return nil
}

// printProjectOrgWarning says a project file's active_org was ignored because
// it does not match a stored organisation: a line in pretty mode, a JSON object
// in JSON mode.
func printProjectOrgWarning(r ui.Renderer, selector, path string, err error) {
	msg := fmt.Sprintf("ignoring active_org %q from %s: %v", selector, path, err)
	if r.Mode == ui.ModeJSON {
		line, _ := json.Marshal(map[string]string{"warning": msg})
		fmt.Fprintln(r.Err, string(line))
		return
	}
	fmt.Fprintln(r.Err, "warning: "+msg)
}

// printActingOrg notes the --org override on stderr: a line in pretty mode, a
// JSON object in JSON mode, so every stderr line under JSON output parses.
func printActingOrg(r ui.Renderer, id, name string) {
	if r.Mode == ui.ModeJSON {
		line, _ := json.Marshal(map[string]map[string]string{"acting_org": {"id": id, "name": name}})
		fmt.Fprintln(r.Err, string(line))
		return
	}
	fmt.Fprintf(r.Err, "acting as organisation %s (%s)\n", name, id)
}

// productClientOpts turns the persistent flags into product client options. It
// is shared by every command that builds a product client, so
// timeout, retry, deprecation warnings, and debug behave the same everywhere.
func productClientOpts(r ui.Renderer) []client.Option {
	opts := []client.Option{
		client.WithRetry(flagRetries, client.DefaultMaxRetryWait),
		client.WithRetryNotify(retrySink(r)),
		client.WithDeprecationNotify(deprecationSink(r)),
	}
	if flagTimeout > 0 {
		opts = append(opts, client.WithTimeout(flagTimeout))
	}
	if flagDebug {
		opts = append(opts, client.WithDebug(debugSink(r, nil)))
	}
	return opts
}

// setupRendererOnly builds the renderer and loads config for commands that do
// not need a product client (auth, keys, schema). No credential is required, so
// these still work on a fresh install.
func setupRendererOnly(cmd *cobra.Command) error {
	base, err := setupBase(cmd)
	if err != nil {
		return err
	}
	rootApp = base
	return nil
}

// setupBase does the work common to both setups: renderer, credential store,
// and config load.
func setupBase(cmd *cobra.Command) (*app, error) {
	// Project config first: it can set --output, so it has to land before the
	// renderer reads that flag. Tooling commands (completion, man) skip it, so a
	// broken .tabstack.toml in the working tree cannot break tab completion.
	var project *config.ProjectConfig
	if !isToolingCmd(cmd) {
		var err error
		if project, err = loadProjectConfig(); err != nil {
			return nil, err
		}
		if err := applyProjectConfig(cmd, project); err != nil {
			return nil, err
		}
	}

	renderer, err := newRenderer()
	if err != nil {
		return nil, withCode(2, err)
	}

	store, err := newStore()
	if err != nil {
		return nil, fmt.Errorf("locate configuration: %w", err)
	}
	cfg, err := store.Load()
	if err != nil {
		return nil, fmt.Errorf("load configuration: %w", err)
	}

	return &app{store: store, cfg: cfg, renderer: renderer, project: project}, nil
}

// newStore builds the credential store. It is a package var so tests can point
// the whole command tree at a temporary config file.
var newStore = func() (config.CredentialStore, error) {
	return config.NewFileStore()
}

// consoleClient builds a client for the auth host with the current session
// attached. Every command that talks to /cli/* goes through this so the session
// is refreshed and persisted in one place.
func consoleClient() (*console.Client, *console.SessionManager) {
	c := console.New(rootApp.cfg.ResolveAuthURL(flagAuthURL))
	sm := c.AttachSession(rootApp.store, rootApp.cfg)
	return c, sm
}

// requireSession returns a console client only when a session is stored, so
// commands can fail with the login hint before making a request.
func requireSession() (*console.Client, *console.SessionManager, error) {
	if rootApp.cfg.Session == nil || rootApp.cfg.Session.AccessToken == "" {
		return nil, nil, withCode(2, errors.New("not signed in. Run: tabstack auth login"))
	}
	c, sm := consoleClient()
	return c, sm, nil
}

// isToolingCmd reports commands that cobra or fang add, not this package:
// `completion <shell>`, `man`, and the hidden __complete requests behind tab
// completion. None of them call the product API, and all of them must work on
// a fresh install with no key, so they skip the client the same way skipClient
// commands do. They carry no annotation because their constructors are not ours.
func isToolingCmd(cmd *cobra.Command) bool {
	switch cmd.Name() {
	case cobra.ShellCompRequestCmd, cobra.ShellCompNoDescRequestCmd:
		return true
	}
	for c := cmd; c != nil && c.HasParent(); c = c.Parent() {
		if !c.Parent().HasParent() && (c.Name() == "completion" || c.Name() == "man") {
			return true
		}
	}
	return false
}
