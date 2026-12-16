# GitHub Codespaces as a sandbox provider

Research for making Nightshift's sandbox commands provider-aware. Primary
sources are GitHub's Codespaces documentation, the GitHub CLI manual, and the
GitHub CLI source code.

## Authentication and capability

- A person signs in with `gh auth login`; GitHub's own Codespaces CLI guide
  assumes this has already happened. Tokens can also come from `GH_TOKEN` or
  `GH_ENTERPRISE_TOKEN` for non-interactive use.
  Sources: [Using GitHub Codespaces with GitHub CLI](https://docs.github.com/en/codespaces/developing-in-a-codespace/using-github-codespaces-with-github-cli),
  [Authenticating with GitHub CLI](https://docs.github.com/en/github-cli/github-cli/authenticating-with-github-cli).
- The OAuth scope that permits creating and managing codespaces is named
  `codespace`. A token may therefore be valid for GitHub API use while still
  being unable to manage codespaces.
  Source: [Scopes for OAuth apps](https://docs.github.com/en/apps/oauth-apps/building-oauth-apps/scopes-for-oauth-apps).
- `gh auth status` reports the active account and refreshes supported tokens,
  but it is not a capability probe for Codespaces. Nightshift treats
  `gh codespace list --limit 1` as the probe: success means the active `gh`
  account can use the provider; failure keeps the provider out of the picker
  or explains an explicit `--provider github-codespaces` failure.
  Source: [`gh auth status`](https://cli.github.com/manual/gh_auth_status).

## Creation

`gh codespace create` is the supported CLI creation path:

```text
gh codespace create -R OWNER/REPO [-b BRANCH]
```

Relevant flags are `--machine`, `--location`, `--devcontainer-path`,
`--display-name`, `--idle-timeout`, `--retention-period`, `--status`, and
`--default-permissions`.
Source: [`gh codespace create`](https://cli.github.com/manual/gh_codespace_create).

The CLI source establishes several behaviors that matter to Nightshift:

- With no `--repo`, `gh` interactively asks for a repository, defaulting to
  the current repository's resolved remote when one exists; it then asks for
  a branch, blank meaning the repository default branch.
- With no `--machine`, one available machine is selected automatically; when
  several exist, `gh` asks. A supplied machine is validated against the
  repository, branch, location, and devcontainer.
- Devcontainer selection is automatic only when exactly one default-path
  devcontainer exists (`.devcontainer.json` or
  `.devcontainer/devcontainer.json`); otherwise `gh` asks.
- Creation can require additional permissions. `gh` offers browser approval
  or continuing without them; `--default-permissions` chooses the latter
  non-interactively.
- The API create call may finish asynchronously. The CLI polls until the
  codespace state is `Available` before printing the codespace name on
  stdout, so a successful create command is already a readiness boundary for
  connecting. Post-create commands and dotfiles can still continue afterward;
  `--status` is the CLI's explicit wait for those.
  Source: [GitHub CLI `create.go`](https://github.com/cli/cli/blob/trunk/pkg/cmd/codespace/create.go)
  and [`api.go`](https://github.com/cli/cli/blob/trunk/internal/codespaces/api/api.go).

GitHub's lifecycle documentation divides creation into VM/storage assignment,
container creation and repository clone, connectability, then post-create
setup. A codespace's work persists across stop and restart, but deletion
discards work that was not committed and pushed.
Sources: [Creating a codespace for a repository](https://docs.github.com/en/codespaces/developing-in-a-codespace/creating-a-codespace-for-a-repository),
[Understanding the codespace lifecycle](https://docs.github.com/en/codespaces/about-codespaces/understanding-the-codespace-lifecycle).

## SSH

`gh codespace ssh -c CODESPACE_NAME` connects a local terminal to a running
codespace. The command starts or finds the remote SSH server, creates a local
tunnel, and runs OpenSSH against it. If no usable key exists, `gh` creates an
automatic `~/.ssh/codespaces.auto` key pair. `--config` can instead print
OpenSSH host configuration, letting ordinary `ssh`, `scp`, `rsync`, and Git
remotes use codespaces.
Sources: [`gh codespace ssh`](https://cli.github.com/manual/gh_codespace_ssh),
[GitHub CLI `ssh.go`](https://github.com/cli/cli/blob/trunk/pkg/cmd/codespace/ssh.go).

The default devcontainer image includes and starts an SSH server. A custom
image that does not include one needs the devcontainer feature:

```json
"features": {
  "ghcr.io/devcontainers/features/sshd:1": {
    "version": "latest"
  }
}
```

Source: [Using GitHub Codespaces with GitHub CLI](https://docs.github.com/en/codespaces/developing-in-a-codespace/using-github-codespaces-with-github-cli).

## Listing, stopping, and deleting

- `gh codespace list` supports JSON fields `createdAt`, `displayName`,
  `gitStatus`, `lastUsedAt`, `machineName`, `name`, `owner`, `repository`,
  `state`, and `vscsTarget`.
  Source: [`gh codespace list`](https://cli.github.com/manual/gh_codespace_list).
- `gh codespace stop -c NAME` stops a running codespace without deleting its
  files.
  Source: [`gh codespace stop`](https://cli.github.com/manual/gh_codespace_stop).
- `gh codespace delete -c NAME` deletes it. `--force` skips confirmation for
  codespaces with unsaved changes, so it is destructive and should never be
  the meaning of a merely detached session.
  Source: [`gh codespace delete`](https://cli.github.com/manual/gh_codespace_delete).

## Integration consequences

1. GitHub Codespaces is repository-centric. Nightshift must therefore learn
   one repository before it can remove the rest of gh's setup cascade: it
   uses `gh repo view` in the current repository, or asks once for
   `OWNER/REPO` when there is no positional repository and no current one.
2. Creation and SSH should delegate backend behavior to `gh` rather than
   reimplementing tunneling, key management, machine validation, or the API
   create call. Nightshift owns the avoidable choices before invoking
   creation: repository default branch, first reported devcontainer, first
   machine in GitHub's ordered machine list, and `--default-permissions`.
   The metadata queries use `gh api --method GET` because adding `-f`
   parameters otherwise changes `gh api` from GET to POST. Explicit
   `--branch`, `--machine`, `--devcontainer-path`, `--location`, idle, and
   retention flags remain overrides.
3. Creation must keep stdin and stdout on the real terminal: piping stdout
   to capture the printed name makes `gh` report `failed to prompt: no
   terminal` whenever any prompt remains. Nightshift passes a random
   `--display-name` and reads the created machine name back from
   `gh codespace list --json name,displayName`. Because Nightshift pre-fills
   the survey choices, that terminal is now for progress and unexpected
   backend interaction rather than a cascade of required questions.
4. `Available` after `gh codespace create` is enough to attempt SSH. Waiting
   for post-create setup is a separate choice and should not be mandatory.
5. `stop` and `delete` must remain distinct. `nsh sbx stop` uses
   `gh codespace stop`, never `delete`, so files and unpushed work persist
   and the codespace can start again. Nightshift's existing
   `--destroy-on-exit` means deletion for local sandboxes, but applying it to
   a Codespace would destroy unpushed work. The integration refuses that
   combination rather than silently choosing a destructive meaning.
6. Codespaces does not use Nightshift's warm pools, checkout volumes, Herdr,
   or the Nightshift API. Pool-, volume-, and attach-specific local flags are
   therefore invalid for the GitHub provider. Universal lifecycle commands
   merge providers but route mutations only to the owning provider. Nightshift
   shows `nsh sbx ssh`/`stop` hints rather than raw gh commands, treats gh
   authentication and capability failures as "not connected", and omits an
   unconnected provider from unfiltered lifecycle catalogues instead of
   repeating gh's onboarding text beside working Local commands.
