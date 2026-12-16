---
name: verify-openhands-conversation-ownership
description: "Model-check OpenHands conversation ownership on SandboxClaims for lost fork/child associations and deletion of a non-empty claim. Use when changing internal/services/openhands/kubestore.go Associate, RemoveConversation, claim, patchConversations, or Delete, or internal/services/openhands/handler.go createRelatedConversation, associateRelated, deleteConversation, or forgetConversation."
---

# Verify OpenHands conversation ownership

Property: once a fork or child conversation is successfully associated with a SandboxClaim, that conversation stays in the claim's ownership annotation until its own deletion, and the claim is never deleted as empty while such a child belongs to it.

Harm if broken: Nightshift can lose the route to a live child conversation, or delete the sandbox while that child still needs it.

## Run

From the repository root:

```sh
scripts/formal/verify-openhands-conversation-ownership
```

The command downloads TLA+ tools `v1.8.0` at a pinned SHA256 on first use and runs TLC. It finishes in seconds. Exit `0` means the bounded model passes. Exit `12` means an invariant violation; read the counterexample before changing anything. Exit `2` means the tool setup failed.

Read every TLC result with the `/statechart` skill. It explains invariant violations as shortest paths in plain words; when the check passes it can draw the statechart. Do not copy `/statechart` commands or options into this skill or scripts because they change between releases and machines.

## Current finding at the sync commit

At the sync commit below, this check does **not** pass. TLC reports real defects in the current design, not modeling errors:

1. `AssociatedConversationsStayRoutable` fails. Shortest counterexample in code terms:
   - `Associate(child-one)` reads the claim as `{parent}`.
   - `Associate(child-two)` also reads the claim as `{parent}`.
   - `Associate(child-one)` patches `{parent,child-one}`.
   - `Associate(child-two)` patches `{parent,child-two}`, replacing the annotation and losing `child-one`.
2. `ClaimNotDeletedWithAssociatedConversation` fails. Shortest counterexample in code terms:
   - `Associate(child-one)` reads the claim as `{parent}`.
   - `RemoveConversation(parent)` reads the claim as `{parent}`.
   - `Associate(child-one)` patches `{parent,child-one}` and succeeds.
   - `RemoveConversation(parent)` patches `{}` from its stale snapshot and returns zero remaining conversations.
   - `forgetConversation` deletes the claim even though `child-one` was successfully associated.

These interleavings correspond directly to `KubeStore.Associate` and `KubeStore.RemoveConversation`: each performs `claim()` and then `patchConversations()` without a per-claim serialization or Kubernetes compare-and-swap. Do not weaken the invariants or edit the model merely to make these failures disappear. A product fix is outside this skill unless the user asks for one.

Control experiment: a scratch variant of the model that serializes each association against the whole remove-and-delete decision passes all 24 reachable states. This means the invariants are not vacuous or impossible. It also shows that serializing only the individual read/patch pair is not enough; the deletion decision must be part of the same critical section, or the protocol must use an equivalent compare-and-swap/retry design that the handler cannot ignore.

## What the model covers

Files and functions covered:

- `internal/services/openhands/kubestore.go`
  - `Associate`
  - `RemoveConversation`
  - `claim`
  - `patchConversations`
  - `Delete`
- `internal/services/openhands/handler.go`
  - `createRelatedConversation`
  - `associateRelated`
  - `deleteConversation`
  - `forgetConversation`

Verification files:

- `formal/openhands-conversation-ownership/ConversationOwnership.tla`
- `formal/openhands-conversation-ownership/ConversationOwnership.cfg`
- `scripts/formal/verify-openhands-conversation-ownership`

Sync commit: `9bba82f0b9b879b423dda982f248b911e131eb1e`

Move this commit forward only after reading the covered code at the new commit and confirming that each TLA+ action still matches one indivisible step in that code.

## Bounds and assumptions

TLA+ is used because the question is whether Kubernetes-backed read/patch operations can interleave badly. Go has no practical general-purpose verifier for this protocol property, and a small model checker exhausts the operation interleavings at far lower cost than flaky concurrency tests.

The model checks one claim containing `parent`, two successful child associations, and one parent removal. Kubernetes reads and merge patches are atomic. It models failure of an in-flight read/patch operation after claim deletion, but not network errors, retries, multiple nightshiftd replicas beyond concurrent operation interleavings, child deletion, control-sandbox state, warm-pool restocking, or conversation traffic after routing.

A pass covers every interleaving in that bounded model, not every Kubernetes or OpenHands behavior.

## When a change touches this area

1. Run the command before editing and record the baseline.
2. If you intentionally change the ownership protocol, update `ConversationOwnership.tla` from the code first, not from the result you want. Keep one atomic code step as one TLA+ action.
3. Rerun the command. A failure that can happen in the real code is a product bug; a step that cannot happen is a modeling error.
4. After any passing result, prove the check can still fail by temporarily breaking the covered code in the way the invariant guards against, rerunning, and then reverting the scratch break.
5. Update the sync commit only after the model and covered code are back in step.
