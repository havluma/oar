# AGENTS.md

Guide for a coding agent that uses or changes this repository. Read [OPEN-SEA.md](OPEN-SEA.md)
first. The full exported API is in [docs/REFERENCE.md](docs/REFERENCE.md).

## What it is

oar is a Go library (module `github.com/havluma/oar`) for one agent's turn: it sends a conversation
to a model (Anthropic Messages API or any OpenAI-compatible `/chat/completions` endpoint), runs the
tools the model asks for inside one guarded folder, and returns the answer. A thin `oar` command wraps it.

## Layout

| Path | Role |
|---|---|
| `oar.go` | package doc, `Config`, `Session`, `Open`, `Ask`, `Families`, `ModelAliases` |
| `loop.go`, `compact.go`, `branch.go` | the turn loop, compaction, trunk and branches |
| `model.go`, `openai.go`, `plaintools.go`, `provider.go` | model drivers (Anthropic, OpenAI-compatible, plain JSON tool protocol), providers and `Resolve` |
| `price.go`, `trace.go`, `log.go` | cost estimate, trace events, the conversation file format |
| `tools.go`, `readonly.go`, `glob.go`, `image.go` | built-in tools (bash, read, edit, write, question; read-only set; grep, glob; pictures) |
| `livetools.go`, `mcp.go`, `jobs.go`, `check.go` | live tool files, MCP servers, long commands as jobs, the external check program |
| `guard.go`, `look.go` | the path and command guard (not a sandbox) |
| `auth.go`, `ownauth.go`, `login.go`, `subscription.go` | credentials, API keys, the browser login and its auth file |
| `marks.go`, `recall.go`, `system.go` | kept marks and anchors, recall search, the system prompt |
| `proc_unix.go`, `proc_windows.go` | per-platform process handling (build tags `!windows` / `windows`) |
| `cli/` | package `cli`: the command (`login`, `logout`, `status`, `run`, `keep`, `tools`), settings, chat |
| `cmd/oar/` | `main` for the `oar` command (calls `cli.Main`) |
| `cmd/fence/` | `fence`, a check program that applies `oar.Guard` from a JSON policy (`Config.Check`) |
| `.github/workflows/ci.yml` | CI |

## Build, vet, test (as CI runs them)

Workflow `.github/workflows/ci.yml`, job `test`, on `ubuntu-latest` and `windows-latest`, Go from
`go.mod` (`go 1.27.0`, toolchain `go1.27.4`), env `GOPRIVATE: github.com/havluma/*`:

```sh
go vet ./...
go test ./...
go test -race ./...     # Linux only (step "race detector (Linux)")
```

Before those, CI rewrites the URL of `github.com/havluma/carrier` with the secret `CARRIER_TOKEN`
(step "let Go fetch the private carrier module"). Only package `cli` imports carrier:
`cli/chat.go` (`carrier/input`, `carrier/msg`, `carrier/spinner`, `carrier/term`) and
`cli/chat_test.go` (`carrier/input`, `carrier/term`); the root package does not.

Build the command: `go build ./cmd/oar`.

## Quick-test habit

Run a fast test of what you changed, then let CI run the rest on both platforms:

```sh
go test . -run TestNameOfYourTest      # root package
go test ./cli -run TestX               # the command
go vet ./...
```

`gofmt -l <file>` must print nothing for every Go file you touch. The full `go test ./...` takes
under a minute; the race run and the second OS are CI's job. `live_test.go` runs against a real
endpoint only when `OAR_LIVE_OPENAI` and `OAR_LIVE_MODEL` are set (also `OAR_LIVE_KEY`,
`OAR_LIVE_TOOLS=json`); otherwise it skips.

## Conventions seen in the code

- Errors: sentinel values (`ErrLimit`, `ErrNoCredentials`, `ErrNoKey`, `ErrNoTools`), wrapped with
  `fmt.Errorf("%w: ...")`; `*NotStarted` marks an error from before anything was sent. Check with
  `errors.Is` / `errors.As`. In `cli`, a `usageError` means exit code 2, other errors exit 1.
