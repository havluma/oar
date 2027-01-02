# oar API reference

Every exported name of package `github.com/havluma/oar` and of package `cli`, grouped by topic,
one line each: name, signature, meaning (from its doc comment). Source of truth: `go doc -all .`
and `go doc -all ./cli`. Then the command's flags and the environment variables the code reads.

## Loop: sessions, turns, trunks

- `Config` — `type Config struct{...}` — what a session works with: folder, tools, model, limits, files (see its field docs).
- `Session` — `type Session struct{...}` — one conversation of the oar in a folder.
- `Open` — `func Open(ctx context.Context, cfg Config) (*Session, error)` — starts a session, going on from its conversation file; an error means nothing was sent.
- `Session.Turn` — `func (s *Session) Turn(ctx context.Context, prompt string, add <-chan Added, on func(Event)) (string, error)` — runs one turn (model calls and tools until done); returns the last text.
- `Session.Compact` — `func (s *Session) Compact(ctx context.Context) error` — replaces the conversation with its brief now.
- `Session.Usage` — `func (s *Session) Usage() Usage` — tokens this session's model calls used so far.
- `Session.Cost` — `func (s *Session) Cost() float64` — estimated cost of those calls, from list prices.
- `Ask` — `func Ask(ctx context.Context, cfg Config, system, prompt string) (string, error)` — one answer to one prompt: no tools, folder or conversation.
- `Added` — `type Added struct{ ID, Text string }` — a message added to a running turn.
- `Event` — `type Event struct{...}` — one thing that happened in a turn.
- `EventType` — `type EventType string` — what happened in a turn.
- `EventMessageStart`, `EventText`, `EventThinking`, `EventToolCall`, `EventMessageEnd`, `EventToolStart`, `EventToolEnd`, `EventAdded`, `EventCompacted` — `const ... EventType` — the events of a turn, in the order they come.
- `ErrLimit` — `var ErrLimit error` — the turn reached its step or token limit and stopped cleanly with a summary answer.
- `IdleTimeout`, `MaxTime` — `const` (90 s, 15 min) — how long a stream may be silent, and one request may take.
- `DefaultMaxAnswer` — `const DefaultMaxAnswer = 4000` — answer length of `Ask` or a branch when Config says nothing.
- `Trunk` — `type Trunk struct{...}` — the fixed shared start of many branches.
- `NewTrunk` — `func NewTrunk(ctx context.Context, cfg Config, system string, opening []Message, keep int) (*Trunk, error)` — makes a trunk; keep is how many last turns a branch keeps.
- `Trunk.Branch` — `func (t *Trunk) Branch() *Branch` — forks a new branch with no history.
- `Branch` — `type Branch struct{...}` — one conversation line on a trunk; safe for concurrent use.
- `Branch.Say` — `func (b *Branch) Say(ctx context.Context, prompt string) (string, error)` — sends a prompt and gives the answer; a failed turn changes nothing.
- `Branch.History` — `func (b *Branch) History() []Message` — the branch's conversation as the model sees it next (a copy).
- `Branch.Save` — `func (b *Branch) Save(path string) error` — writes the branch to a conversation file.
- `System` — `func System(cfg Config, dir string) string` — the system prompt for cfg in dir (with guide, skills, AGENTS.md/CLAUDE.md).
- `SkillList` — `func SkillList(dirs []string) string` — the skills of dirs as the system prompt lists them.
- `AskDefault` — `const AskDefault string` — describes the question tool when `Config.AskHow` is empty.

### Conversation file and compaction

- `Line` — `type Line struct{...}` — one event of the conversation file (one JSON object per line).
- `Log` — `type Log struct{ Path string; ... }` — a conversation file, appended as events happen.
- `Log.Write` — `func (g *Log) Write(e Line) error` — appends one event.
- `Ext` — `const Ext = ".oar.jsonl"` — the conversation file's name ending.
- `File` — `func File(dir, id string) string` — the conversation file of id in dir.
- `Restore` — `func Restore(path string) (msgs []Message, brief string, decisions []string, err error)` — rebuilds a conversation from its file.
- `Seed` — `func Seed(path, model, dir, brief string) error` — starts a conversation file with a brief, as if compacted.
- `Forget` — `func Forget(path string) error` — marks the latest plain prompt and answer as forgotten.
- `CheckpointHead` — `const CheckpointHead string` — first line of a checkpoint brief (`Config.Checkpoint`).
- `Message` — `type Message struct{ Role string; Content []Block }` — a user or assistant message.
- `Block` — `type Block struct{...}` — one piece of a message in the Messages API shape.
- `Call` — `type Call struct{ ID, Tool string; Args json.RawMessage }` — a tool call of the assistant.
- `Thought` — `type Thought struct{ Text, Signature, Redacted string }` — a piece of thinking with its signature.

