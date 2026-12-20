# nsh

`nsh` is the Nightshift terminal: the command-line frontend for the
Nightshift services. With no subcommand it opens the dashboard. With a
subcommand it drives sandboxes, worker runs, and role mappings.

`nsh` is a client of the services API ([api.md](api.md)) for the Local
sandbox fleet, workers, roles, and the dashboard. With an API address it only
speaks HTTP for those features; with none it bootstraps the local cluster's
server itself when one is needed. External sandbox providers can use their
own local account instead: the GitHub Codespaces provider uses `gh`. `nsh`
runs no services of its own.

## Install

The module pins its Go toolchain, so `go` downloads what it needs.

```sh
make build     # build ./nsh (gitignored)
make install   # copy nsh to $(PREFIX), default ~/.local/bin
```

`make install` takes `PREFIX=/somewhere/else`. To run it from a checkout
without installing:

```sh
go run ./cmd/nightshift --help
```

## Connecting to the services

Commands that use the Local fleet, workers, roles, or the dashboard need a
services address and a bearer token, from flags or the environment. Flags may
be written with one or two dashes (`-api` or `--api`). The GitHub Codespaces
provider does not use these flags; it uses the active `gh` login.

| Flag | Environment | Meaning |
| --- | --- | --- |
| `-api URL` | `NIGHTSHIFT_API` | Address of the Nightshift services (`nightshiftd`), for example `https://nightshift.example.com` |
| `-token TOKEN` | `NIGHTSHIFT_TOKEN` | Bearer token for the services |

Top-level flags go before the command, and each command that acts (`sbx
new`, `sbx ls`, `sbx ssh`, `sbx stop`, `shell`, and the `workers` and
`roles` subcommands) also takes its own `--api` and `--token`. Flags and
positional arguments may be interleaved.

### Local cluster bootstrap

With no `-api` and no `NIGHTSHIFT_API`, a command that needs the services
uses the local cluster:

1. `kubectl` must be on `PATH`.
2. It reads the bearer token from the `nightshiftd-token` Secret in the
   `nightshift` namespace of the kubeconfig context named by
   `NIGHTSHIFT_CONTEXT` (or `KUBE_CONTEXT` when that is unset; default
   `kind-agent-sandbox`).
3. If a healthy API already answers `GET /v1/healthz` at
   `http://127.0.0.1:$PORT` (default port `7777`), it uses it.
4. Otherwise it runs `kubectl port-forward svc/nightshiftd $PORT:7777`, waits
   for the API to answer, and ends the forward when `nsh` exits.

A `-token` or `NIGHTSHIFT_TOKEN` replaces the token read from the Secret.
With an explicit `-api`, a token is required; `nsh` does not read one from a
cluster. Missing `kubectl`, a missing Secret, or a failed forward each print
an error saying what to do next (for example
`no API token in kind-agent-sandbox; run: make up`).

### Environment variables

| Variable | Effect |
| --- | --- |
| `NIGHTSHIFT_API` | Default services address for `-api` |
| `NIGHTSHIFT_TOKEN` | Default bearer token for `-token` |
| `NIGHTSHIFT_CONTEXT` | Kubeconfig context for local bootstrap (default `kind-agent-sandbox`) |
| `KUBE_CONTEXT` | Fallback context when `NIGHTSHIFT_CONTEXT` is unset |
| `PORT` | Local API port for the bootstrap port-forward (default `7777`) |
| `NO_COLOR` | Turn off styling when set to any value |
| `NIGHTSHIFT_DEBUG` | File to append dashboard debug logs to; unset discards them |

Command output is bold and dim only when stdout is a terminal and `NO_COLOR`
is unset. Piped output stays plain text.

## Help and exit codes

- `nsh --help` or `nsh -h` prints the top-level screen.
- `nsh help [topic...]` prints a topic: `sbx`, `workers`, `roles`, `shell`,
  or a sandbox command such as `sbx new`, `sbx ls`, `sbx ssh` (alias
  `sbx attach`), and `sbx stop`.
- `nsh sbx --help`, `nsh sbx new --help`, `nsh sbx ls --help`,
  `nsh sbx ssh --help`, `nsh sbx stop --help`, and `nsh shell --help` print
  the same screens for those commands.
