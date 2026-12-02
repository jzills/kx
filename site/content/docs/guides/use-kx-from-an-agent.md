---
title: Use kx from an agent
description: kx mcp serves diagnostics, ownership, evidence and marks to an AI agent over MCP — read-only against the cluster; it reads your indexes always, and saves its own listings only if you opt in.
weight: 9
---

The `kx mcp` command runs a Model Context Protocol server on stdin/stdout.
An agent gets the same view of the cluster kx gives you — health, ownership, events, logs, usage, manifests, image scans — and can read the numbers from your terminal's own listing, without ever writing to it unless you ask it to.

## Setup

For Claude Code:

```bash
claude mcp add kx -- kx mcp
```

For any client that reads its MCP server list as JSON:

```json
{
  "mcpServers": {
    "kx": {
      "command": "kx",
      "args": ["mcp"]
    }
  }
}
```

The server reads the same kubeconfig your shell does, so whatever `kubectl config current-context` reports is where the agent starts.

## The tools

| Tool | Reads |
| --- | --- |
| `list_marks` | Every mark you've pinned, in any cluster. |
| `mark` | Pins a name to a resource — the one write the server makes. |
| `list_resources` | Names and namespaces of one kind; with `lastRun`, the newest Job of each CronJob. |
| `diagnose` | Health: one resource's findings, or a namespace sweep. |
| `tree` | Ownership: what a resource owns and is owned by. |
| `events` | Warning and normal events recorded against one resource. |
| `logs` | Recent container logs, one Pod or a workload's Pods aggregated. |
| `top` | Current CPU and memory, against limits or Node capacity. |
| `describe` | `kubectl describe`'s account of one resource, which shows a Secret's sizes, never its values. |
| `get_yaml` | A resource's manifest, narrowable to a few fields, Secrets redacted. |
| `rollout_history` | A workload's revisions, or one revision's Pod template. |
| `scan` | Image CVEs from the configured scanner, at most 50 images a call by default. |

Your MCP client lists each tool's arguments itself, from the server's `tools/list` reply, with a description of every one.

## Attaching what you see

The server also offers resources: things you attach to a message instead of describing them.
In Claude Code, type `@` and pick one; it lands in your message as `@kx:` followed by its URI, where `kx` is the name you registered the server under.

| Resource | Holds |
| --- | --- |
| `kx://listing` | Your current kx listing: the command that made it, its context and namespace, and its rows in order, each with its index. The value of a `--token` or `--password` in that command reads `<redacted>`, and so does a `--proxy-url` with an `@` in it, since that is where a user and password go. |
| `kx://context` | The context and namespace the next tool call reaches, and the kx version serving it. |
| `kx://marks` | Every mark, as `list_marks` returns them. |
| `kx://docs/…` | One page of these docs per resource, such as `kx://docs/concepts/marks`. |

So "what's wrong with 3 in @kx:kx://listing?" works without pasting the table.
Its indexes are yours, the ones `kx describe 3` resolves, so they are there whether or not the server runs with `--write-listings`.
Like any index, they are read live: list again before the agent acts and 3 can name a different row, which is why the agent says which resource it resolved before it acts.
The agent acts on a row by passing its index, not the name it reads, so a listing you made in another context is refused as `kx describe 3` would refuse it, rather than sending the agent to a resource of the same name on the cluster you've since switched to.
No resource reaches the cluster.
Nor does one write to kx's state, with the one exception every kx command shares: a state file in a format this kx does not write is reset when it is read.
So when an upgrade changes that format, a server left running from before it clears the new kx's history and marks the first time it reads them; restart `kx mcp` after you upgrade kx.

## Running an investigation

The server's prompts are investigations written out once, which you run as commands.
Claude Code lists each as `/kx:` and its name; typing `/mcp__kx__triage` runs it too.

