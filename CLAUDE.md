# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Overview

`tabstack` is a Go CLI client for the Tabstack AI API: browser automation, web research, and structured extraction/generation from any URL. It is a hand-written HTTP client (no generated code) wrapped in a Cobra command tree.

## Commands

```bash
make build       # build into ./bin/tabstack (version stamped from `git describe`)
make install     # install into $GOPATH/bin (make install-local for /usr/local/bin, no Go PATH needed)
make run ARGS="extract markdown --url ..."
make lint        # gofmt -w . then go vet ./... then scripts/lint-copy.sh
make lint-copy   # copy lint alone (em dashes, banned terms)
make test        # go test ./...
make smoke       # live API smoke test (needs a key; SKIP_AGENT=1 skips the costly calls)
make snapshot    # goreleaser local release build, no publish
make help        # list all targets
```

Single test: `go test ./cmd -run TestResolveSchemaArg -v` (packages are `./cmd`, `./cmd/tabstack`, `./internal/...`, `./scripts`). CI runs `go test -race ./...`, so reproduce race failures with `-race`.

Version is injected via `-ldflags -X .../cmd.version=$(VERSION)`; `VERSION` comes from `git describe --tags --always --dirty`, falling back to `dev`. Releases are goreleaser on a `v*` tag (`.goreleaser.yaml`, `.github/workflows/release.yml`).

Tests live alongside each package (`*_test.go`); GitHub Actions (`.github/workflows/ci.yml`) runs gofmt/vet/build/`test -race`/copy-lint on push and PRs, copy lint last so a stray em dash cannot mask a real correctness failure. `client.WithHTTPClient` injects a mock `*http.Client` for tests; no unit test makes a live call. `scripts/smoke-test.sh` (`make smoke`) exercises every command against the live API.

## Architecture

Three layers, each in its own package:

- **`cmd/tabstack/main.go`**: entry point; builds the root command and runs it through `fang.Execute` (charmbracelet/fang), which renders styled help, errors, version output, and adds `completion`/`man` subcommands. fang prints errors itself and returns them, so main keeps owning the exit-code mapping: it checks for any error implementing `Code() int` (the `coded` interface) and exits with that code, else maps cobra usage errors to 2, else 1. Version is handed to fang via `cmd.Version()` (stamped by `-ldflags`). (Lives in its own dir so `go install .../cmd/tabstack` produces a `tabstack` binary.)
- **`cmd/`**: Cobra command tree, one file per endpoint group (`agent`, `extract`, `generate`, `schema`, `auth`, `keys`). Each leaf command only builds its request and calls the client. The auth flow is split across `auth.go` (status/logout/sessions), `login.go` (the OAuth flow and loopback callback), `switch.go` (org switching), `keysetup.go` (the shared key-setup prompt), and `orgs.go` (org selector resolution).
- **`internal/client/`**: the HTTP client and per-endpoint request/response types for the **product** host. Sends the org-scoped API key, never the session.
- **`internal/console/`**: the client for the **auth and management** host (`console.tabstack.ai`): `/oauth/*` (PKCE authorize URL, code exchange, refresh) and `/cli/*` (me, organizations, api_keys, sessions, logout). Sends the user-scoped session token, never an API key. Split by host on purpose so the wrong credential cannot reach the wrong endpoint.
- **`internal/schemas/`**: fetches the public `tabstack-schemas` GitHub repo and manages the local schema store (`schema pull`/`schema list`). Kept separate from `client`: it talks to `raw.githubusercontent.com` unauthenticated, so it must never see the API bearer token. Mirrors `client`'s injectable-`http.Client` pattern (`schemas.WithHTTPClient`) for tests.
- **`internal/config/`**: credential and base-URL resolution. Also resolves `SchemasDir()` (the default `schema pull` destination, alongside the config file under the tabstack config home).
- **`internal/ui/`**: output rendering (pretty vs JSON), styles, spinner.

### Shared app context

Only `--output`, `--no-color`, and `--debug` are root persistent flags (`--debug` for the parsing reason below). The credential and endpoint flags are registered per subtree by `addProductFlags`/`addBaseURLFlag`/`addAuthHostFlag`/`addOrgFlag` (`cmd/root.go`), so help for `schema list` or `config show` no longer advertises `--api-key` and `--timeout`, which those commands never read. The split follows actual use: product-host commands (`agent`, `extract`, `generate`) take the credential, base URL, timeout, retry, and org flags; `auth` and `keys` take `--auth-url`, with `--org` on `keys` and on `auth login` only; `config` takes both URL flags because `config show` displays them; `schema` takes none. Passing a flag to a command that does not read it is now an "unknown flag" error rather than a silent no-op. `TestFlagPlacement` pins the whole matrix. `--debug` is a deliberate exception and stays on the root: cobra decides whether a flag consumes the next argument while still scanning for the subcommand, using only the flags it knows there, so a **boolean** registered per subtree makes `tabstack --debug extract markdown URL` swallow `extract` and fail with "Unknown command markdown". Valued flags survive that position by luck. `TestGlobalBooleanFlagsParseBeforeSubcommand` guards it.

