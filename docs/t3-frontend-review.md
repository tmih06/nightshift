# T3 Code frontend review: Nightshift routes and components

Audit of every frontend route and component Nightshift adds to the pinned
T3 Code web app (`web/t3code` at `eea4436`), compared with the upstream
components they sit beside. Findings were fixed in
`web/t3code-patches/0010-fix-t3-align-nightshift-frontend-with-upstream-patterns.patch`
unless marked **remaining**.

## Inventory

### Routes touched (3 files, whole-app blast radius)

| Route file | Nightshift change | Verdict |
| --- | --- | --- |
| `routes/__root.tsx` | Wraps the shell in `NightshiftProvider` | Acceptable, see below |
| `routes/_chat.index.tsx` | Replaces home with `NightshiftHome`; adds `?session=` search param for all builds | Works, several visual issues (fixed) |
| `routes/_chat.settings.general.tsx` | Injects Nightshift sections into General settings | Placement was the problem (fixed) |

Indirectly affected: every thread route (pairing registers workspace
environments), every settings route (General is the landing panel),
`hostedPairing.ts` (`isHostedStaticApp` forced true), and the sidebar on
every page.

### New components (`apps/web/src/nightshift/`, ~3,100 lines)

| File | Lines | Role |
| --- | --- | --- |
| `Workspaces.tsx` | 981 | Controller hook + provider, sidebar sessions, home, landing |
| `SessionComposer.tsx` | 554 | New-session composer with 5 pickers |
| `WorkspaceSettings.tsx` | 474 | Sandbox-provider + AI-account settings sections |
| `WorkspaceSetup.tsx` | 493 | 5-step guided-setup wizard |
| `SetupAiAccounts.tsx` | 229 | AI sign-in flow inside the wizard |
| `workspacePool.ts` (was `.tsx`) | 127 | Account registry hook + API helper |
| `AccountIdentity.tsx` | 122 | Provider names, icons, status badges/dots |
| `WorkspaceLabels.ts` | 10 | Environment/project label overrides |
| `mode.ts` | 24 | Nightshift detection + credentialed fetch |
| `sessionLanding.ts` | 32 | Recent-thread pick + stop sequencing |

### Upstream components modified

| File | Change | Verdict |
| --- | --- | --- |
| `components/Sidebar.tsx` | Session list replaces project/thread tree; New Thread rerouted | Intentional, rough edges (fixed) |
| `components/settings/SettingsPanels.tsx` | `GeneralSettingsPanel` gains `{children}` | Placement only (fixed) |
| `components/chat/ModelListRow.tsx` | Extracted `ModelPickerRowLabel` for Nightshift reuse | Unnecessary coupling (reverted) |
| `components/chat/ModelPickerContent.tsx` | Extracted `ModelPickerListPane` for Nightshift reuse | Unnecessary coupling (reverted) |
| `components/sidebar/SidebarThreadRow.tsx` | Exported `ThreadRenameInput`, added `label` prop | Fine, kept |
| `state/entities.ts`, `state/environments.ts` | Relabel projects/environments from workspace map | Fragile, see below |
| `lib/runtime.ts`, `hostedPairing.ts` | Credentialed workspace fetch; hosted-static forced | Hacky but contained |

## Cross-cutting problems

1. **Three nouns for one thing.** UI code says *workspace*, *session* and
   *environment* interchangeably (`Workspace sessions` section,
   `Session name`, `Session stopped`, `session.spec.name`, environment
   labels overwritten with session names). Users cannot build a mental
   model. **Remaining:** pick one user-facing noun everywhere. The API
   type is `Workspace`, the sidebar heading is “Workspace sessions”, so
   “session” is the headline noun and “environment” should never surface.
2. **Every surface invented its own pattern.** Three picker paradigms in
   one composer row (Select, Popover+Combobox, Popover+form), two dialog
   paradigms, two error styles (`text-destructive` vs
   `text-destructive-foreground`, with and without `text-sm`), two
   status systems (custom dot/icon vs Badge), giant `Empty` boxes inside
   settings panels. Upstream already has one answer for each of these.