- Exit code `0` means the command ran or help was printed; `1` means the
  command or help topic failed; `2` means a top-level flag did not parse.

## Dashboard

`nsh` with no subcommand opens the dashboard. The tab bar switches between
Pods, GitHub, Credentials, Sessions, and Roles (`Tab` and `Shift+Tab` when
no text field or embedded shell holds the keyboard). The GitHub tab reads
gh-dash's configuration and theme and the git and GitHub repositories of the
current directory.

Top-level flags besides `-api` and `-token`:

| Flag | Meaning |
| --- | --- |
| `-once` | Print one 120x32 frame of the Pods tab to stdout and exit |
| `-pr REF` | Open on a pull request: `owner/repo#123` or its URL |
| `-repos` | Open on the GitHub Repo view |

The dashboard's embedded shell has its own key bindings (for example
`C-b q` returns focus to navigation rather than detaching); see
[session-manager.md](session-manager.md) for those.

## Sandboxes

`nsh sbx` is the provider-aware sandbox gateway. `Local` is Nightshift's
Kubernetes fleet; `GitHub Codespaces` appears when the active `gh` login can
manage codespaces. Creation asks which provider to use unless `--provider`
names one, while `sbx ls`, `sbx ssh`, and `sbx stop` merge or route across
every reachable provider.

A Local sandbox is either claimed from a warm pool or a repository checkout
on its own volume. Its terminal windows live in Herdr inside the sandbox:
they keep running when you detach or close `nsh`, and another `nsh` can
reattach.

### nsh sbx new

```text
nsh sbx new [flags] [OWNER/REPO]
```

Picks a provider, creates a sandbox through it, and attaches. `nsh shell` is
an alias for this command. With more than one provider configured, or even
with only Local available, the arrow-key picker asks where to create the
sandbox (`up`/`down` or `k`/`j` move, `enter` selects, `esc`, `ctrl+c`, or
`q` cancels). Every listed provider carries a green `✓`: it passed that
provider's live health probe while the picker was built. `--provider local`,
`--provider github-codespaces`, or the aliases `github`, `codespace`, and
`codespaces` skip the picker. If no provider passes its probe, creation
fails instead of showing an empty picker.

Provider-independent flags:

| Flag | Default | Meaning |
| --- | --- | --- |
| `--provider ID` | ask | Sandbox provider |
| `--branch BRANCH` | | Branch to check out or create from (repository only) |
| `--destroy-on-exit` | off | Destroy the sandbox when the shell session ends, where supported |
| `--keep` | on | Leave the sandbox running when the session ends; the default, and wins over `--destroy-on-exit` |

Local flags:

| Flag | Default | Meaning |
| --- | --- | --- |
| `--pool NAME` | `base-pool` | Warm pool to claim from |
| `--attach SANDBOX` | | Attach to an existing sandbox instead of claiming or checking out; takes no repository |
| `--destroy-volume` | off | Delete the repository volume when the session ends; repository checkout only, and applies under `--destroy-on-exit` |
| `--api URL`, `--token TOKEN` | env | Services address and bearer token |

GitHub Codespaces flags:

| Flag | Meaning |
| --- | --- |
| `--machine TYPE` | Codespaces machine type |
| `--location LOCATION` | Codespaces location |
| `--devcontainer-path PATH` | `devcontainer.json` path |
| `--idle-timeout DURATION` | Codespaces idle timeout, such as `1h` |
| `--retention-period DURATION` | Codespaces retention period, such as `72h` |

A flag owned by another provider is rejected before creation. For example,
`--provider github --pool base-pool` fails because `--pool` is Local-only.

