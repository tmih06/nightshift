# AGENTS.md

Rules for working in this repository. Read `CONTEXT.md` first: it holds the
project context, the layout, and the verify commands.

## Working principles

- Read before you write. Check `CONTEXT.md`, `ARCHITECTURE.md`, and the code
  you are about to touch before changing it.
- Keep each change small and focused on one concern. Do not refactor or
  reformat code the task does not need.
- Verify before you call work done. Run the checks under "Verify" in
  `CONTEXT.md` that cover your change, and report failures as they are.
- Keep the docs true. When a change alters behavior, layout, or commands,
  update `CONTEXT.md`, `ARCHITECTURE.md`, or `docs/` in the same change. When
  it ships a roadmap item, tick it in `README.md`.
- Keep `README.md` free of technical detail. It speaks to people who want to
  know what Nightshift does, not how.
- Stay scoped to Nightshift's cluster resources. Touch only the
  `kind-agent-sandbox` cluster and Nightshift's namespaces (`nightshift` and
  `nightshift-egress`), and clean up any claim you create.
- Ask before anything hard to undo: deleting cluster resources you did not
  create, force-pushing, or rewriting history.
- Keep build output, binaries, and credentials out of the repo. Never bake
  secrets into the sandbox image.

## Quality gate

Run `make quality-tools` once, then `make gate` before calling work done. It
builds, lints changed packages, and runs the diff rules in seconds. CI runs
`make gate-full`, which adds race tests, Semgrep, coverage, the debt ratchet,
and vulnerability scans.

- Build and test: `go build ./...`, `go test ./...`.
- One linter: `.tools/bin/golangci-lint run --enable-only errcheck ./internal/tui/app/...`.
- Semgrep rules: `semgrep scan --metrics=off --config .semgrep/slop.yml internal`.
- Debt fell: `make quality-baseline`, then commit the lower counts.

A human's explicit instruction takes priority over every rule in this file, including this gate. These rules bind agents acting on their own: never bypass the gate, never add `//nolint`, `t.Skip`, or disable a rule to make it pass, and never edit gate config to loosen it. If a rule seems wrong, stop and ask the human.

## Go conventions

- Wrap errors with `%w` and surface them as UI status (`internal/services/cluster/volume.go`).
- Keep stdout clear: it belongs to the TUI. Log through `log`, which
  `cmd/nightshift/main.go` discards unless `NIGHTSHIFT_DEBUG` names a file.
- Take `ctx` first. Commands with no parent start from `context.WithTimeout`
  (`internal/tui/repoview/model.go`).
- Respect the layers: `internal/services` owns the cluster and `internal/tui` reaches
  it only through `api/v1` and `api/client`. Inside the services, `cluster`,
  `egress`, and `manifest` are leaves and `session` imports only `cluster`. Tabs
  talk through `internal/tui/app`, and vendored code imports nothing
  first-party. `depguard` and `internal/architecture_test.go` enforce this.
- Give every goroutine an owner: a `sync.WaitGroup`, done channel, or context
  (`internal/tui/dashboard/model.go`).
- Write first-party tests with the standard library and plain `t.Errorf`
  (`internal/tui/dashboard/dashboard_test.go`).
- Reuse `internal/services/cluster` for `kubectl`, `internal/services/session`
  for Herdr, `internal/tui/dialog` for dialogs, and gh-dash's `tui/theme` for styling.

## Guardrails

### Root-cause fixes must leave a guardrail

Whenever you fix a bug or defect by finding its root cause, you MUST also add a rule that prevents the same class of problem from recurring, in the same PR. Do this in order of preference:

1. **Mechanical enforcement**: a new or tightened golangci-lint setting, a Semgrep rule (with positive and negative fixtures), a forbidigo/depguard entry, or a regression test that fails without the fix.
2. **A written rule** in the "Learned rules" section below, when it cannot be enforced mechanically.

Every entry in "Learned rules" must follow this format, be specific and testable, and be checked for duplicates first (merge with or sharpen an existing rule instead of adding near-copies):

- **Rule**: one imperative sentence.
- **Why**: the incident or bug that caused it (PR, commit, or issue link).
- **Enforced by**: the lint rule, Semgrep id, or test name, or "manual" if none.

A fix PR that adds no rule must say why in its description (for example, "one-off typo, no recurring class"). Do not add vague rules like "be careful with errors". If a rule can't be made specific enough to check, don't add it.