`cmd/root.go` defines `app{store, cfg, key, client, renderer, orgOverride}` and stores it in the package-global `rootApp`. The root command's `PersistentPreRunE` populates it **once** before any subcommand runs, so leaf commands never re-resolve config or rebuild the client. Commands tagged with the `skipClient` annotation (all of `auth`, `keys`, and `schema`) get a config-and-renderer setup with no product client, so they work before an API key exists. `consoleClient()`/`requireSession()` build the auth-host client with the session attached.

### Credentials, orgs, and resolution priority

Two credentials, never conflated: a **session** (`Config.Session`, OAuth access + refresh token, user scoped, auth host only) and **API keys** (`Config.Orgs[orgID].APIKey`, org scoped, product host only). In code they are always `SessionToken`-ish and `APIKey`-ish, never a bare `Token`/`Key`.

`Config` is real TOML (`github.com/pelletier/go-toml/v2`) at `$XDG_CONFIG_HOME/tabstack/config.toml`, version 1. **Struct field order matters**: TOML tables (`session`, `orgs`) must come after the scalars, so they are declared last. `Orgs` is keyed by organisation **id** — names are display only and can change.

All reads and writes go through `config.CredentialStore` (`Load`/`Save`/`Path`) so an OS keychain implementation can be added without touching command code; `FileStore` is the only implementation. Saves are atomic (temp file in the same dir → chmod 0600 → rename), the parent dir is forced to 0700, and a group/world-readable file warns on load without refusing to run.

**Migration**: a file with no `version` and a top-level `api_key` has that value moved to `LegacyAPIKey` in memory on load. Nothing is rewritten until the next successful `Save`, and the old key is never deleted. `LegacyAPIKey` is only used while `ActiveOrg` is empty. There is deliberately no `config migrate` command — migration is automatic and lossless, so an explicit verb would be a no-op nobody knows when to run. `cmd/config.go` covers what migration actually leaves behind: `config show` (whole file, every org, secrets redacted via `config.Redact` with no flag to print them in full), `config path` (scriptable), and `config drop-legacy-key`, which refuses unless the active org has a key of its own so it cannot strand a user without a working credential (`--force` overrides).

`Config.ResolveAPIKey` is the single product-credential resolver every command shares: **`--api-key`/`--key`** → **`TABSTACK_API_KEY`** → **stored key for the `--org` override** → **stored key for `ActiveOrg`** → **`LegacyAPIKey` (only with no active org)** → error. A `--org` override with no stored key is an error naming the exact `keys create` command, never a fallback to another org's key. `KeySource`/`EnvOverriding` are tracked so `auth status` can explain the resolution without printing the key. URLs resolve separately (`ResolveBaseURL`, `ResolveAuthURL`): file → env → flag.

`--org` is a one-shot override: it resolves against the **local** config only (product commands never make a management call to pick a key), never mutates `ActiveOrg`, and prints the acting org to stderr so it lands in logs rather than piped stdout.

### Project configuration

`internal/config/project.go` holds the layer; `cmd/project.go` applies it. `.tabstack.toml` is found by walking **up** from the working directory, stopping at a `.git` directory, `$HOME`, or the filesystem root, so it works from a subdirectory of a monorepo without a stray file in a shared parent leaking into unrelated runs.

`ProjectConfig` is a **strict allowlist and that is the entire design**. A project file arrives by `git clone`, so anything it can set is something a repository author can set on your machine. Credentials (`api_key`, `legacy_api_key`, `session`, `orgs`) are rejected because a project file is the file people commit. **Endpoints (`base_url`, `auth_url`) are rejected because they decide where the API key is sent**: honouring them from a cloned repository would make `git clone && tabstack extract` a credential-exfiltration primitive. They remain flag- and env-only, for development. `active_org` is allowed: it is a selector for one of *your* organisations, not a secret. A denied or unknown key is exit 2 naming it, never a silent omission, because silence leaves the author believing it took effect.