## Tools

- `Tool` — `type Tool struct{ Def ToolDef; Run func(...); See func(...); ... }` — one tool.
- `ToolDef` — `type ToolDef struct{ Name, Description string; InputSchema json.RawMessage }` — a tool as the model sees it.
- `Tools` — `func Tools(g Guard, env []string, ask func(Question) (string, error)) []Tool` — bash, read, edit, write (and question when ask is set) inside the guard.
- `ReadOnlyTools` — `func ReadOnlyTools(g Guard) []Tool` — read, ls, grep, git (log, status, diff) through g.
- `ToolNames` — `var ToolNames []string` — the oar's own tools in offer order (`Config.Only` picks).
- `ReadOnlyNames` — `var ReadOnlyNames []string` — the read-only tools in offer order.
- `ReadOnlyMax` — `const ReadOnlyMax = 8 << 10` — bytes per tool result of a read-only agent.
- `BuiltinToolNames` — `func BuiltinToolNames() []string` — names no live tool may take.
- `Question` — `type Question struct{ Text, Why, Default, Urgency, Sure string }` — what the question tool asks.
- `Image` — `type Image struct{ MediaType, Data, Path string }` — a picture as the model gets it.
- `LoadImage` — `func LoadImage(path string) (Image, error)` — reads a picture, scaled down when too large.
- `IsImage` — `func IsImage(p string) bool` — whether read shows p as a picture.
- `LiveTool` — `type LiveTool struct{...}` — one tool file of a tools folder.
- `LiveSkip` — `type LiveSkip struct{ File, Why string }` — a skipped tool file and why.
- `LiveSkip.String` — `func (s LiveSkip) String() string` — the skip as text.
- `LiveExt` — `const LiveExt = ".md"` — a tool file's name ending.
- `LoadLiveTools` — `func LoadLiveTools(dirs, taken []string) (tools []LiveTool, skipped []LiveSkip)` — reads the tool files of dirs.
- `CheckLive` — `func CheckLive(g Guard, d LiveTool, args map[string]json.RawMessage) error` — why g refuses live tool d on args.
- `Jobs` — `type Jobs struct{ Dir string; After time.Duration; Runner []string }` — runs bash commands in runners so long ones go on away.
- `Jobs.Run` — `func (j *Jobs) Run(ctx context.Context, job Job, stdin string) (JobResult, error)` — runs a job, waits up to After.
- `Job` — `type Job struct{...}` — one command to run.
- `JobEnd` — `type JobEnd struct{ Code int; Error string; Ended time.Time }` — how a job ended (done.json).
- `JobEnd.Words` — `func (e JobEnd) Words() string` — the end in a few words.
- `JobResult` — `type JobResult struct{...}` — what a call gets of its job.
- `RunJob` — `func RunJob(dir string) (job Job, end JobEnd, away bool, err error)` — the runner's part: runs the job in its folder.
- `ReadJobEnd` — `func ReadJobEnd(dir string) (JobEnd, error)` — reads how a job ended.
- `JobOutput` — `func JobOutput(dir string) string` — the end of a job's output.
- `AwayText` — `func AwayText(r JobResult) string` — what the turn gets of a job that went away.
- `AwayAfter` — `const AwayAfter = time.Minute` — wait before a job goes on away.

## Providers and models