| Prompt | Arguments | Asks the agent to |
| --- | --- | --- |
| `triage` | `namespace`, optional | Sweep the namespace, follow the worst finding to a cause, and mark the resource at fault. |
| `explain` | `target`, then `namespace` for a kind/name | Find out why one resource is unhealthy, from its findings, tree, events and logs. |
| `rollout` | `target`, then `namespace` for a kind/name | Compare a workload's last two revisions against what has gone wrong since. |
| `cves` | `namespace`, optional | Scan the namespace's images and rank what is fixable. |

A target is one word, spelled as kx takes it: `deploy/api`, `@api`, or an index such as `3`.
So `/kx:explain 3` explains the third row of your current listing, and the agent names the resource it resolved to.
It spends the index on its first call only and names the resource from then on, so a listing saved partway through, by you or by the agent's own `tree` call, can't send it to another row.
A prompt is only instructions: the agent does the work with the same read-only tools.

## What it will never do

Every tool, `mark` included, is read-only against the cluster: kubectl only ever runs `get`, `describe`, `logs`, `top` and `rollout history`; client-go only ever `get`s, `list`s and `watch`es.
Nothing an agent calls here deletes, patches, scales, execs, port-forwards or edits anything.

The `mark` tool is the one write, and it writes kx's own state, not the cluster — the same `~/.kx/state.json` a mark set from your terminal lives in, so `@culprit` resolves the same resource whether you or the agent set it.
It only ever adds: it refuses any name that is already a mark, even one on the same resource, and there is no tool to remove one.

By default, the server never touches the history your `kx get` builds.
An agent's `list_resources`, `diagnose`, `tree` or `top` never saves a listing, so `kx 3` in your terminal resolves the same resource before, during and after an agent session runs alongside it.
That only changes if you start the server with `--write-listings` — see the next section.

Every kind, name and namespace an agent sends is validated before it reaches kubectl's argv — a leading `-` is refused rather than read as a flag — so a target can name a real resource but never inject one.
Image references a `scan` reads out of Pod specs get the same treatment: one that starts with `-` or contains `://` (a source URL to scout, such as `fs:///home`) — or, under grype, starts with one of its source prefixes such as `dir:` — comes back as an error row and never reaches the scanner.

{{% kx-note %}}
Marks are shared with your terminal, not private to the agent.
Running `kx mark api 3` at your prompt and an agent's `mark` tool write and read the same names, so a mark you hand an agent, or one it sets and tells you about, works either way from then on.
The agent can add a mark but never move one, and `kx mark` lists the ones it added with `kx mcp` in a VIA column.
Mark the same name yourself and it becomes yours.
{{% /kx-note %}}

## Sharing indexes with the agent

Indexes cross the bridge between your terminal and the agent in both directions.

The server uses the `KX_STATE` and `KUBECONFIG` its MCP client launched it with, not your shell's.
If your terminal sets a different `KX_STATE`, the bridge looks at a different state file from yours, in both directions.

**Terminal → agent.** You run `kx get pods`, then tell an agent "diagnose 3".
Give the agent an `index` of `3` in place of a `kind`/`name` target — a mark also works the same way — and it resolves against whatever listing your terminal currently has open, the same row `kx describe 3` would name.
This read is always on, needs no setup, and never writes anything: the agent learns the resolved name and namespace back in the result, never the number it sent.

**Agent → terminal.** By default an agent's own listings — `list_resources`, a `diagnose` sweep, `tree`, `top` — are never saved, so there's nothing in them for you to spend from your shell.
Start the server with `--write-listings` and that changes: those four tools save what they list to your kx history exactly as the matching CLI command would, and return each row's index.
An agent's `tree` call with a target (the analog of `kx tree 3`) still saves the whole walk it returns, so a tree node it shows you keeps the index it was saved at.
Each listing is stamped with the context it was read in, so if you switch context while an agent's sweep is running, its numbers are refused in the new context rather than resolved there.

```bash
claude mcp add kx -- kx mcp --write-listings
```