3. **God component.** `Workspaces.tsx` held the controller (340 lines),
   provider, sidebar list, home, login, landing and settings glue.
   **Partially fixed:** controller type + `useNightshiftWorkspace` hook
   exported for splitting. **Remaining:** split sidebar/home into their
   own files.
4. **No real routes.** Selection is a `?session=` param on `/`, settings
   are children injected into another panel, and the wizard auto-opens a
   modal. Deep links, breadcrumbs, settings search and the command
   palette know nothing about Nightshift. **Remaining:** a real
   `_chat.settings.nightshift.tsx` (with a nav entry) and session routes.
5. **Hardcoded product strings.** `Ask OpenCode…` placeholder on Codex
   sessions, `"/home/node/workspace/project"` in three places,
   `j…@example.com` email truncation. **Fixed** (placeholder removed,
   full email shown; path constant still duplicated — **remaining**).

## Per-surface findings

### `Workspaces.tsx` — provider, sidebar, home, landing

- `useController` polls the registry every 2.5s, pairs on selection,
  retries attaches, probes providers, launches threads and owns six
  pieces of modal/error/busy state. Correct but unreadable; every
  consumer re-renders on any change.
- **Sidebar sessions:** an invisible chevron `Button` reserved layout
  space for sessions without threads (focusable-looking dead control).
  Fixed with an aria-hidden spacer. Rows showed only the session name;
  fixed to include the repo suffix and a relative time on thread
  sub-rows. Thread sub-rows were bare titles — no time, no status —
  unlike upstream `SidebarThreadRow` density. Session status icon was
  always `text-info-foreground` (even Ready); now colored per status.
- **Home/login:** login was an `Empty` block plus a left-aligned input
  and small button inside a `max-w-[calc(...)]` arbitrary-value hack.
  Rebuilt on the upstream `NoProjectsHero` pattern (`SidebarInset`,
  `Empty`, visible `Label`, full-width submit). Composer headline was a
  hand-rolled `h1`; now uses the hero `EmptyTitle` scale.
- **Landing:** stopped/failed states stacked full-width default-size
  buttons via `EmptyContent`; now a centered `size="sm"` button row
  like upstream `DraftStartError`. Loading spinner media treatment
  differs from the icon-media states (kept, spinner in two stacked
  “cards” would look wrong).
- **Add-agent dialog:** bare `Textarea` with no label, no `DialogPanel`,
  hardcoded OpenCode placeholder, bare `text-destructive` error. Fixed:
  `Label` + `DialogPanel`, placeholder removed, `text-sm
  text-destructive-foreground` alert.

### `SessionComposer.tsx`

- Five controls, three paradigms. `AccountPicker` was a one-off
  Popover+Combobox with search over typically one account, reusing
  model-picker internals (`ModelPickerListPane`, `ModelPickerRowLabel`)
  — which forced two upstream files to be patched just to extract them.
  Fixed: accounts are a plain `Picker` (Select) like the other four;
  both upstream extractions reverted.
- Agent/model choices both carried the detail “Agent and model” —
  pure noise under each label. `Picker` detail is now optional and
  omitted there.
- Sandbox picker bypassed `savePreferences` with duplicated
  set+write logic. Fixed. Its label was “Sandbox”, colliding with the
  size picker’s “Sandbox size”; now “Sandbox provider” vs “Sandbox
  size”.
- Repository popover is the only control whose invalid state is
  explained inline, yet the send button just disables with a
  `disabledReason` tooltip. Acceptable (upstream composers do the
  same), but first-run users get no hint until they open the popover.
  **Remaining:** surface repository/size hints under the composer.
- Error for missing Codex account appears only as that tooltip.

### `WorkspaceSettings.tsx`

- “No providers / no AI accounts” used `Empty size="compact"`, whose
  `min-h-64` renders a ~256px empty slab inside a settings section.
  Fixed: plain `SettingsRow` title/description, like every other
  upstream empty settings group.
