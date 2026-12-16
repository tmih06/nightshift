---- MODULE ConversationOwnership ----
EXTENDS FiniteSets, Integers

\* This is a bounded model of the ownership writes in
\* internal/services/openhands/kubestore.go:
\*
\* * Associate reads the claim with claim(), then writes the union with
\*   patchConversations.
\* * RemoveConversation reads the claim with claim(), then writes the
\*   difference with patchConversations.
\* * Handler.forgetConversation deletes the claim when RemoveConversation
\*   returns zero remaining conversations.
\*
\* Each Start action is the atomic Kubernetes read. Each Patch action is the
\* atomic Kubernetes merge patch. The interleaving between them is what the Go
\* code allows: neither Associate nor RemoveConversation serializes that
\* read/patch pair per claim.

AssocOps == {"associate-child-one", "associate-child-two"}
RemoveOp == "remove-parent"
Ops == AssocOps \cup {RemoveOp}

AssocId(op) ==
  IF op = "associate-child-one" THEN "child-one" ELSE "child-two"

VARIABLES claimIds, claimExists, pc, snapshot, removeRemaining
vars == <<claimIds, claimExists, pc, snapshot, removeRemaining>>

Init ==
  /\ claimIds = {"parent"}
  /\ claimExists = TRUE
  /\ pc = [op \in Ops |-> "idle"]
  /\ snapshot = [op \in Ops |-> {}]
  /\ removeRemaining = -1

StartAssociate(op) ==
  /\ op \in AssocOps
  /\ claimExists
  /\ pc[op] = "idle"
  /\ snapshot' = [snapshot EXCEPT ![op] = claimIds]
  /\ pc' = [pc EXCEPT ![op] = "read"]
  /\ UNCHANGED <<claimIds, claimExists, removeRemaining>>

PatchAssociate(op) ==
  /\ op \in AssocOps
  /\ claimExists
  /\ pc[op] = "read"
  /\ claimIds' = snapshot[op] \cup {AssocId(op)}
  /\ pc' = [pc EXCEPT ![op] = "done"]
  /\ UNCHANGED <<claimExists, snapshot, removeRemaining>>

StartRemove ==
  /\ claimExists
  /\ pc[RemoveOp] = "idle"
  /\ "parent" \in claimIds
  /\ snapshot' = [snapshot EXCEPT ![RemoveOp] = claimIds]
  /\ pc' = [pc EXCEPT ![RemoveOp] = "read"]
  /\ UNCHANGED <<claimIds, claimExists, removeRemaining>>

PatchRemove ==
  /\ claimExists
  /\ pc[RemoveOp] = "read"
  /\ claimIds' = snapshot[RemoveOp] \ {"parent"}
  /\ removeRemaining' = Cardinality(snapshot[RemoveOp] \ {"parent"})
  /\ pc' = [pc EXCEPT ![RemoveOp] = "done"]
  /\ UNCHANGED <<claimExists, snapshot>>

DeleteClaim ==
  /\ claimExists
  /\ pc[RemoveOp] = "done"
  /\ removeRemaining = 0
  /\ claimExists' = FALSE
  /\ claimIds' = {}
  /\ UNCHANGED <<pc, snapshot, removeRemaining>>

FailAfterDelete(op) ==
  /\ op \in Ops
  /\ ~claimExists
  /\ pc[op] = "read"
  /\ pc' = [pc EXCEPT ![op] = "failed"]
  /\ UNCHANGED <<claimIds, claimExists, snapshot, removeRemaining>>

Next ==
  \/ \E op \in AssocOps: StartAssociate(op)
  \/ \E op \in AssocOps: PatchAssociate(op)
  \/ StartRemove
  \/ PatchRemove
  \/ DeleteClaim
  \/ \E op \in Ops: FailAfterDelete(op)

Spec == Init /\ [][Next]_vars

\* A successful child association must stay in the ownership annotation while
\* the claim exists. In code terms, Lookup must keep routing that child to
\* this sandbox.
AssociatedConversationsStayRoutable ==
  \A op \in AssocOps:
    (pc[op] = "done" /\ claimExists) => AssocId(op) \in claimIds

\* Within this model's scope no child is deleted after association, so a claim
\* that owns a successful child must not be deleted as empty.
ClaimNotDeletedWithAssociatedConversation ==
  \A op \in AssocOps:
    pc[op] = "done" => claimExists
====
