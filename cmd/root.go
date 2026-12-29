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

	// orgOverride is the organisation id resolved from --org, empty when the
	// flag was not used. It is per-invocation only and never written to config.
	orgOverride string
}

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
		Long: "tabstack is a CLI for the Tabstack AI API: web research with cited " +
			"sources, structured extraction and generation from any URL, and " +
			"browser automation.\n\n" +
			"AI agents: run `tabstack agent-guide` for when to use each command, " +
			"output shapes, and exit codes.",
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       version,
		// Build the shared app context before any subcommand runs. We skip the
		// product client for commands that do not need one (auth, keys, schema,
		// help, version) by checking an annotation, so `auth login` works before
		// any credential exists.
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Annotations["skipClient"] == "true" {
				return setupRendererOnly()
			}
			return setupApp()
		},
	}

	pf := root.PersistentFlags()
	pf.StringVar(&flagAPIKey, "api-key", "", "API key (overrides env and stored keys)")
	pf.StringVar(&flagAPIKey, "key", "", "alias for --api-key")
	pf.StringVar(&flagBaseURL, "base-url", "", "product API base URL")
	pf.StringVar(&flagAuthURL, "auth-url", "", "auth and management host URL")
	pf.StringVar(&flagOrg, "org", "", "act as this organisation for one command (id, name, or unique prefix)")
	pf.StringVarP(&flagOutput, "output", "o", "", "output format: pretty|json (default: pretty on a TTY, json when piped)")
	pf.BoolVar(&flagNoColor, "no-color", false, "disable coloured output")
	pf.DurationVar(&flagTimeout, "timeout", 0, "timeout per request attempt for non-streaming calls (e.g. 30s); retries each get their own")
	pf.BoolVar(&flagDebug, "debug", false, "print request id, timing, and rate-limit headers to stderr for each API call")
	pf.IntVar(&flagRetries, "max-retries", client.DefaultMaxRetries, "retries for a rate-limited call (429, or 503 with Retry-After), honouring the server's wait; 0 disables")
	// --key is the documented short form in the credential precedence; keep the
	// help output to one entry rather than two that mean the same thing.
	_ = pf.MarkHidden("key")

	root.AddCommand(
		newAgentCmd(),
		newExtractCmd(),
		newGenerateCmd(),
		newSchemaCmd(),
		newAuthCmd(),
		newKeysCmd(),
		newConfigCmd(),
		newAgentGuideCmd(),
	)

	return root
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
func setupApp() error {
	base, err := setupBase()
	if err != nil {
		return err
	}

	if flagOrg != "" {
		id, err := resolveOrgLocal(base.cfg, flagOrg)
		if err != nil {
			return withCode(2, err)
		}
		base.orgOverride = id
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
func setupRendererOnly() error {
	base, err := setupBase()
	if err != nil {
		return err
	}
	rootApp = base
	return nil
}

// setupBase does the work common to both setups: renderer, credential store,
// and config load.
func setupBase() (*app, error) {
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

	return &app{store: store, cfg: cfg, renderer: renderer}, nil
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
