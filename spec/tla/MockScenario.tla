---------------------------- MODULE MockScenario ----------------------------
EXTENDS Naturals, Sequences, TLC

CONSTANTS Environments, Mutate
VARIABLES state, generation, replies, nextHit
vars == <<state, generation, replies, nextHit>>

Init ==
    /\ state = [e \in Environments |-> "started"]
    /\ generation = [e \in Environments |-> 0]
    /\ replies = [e \in Environments |-> <<>>]
    /\ nextHit = [e \in Environments |-> 0]

\* Each DB transaction selects the rule and reply against the same state.
Request(e, begin) ==
    LET from == IF begin THEN "started" ELSE "ready"
        after == IF begin THEN "ready" ELSE "done"
    IN /\ Len(replies[e]) < 4
       /\ (state[e] = from \/ (Mutate /\ begin))
       /\ state' = [state EXCEPT ![e] = after]
       /\ replies' = [replies EXCEPT ![e] = Append(@, [epoch |-> generation[e],
             observed |-> state[e], required |-> from, reply |-> after, hit |-> nextHit[e]])]
       /\ nextHit' = [nextHit EXCEPT ![e] = @ + 1]
       /\ UNCHANGED generation

Reset(e) ==
    /\ generation[e] < 1
    /\ state' = [state EXCEPT ![e] = "started"]
    /\ generation' = [generation EXCEPT ![e] = @ + 1]
    /\ nextHit' = [nextHit EXCEPT ![e] = 0]
    /\ UNCHANGED replies

Next == \E e \in Environments: Request(e,TRUE) \/ Request(e,FALSE) \/ Reset(e)
Spec == Init /\ [][Next]_vars

LegalReplies == \A e \in Environments: \A i \in 1..Len(replies[e]):
    LET r == replies[e][i] IN
    /\ r.observed = r.required
    /\ r.reply = IF r.required = "started" THEN "ready" ELSE "done"
    /\ IF i=1 THEN r.hit=0 ELSE
           LET p == replies[e][i-1] IN
           IF p.epoch=r.epoch THEN r.hit=p.hit+1 /\ r.observed=p.reply
           ELSE r.epoch>p.epoch /\ r.hit=0 /\ r.observed="started"
=============================================================================