- Usage meters were ragged left-aligned text lines with a 192px bar.
  Fixed: label/value justified rows (`tabular-nums`) over a
  full-width-track bar in a `max-w-sm` grid; same for quota windows.
  `UsageBar` gained proper `aria-valuemin/max`.
- `ConnectSandbox` abused `SettingsRow` for the paid-launches toggle
  inside a dialog form, and had no `DialogPanel`. Fixed: panel +
  label/description/switch row matching upstream dialog forms.
- Failover switch crams label+switch into the control slot. Kept — it
  reads clearly — but it is the only row whose control contains its own
  label; **remaining** candidate to move into the description.

### `WorkspaceSetup.tsx` + `SetupAiAccounts.tsx`

- The wizard hand-rolled its header (“Nightshift setup · Step N of 5”
  description + large title) instead of upstream
  `WizardHeader`/`WizardSteps`/`WizardPanel`/`WizardFooter` used by
  `ConnectOnboardingDialog`. No step navigation, no progress affordance.
  Fixed: `WizardHeader` with clickable-back `WizardSteps`,
  `WizardPanel`, `WizardFooter` with Skip as the leading action.
- Step 4 rendered the summary list **and** the snapshots block
  (`step >= 3`), duplicating providers and snapshot rows. Fixed:
  snapshots only on step 3.
- `SetupAiAccounts` showed every message (including errors) as muted
  `role="status"` text, the sign-in link as a bare underlined anchor,
  and the device code as unstyled `<code>`. Fixed: error/status tones,
  outline button link, bordered mono code chip (upstream uses boxed
  per-character codes; a single chip is close enough at this size).
- Account rows put the provider *name* in the status slot and a static
  “Signed in” description. Fixed: icon+identity in the title, provider
  as description, real `AiAccountStatus` badge as status.

### `AccountIdentity.tsx`

- `SandboxProviderIcon` returned bare lucide icons whose size depended
  on each caller remembering a `[&_svg]:size-4` wrapper. Fixed:
  internal fixed-size wrapper.
- `AiProviderIcon` rendered icon **and** provider name, then callers
  appended the account label — “Codex j…@example.com” with a redundant
  name. Fixed: icon only; provider name is now exported as
  `aiProviderName` and used in descriptions.
- `aiAccountLabel` truncated emails to `j…@host`. Fixed: full email,
  CSS truncation handles width.
- Status is conveyed three ways (Badge in settings, dot in picker,
  text in picker detail). The dot+text pairing in the unified picker
  is fine; **remaining:** picker rows could drop the dot where the
  detail already says “Ready”.

### `workspacePool.ts` (renamed from `.tsx`)

- No JSX in the file; `.tsx` was wrong. Renamed to `.ts`.
- Two API layers (`nightshiftAPI` here, `api()` wrapper in
  `Workspaces.tsx`) and three different error-status checks across
  callers (`hasStatus`, `"status" in failure`, ignore). **Remaining:**
  one helper, one error type.

### Routes and upstream hijacks

- `__root.tsx`: provider wraps only the sidebar layout; dialogs and
  pop-outs mount outside (they work via portals/toasts, but any future
  nightshift dialog host must remember this split).
- `_chat.index.tsx`: `validateSearch` adds `session` for upstream
  builds too, and `IndexDraftLanding` is dead code in nightshift
  builds. Acceptable, but the route now carries both products.
- `_chat.settings.general.tsx` + `SettingsPanels.tsx`: Nightshift
  sections rendered **above** Notifications, pushing core settings
  down and reading as bolted-on ads. Fixed: children render last.
- `Sidebar.tsx`: in nightshift mode the entire upstream project/thread
  tree (pins, DnD, archived, PR badges) is replaced by the flat session
  list. Intentional for the product, but it is the single biggest
  visual discontinuity: unpairing a workspace or searching silently
  switches sidebar paradigm. **Remaining:** thread sub-rows should gain
  the upstream row affordances (status, time/actions) or explicitly
  document the simpler contract.