### Maintaining the rules

When a learned rule becomes mechanically enforced, update its "Enforced by".
Prune rules that no longer apply. Past about 200 lines, move older detail into
`docs/rules/` and link to it.

## Learned rules

- **Rule**: Reuse T3's message editor, send action, and composer controls for Nightshift session creation.
  - **Why**: The separate session form diverged from the stock T3 composer (PR #33).
  - **Enforced by**: Manual comparison with the T3 draft composer.
- **Rule**: Disable the T3 connection before stopping its Nightshift sandbox.
  - **Why**: A saved connection can retry discovery after the gateway loses its ready target (PR #33).
  - **Enforced by**: `sessionLanding.test.ts`.
- **Rule**: Give every external command a deadline.
  - **Why**: A `git clone` stalled forever on a hung stream (`82ea704`).
  - **Enforced by**: `noctx`.
- **Rule**: Assign a mutating model command to a variable before `return m, cmd`.
  - **Why**: Go leaves the order unspecified, so 8 sites may return stale state (`docs/quality-discovery.md`).
  - **Enforced by**: `gocritic` `evalOrder`.
- **Rule**: Build render output in one `strings.Builder` pass, never by repeated joins.
  - **Why**: An O(N^2) join made the commits tab lag (`4b3e2f4`).
  - **Enforced by**: `perfsprint`, `BenchmarkPRCommitsTab`.
- **Rule**: Send all input to the shell while it holds focus.
  - **Why**: Wheel and click events leaked past the focused shell (`28619be`).
  - **Enforced by**: `TestNoInputLeaksFromShell`.
- **Rule**: Drain shell input as one ordered batch at a time.
  - **Why**: Concurrent sends reordered fast typing (`b18d72a`).
  - **Enforced by**: `TestShellInputQueue`.
- **Rule**: Make the zero value of model state the correct default, never a
  sentinel constant the constructor must initialize.
  - **Why**: `shellPin` used -1 for "follow the live screen", but the zero
    value 0 meant "pinned at the oldest row", so a fresh shell clamped every
    wheel-up back to the pin it already held and scrolling never moved.
  - **Enforced by**: `TestAFreshShellFollowsAndScrolls`.
- **Rule**: Give every provider a quota and model fetcher when it joins the
  shipped access tokens.
  - **Why**: Devin signed in and carried traffic but its binding had no
    fetcher, so its quota windows and model list stayed empty.
  - **Enforced by**: `TestEveryShippedAccessTokenFetchesQuota`.
- **Rule**: Scale usage graphs against the sandbox limit, not the window's peak.
  - **Why**: A 45% load drew as a full graph (`e14c24f`).
  - **Enforced by**: `TestBrailleGraph`.
- **Rule**: Resolve gate package lists through `go list ./...`.
  - **Why**: The fast gate linted Semgrep fixtures as a package (`a413a9b`).
  - **Enforced by**: manual.
- **Rule**: Keep `k8s/` YAML lines within 80 columns.
  - **Why**: A long comment failed Lint on `main` (`9ee64a4`).
  - **Enforced by**: `make lint`.

- **Rule**: Forward the API in `with-api` when `NIGHTSHIFT_API` names its own
  local port.
  - **Why**: An exported address from an earlier session made `make tui` skip
    the forward and fail with connection refused (`13a8f3e`).
  - **Enforced by**: `TestWithAPIForwardsALeftoverLocalAddress`.

- **Rule**: In `with-api`, let the token read fail soft so the "run: make up"
  message is what a missing secret prints.
  - **Why**: `make tui` died with kubectl's raw `NotFound`: `set -e` and
    `pipefail` exited on the failed read before the empty-token check.
  - **Enforced by**: `TestWithAPISaysToRunMakeUpWithoutAToken`.

- **Rule**: Type into a terminal through the sender's own viewer, and never
  attach one at a made-up size.
  - **Why**: Keys went through a second viewer at 160x40, so typing resized the
    terminal away from the one on screen and garbled it (`02b65ed`).
  - **Enforced by**: `TestTypingKeepsTheTerminalsSize`.
- **Rule**: Share one in-flight cluster read between requests, and start none
  per key press or screen read of a known claim.
  - **Why**: Concurrent screen reads stacked `kubectl` processes until
    `nightshiftd` was throttled and OOM-killed (`cbf342a`).
  - **Enforced by**: `TestClaimedSharesOneClusterRead`,
    `TestHeldLinksShareOneClusterRead`,
    `TestOverlappingFleetReadsShareTheirKubectls`,
    `TestTheServicesHaveRoomForTheirKubectls`.
- **Rule**: Give each styled part of a highlighted row the highlight's
  background itself.
  - **Why**: A style around the whole account row ended at the first part's
    reset, so the selection stopped after the dot (`cbf342a`).
  - **Enforced by**: `TestSelectedRowIsHighlightedToTheEnd`.

- **Rule**: Start a command in a sandbox that nobody is watching with
  `hc run --bg` in a one-shot exec, never by typing into a session.
  - **Why**: Each run kept a 48 MB `kubectl exec hc connect` alive in
    `nightshiftd` until it was deleted, enough to OOM-kill it after about nine.
  - **Enforced by**: `TestStartingARunHoldsNoConnectionOpen`.

- **Rule**: Read Antigravity quota as the provider's grouped pools, never as
  one window per available model.
  - **Why**: `fetchAvailableModels` named retired routes, so the Accounts tab
    spread stale per-model bars instead of agy's Gemini and Claude & GPT pools.
  - **Enforced by**: `TestActiveQuotaFetcherFetchesEveryProvider`,
    `TestAntigravityQuotaWindowsKeepAgyPools`.

- **Rule**: Apply the workload manifest before restarting a workload whose
  deployment spec the checkout changed.
  - **Why**: `make redeploy` restarted an older egress spec without its usage
    volume, so the restart discarded every in-memory usage counter.
  - **Enforced by**: manual.

- **Rule**: Record egress usage transactionally in SQLite and derive usage
  views from durable aggregates, never as restart-time snapshots alone.
  - **Why**: In-memory counters and JSON daily snapshots lost detailed usage
    whenever the egress pod restarted.
  - **Enforced by**: `TestSQLiteUsagePersistsEveryRequestAcrossReopen`,
    `TestSQLiteUsagePrunesRawEventsAfterTheRecentWindow`,
    `TestSQLiteUsageHandlesConcurrentRecords`.

- **Rule**: Build each sandbox login from a named list of fields, none of which
  names the real account.
  - **Why**: Filters that copied the rest of a login sent Codex's `id_token`
    (an email) and Claude's account UUIDs into sandboxes.
  - **Enforced by**: `TestSandboxLoginsNameNoAccount`.
- **Rule**: Never forward an endpoint that names a login's account; have the
  egress proxy answer it as `nightshift@proxy.local`, never with a blank email.
  - **Why**: agy fetched the real email from Google's `userinfo` through the
    proxy, and a blank answer then left its `/usage` loading forever.
  - **Enforced by**: `TestShippedPolicyNeverAsksGoogleWhoTheAccountIs`,
    `TestProxyAnswersAListedPathWithoutForwardingIt`.
- **Rule**: Answer in the egress proxy any endpoint whose reply a CLI compares
  with a value that is a placeholder in its sandbox login.
  - **Why**: Codex 0.171 did not find its placeholder `account_id` among the
    real ones and failed with "selected workspace missing from routing
    discovery".
  - **Enforced by**: `TestShippedPolicyAnswersCodexWorkspaceDiscovery`.
- **Rule**: Refuse a protocol the egress proxy cannot carry with the status
  that makes clients fall back, never forward a stripped request.
  - **Why**: Codex's WebSocket upgrade reached `chatgpt.com` as a plain `GET`,
    and its `405` made Codex retry and print errors before using HTTP.
  - **Enforced by**: `TestProxyRefusesWebSocketsSoClientsUseHTTP`.
- **Rule**: Mark an account active only from the proxy's live pool state, never
  from the chain order.
  - **Why**: The Accounts tab called a cooling first account the one in use
    while another carried the traffic.
  - **Enforced by**: `TestInUseFollowsTheProxyNotTheOrder`.
- **Rule**: Say an account is active on its chain, never that a sandbox uses it,
  and name none on a pod or inside a sandbox.
  - **Why**: "in use by sandboxes", then an account line on each pod, described
    something that does not happen: the proxy picks an account per request.
  - **Enforced by**: `TestTheTabNeverSaysASandboxUsesAnAccount`.

- **Rule**: Swap a credential a CLI sends inside a protobuf body through a
  rule with `proto_bodies`, never by replacing its bytes in place.
  - **Why**: Devin sends its key in Connect RPC metadata, behind length
    prefixes a byte-for-byte swap of a longer real key would corrupt.
  - **Enforced by**: `TestProxySwapsAKeyInsideProtobufAndHidesTheAccount`,
    `TestShippedPolicyProxiesDevinsKeyAndHidesItsAccount`.

- **Rule**: Add a sign-in only as a `Provider` in
  `internal/services/auth/providers`, with its secret bound and swapped in
  `k8s/egress.yaml`; never run another login program beside nightshift-auth.
  - **Why**: CLIProxyAPI plus a shell refresher and its own image did one
    job, and Devin could not be added to it at all.
  - **Enforced by**: `TestEveryAgentIsSwappedByTheProxy`.

- **Rule**: Drop a started sign-in only once it succeeds; a failed answer or
  a device code not yet approved leaves it open.
  - **Why**: nightshift-auth deleted a sign-in before finishing it, so the
    Accounts tab's "try again" after a mistyped paste always failed.
  - **Enforced by**: `TestAFailedAnswerLeavesTheSignInOpen`,
    `TestADeviceSignInWaitsForApproval`.

- **Rule**: List an account's models as its CLI offers them, never as the
  provider's raw catalog.
  - **Why**: agy's catalog holds some thirty internal, retired, and disabled
    entries where `agy models` offers ten.
  - **Enforced by**: `TestModelsAreWhatTheCLIOffers`.

- **Rule**: Read rotating credentials in the egress proxy from the secret
  object on the API server, never from the volume mirror alone.
  - **Why**: Kubelet secret propagation varies between seconds and two
    minutes, so a Devin sign-in took 89 seconds to reach the proxy while the
    CLI failed with "invalid api key".
  - **Enforced by**: `TestTheAPIsSecretsReachRequestsBeforeTheVolumeCatchesUp`,
    `TestReloadKeepsTheSecretsWhenTheAPIReadFails`,
    `TestAMissingAPISecretKeyConvergesToEmpty`.

- **Rule**: Acknowledge to a worker link only event offsets its own requests
  carried and the Worker has recorded; never an inbox seq or the events file's
  size.
  - **Why**: Seeding the ack from `after` and `events_offset` would have made a
    link skip events it never sent (issue #18).
  - **Enforced by**: `TestLinkAcksOnlyTheEventsItWasSent`,
    `TestLinkNeverAcksWhatItCouldNotRecord`.
- **Rule**: Derive a sandbox's placeholder for a per-sandbox credential from the
  secret itself, never from a name another sandbox can know.
  - **Why**: A link placeholder built from the worker's name let any sandbox
    speak for any worker (issue #18).
  - **Enforced by**: `TestProxySwapsOnlyAWorkersOwnPlaceholder`.
- **Rule**: Skip only the exec, never the turn deadline or the state machine,
  when another channel is reporting a worker's status.
  - **Why**: A fresh link stopped the controller scheduling its worker, so a
    hung turn never timed out (issue #18).
  - **Enforced by**: `TestALinkedTurnStillTimesOut`.
- **Rule**: Copy into each service image every first-party package its program
  imports.
  - **Why**: The egress proxy started importing `api/v1`, which every test
    passed and only `docker build` caught (issue #18).
  - **Enforced by**: `TestImagesCopyEveryPackageTheirProgramImports`.
- **Rule**: Launch a worker without an optional feature whose component is
  missing or whose setup fails, never fail the launch.
  - **Why**: Without the egress proxy there is no link token Secret, and every
    resident worker would have stayed at `starting` (issue #18).
  - **Enforced by**: `TestAWorkerLaunchesWithoutALinkToken`.
- **Rule**: Restart the turn clock whenever any channel moves a worker out of
  `waiting`.
  - **Why**: A link report with a message queued marked an idle worker working
    with its last turn's start time, ready to time out (#23).
  - **Enforced by**: `TestAFollowUpStartsANewTurnClock`.
- **Rule**: Rate-limit and share any cluster read that a sandbox's request can
  trigger.
  - **Why**: Each link request with a made-up bearer read the token Secret
    (#23).
  - **Enforced by**: `TestBadPlaceholdersCannotHammerTheSecret`.
- **Rule**: Delete what belongs to an object before the object a retry starts
  from.
  - **Why**: A failed token delete after the Worker's left the token for good
    (#23).
  - **Enforced by**: `TestAFailedTokenDeleteLeavesTheWorkerToRetry`.
- **Rule**: Label every generated Sandbox or Job pod template so a sandbox
  NetworkPolicy selects it, never the outer Sandbox alone.
  - **Why**: `agent-sandbox` does not copy Sandbox metadata labels onto the pod,
    so volume and worker pods bypassed `sandbox-volume-egress` and reached
    `nightshiftd` and the Kubernetes API server directly.
  - **Enforced by**: `TestVolumeSandboxLabelsItsPodForTheVolumeNetworkPolicy`,
    `TestWarmPoolTemplatesRestrictEgressToTheProxy`.
- **Rule**: Answer a link poll for a deleted Worker with a final stop, never a
  5xx or 404.
  - **Why**: A deleted Worker returned HTTP 500 to its held link, logging errors
    and making the linker retry until killed.
  - **Enforced by**: `TestLinkStopsCleanlyWhenWorkerIsDeleted`,
    `TestWorkerLinkStopsCleanlyWhenWorkerDisappears`.
- **Rule**: Stream MITM responses through bounded buffers, never read whole
  response bodies to EOF in memory.
  - **Why**: `captureResponse` called `io.ReadAll` on every MITM reply, so
    large `git-upload-pack` fetches OOMKilled `egress-proxy` into
    `CrashLoopBackOff` and stalled streaming LLM responses until EOF.
  - **Enforced by**: `TestProxyStreamsResponsesWithoutBufferingToEOF`,
    `TestProtoEnvelopeStreamScrubsFrameByFrame`,
    `TestScrubReaderRedactsSecretsSplitAcrossChunkBoundaries`,
    `TestProxyStreamsLargeBinaryResponseWithScrubbing`.
- **Rule**: Track shell scrollback by newest render sequence (never monotonic
  `max`), and render `wait == 0` scroll probes immediately even at the same
  scroll offset.
  - **Why**: Scrollback clears (`\x1b[3J`) left `shellBack` stuck high so every
    scroll render was rejected as stale, live output during a probe RTT dropped
    scroll updates, and zero-wait probes at `v.lastScroll` returned empty views.
  - **Enforced by**: `TestZeroWaitProbeAlwaysRendersAtSameScroll`,
    `TestScrollbackShrinkDoesNotDeadlockScrolling`,
    `TestScrollProbeAppliesWhileOutputGrowsScrollback`.

- **Rule**: Give `url.URL.Path` unescaped text and `RawPath` its escaped form;
  never assign an escaped path to `Path`.
  - **Why**: The API client escaped every path twice, so a session parent
    holding `/`, `#`, or a space asked for a different session (issue #25).
  - **Enforced by**: `TestTheClientReadsTranscriptsAndThreads`.
- **Rule**: Mount a worker's volume to read it without a `subPath`, and only
  once the worker has had a sandbox.
  - **Why**: A transcript read during setup made kubelet create `state/` as
    root before the clone did, so the agent exited at once (issue #25).
  - **Enforced by**: `TestTranscriptReaderIsAReadOnlyShortLivedJob`,
    `TestNothingMountsAVolumeBeforeItsSandbox`.
- **Rule**: Make a `subPath` directory as the sandbox's user before a pod mounts
  it, on volumes cloned by an earlier release too.
  - **Why**: A volume cloned before `state/` existed would have had kubelet make
    it as root under a resident worker (PR #26 review).
  - **Enforced by**: `TestAClonedVolumeGetsItsStateDirBeforeAResidentSandbox`.
- **Rule**: Leave nothing that reads as running behind a launch that failed to
  start.
  - **Why**: The run script of a failed `hc run` made a lost resident agent look
    alive, so nothing launched it again (PR #26 review).
  - **Enforced by**: `TestAFailedLaunchStaysRetryable`.
- **Rule**: Look again, after creating an object, for what would have forbidden
  creating it.
  - **Why**: A create that looked for a tombstone before a concurrent
    `keep=true` delete wrote one took over the kept volume (PR #26 review).
  - **Enforced by**: `TestACreateThatLostToAKeepingDeleteIsWithdrawn`,
    `TestAKeptVolumeIsNeverSetUpAgain`.
- **Rule**: Enforce a cache's bound where it grows, not only where it is read.
  - **Why**: The link appended to transcript logs nobody was reading, past their
    byte limit (PR #26 review).
  - **Enforced by**: `TestTheLinkCannotGrowACachedLogPastItsBound`.
- **Rule**: Read a file with one command whose exit status is the read's, never
  through a pipeline, which reports only its last command's failure.
  - **Why**: A failed read of the events file looked like an empty transcript,
    which a kept run's cache then went on serving (PR #26 review).
  - **Enforced by**: `TestAnUnreadableEventsFileIsAnError`,
    `TestAFailedReadOfTheEventsFileIsAnError`.
- **Rule**: Number repeated requests in the TUI and apply an answer only when it
  is newer than the last one applied.
  - **Why**: An older session list moved the selection off the thread being read
    (PR #26 review).
  - **Enforced by**: `TestAnOlderListAnswerChangesNothing`.
- **Rule**: Give a test's second scenario a fake of its own rather than mutate
  one a server handler may still be reading.
  - **Why**: `TestTheClientWatchesTheFleet` raced its own handler and failed the
    full gate now and then.
  - **Enforced by**: `go test -race` in `make gate-full`.
- **Rule**: Draw the Sessions tab's turn rules and dividers in the theme's
  `PrimaryBorder`, never in `FaintBorder`.
  - **Why**: `FaintBorder` is all but the background of a dark terminal, so
    turn separators and the pane divider were invisible (issue #25).
  - **Enforced by**: `TestNothingIsDrawnInTheInvisibleBorderColor`.
- **Rule**: Draw a worker's text with glamour only through
  `internal/tui/threadview/markup.go`, which neutralizes character references
  and HTML first and keeps only color sequences after.
  - **Why**: Glamour dropped `Vec<String>`'s type from agent text and turned
    `&#27;` into a real escape character (issue #25).
  - **Enforced by**: `TestMarkdownHidesNothingAnAgentWrote`,
    `TestMarkdownCannotMakeEscapeSequences`.
- **Rule**: Put the speaker's role and name over every block of a thread,
  and cover it in tests with the participants the services send.
  - **Why**: Only the lead's messages were headed, so a worker's reply could
    not be told from them, and the session's row showed no replies (issue #25).
  - **Enforced by**: `TestEachSpeakerIsNamedOverWhatTheySaid`.

- **Rule**: Keep the latest matching runs during a CLI worker watch, and
  build the output slice only when the wait ends.
  - **Why**: Rebuilding the snapshot on every update grew allocations with
    both the fleet size and the event count (issue #19).
  - **Enforced by**: `BenchmarkWorkerWatch`.

- **Rule**: Name an agent only in `internal/services/agent/catalogue.go`;
  the runs, the server, the checkouts, and the CLI ask the catalogue.
  - **Why**: Three separate checks and two scripts said `ompig-slim`, so a
    second worker agent meant editing all of them.
  - **Enforced by**: `TestNoCodeNamesAnAgentOutsideTheCatalogue`.

- **Rule**: Verify an agent image with the version command its
  `agent.env` names (`VERSION_COMMAND`), never by assuming `--version`
  prints the agent's release.
  - **Why**: ompig-slim's `--version` prints its upstream Pi's `1.5.0`, so
    the image build failed matching `0.3.1-beta.634` against it while
    `ompig-slim version` named the release (CI run 48710049347).
  - **Enforced by**: `TestAgentInstallChecksTheAgentsOwnVersionCommand`.

## Commit messages

Every commit message follows [Conventional Commits 1.0.0](https://www.conventionalcommits.org/). The format is `type(scope): subject`.

- Pick the type from this list: feat, fix, docs, chore, refactor, ci.
- Set the scope to the area you changed: sbx, warmpool, claim, docs, or go. Omit the scope when the commit spans areas.
- Write the subject in the imperative mood and lowercase. Keep it to 50 characters or fewer, with no trailing period.
- Mark a breaking change with `!` after the type. Add a `BREAKING CHANGE:` footer that names what breaks.
- Wrap the body at 72 characters. The body explains why. The diff shows what.

Examples:

- `feat(sbx): name each claim after its run`
- `fix(claim): default shutdownPolicy to Delete`
- `docs: add the pool and claim diagrams`