- `Model` — `type Model interface{ Stream(ctx, Request, func(Delta)) (Response, error) }` — what the oar talks to.
- `Request` — `type Request struct{...}` — one model call.
- `Response` — `type Response struct{ Message Message; StopReason string; Usage Usage }` — the model's message.
- `Delta` — `type Delta struct{ Text, Tool, Thinking string; Restart bool }` — a streamed piece of the answer.
- `Usage` — `type Usage struct{ In, Out, CacheRead, CacheWrite int }` — tokens of one call.
- `Anthropic` — `type Anthropic struct{...}` — driver for Anthropic's Messages API.
- `Anthropic.Stream` — `func (a *Anthropic) Stream(ctx context.Context, req Request, on func(Delta)) (Response, error)` — streams an answer; a broken stream is asked once more.
- `OpenAI` — `type OpenAI struct{...}` — driver for any OpenAI-compatible chat completions endpoint.
- `OpenAI.Stream` — `func (o *OpenAI) Stream(ctx context.Context, req Request, on func(Delta)) (Response, error)` — streams an answer.
- `OpenAI.Models` — `func (o *OpenAI) Models(ctx context.Context) ([]string, error)` — models the endpoint offers.
- `OpenAIURL` — `const OpenAIURL string` — OpenAI's own API, the base URL when none is given.
- `PlainTools` — `type PlainTools struct{ Model Model }` — tools through a plain JSON protocol for models without native tools.
- `PlainTools.Stream` — `func (p PlainTools) Stream(ctx context.Context, req Request, on func(Delta)) (Response, error)` — asks with the plain protocol.
- `WithToolFallback` — `func WithToolFallback(m Model) Model` — native tools until `ErrNoTools`, then `PlainTools`.
- `ErrNoTools` — `var ErrNoTools error` — the model has no native tool calling.
- `NotStarted` — `type NotStarted struct{ Err error }` — an error from before anything was sent.
- `NotStarted.Error` — `func (e *NotStarted) Error() string` — its text.
- `NotStarted.Unwrap` — `func (e *NotStarted) Unwrap() error` — its cause.
- `Provider` — `type Provider struct{ Protocol, URL, KeyEnv string; Header map[string]string; MaxTokensField, Tools string }` — a model service by protocol.
- `Providers` — `var Providers map[string]Provider` — built-in `anthropic` and `openai`.
- `ProtocolAnthropic`, `ProtocolOpenAI` — `const` — the two protocols.
- `Provider.Client` — `func (p Provider) Client(name string, env func(string) string) (Model, error)` — the model of p.
- `Provider.OpenAI` — `func (p Provider) OpenAI(name string, env func(string) string) (*OpenAI, error)` — the endpoint of an openai provider.
- `Ref` — `func Ref(ref string, providers map[string]Provider, aliases map[string]string) (name string, p Provider, model string, err error)` — reads a model reference.
- `Resolve` — `func Resolve(ref string, providers map[string]Provider, aliases map[string]string, env func(string) string) (Config, error)` — a reference as Config's Client, Provider, Model, Auth.
- `Family` — `type Family struct{ ID string; In, Out, CacheRead float64; Long int; LongIn, LongOut float64 }` — a model family: newest id and list prices (cache reads as a part of the input price, and the prices of a prompt over `Long` tokens).
- `Families` — `var Families map[string]Family` — haiku, sonnet, opus.
- `DefaultFamily` — `const DefaultFamily = "sonnet"` — family when Config names none.
- `DefaultModel` — `var DefaultModel string` — model when Config names none.
- `ModelAliases` — `var ModelAliases map[string]string` — family aliases to model refs.
- `Alias` — `func Alias(m string) string` — m with a model alias made its id.
- `ModelID` — `func ModelID(m string) (string, error)` — the Anthropic model id of m.
- `ThinkingBudget` — `func ThinkingBudget(level string) int` — thinking tokens of a level.
- `Cost` — `func Cost(model string, u Usage) float64` — estimated cost of one call from list prices.
- `Tokens` — `func Tokens(n int) string` — a token count short (2M, 450k).

## MCP

- `MCPServer` — `type MCPServer struct{ Name, URL string; Headers map[string]string; Allow []string }` — a Streamable HTTP MCP server; only allowed `readOnlyHint` tools are offered as `<Name>_<tool>`. Header values come from env variables named in Headers. A listing is kept in the process for an hour (per server, `Allow` and header values) and used by every session; its connection then opens at the turn's first call.

## Auth and login