`applyProjectConfig` pushes settings through **pflag** rather than the bound variables, so a bad value fails with the flag's own parser message. The `Changed()` check is the crux: flags carry meaningful defaults (`--timeout 2m`, `--max-retries 2`, `--concurrency 4`), so without it the default would always beat the file and project config would silently never apply. Settings for flags a command does not have are skipped, so a project pinning `--concurrency` does not break `auth status`.

Ordering matters in `setupBase`: project config is applied **before** `newRenderer()`, because it can set `--output`. `active_org` is fed through the existing `orgOverride` path rather than mutating `cfg.ActiveOrg`, which would otherwise be written back to the user's own config on the next `Save`. Unlike `--org`, it never fails a command: it is skipped when an explicit key (`--api-key`, `TABSTACK_API_KEY`) is set, and an unresolvable selector prints a `warning` and falls back to the user's active org.

Messages here lead with a literal word (`project config /path/... sets ...`) rather than the path, because fang title-cases the first word and turned `/tmp/proj/...` into `/Tmp/Proj/...`. That is the blind spot documented in `scripts/lint-copy.sh`: a format string starting with `%s` hides the substitution from the rule.

### OAuth login and org switching

`cmd/login.go` runs authorization code + PKCE (S256 only, `plain` is not implemented): 32-byte `crypto/rand` verifier and state, a listener on `127.0.0.1:0` (literal, never `localhost`) whose port builds the redirect URI, a one-shot handler that 404s every path but `/callback`, `subtle.ConstantTimeCompare` on state, RFC 9207 `iss` check, and a 2-minute timeout. The callback page sets `Referrer-Policy: no-referrer` and contains neither code nor state, is explicitly `Flush`ed, and the loopback server is torn down with `Shutdown` (not `Close`) so the page reaches the browser instead of a reset on the fast failure path. On success the page redirects the browser to the console's `/oauth/connected` (built from the configured auth host) via a `meta refresh` with a manual-link fallback — never a value from the callback query, so nothing leaks onward — rather than leaving it parked on the loopback URL; the failure page stays put so the error is readable. `openBrowser`/`hasDisplay` are package vars so the whole flow is testable end to end against `httptest` with no browser. `ExchangeCode` sends a `label` (the hostname) so each session is legible in `auth sessions` rather than showing up as the Go User-Agent.

`console.SessionManager` owns the live session: it hands out a valid access token, refreshes when expired (**single-flight**: the server rotates the refresh token, so two concurrent refreshes would leave one holding a dead value), persists the rotation, and reads `expires_in` off every response into an absolute `ExpiresAt` (the lifetime is never hardcoded). A 401 from `/cli/*` is read for its error code: `session_expired` (an aged-out access token, or a 401 with no recognised code) refreshes **once** and retries **once**, then fails with `ErrSessionExpired`; `invalid_session` (unknown/revoked/wrong-audience token) is terminal immediately with `ErrInvalidSession` and **no** refresh, since handing the server the same identity cannot help. It never loops. Single-flight only guards *within* a process; across processes (concurrent CLI invocations share the stored session), an `invalid_grant` on refresh triggers a re-read of the store: if the persisted refresh token changed, a sibling already rotated, so the manager adopts that session (or retries once with its token) instead of forcing a needless re-login.

Org switching (`cmd/switch.go`) is a credential change, not a display setting. Selector resolution (`cmd/orgs.go`) is exact id → exact case-insensitive name → unique case-insensitive prefix, with ambiguity and unknown values listing candidates and failing rather than guessing. A single-org user is told so instead of being shown a picker. If `/cli/organizations` is unreachable and the argument matches an org already in config, the switch proceeds with a warning; an org list the server actively rejected is a hard error.

`console.RevealEnabled` gates the `/cli/api_keys/:id/reveal` endpoint and the "use existing key" login option. Both are part of the auth contract, so it is on; the constant remains the single switch that would remove the whole reveal path cleanly if the product ever pulls it. Even when on, login only offers "use existing" once it has listed the org's keys and found at least one to adopt, and `--api-key-setup=existing` errors when the org has none; a single candidate is adopted without prompting. The same adoption is available on demand as `keys use [key-id]` (`cmd/keys.go`), which unlike the login path also replaces an already-stored key; both share `cmd/keysetup.go`'s `adoptKey`/`chooseKey` (id-match, or sole-candidate/prompt selection). `console.DefaultScopes` is provisional and overridable with `TABSTACK_OAUTH_SCOPES`.

### Two request styles

The client splits on transport, not endpoint:

- **`doJSON`**: single JSON request/response. Used by `extract/json`, `extract/markdown`, `generate/json`, `automate/{id}/input`. Schema-driven endpoints (`extract/json`, `generate/json`) return `json.RawMessage` verbatim because the response shape is caller-defined by the supplied JSON schema.
- **`doStream`**: Server-Sent Events. Used by `automate` and `research`. Deliberately imposes **no** client timeout (a hard timeout would cut the stream); cancellation flows through `context`. `--timeout` only affects non-streaming calls.

**Rate-limit retries** (`internal/client/retry.go`): both styles go through `Client.send`, which retries a 429 always and a 503 only when it carries `Retry-After` (every endpoint is a POST and `automate` has side effects, so only responses where the server said the request was not processed qualify; other 5xx and network errors are never retried). The wait is `Retry-After` → rate-limit reset (`ParseRateLimit`) → 1s/2s/4s backoff. `WithRetry(max, maxWait)` sets the budget (`--max-retries`, default 2; `DefaultMaxRetryWait` 30s): a longer wait is not blocked on, and the final `APIError` carries `RetryAfter` (only a server-provided wait, never the local backoff) so the message ends in `(retry after Ns)`. For streams only the initial response is retried. `WithRetryNotify` feeds `cmd/debug.go`'s `retrySink`, which always (not only with `--debug`) writes a notice to stderr. `cmd/root.go`'s `productClientOpts` builds timeout/retry/debug options for every product client.

`--timeout` defaults to `defaultTimeout` (2m, `cmd/root.go`) so a wedged request cannot hang forever; `--timeout 0` disables it (the `flagTimeout > 0` guard in `productClientOpts` simply omits the option). `client.WithTimeout` stores the duration on the `Client`; `send` applies it to each JSON attempt through `timedHTTP` and never to streams, because an `http.Client.Timeout` bounds reading the body and would cut an SSE stream off.

`internal/client/sse.go` (`ParseSSE`) is a from-scratch SSE parser with a 4MB scanner buffer (extracted page content exceeds the default 64KB token limit).

### Debug flag

`--debug` (root, persistent) surfaces per-call diagnostics. `client.WithDebug(sink)` (`internal/client/debug.go`) wraps the http transport with a `debugTransport` that times each `RoundTrip` (request → response headers, i.e. server latency / time-to-first-byte, which is also the only meaningful timing for a long-lived stream) and reads the `x-trace-id` header and rate-limit state into a `DebugInfo`. Rate limits come from `ParseRateLimit` (`internal/client/ratelimit.go`), which accepts the IETF structured `RateLimit`/`RateLimit-Policy` fields, the earlier `RateLimit-*` draft headers, and `X-RateLimit-*` (reset as unix seconds, or a delta when below 1e9), per field in that order, so `--debug` survives the API changing header shape. It composes over `WithHTTPClient`/`WithTimeout` and touches no bodies or credentials. `cmd/debug.go`'s `debugSink` renders each `DebugInfo` to **stderr** (never stdout, so piping and NDJSON stay clean): a compact line in pretty mode, a JSON object under `--output json`. Only product-host calls are instrumented; the `client` package stays free of any `ui` dependency (the sink is a plain `func(DebugInfo)`).

### Provenance flag

`extract markdown`, `extract json` and `generate json` return a `client.Source` alongside the result, read by `sourceFrom` (`internal/client/source.go`) from the `X-Tabstack-Final-Url`, `X-Tabstack-Origin-Status`, `X-Tabstack-Retrieved-At`, `X-Tabstack-Checksum`, `X-Tabstack-Cache`, `Age` and `X-Trace-Id` response headers (`doJSON` returns headers for this). `--provenance` (`-p`) prints it via `cmd/provenance.go` to **stderr**, like `--debug`, so stdout stays exactly what the API returned: an aligned block in pretty mode, one `{"provenance":{...}}` line under `--output json`. Absent or unparsable headers are omitted, never fatal.

### Schema pull (third transport)

`schema pull` fetches pre-defined extraction schemas from the public `tabstack-schemas` repo into a local store, so they can be fed to `extract json`. `index.json` at the repo root is the manifest; `schemas.Index.Resolve` maps a selector (bare name, category, or full repo path) onto entries. The on-disk layout mirrors the repo (`<store>/jobs/job-posting.json`) for stable identity. On re-pull, `schemas.Equal` compares canonicalised JSON (key-order/whitespace-insensitive) so only real content drift counts as a conflict; conflicts prompt overwrite/keep/quit on a TTY, and on a non-TTY (or with a customised file and no `--force`) fail with exit 2 rather than silently clobbering local edits. Schema files are written 0644/0755 (not secrets, unlike the 0600 `config.toml`).