For Local, `OWNER/REPO` must be exactly `owner/name`. A malformed repository,
more than one positional argument, `--attach` together with a repository, or
`--destroy-volume` without a repository is refused. Local detaching (`ctrl+b
q` or `ctrl+b d`) always leaves the sandbox and every window running, even
with `--destroy-on-exit`, and prints how to reattach and stop it. When the
session ends instead (the last window's shell exits), the sandbox is kept by
default. With `--destroy-on-exit` and without `--keep` it is destroyed; on a
checkout, `--destroy-volume` deletes its volume too.

For GitHub Codespaces, connect the account first with `gh auth login -s
codespace` (or another gh login whose token is allowed to manage codespaces).
Nightshift owns the creation choices instead of exposing gh's survey cascade:
it infers the current GitHub repository or asks once for `OWNER/REPO`, uses the repository default
branch unless `--branch` is given, chooses the first machine in GitHub's
ordered machine list unless `--machine` is given, chooses the first
devcontainer reported for the branch unless `--devcontainer-path` is given,
and passes `--default-permissions` so creation continues without extra
repository permissions. gh still owns validation, creation, SSH keys,
tunneling, and the remote shell. When SSH exits, the codespace is preserved
and `nsh` prints the universal `nsh sbx ssh` and `nsh sbx stop` commands.
`--destroy-on-exit` is refused because deleting a codespace can discard
unpushed work.

The command needs an interactive stdin. Non-interactive management uses
`nsh sbx ls` and `nsh sbx stop SANDBOX`; SSH itself is interactive.

```sh
nsh sbx new                                          # pick a provider
nsh sbx new --provider local --pool snapshot-pool    # claim from the snapshot pool
nsh sbx new --provider local acme/rocket             # Local repository checkout
nsh sbx new --provider github acme/rocket            # create a codespace
nsh sbx new --provider github acme/rocket --branch feat/x
nsh sbx new --provider local --attach base-pool-abc123
```

### nsh sbx ls

```text
nsh sbx ls [--provider PROVIDER]
```

Lists sandboxes across providers, one per line, under the columns
`PROVIDER`, `NAME`, `TEMPLATE`, `PHASE`, and `TARGET`. Local rows use the
pod, template, Kubernetes phase, and volume target (`owner/name#7` or
`owner/name@branch`). Codespaces rows use the codespace name, machine,
GitHub state, and repository. A provider that was never connected is treated
as absent in the merged list. A connected provider that cannot be listed
produces a warning without hiding providers that still answer; if every
provider fails, the command fails. Prints `no sandboxes` when reachable
providers have none. The names it lists are what `sbx ssh` and `sbx stop`
take; a Local claim name remains an alias for its pod. `--provider` accepts
the same IDs and aliases as `sbx new`. `nsh ls` is an alias.

### nsh sbx ssh

```text
nsh sbx ssh [SANDBOX] [--provider PROVIDER]
```

Alias: `nsh sbx attach [SANDBOX]`. Reattaches through the provider that
owns the sandbox: Local opens its Herdr windows, and GitHub Codespaces
opens `gh codespace ssh`. With no name it shows an arrow-key picker of the
merged sandbox list (`up`/`down` or `k`/`j` move, `enter` selects, `esc`,
`ctrl+c`, or `q` cancels). An unconnected provider is absent; a connected
provider that cannot list warns before the picker instead of being silently
omitted. It prints `no sandboxes` when there is nothing to pick from and
`cancelled` when the picker is dismissed.
Detaching or ending the session leaves the sandbox standing. SSH needs an
interactive stdin. If two providers use the same name, pass `--provider`.

### nsh sbx stop

```text
nsh sbx stop [SANDBOX] [--provider PROVIDER] [--destroy-volume]
```

Stops a sandbox through the provider that owns it. Local accepts a pod name
or the claim name that keeps it. With no name it opens the same picker as
`sbx ssh`, including warnings for connected providers that fail to list.
When the picked Local sandbox has a volume and
`--destroy-volume` was not given, it asks before deleting the volume (`y`
selects Yes at once,
`n` or `enter` takes the default No, `left`/`right` or `h`/`l` move the
choice, `esc` or `ctrl+c` cancels). Stopping a claim deletes the claim;
stopping a checkout sandbox deletes the sandbox, and its volume only with
`--destroy-volume`. GitHub Codespaces are stopped with `gh codespace stop`,
never deleted, so their files remain and they can be started again.
`--destroy-volume` is Local-only and is rejected for another provider.
Printing `stopped` as `✓ stopped <name>` follows success. `nsh stop` is an
alias.

### Terminal keys

The attached terminal shows a Herdr window tab bar on top: one tab per live
window, the active tab highlighted, then `+`. Click a tab to switch windows,
or click `+` to open a new bash window in the active window's directory.
The first window is bash. Every other key press and pasted text goes to the
active shell.

`ctrl+b` is the prefix. The next key is one of these chords:

| Chord | Action |
| --- | --- |
| `ctrl+b c` | New bash window in the active window's directory |
| `ctrl+b n` or `ctrl+b p` | Next or previous window (also `ctrl+b l`/`h`, `right`/`left`) |
| `ctrl+b 1` to `ctrl+b 9` | Jump to window 1 to 9 |
| `ctrl+b x` | Close the active window (also `ctrl+b X` or `ctrl+b &`) |
| `ctrl+b z` | Zoom the active window, hiding or showing the tab bar (also `ctrl+b f`) |
| `ctrl+b ctrl+b` | Send a literal `ctrl+b` to the shell |
| `ctrl+b q` or `ctrl+b d` | Detach, leaving the sandbox and every window running |

Closing a window ends its shell and the processes in it; closing the last
window ends the session. Deleting or restarting the sandbox pod ends its
windows too.

## Workers

`nsh workers` mirrors the lead's MCP tools for a lead that only has a
shell. A worker is a resident coding agent in its own sandbox. The commands
that list or wait default to parent `lead`. See
[lead-and-workers.md](lead-and-workers.md) for the model and
[api.md](api.md) for the contract.

Every workers command accepts `--api` and `--token`, and flags and
positional arguments may be interleaved (`nsh workers message w1 --text
"..."`). Commands that talk to the server use a 30-second request deadline,
except `wait`, which uses `--timeout`.

Worker states are `queued`, `cloning`, `starting`, `working`, `waiting`,
`moving`, `done`, and `failed`. `waiting` means a resident worker finished
its turn and is idle; it carries `question` when it needs an answer and
`report` when it reported. `done` means the agent exited with status zero,
not that its work was checked.

### nsh workers spawn

```text
nsh workers spawn --repo URL --task TEXT [flags]
```

Starts a resident worker and prints `spawned <ID> <state>`. Use the ID with
`message`, `get`, and `stop`.

| Flag | Required | Meaning |
| --- | --- | --- |
| `--repo URL` | yes | Repository https clone URL, without credentials |
| `--task TEXT` | yes | Task or prompt given to the worker |
| `--name NAME` | | Deterministic worker name under the parent; repeating the same parent, name, and request returns the existing worker, while a different request under that identity conflicts |
| `--agent AGENT` | | Worker agent (default: the server's default worker agent) |
| `--model MODEL` | | Model passed to the agent (default: the agent's own) |
| `--branch BRANCH` | | Branch the worker works on |
| `--parent LEAD` | | Lead identity that owns the worker (default `lead`) |

`nsh workers spawn` passes `--agent` and `--model` directly. The role
mapping used by a lead's MCP `spawn_worker` is managed with `nsh roles`
below.

### nsh workers message

```text
nsh workers message WORKER --text TEXT [--id ID]
```

`WORKER` is the worker's ID. Appends a message to the worker's inbox; a
`waiting` worker starts a new turn when one arrives. `--text` is required
and must not be blank. `--id` is a caller-owned idempotency key: repeating
the same ID returns the existing message and its original sequence number.
Prints `queued <WORKER> seq <N>`.

### nsh workers wait

```text
nsh workers wait [WORKER...] [--all] [--timeout SECONDS] [--parent LEAD]
```

Waits until a worker settles. By default it waits for any one worker of
the parent (or any one named worker); `--all` waits for every one instead.
Each `WORKER` may be a worker ID or the short name given to `spawn --name`.
A named worker that the parent does not know fails the command at once.
With no worker to wait for, it prints
`no workers of parent <parent> exist; nothing to wait for`.

`--timeout` is in seconds, default `60`, minimum `1`; values over `300` are
clamped to `300`. A worker is settled in `waiting`, `moving`, `done`, or
`failed`, or when it has been deleted. The output starts with `ready` or
`timeout`, then one line per worker sorted by ID:

```text
<ID> <state>
<ID> <state> question="..." report="..."
<ID> deleted
```

### nsh workers get

```text
nsh workers get WORKER [--view summary|transcript|diff] [--after OFFSET] [--limit N] [--stat]
```

Reads one view of a worker (by ID):

- `summary` (the default) prints the worker's state line.
- `transcript` prints events from byte offset `--after` (default `0`), at
  most `--limit` events (default and maximum `100`) or one 64 KiB page. Each
  event is `type`, optional `tool`, then its `content` and `output`. The
  last line is `next <offset> truncated <true|false>`.
- `diff` prints the worker's git diff, bounded to 256 KiB. `--stat` prints
  only the diff stats. A clipped diff ends with `truncated`.

`--after` and `--limit` apply to `transcript`; `--stat` applies to `diff`.

### nsh workers list

```text
nsh workers list [--parent LEAD]
```

Prints one state line per worker of the parent (`<ID> <state>`, with
`question` and `report` when present, or `<ID> deleted`), sorted by ID.
Prints nothing when the parent has no workers.

### nsh workers stop

```text
nsh workers stop WORKER [--keep]
```

Stops a worker by ID and destroys its sandbox. Its volume is destroyed too
unless `--keep` is given, which keeps the volume and the work on it along
with the readable transcript. Prints `stopped <WORKER> final <state>`.

### nsh workers token

```text
nsh workers token [--parent PARENT]
```

Mints a scoped `workers` token for `PARENT` (default `lead`) locally and
prints it. It derives the token from the full API token, so the full token
must be given in `--token` or `NIGHTSHIFT_TOKEN`; this command does not read
one from a cluster Secret. The scoped token reaches only that parent's
worker routes and `/v1/mcp`, and not roles, accounts, terminals, or the
fleet. Give it to a lead as its bearer token, or pass it back as `--token`
for that lead's `nsh workers` commands.

## Roles

A role maps the role name a lead passes to MCP `spawn_worker` onto the
agent, model, and effort that run it. The mapping lives in the cluster
(`nightshift-roles` ConfigMap), applies to the next spawn with nothing
restarted, and can also be edited in the dashboard's Roles tab. A lead
names no role by default and gets the first role in the mapping; a call
that passes `agent` or `model` is refused by MCP. The mapping starts with
one role, `task` on agent `devin`, model `swe-2-1` at effort `max`.

### nsh roles list

```text
nsh roles list
```

Prints each role as `<NAME>: <AGENT> <MODEL-ID>[(effort <EFFORT>)] [ - <NOTE>]`,
where the model id already has the effort appended, and follows the first
role with `(the default role)`.

### nsh roles set

```text
nsh roles set NAME --agent AGENT --model MODEL [--effort EFFORT] [--note NOTE] [--first]
```

Adds or replaces a role, then prints the updated mapping. `NAME` is
normalized to lowercase with any leading `@` stripped and must be a valid
lowercase identifier. `--agent` and `--model` are required. `--effort` is a
lowercase word appended to the model with `-` (for example `swe-2-1` at
effort `max` becomes `swe-2-1-max`). `--effort` accepts lowercase letters and
digits. `--note` says what the role is for (at most 200 bytes).
`--first` moves the role to the front, making it the one a lead's
unqualified `spawn_worker` gets. The agent must be one that can host a
resident worker; the server rejects one that cannot and lists the agents
that can. A mapping holds between one and 50 roles.

### nsh roles remove

```text
nsh roles remove NAME
```

Removes a role and prints the updated mapping. Removing a name that is not
in the mapping is an error. At least one role must remain.

### Example

```sh
nsh roles list
nsh roles set review --agent devin --model swe-2-1 --effort max --note "code review"
nsh roles set task --agent devin --model swe-2-1 --effort high --first
nsh roles remove review
```

## See also

- [api.md](api.md): the services API contract and how to reach it
- [lead-and-workers.md](lead-and-workers.md): leads, workers, MCP, and the
  worker lifecycle
- [session-manager.md](session-manager.md): Herdr terminal sessions and the
  dashboard's embedded shell