- `Credentials` — `type Credentials interface{ Apply(*http.Request) error; Name() string }` — authorizes a request.
- `Key` — `type Key struct{ From string; Get func() (string, error); Header string }` — an API key from one place.
- `Key.Apply` — `func (k Key) Apply(req *http.Request) error` — sets the key's header.
- `Key.Name` — `func (k Key) Name() string` — From.
- `EnvKey` — `func EnvKey(name string, env func(string) string) Key` — Anthropic's key from variable name.
- `First` — `func First(sources ...Credentials) Credentials` — the first source with credentials.
- `Has` — `func Has(c Credentials) error` — whether c has credentials now.
- `Which` — `func Which(c Credentials) string` — the source that gives credentials now.
- `OwnAuth` — `func OwnAuth(choice string, env func(string) string) (Credentials, error)` — the oar's own Anthropic credentials by choice.
- `AuthAuto`, `AuthKey`, `AuthLogin` — `const` (`""`, `"key"`, `"login"`) — the choices of `OwnAuth`.
- `ErrNoCredentials` — `var ErrNoCredentials error` — a source has nothing to give.
- `ErrNoKey` — `var ErrNoKey error` — no Anthropic API key from any source.
- `KeyEnvs` — `var KeyEnvs []string` — key variables tool commands never get.
- `WithoutKeys` — `func WithoutKeys(env []string) []string` — env without `KeyEnvs`.
- `Login` — `func Login(ctx context.Context, o LoginOptions) error` — signs in to a Claude subscription in the browser.
- `LoginOptions` — `type LoginOptions struct{...}` — how Login talks to the person.
- `Logout` — `func Logout(ctx context.Context, path string) (bool, error)` — removes the stored login.
- `LoginExpires` — `func LoginExpires(path string) time.Time` — when the stored access token runs out.
- `Subscription` — `type Subscription struct{ Path, Relogin string; ... }` — the stored login as Credentials.
- `NewSubscription` — `func NewSubscription(path string) *Subscription` — the login in auth file path.
- `Subscription.Apply` — `func (s *Subscription) Apply(req *http.Request) error` — signs req with the login.
- `Subscription.Name` — `func (s *Subscription) Name() string` — where the login is.
- `Subscription.Token` — `func (s *Subscription) Token(ctx context.Context, force bool) (string, error)` — the access token, refreshed when due.
- `AuthFile` — `func AuthFile(env func(string) string) string` — the login file: `OAR_AUTH_FILE`, else auth.json in Home.
- `Home` — `func Home(env func(string) string) string` — the oar's folder: `OAR_HOME`, else oar in the config folder.

## Marks, anchors, recall

- `Mark` — `type Mark struct{ ID, Kind, Text string; At, Until time.Time }` — one thing the agent keeps.
- `MarkKinds` — `var MarkKinds []string` — decision, promise, open, lesson.
- `Marks` — `func Marks(path string, now time.Time) ([]Mark, error)` — live marks in a marks file.
- `DropMarks` — `func DropMarks(path string, ids []string) (dropped, missing []string, err error)` — lets marks go.
- `MarksFile` — `func MarksFile(conv string) string` — the marks file next to a conversation file.
- `MarksBlock` — `func MarksBlock(ms []Mark) string` — marks as a compaction's brief carries them.
- `MarksSize` — `func MarksSize(ms []Mark) int` — bytes of text in ms.
- `MarksMax` — `const MarksMax = 4 << 10` — byte budget of all live marks.
- `MarksExt` — `const MarksExt = ".keep.json"` — a marks file's name ending.
- `Anchors` — `func Anchors(path string) (text string, cut bool)` — the anchors file's text, at most AnchorsMax.
- `AnchorsBlock` — `func AnchorsBlock(path string) string` — anchors as a compaction's brief carries them.
- `AnchorsMax` — `const AnchorsMax = 4 << 10` — bytes of anchors a compaction keeps.
- `Passage` — `type Passage struct{ Date time.Time; Clock bool; Where, Text string; ... }` — a piece of what was written.
- `Recall` — `func Recall(ctx context.Context, query string, dirs []string, n int) ([]Passage, error)` — the n best passages for query.
- `RecallTool` — `func RecallTool(dirs ...string) Tool` — the recall tool over dirs.
- `RecallMax` — `const RecallMax = 8` — default passage count.
- `FormatPassages` — `func FormatPassages(ps []Passage, width int) string` — passages as the recall tool gives them.

## Guard

- `Guard` — `type Guard struct{ Root string; Write, Read, Protect, Allow, Secrets, Look, Trusted, Env []string; Program string }` — keeps tools inside the allowed folders; not a sandbox.
- `Guard.Path` — `func (g Guard) Path(p string, write bool) (string, error)` — resolves p and refuses it outside the allowed folders or when secret.
- `Guard.Command` — `func (g Guard) Command(command string) string` — why a shell command is refused ("" when allowed).
- `Guard.Secret` — `func (g Guard) Secret(p string) bool` — whether p holds secrets.
- `IsSecret` — `func IsSecret(p string) bool` — secret by name or place (.env, keys, .ssh, ...).
- `Refuse` — `func Refuse(command string) string` — commands refused outright.

## Trace