`extract json` and `generate json` accept `--schema-name <name>` to consume a pulled schema instead of inline `--schema`. `cmd/helpers.go`'s `resolveSchemaArg` is the shared resolver for both (mutual-exclusion check + inline-vs-store resolution); `schemas.FindLocal` is the offline counterpart to `Index.Resolve`, resolving the selector by scanning the local store (never the network). Both flags share the `--storage` override.

Pull records provenance in `<store>/.manifest.json` (`schemas.Manifest`): the canonical SHA-256 (`CanonicalSHA`, formatting-insensitive) of each schema as pulled. `schema status` reads it to classify each schema — `modified` (local file's canonical hash ≠ recorded), `outdated` (current remote's hash ≠ recorded; skipped with `--local`), `missing`, `untracked`. `schema rm` deletes files and their manifest entries; `schema path` prints a stored schema's local path for scripting.

The library index is cached per store in `<store>/.index-cache.json` (`schemas.CachedIndex`, 1h TTL, `--refresh` to bypass, stale-cache fallback when offline). Both bookkeeping dotfiles are skipped by `ListLocal`. Shell completion for `pull` selectors (from the cached index) and `--schema-name`/`rm`/`path` (from the local store) lives in `cmd/schema.go` and honours a typed `--storage`.

Beyond the schema store, `cmd/helpers.go` supplies `fixedCompletions(...)` for the enum flags (`--effort`, `--mode`, `--output`, `--api-key-setup`) and `completeOrgs` for `--org` and the `auth switch` positional. `completeOrgs` reads the config store only and never calls the management API: completion runs on every tab press, and `--org` is defined to resolve locally anyway.

### Batch input