- `entities.ts`/`environments.ts` label overrides rewrite project
  titles and environment labels from a `localStorage` map, gated on
  the exact string `"/home/node/workspace/project"`. Works, but any
  workspaceRoot change silently un-labels everything. **Remaining:**
  carry the workspace id/project title on the environment itself
  instead of string matching.
- `hostedPairing.ts` forcing hosted-static mode flips `__root` into
  the hosted branch (no primary auth gate, no `EventRouter`). It is
  the reason nightshift looks like a hosted app to upstream code —
  convenient, but every upstream hosted-only surface (cloud prompts,
  pairing links) now has to be checked against nightshift. Documented
  here as a known coupling.

### i18n

- Patches 0005/0006 regenerate all 11 locale files (~227 new English
  strings, thousands of lines of churn). The fix pass adds no new
  user-facing strings; three strings it removes (`Ask OpenCode…`,
  “Search accounts…”, “No matching accounts”) will linger as unused
  translations until the next regeneration. **Remaining:** regenerate
  translations and drop unused keys; several non-English strings in
  0005 look machine-translated and should be reviewed by a native
  speaker before shipping outside English.

## What good looks like (the patterns fixes now follow)

- Full-page states: `SidebarInset` + `Empty` (hero for home, icon media
  for stopped/failed) like `NoProjectsHero`/`HostedEmptyState`.
- Settings: `SettingsSection`/`SettingsRow` only; no `Empty` slabs;
  label/value rows with `tabular-nums` for numbers.
- Dialogs: `DialogHeader` + `DialogPanel` + `DialogFooter`, visible
  `Label`s, `text-sm text-destructive-foreground` alerts.
- Wizards: `WizardPopup/Header/Steps/Panel/Footer` like
  `ConnectOnboardingDialog`.
- Composer controls: the shared `Picker` (Select) for every choice;
  popovers only where a form is edited (repository).
- Identity: icons fixed-size and icon-only; names rendered once, by
  the caller, with CSS truncation.

## Follow-up: composer pickers rebuilt on the upstream model picker (0011)

The first fix pass unified Nightshift's pickers onto a generic `Select`,
which made them *less* like T3, not more. Upstream's model picker
(`ProviderModelPicker`/`ModelPickerContent`) is a searchable combobox:
`sm` composer triggers with provider icon + name and no chevron, a
`w-screen max-w-90` popup whose list pane is `bg-muted/40`, rows with
`size-4` provider icons, check indicators and `text-muted-foreground/70`
sub-labels, right-aligned in the composer footer next to the send button
(`justify-end`, `gap-0.5`, `data-popup-open:bg-accent` while open).

`0011` rebuilds the Nightshift composer on that structure: one
`ComposerPicker` (Popover + Combobox + re-extracted `ModelPickerListPane`
and `ModelPickerRowLabel`) behind the agent/model, AI-account, sandbox
and size controls; `sm` triggers with per-choice provider icons; search
on the model and account pickers (upstream “Search models…” copy); the
footer clustered at the right like upstream `ChatComposer`. The home
headline now copies `DraftHeroHeadline` classes (`font-normal text-2xl
sm:text-3xl`, `max-w-5xl`) instead of the `Empty` hero title scale, and
wizard settings lists use borderless `variant="plain"` sections instead
of grouped cards nested inside the wizard panel. The browser test was
updated for the new trigger semantics (button triggers, combobox options)
and for full-email labels, and passes in Chromium (3/3). Screenshots of
login, composer and the open model picker were verified against the
built bundle.

Still not T3-native (see remaining items above): the sidebar session
list replaces upstream project/thread rows wholesale, Nightshift
settings live inside General instead of a dedicated searchable panel,
and there are no Nightshift routes of its own. Reusing
`ProviderModelPicker` verbatim was rejected: it requires real
`ProviderInstanceEntry`/`ServerProvider` objects from a connected
environment, which the pre-workspace home composer does not have.

## Follow-up: providers page restored to stock, sandbox moves to Environments (0012–0014)

