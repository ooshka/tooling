# revai

Review AI: a local PR review workspace where a developer and an AI agent
discuss code privately alongside the public Bitbucket Data Center conversation.

See [ROADMAP.md](ROADMAP.md) for the architecture and implementation plan.

## Build

Requires Go 1.22 or later.

```
make test      # vet and run the tests
make build     # bin/revai
make install   # go install into $GOBIN (default ~/go/bin)
```

The agent runs `claude` (override with `$REVAI_CLAUDE`) on the default model
unless `$REVAI_AGENT_MODEL` or `revai agent --model` names one.