- Tests sit next to the code in the same package (`package oar`, `package cli`, `package main`),
  one `_test.go` per topic (`guard_test.go`, `marks_test.go`, ...). The model is faked
  (`fakeModel` in `loop_test.go`), MCP servers with `httptest` (`mcp_test.go`), files in `t.TempDir()`.
- Platform code goes in `proc_unix.go` (`//go:build !windows`) and `proc_windows.go`
  (`//go:build windows`), each defining the same unexported functions (`detach`, `killTree`, ...).
- Functions that read the environment take `env func(string) string` (nil means `os.Getenv`), so
  tests pass their own.
- Doc comments on exported names, in plain short sentences; the package doc is in `oar.go`.
- One table per fact: model families in `Families`, aliases in `ModelAliases`, providers in
  `Providers`, tool names in `ToolNames`.

## How to add ...

- **A model of a known family**: change its line in `Families` (`oar.go`); `ModelAliases`,
  `Alias`, `ModelID` and `Cost` (`price.go`) follow from it. Update tests that name the old id
  (`git grep -n claude-` in `*_test.go`).
- **A provider** (a service speaking an existing protocol): no code; a settings entry
  (`"providers"` in `config.json`, type `Provider` in `provider.go`). Built-in ones: `Providers` in
  `provider.go`. If its key variable must be hidden from commands, add it to `KeyEnvs` (`auth.go`).
- **A protocol**: a new type implementing `Model` (`Stream`), like `Anthropic` (`model.go`) or
  `OpenAI` (`openai.go`), plus a `Protocol*` constant (`provider.go`) and a branch in `Provider.Client` there.
- **A built-in tool**: a `xxxTool(g Guard) Tool` function in `tools.go` (pattern: `readTool`,
  `writeTool`), added in `tools()` there and to `ToolNames`; a blurb in `toolBlurb` (`system.go`).
  A read-only tool goes in the list `ReadOnlyTools` returns (`readonly.go`) and in `ReadOnlyNames`. Every path goes
  through `Guard.Path`, every command through `Guard.Command`.
- **A caller's tool** (no change here): pass `Config.Tools`, a live tool file (`Config.ToolDirs`,
  `livetools.go`) or an MCP server (`Config.MCP`).
- **A command or flag**: `cli/main.go` (`usage` text, `app.main` switch, `parseRun`); keep the
  usage text and the package doc in sync, and add a test in `cli/main_test.go`.

## Keys and secrets

- Never write keys, tokens or credentials into files, tests or docs. Tests use fake values.
- The code reads keys only from the environment or the login file:
  `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `OPENROUTER_API_KEY`, `AZURE_OPENAI_API_KEY` (`KeyEnvs`;
  stripped from tool commands by `WithoutKeys`), a provider's `key_env`, MCP header variables
  (`MCPServer.Headers` names variables, never values).
- The browser login is kept in `auth.json` under `OAR_HOME` (else the user config folder), or at
  `OAR_AUTH_FILE`. A keyring or vault is the caller's: plug it in as `Credentials` (`Key`, `First`).
- Other variables read: `ANTHROPIC_BASE_URL` (base URL of the built-in anthropic provider, not a
  secret), `OAR_SHELL` (bash to use), `APPDATA`, `HOME`, `XDG_CONFIG_HOME`,
  `ProgramFiles`, `ProgramW6432`, `ProgramFiles(x86)`, `LOCALAPPDATA` (finding folders and Git Bash).

## Do not

- Commit secrets, `.env` files, `auth.json` or `config.json` with keys.
- Weaken `Guard`, `IsSecret`, `Refuse` or `WithoutKeys` without a test that shows the new rule.
- Add dependencies to the root package (it uses the standard library plus `golang.org/x/sys`
  in `proc_windows.go`).
- Name a dated model id in callers where a family alias (`anthropic:sonnet`) works.