`/settings/providers` was a dead end in Nightshift mode: upstream renders
only “Connect an environment to set up its providers.” when no
environment is in scope, Nightshift has no primary environment
(hosted-static), and the settings scope boundary replaced the page with
a reconnect notice before anything else could render. An interim fix
(0012–0013) injected Nightshift sections into that page; that was
rejected — the providers screen must be T3’s own. `0014` therefore
restores `_chat.settings.providers.tsx` and `_chat.settings.tsx` to
stock upstream byte-for-byte, and moves the sandbox-provider section
to the **Environments** settings page (`/settings/connections`), where
it renders inside the same `SettingsPageContainer` flow below T3’s
environment map/list (`SandboxProvidersSection`, extracted from
`WorkspaceSettings`). General settings keep only the setup row and AI
accounts. Per-workspace T3 providers are managed on the stock Providers
page once an environment is in scope (paired workspace selected in the
settings scope picker); AI-account sign-in remains in the guided setup
wizard. Verified live with screenshots of Providers (stock), and
Environments (sandbox section with Connect, in-flow). Note the stock
dead-end text when no environment is in scope — that is upstream’s own
empty state, kept deliberately.

## Follow-up: Nightshift registered as the backend environment (0015)

Nightshift is now the only environment source in this build. The
Environments graph registers it as a connected environment node
(**This browser → Nightshift**, “Nightshift” route pill) via a synthetic
`FleetEnvironmentInput` injected in `useFleetGraph` — graph-only: it is
never added to the connection catalog, carries no dialable routes, and
`canWriteAccess` is false, so nothing connects, links or mints through
it; its details panel shows a backend summary instead of saved-backend
controls. All Add-environment affordances are removed in Nightshift
mode: the header `AddEnvironmentDialog`, the map target-node add button,
connect-machine rows, and `Add route` buttons (`onAddRoute` is now
optional and passed `undefined`).

The Environments page registers the backend in-flow below the upstream
map/list (`NightshiftBackendSections`): a **Sandboxes table**
(`SandboxInventory.tsx`, upstream `ui/table` primitives) listing every
sandbox — claimed workspace sessions (Working/Starting/Stopped/Failed,
external-provider sessions flagged External, standbys Reserved), warm
pool standbys (Ready/Starting, from `/v1/fleet`), with provider, size/
agent detail and relative updated time, polling every 5s — followed by
Sandbox providers (Connect) and AI accounts with the sign-in form
(`WorkspaceSettings signIn`), so accounts can be added from the same
tab that registers the backend. Verified live by screenshot: graph
node, in-use route, table rows (claimed + warm Ready), no Add
environment button; page text confirms the sign-in section renders.

## Follow-up: Providers tab adapted to Nightshift accounts (0016)

The AI-accounts sections injected into Environments (0015) and the
earlier Providers-page injection (0012–0013) were both wrong placements.
`0016` puts Nightshift’s account system where T3 puts providers: the
Providers tab itself, in T3’s provider-screen shape. With no environment
in scope the route renders `NightshiftProvidersPanel` — upstream
`@container/providers` page, provider cards (`h-5` brand icon,
semibold name, status summary, grouped-card chrome) fed by
nightshift-auth (`GET /v1/accounts`): signed-in accounts with status
badges, quota bars and Codex failover, and an Authentication section
per provider running the real sign-in flow (`SetupAiAccounts` with
`fixedProviderId`). With a workspace environment in scope the stock
`ProviderSettingsPanel` renders unchanged. AI accounts are removed
from Environments (graph, sandbox table and sandbox providers remain)
and from General (setup row only). Verified live by screenshot:
provider cards with AUTHENTICATION + Sign in on Providers; no AI
section on Environments.

## Verification

- `effect-tsgo tsc -p apps/web/tsconfig.json` — clean.
- Web build (`bun --bun run build`) and server build
  (`node scripts/cli.ts build`) — clean.
- `SessionComposer.browser.test.tsx` in Chromium — 3 passed.
- Live screenshots: `/settings/providers` (stock, then Nightshift
  panel), `/settings/connections` graph + sandbox table.
- Patch series re-applies cleanly (`make t3code-patches`).