- `Trace` — `type Trace struct{...}` — one step of a turn (request, headers, first, progress, retry, done, error, refresh, compact, tool, check, mcp); never content or secrets.
- `WithTrace` — `func WithTrace(ctx context.Context, fn func(Trace)) context.Context` — ctx with fn following steps.
- `TraceOf` — `func TraceOf(ctx context.Context) func(Trace)` — ctx's follower, nil when none.

## Package cli

- `Main` — `func Main() int` — runs the command with the process's arguments; exit code.
- `App` — `type App struct{...}` — the command with its streams and environment.
- `New` — `func New(in io.Reader, out, errOut io.Writer, env func(string) string, environ []string, stdinIsTerminal bool, client oar.Model) *App` — an App (client set in tests).
- `App.Settings` — `func (x *App) Settings() (Settings, error)` — reads config.json.
- `App.ConfigFile` — `func (x *App) ConfigFile() string` — where the settings are.
- `App.Config` — `func (x *App) Config(o RunOptions, s Settings) (oar.Config, error)` — the oar.Config of a run.
- `App.NewChat` — `func (x *App) NewChat(from, boxFile string) *Chat` — a chat.
- `Chat` — `type Chat struct{...}` — a person and an agent talking in a loop.
- `Chat.Say` — `func (c *Chat) Say(text string)` — shows what the agent said.
- `Chat.Note` — `func (c *Chat) Note(line string)` — shows a line about the run.
- `Chat.Ask` — `func (c *Chat) Ask(q oar.Question) (string, error)` — asks the person.
- `Chat.OnTerminal` — `func (c *Chat) OnTerminal() bool` — whether a person is at the box.
- `Chat.Loop` — `func (c *Chat) Loop(ctx context.Context, turn func(context.Context, string) error, onErr func(error)) error` — a turn per message until the person ends.
- `Settings` — `type Settings struct{...}` — config.json: model, auth, tools, thinking, max_steps, max_tokens, compact_at, tool_dirs, check, mcp, providers, aliases.
- `RunOptions` — `type RunOptions struct{ Dir, Model, Tools, Auth, Thinking string; Yes bool; MaxSteps, MaxTokens int }` — a run's options.
- `RunTools` — `var RunTools []string` — tools a run may name.
- `UsageError` — `type UsageError = usageError` — called wrong (exit 2).
- `Usage` — `func Usage(msg string) error` — a UsageError with msg.
- `IsTerminal` — `func IsTerminal(f *os.File) bool` — whether f is a terminal.

## Command `oar` (cmd/oar, cli/main.go)

Commands: `login [--manual]`, `logout`, `status`, `run [flags] [prompt | -]`, `run --chat`,
`keep list [--json] [--dir d | --file f]`, `keep --drop id [--dir d | --file f]`,
`tools [--json] [--tool-dir d]...`, `--help`. Exit: 0 done, 1 failed, 2 called wrong, 130 stopped.

Run flags: `--model m`, `--tools list` (read, grep, glob, bash, edit, write; default read,grep,glob),
`--yes` (allow bash, edit, write), `--chat`, `--dir d`, `--auth login|key`, `--thinking l`,
`--max-steps n`, `--max-tokens n`, `--tool-dir d` (repeatable), `--check w` (repeatable: one word
of the check program's argv), `-v` (tool calls and credentials on stderr).

## Command `fence` (cmd/fence)

`fence <policy.json|dir>`: a check program for `Config.Check`. Reads `{"tool","input","dir"}` (and
`"live"`) on stdin, applies `Guard` from the policy entry whose `root` holds the dir. Exit 0 allows,
1 refuses (reason on stdout), 2 broken check (also refused).

## Environment variables read by the code

- `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `OPENROUTER_API_KEY`, `AZURE_OPENAI_API_KEY` — model keys (`KeyEnvs`), hidden from tool commands.
- `ANTHROPIC_BASE_URL` — base URL of the built-in anthropic provider.
- `OAR_HOME` — the oar's folder (auth.json, config.json, keep/); `OAR_AUTH_FILE` — the login file.
- `APPDATA`, `HOME`, `XDG_CONFIG_HOME` — the default config folder.
- `OAR_SHELL` — the bash tool commands run in; `ProgramFiles`, `ProgramW6432`, `ProgramFiles(x86)`, `LOCALAPPDATA` — finding Git Bash on Windows.
- `OAR_LIVE_OPENAI`, `OAR_LIVE_MODEL`, `OAR_LIVE_KEY`, `OAR_LIVE_TOOLS` — only `live_test.go`.
- A provider's `key_env` and the variables named in `MCPServer.Headers` — set by the caller.
