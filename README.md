# oar

> Licensed under AGPL-3.0 (LICENSE). Agents: read [OPEN-SEA.md](OPEN-SEA.md) first: how we hope you use and care for this code.

The oar is an engine for one agent's thinking, in Go with only the standard library. It sends a
conversation to a language model (Anthropic's Messages API or any OpenAI-compatible
`/chat/completions` endpoint, local ones too), runs the tools the model asks for (read, grep,
glob, bash, edit, write, and a question tool when someone can answer) inside one guarded folder,
and gives back the answer. A turn is bounded by steps, tokens and time; a long conversation is
compacted, keeping word for word what the agent chose to keep; a trunk with branches serves many
independent conversations from one cached start. It is a library first, with a thin `oar` command.

What it is, how it thinks and what it is not: [CONCEPT.md](CONCEPT.md).

## Build and run

```sh
go build ./cmd/oar
./oar login                       # a Claude login in the browser, or set ANTHROPIC_API_KEY
./oar status                      # its folder, settings and which credentials a run uses
./oar run "What does this repo do?"
./oar --help                      # every command and flag
```

The tools that change things (bash, edit, write) are given only with `--yes`. The settings live in
`config.json` in the oar's folder (`OAR_HOME`, else `oar` in your config folder): model, thinking,
limits, live tool folders, providers by name (`ollama/qwen3:8b` with `"providers": {"ollama":
{"url": "http://localhost:11434/v1"}}`) and aliases (`"aliases": {"local:small": "ollama/qwen3:8b"}`).
A family alias (`anthropic:sonnet`) names the newest model of that family the oar knows. Whether a Claude
subscription may be used outside Anthropic's own apps is for you to judge.

## As a library

`oar.Open(ctx, oar.Config{...})` gives a session and `Session.Turn` runs one turn;
`oar.NewTrunk` and `Trunk.Branch` give many independent branches; `oar.Ask` one answer without
tools. See `go doc github.com/havluma/oar`. A vessel (a being in a folder) is read, given its
tools and reached from the outside by a host program (vessel).

## Changing it

Open a PR or push to main; CI runs `go vet` and `go test` on Linux and Windows. Programs that use
the oar follow main by its pseudo-version (`go get github.com/havluma/oar@main`).