`cmd/batch.go` holds everything: `extract markdown` and `extract json` take `<url>...`, with a bare `-` expanding a newline-delimited list read from `stdinReader` (a package var, so the path is testable without a pipe, matching `login.go`'s `openBrowser`). Only one thing per invocation may read stdin, so `extract json - --schema -` is exit 2 naming both; the URL list is resolved **before** the schema so the conflict surfaces instead of the list silently arriving empty. Duplicates are dropped, which also stops two workers racing onto one filename.

Every URL is validated up front, so a batch ends 0 or 3 (1 if cancelled) and a typo never costs a paid request.

`runBatch` bounds concurrency with a semaphore and emits results in **input order** via a sliding window (`flushReady`), not completion order: these commands are aimed at CI, where output gets diffed. Emitting from the window rather than collecting everything first keeps progress visible on a long run. Files are written in the worker, unlocked, so a slow early URL does not hold back everyone else's writes.

**One URL with no batch flags takes the original single-result path, byte for byte**, so existing scripts are unaffected; `--batch` forces the envelope so a wrapper can rely on one shape. `outputFileName` always appends an 8-hex SHA-256 prefix of the URL, making a name a pure function of its URL: adding a URL never renames another file, which is what makes repeat runs idempotent.

`batchOutcome` prints only the per-URL detail and returns the count as the error, so the caller renders the total once rather than both saying it. Exit 3 for any failure, deliberately one code: per-URL detail is already in the output, and two codes for partial failure would be harder to branch on.

### Cancellation

`cmd/tabstack/main.go` installs one `signal.NotifyContext` (SIGINT, SIGTERM) around the context handed to `fang.Execute`, and every command threads `cmd.Context()` down to its request, so Ctrl-C cancels the call in flight instead of killing the process mid-request. Two `context.Background()` uses survive on purpose: the loopback shutdown in `cmd/login.go` (inheriting cancellation would reset the connection instead of flushing the callback page to the browser) and the completion helper in `cmd/schema.go`, which carries its own short timeout.

`ErrInterrupted` is returned for a cancelled run and rendered by a custom `fang.WithErrorHandler` as a plain `cancelled` line rather than the red ERROR box, since Ctrl-C is the user getting what they asked for. It still exits 1. `classifyError` maps any wrapped `context.Canceled` onto it, because the signal handler is the only thing that cancels the root context.

`--max-duration` (`agent automate`, `agent research`) bounds a **whole stream**, which `--timeout` deliberately never does. `classifyStreamError` tells the two endings apart by which context ended: the signal handler cancels the parent, while `--max-duration` expires only the derived one. Both exit 1, but only expiry explains itself, naming the flag and the elapsed time.

Tests that call a `RunE` directly must `SetContext`: cobra only populates the command context via `Execute`, so `cmd.Context()` is otherwise nil and the request fails with "net/http: nil Context".

### Streaming outcome handling

Streaming endpoints signal failure **in-band** (a `task:completed`/`complete` event with `success:false`, or an `error` event) rather than via HTTP status. `cmd/agent.go`'s `runStream` watches events to capture the final answer and failure state, then the command maps that onto an exit code. The spinner only animates in pretty mode on a real TTY (`os.Stderr`).

### Agent guide

`AGENTS.md` is the agent-facing reference (when to use each command, flags, output shapes, rate limits, exit codes). It is embedded in the binary by the root-level package `tabstack` (`guide.go`, since `go:embed` cannot reach outside a package's directory) and printed verbatim by `tabstack agent-guide` (`cmd/guide.go`, `skipClient`, raw Markdown in every output mode). The root command's help points agents at it. Any change to commands or flags should update `AGENTS.md` too, since it ships in the binary.

### Exit codes (scriptability)

`cmd/helpers.go` defines `exitErr{code, err}` and `classifyError`:
- **1**: runtime/network error
- **2**: usage error, bad input, or missing configuration
- **3**: API error (`client.APIError`) or in-band stream failure

The codes are documented public behaviour, so **every usage error carries code 2 on the error itself**. `main.go` used to infer it by string-matching Cobra's message prefixes, which made the contract hostage to Cobra's wording; that function is gone. Three routes produce a coded usage error, and between them they cover every path:

- **positional arity**: `exactArgsNamed`, `minArgsNamed`, `maxArgsNamed`, `noArgsNamed`, all returning `withCode(2, ...)`. `cobra.ArbitraryArgs` on `schema pull` is the one stock validator left, and is safe because it can never fail.
- **a stray argument to a grouping command**: `applyGroupBehaviour` walks the tree in `NewRootCmd`.
- **flag parsing**: one `root.SetFlagErrorFunc`, inherited by the whole tree, covering unknown flags, unknown shorthands, and values that fail to parse for their type.

`applyGroupBehaviour` has to set **both** `Args` and `RunE`, for two reasons buried in Cobra: `Find` calls its own `legacyArgs` **only when `Args` is nil**, and `execute()` returns `flag.ErrHelp` for a non-runnable command **before** it reaches `ValidateArgs`. With only one of the two, `tabstack extract nope` printed help and exited 0. It also sets `skipClient`, because `ValidateArgs` runs before `PersistentPreRunE` and the no-argument help path would otherwise demand an API key just to print help. Annotations are not inherited, so leaves keep their own behaviour.

`cmd/tabstack/main_test.go` asserts the whole table against the **built binary**, which is the only place the contract actually holds.

`client.APIError` renders as `api error (NNN): <message>`, optionally followed by status guidance and `(trace id <id>)`. Three details are deliberate. The literal `api error (NNN):` substring is preserved because that is what anything grepping stderr matches on (JSON `error` values and batch `error.message` start with it). In pretty mode, `errorHandler` (`cmd/tabstack/main.go`) prefixes `request failed: ` because fang title-cases the first word, which turned it into `Api error` and silently broke that same grep. And `TraceID`/`RetryAfter` are captured in `decodeError` from `x-trace-id` and `Retry-After`, putting the support id on the failure rather than only under `--debug`, which you would have had to know to pass beforehand. `guidance()` covers 401 and 403 only (a 429 gets the `(retry after Ns)` suffix from `Error()` when the server named a wait); a generic hint on every status would be noise. `console.APIError` carries `TraceID` too, since console failures also exit 3.

`cmd/auth.go`'s `classifyConsoleError` is the auth-host counterpart: an expired or missing session is a configuration problem (2), a rejected management request is an API error (`console.APIError`, 3), anything else falls through to `classifyError`.

### Support surfaces

`RepoURL`/`IssuesURL`/`DocsURL` (`cmd/helpers.go`) back both the root help's HELP AND SUPPORT block and the bug-report footer, so the two cannot drift.

`IsLikelyBug` gates that footer and the bar is deliberately high: only an exit-1 failure that is **not** cancellation, a deadline, or a `net.Error` qualifies. A footer on every dropped connection teaches people to ignore it, which costs the reports worth having. `*url.Error` and `*net.OpError` both satisfy `net.Error`, so one `errors.As` covers the HTTP stack.

`redactedCommandLine` strips `--api-key`/`--key` values in both the spaced and `=` forms. This is the one place the CLI invites someone to paste their command line into a public issue, so it is the one place a secret must not survive; `TestRedactedCommandLineHidesSecrets` covers all four spellings.

### Deprecation warnings

`internal/client/deprecation.go`: `Client.send` passes every product response to `ParseDeprecation`, which reads `Deprecation` (RFC 9745 `@unix`, plus the older `true`/HTTP-date forms), `Sunset` (RFC 8594), and a `Link` with `rel="deprecation"`/`"sunset"`. `WithDeprecationNotify` fires at most once per method+path per `Client` (mutex-guarded, in case a `Client` is shared across goroutines). `cmd/debug.go`'s `deprecationSink` prints it to stderr, always on.

### Output modes

`resolveMode` (root.go): `--output pretty|json` wins; otherwise **pretty on a TTY, JSON when piped**, so `tabstack ... | jq` works without a flag. JSON streams emit NDJSON (one line per event). The renderer never reshapes caller-defined schema results.

The one deliberate exception is `extract markdown --raw`, which prints the document body through `ui.Renderer.PrintRaw` **regardless of mode**. Mode-awareness is precisely what makes `> page.md` write a JSON envelope into a Markdown file, so raw output must not consult it. `PrintRaw` normalises to exactly one trailing newline (and writes nothing for empty content) so redirects and `$(...)` capture both behave. The JSON envelope from `PrintMarkdown` is left untouched: `--raw` is the escape hatch, so existing consumers keep working. It is mutually exclusive with `--metadata`, which would contradict it.

**Every other command honours the mode.** `auth`, `keys`, `config`, and `switch` used to ignore it entirely and print human text into a pipe. They now branch on `jsonMode(r)` and emit through `emitJSON`, using **declared structs** (`statusJSON`, `configShowJSON`, `keyListJSON`, `createdKeyJSON`, `actionJSON`, `switchJSON`, `pullResult`, `rmResult`) rather than ad-hoc maps, so the wire shape is reviewable in one place. Single-confirmation commands share `actionJSON` so a script can branch on `.ok` without learning a type per command.

Redaction is not mode-dependent: `config show` and `auth status` emit previews via `config.Redact` in JSON exactly as in pretty, the refresh token has no field at all, and `keys list` restates `console.APIKey` precisely so the plaintext it may carry cannot escape. `keys create` is the sole exception and emits `api_key`, because that is the one moment the API returns it and pretty mode prints it too. `TestConfigShowJSONRedactsEverything` guards this.

**stdout is results, stderr is progress.** `schema pull`/`rm` write their per-schema lines to stderr in both modes and keep stdout for the tally (pretty) or the summary object (JSON). `keys revoke`'s "org now has no key" advice likewise moves to stderr under `--output json`.

`schema list --local` emits objects keyed by `path`, matching `schema list`, so `jq '.[].path'` works against either; it previously emitted bare strings, giving one command two shapes.

Under JSON mode every stderr line a product command writes is a JSON object with one top-level key (`error`, `retry`, `deprecation`, `warning`, `hint`, `acting_org`, `debug`, `provenance`), documented in AGENTS.md's stderr table, which is a stability promise (AGENTS.md "Stability"). Errors get there through `fang.WithErrorHandler` in `cmd/tabstack/main.go`: when `cmd.JSONOutput()` is true it calls `cmd.PrintJSONError` (`ui.Renderer.PrintError`, which adds `status`/`retry_after_seconds` for a `client.APIError`), otherwise `fang.DefaultErrorHandler`. A new stderr line in a product command must follow the same rule.

### Input ergonomics

`readInput`/`readJSON` (helpers.go) accept a literal string, `@file`, or `-` for stdin, mirroring curl's `-d`. They take the flag name as a second argument purely so a failure can say which part of the command to change.

Reads go through the `stdinReader` package var, never `os.Stdin` directly, and every `-` path is gated by `requirePipedStdin`. Without that gate, `-` on an interactive terminal blocked forever with **no output at all**, so a forgotten pipe looked like a frozen shell rather than a mistake; it is now exit 2 naming the flag. `stdinIsTerminal` is a package var too, so both branches are testable without a pty (`TestStdinGuardRefusesATerminal`). Only one input per invocation may read stdin, which `resolveURLs` enforces against the URL list. `readJSON` validates JSON locally so a malformed schema fails with a clear message instead of an opaque API 400.

`warnUnlikelySchema` goes one step further for schemas specifically: a JSON object carrying none of the keywords in `schemaShapeKeywords` probably describes example values (`{"title":"string"}`) rather than a shape, which is the commonest first mistake and otherwise surfaces only as an API 400. It is called from `resolveSchemaArg`, **not** `readJSON`, because `readJSON` also backs `--data`, where schema advice would be wrong. It is a hint and never an error: schemas are server-validated, so a local heuristic must not block a request that would have worked. It writes to `warnWriter()` (stderr, or `io.Discard` when `rootApp` is unset) and cannot touch stdout or the exit code. The keyword set is deliberately wider than `type`/`properties` so `$ref`, `enum`, and `oneOf` schemas do not cry wolf.

## Documentation

`docs/` is the command reference: `docs/README.md` is the index and shared conventions (credentials, key resolution, output rules, exit codes, environment), then one page per command group. Each page documents every subcommand's arguments, flags, examples, and **the exact `--output json` shape**. When adding or changing a command, update its page in the same commit: the JSON shapes written there are the closest thing to a published contract for them.

The three docs have different jobs and should not be merged: `README.md` sells and orients, `docs/` is the reference, `AGENTS.md` is the machine-facing cheat sheet for LLM callers.

## Conventions

- New endpoints: add a request type + method in `internal/client/`, then a leaf command in `cmd/`. Reuse `geoTarget()`, `readJSON()`, and the shared `effort`/`geo`/`no-cache` flag names (register the last with `addNoCacheFlag`, which also wires the hidden `--nocache` alias).
- `GeoTarget` and `Effort` (`min`/`standard`/`max`) are shared across fetch-based endpoints.
- Irreversible **remote** actions (`keys revoke`, `auth logout --all`, `auth sessions --revoke`) go through `confirmDestructive` and take `--yes`. Declining exits 0, matching `schema pull`'s `[q]uit`; a non-TTY without `--yes` is exit 2 naming the flag, never a silent proceed or a hang. `--force` keeps its separate meaning: overwrite a **local** file (`schema pull`).
- Validate caller input locally where the server has known limits (e.g. `maxInstructionsLen = 20000` in `cmd/generate.go`). `cmd/helpers.go` holds the shared checks: `validEffort`, `validGeo` (alpha-2 only), `validURL` (http/https + host), and `validFetchFlags` which bundles effort and geo for the fetch-based commands.
- Positional arity uses `exactArgsNamed("<url>")`, not `cobra.ExactArgs`, so the error names the argument instead of saying "accepts 1 arg(s), received 0".

### Copy lint (voice rules, enforced in CI)

`scripts/lint-copy.sh` fails the build on two mechanical voice rules, so new help text, error strings, and docs must respect them:

- **No em dash (U+2014) or horizontal bar (U+2015)** in `*README.md`, `*AGENTS.md`, or any `*.go` file (help and error copy). Use a comma, a colon, or two sentences. The **en dash (U+2013) is allowed**: it is the right character for the numeric ranges the docs already use (`~1–5s`, `1–100`). `CLAUDE.md` is deliberately exempt from this rule: it is machine-facing and uses em dashes on purpose.
- **No scraper-family term** (`scrape`/`scraper`/`scraping`) in any `*.md` (this file included) or `*.go`. <!-- lint-copy: allow --> The product does structured extraction and browser automation; prefer "extract"/"automate".

`openapi.yaml` is out of scope for both rules: it is an export of the server's spec (its prose cites server-side source files), so local edits would be lost on the next re-export.

Escape hatch: append `lint-copy: allow` inside a comment that is real for that file type, `//` for Go and `<!-- -->` for Markdown. A `//` inside a URL does not count, and a Markdown comment does not exempt a Go line (or the reverse). The match is textual, so a `//` inside a Go string or a full HTML comment inside a code span still counts; review any line that carries the marker.

The lint scans untracked-but-not-ignored files as well as tracked ones, so a brand new file fails locally instead of after `git add` in CI. It runs through `git grep`, which exits 1 for "no match" and >1 for a git-level error, so the script **fails closed**: a broken checkout exits 2 rather than reporting clean. A *per-file* failure (an unreadable path) is only reported on stderr and still exits 1, so any git grep stderr is exit 2 as well: a file the scan could not read must never count as clean. `--no-color`/`--no-column` neutralise output-shaping git config, since a contributor's `grep.column` would shift the record fields and break the escape hatch. `scripts/lint_copy_test.go` covers the scope, escape-hatch, and fail-closed behaviour under `go test ./...`.

### Docs that must track the code

- **`README.md`**: user-facing command reference.
- **`AGENTS.md`**: how an LLM agent should drive the CLI (flags, output shapes, exit codes, gotchas). It predates OAuth login, `--org`, `--debug`, and `schema`, so it still describes `auth login` as a key prompt: treat it as needing an update whenever those surfaces change, not as ground truth.
- **`openapi.yaml`**: the API spec the hand-written client mirrors, exported from the server. Check it before adding a request type; do not hand-edit its copy.
- **`CONTRIBUTING.md`** points contributors at this file for architecture.