An agent-made listing is tagged, so you can tell it apart from your own: `kx state` shows it with a `via kx mcp` caption, `kx state --all` adds a VIA column naming `kx mcp` beside each agent entry, and `kx delete`/`kx drain` add "— from a kx mcp listing" to their confirm prompt when the index you're spending resolves against one.
Past that tag, it's an ordinary entry on your history stack — `kx state back` steps behind it like any other listing.
An agent listing the Pods you just listed with a plain `kx get pods` pushes its own entry beside yours, because the agent always names the namespace and your query didn't, so `kx state back` steps from the agent's copy to yours.
Had you typed the namespace too (`kx get pods -n default`), the two are the same query, and the agent's entry replaces yours, tag and all, as any re-run would.
That cuts both ways: agent listings count toward `max_history` (10 by default), so a busy agent can push your own listings off the stack, and an agent save while you've stepped back with `kx state back` drops the entries ahead of you, the same as any new listing would.

**Accepted risk.** With `--write-listings` on, an agent's listing becomes your *current* listing the moment it saves, so `kx delete 3` right after can mean the agent's row 3, not the one you last ran `kx get` for.
Every mutating command now says so when the index it resolves came from an agent's listing.
The `kx delete` and `kx drain` commands fold that into their confirm prompt, so you see it before you answer; skip the prompt with `--yes`/`-y` and they print the stderr notice below in its place.
The `kx scale`, `kx rollout` (`restart`, `undo`, `pause` and `resume`), `kx cordon`, `kx uncordon`, `kx debug`, `kx edit`, `kx exec`, `kx label`, `kx annotate`, `kx patch`, `kx taint` and `kx cp` print a muted line to stderr before they act: `Index 3 is from a kx mcp listing — Pod/web-healthy-abc123. Run 'kx state' to see it.`
It is a notice, not a prompt — nothing pauses, stdout is unchanged, and the exit code doesn't change either.
Commands that only read — `kx describe`, `kx logs`, `kx yaml`, `kx port-forward`, `kx events`, `kx tree`, `kx diag`, and `kx rollout status` and `history` — print nothing.
The `kx state` command shows which listing is current; `kx state back` is the way out if it isn't the one you meant.
The same live-resolution rule that makes index reads useful also makes them relative: an index always resolves against whatever listing is current *at the moment of the call*, so relisting between speaking a number and the agent acting on it changes what that number means — in the terminal or from an agent, alike.

**Concurrent writers.** The CLI and a running `kx mcp` server can both be mid-write to `~/.kx/state.json` — a mark from your terminal while `--write-listings` saves a sweep, say.
Every write takes a lock file beside the state file first, so one write finishes before the next one reads, instead of the two racing and one silently overwriting the other.
A writer that can't get the lock within a few seconds, because another kx holds it, fails rather than hanging.
Where no lock can be taken at all — a filesystem that doesn't support locking, or a lock file kx can't open even read-only — the write goes ahead unlocked, as kx wrote before the lock existed, rather than refusing every write.

## Secrets

On a Secret, the `get_yaml` tool redacts every value under `data` and `stringData`, and the `kubectl.kubernetes.io/last-applied-configuration` annotation, which carries a Secret's whole last-applied manifest, plaintext data included.
Keys are kept; values become `<redacted>`.

Redaction goes by what kubectl returns as well as by what was asked for: any manifest that comes back as a core `v1` Secret is redacted, however its kind was spelled (`secret`, `secrets.v1.`) and whether it was named directly or through a mark.

## Context follows your kubeconfig, live

The server keeps no state of its own about which cluster it is pointed at — it reads your kubeconfig on every call.
Switch context in another terminal and the agent's next call reads the new cluster.
Every result names the `context` it came from, so an agent — and you, reading the transcript — can tell which cluster answered.

## Scripting it by hand

Piping a request straight in closes stdin the moment `printf` finishes, and the server reads that as the client hanging up: it cancels whatever was still in flight, and the reply can be lost.

```bash
printf '...' | kx mcp             # the reply can be lost at EOF
(printf '...'; sleep 1) | kx mcp  # keep stdin open past the write
```

A real MCP client keeps its stdin pipe open for the life of the session, so this only bites when driving the server by hand.
