---------------------------- MODULE WorkflowJoin ----------------------------
EXTENDS Naturals, FiniteSets
CONSTANT Mutant
VARIABLES complete, fires, cancelled
vars == <<complete,fires,cancelled>>
Branches == {"left","right"}
Init == complete={} /\ fires=0 /\ cancelled=FALSE
Finish(b) == /\ b \notin complete /\ complete'=complete\cup{b} /\ UNCHANGED <<fires,cancelled>>
Join == /\ complete=Branches /\ ~cancelled /\ fires<IF Mutant THEN 2 ELSE 1
        /\ fires'=fires+1 /\ UNCHANGED <<complete,cancelled>>
Cancel == /\ ~cancelled /\ cancelled'=TRUE /\ UNCHANGED <<complete,fires>>
Next == (\E b\in Branches: Finish(b)) \/ Join \/ Cancel
Spec == Init /\ [][Next]_vars
JoinOnce == fires<=1
JoinAfterBranches == fires>0 => complete=Branches
=============================================================================
