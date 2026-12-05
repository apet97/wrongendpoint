----------------------------- MODULE MCRetention -----------------------------
EXTENDS Delivery, TLC

CONSTANTS t1, t2, w1, w2

MCTasks   == {t1, t2}
MCWorkers == {w1, w2}
MCOwnerOf == (t1 :> w1) @@ (t2 :> w2)
=============================================================================
