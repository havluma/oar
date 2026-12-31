# The oar

The oar is an engine for one agent's thinking: it sends a conversation to a language model, runs
the tools the model asks for, and gives back the answer. The model is the water; the oar is the
shape you give it so it moves you somewhere. It is a small Go library with a thin command around
it. The library depends on nothing but Go's standard library; only the thin command (`cli`,
`cmd/oar`) uses the carrier terminal library for its terminal.

## One model call

Everything rests on one call: a system prompt, a list of messages, and a few settings go in;
the model's answer streams out. The answer is text, maybe thinking, and maybe tool calls.

- **Providers.** One interface (`Model`) with two drivers, by protocol and not by vendor:
  Anthropic's Messages API, and any OpenAI-compatible `/chat/completions` endpoint. Those two
  cover most services: OpenAI-compatible is OpenAI, Azure, OpenRouter, Ollama, vLLM, LM Studio,
  llama.cpp; anything else goes through a gateway that speaks one of them. A provider is a
  settings entry (protocol, url, key variable, headers, the max-tokens field), so a new service
  is a line of settings, not code. `anthropic` and `openai` are built in.
- **One resolver.** `oar.Resolve(ref, providers, aliases, env)` turns a model reference
  (`provider/model`, or an alias) into the client, provider and model of a run, with clear errors
  (unknown provider, no url, no key). Every program on the oar (its command, a vessel's runner,
  maren) resolves models this one way.
- **Aliases.** A family alias (`anthropic:haiku`, `anthropic:sonnet`, `anthropic:opus`) names the
  newest model of that family the oar knows, optionally with a thinking level
  (`anthropic:opus:high`). Callers name a family, never a dated model id, so they move up when the
  oar does. Settings may add aliases of their own (`"local:small": "ollama/qwen3:8b"`) or override
  these: one table.
- **Credentials** are a small interface that signs each request. The driver never knows where a
  key lives (environment, keyring, a login), and the tools never see it.
- **A model without native tools** still gets them, through a plain JSON protocol in the prompt.

## Limits and retries

A call can fail in two different ways, and the oar treats them differently.

- **Before anything streamed** (overloaded, rate limited, a server error): the call is tried
  again a few times, waiting a little longer each time. Nothing was seen, so nothing is repeated.
- **While it streamed** (the connection broke off, or went quiet too long): the answer is asked
  for again once, and the caller is told so. A stop the caller asked for is never retried.
- **Limits** keep a turn bounded: model calls per turn, tokens per turn, a time limit with no
  data and in total. Past a limit the turn ends with a clear reason. It never loops on quietly.

## A turn and a conversation

A **turn** is one prompt and everything until the model answers without calling a tool: call the
model, run the tools it asked for, give it the results, call again. A **session** is a
conversation of turns, optionally written to a file, one line per event, so it can be resumed,
read and searched.

The caller can follow a turn as events (text, tool calls, results) and as a trace of steps
(requests, waits, usage) that never contains what was said or a secret. A message can be added
to a running turn, and a stopped turn keeps the tool results it already has.

## A trunk with branches: many calls at once

Many visitors, users or lines of thought often share one start: the same system prompt and
opening, then each goes its own way. The oar models this as a **trunk** and its **branches**.

- The trunk is fixed once made: a system prompt and an opening that every branch begins with.
  Because the start is identical, the provider can cache it: a thousand branches pay for the
  long start almost once.
- A branch holds only its own last few turns, a rolling window on top of the trunk. A long
  conversation costs about as much as a short one.
- Branches never see each other and are safe to use at once. Two prompts on the same branch take
  turns. A failed turn leaves the branch as it was.
- Branches live in memory and are forgotten when dropped. Nothing touches the disk unless the
  caller saves one.

The rule underneath: **share the start, not the state.** What every call needs is written once
and never changes. What one call adds belongs to that call alone.

## Trimming the history

A conversation outgrows the model's context. The oar has two ways to make it fit:

- **Rolling** (branches): keep the trunk and the last N turns, drop the oldest.
- **Compaction** (long sessions): what came before becomes a summary. Before that, the agent
  chooses what must survive word for word: **anchors** (never lost) and **marks**, short kept
  notes of a kind (a decision and its reason, a promise, an open thread, a lesson), each with an
  optional end date. Marks have a small fixed budget: one past it is refused, never cut.

**The lesson of the cut prefix.** A model's thinking blocks are signed against the exact
messages that came before them. Once that prefix is cut, rolled or replaced, the signature no
longer matches and the API refuses the whole request. So whenever history is trimmed, the
thinking blocks of the kept assistant messages are dropped. Only an unfinished tool exchange
(the last call and its results) keeps its thinking, because the API needs it to continue. More
generally: **anything bound to a prefix must go when the prefix goes.** Trim at turn
boundaries, and treat signed or cached content as part of the past it was made in.

## Tools

The oar's own tools are few: read, grep, glob, bash, edit, write, and a question tool when
someone can answer. A caller picks among them and adds its own.

- **A guard, not a sandbox.** The tools keep to the working folder and to the folders the caller
  allows. They refuse secrets files and folders that must never change. A read-only set exists
  for an agent that only looks.
- **Changing tools need consent.** A tool that changes something is only given when asked for.
- **Long calls can go away.** A command that runs long becomes a job: the turn gets a handle
  and goes on, and the result comes back later as news.
- **Live tools.** An agent can write a tool for itself, one small file in a tools folder, read
  again every turn, and use it at its next turn with no build. A tool names no machine's paths,
  so it travels with its folder.

## What the oar is not

- **Not a being.** It has no purpose, no memory between programs, no voice. That is the
  host program's (a vessel): the oar is how one agent thinks and acts within a turn; the vessel
  is where an agent lives between turns.
- **Not an orchestrator.** It does not decide who runs when, wait for events, or keep queues.
  The program using it does.
- **Not a sandbox.** The guard reads what a command says. Real isolation is the host's job.
- **Not a server.** Ways in from the outside (HTTP, a token) belong to whoever hosts the agent.
- **Not tied to one program.** It imports nothing of the programs that use it.

## Using it in your own tool

The oar is a library first. To adopt it you decide five things. Everything else has a default.

- **Where the model is.** Pick a provider and a model by family (`anthropic:sonnet`), or name an
  OpenAI-compatible endpoint (`provider/model` plus its URL in the settings). A local model works
  too. With no native tool calling, the plain JSON protocol takes over.
- **Whose credentials.** Plug in your own `Credentials` (a key from your keyring, your
  environment, your vault). The oar never stores or prints them, and the tools never see them.
  A subscription login exists, but whether its terms allow your use is your call.
- **Where it may work.** One working folder, plus any folders it may read or write and any it
  must never touch. Then the tools: read-only, or with changing tools you allow explicitly.
- **What it keeps.** In memory only, or a conversation file you name, which you can resume.
  Compaction, anchors and marks then come with it. For many parallel calls, use a trunk and
  branches instead of many sessions.
- **How long it may go.** Steps, tokens and time per turn, and when to compact. The defaults
  fit a coding turn. A chat or a public page wants smaller ones.

What you bring yourself: deciding when a turn runs, what wakes it, and where its answer goes.
If the work needs it, also persistence beyond the conversation file and isolation stronger than
the guard. The oar asks nothing of your program and imports nothing from it. The small `oar`
command (login, status, run) is a convenience over the same library.

## Principles

1. **One call is the unit.** Everything is built from a single, well-behaved model call: bounded,
   retried only when nothing was seen, traced without content.
2. **Name families, not versions.** Callers ask for "the newest Sonnet". The oar knows which one
   that is today.
3. **Share the start, not the state.** A fixed trunk and independent branches let many calls
   run at once, cheaply and without seeing each other.
4. **Cut cleanly.** History is trimmed at turn boundaries, and whatever is bound to the cut part
   (thinking signatures, cache) goes with it.
5. **The agent chooses what it keeps.** Compaction keeps anchors and marks word for word. The
   rest may go, and the budget is fixed.
6. **Tools hold their own lines.** The guard lives in the tools, so every caller gets it.
   Changing things needs explicit consent.
7. **Small and standard.** Standard library only, a thin command, a library first.
