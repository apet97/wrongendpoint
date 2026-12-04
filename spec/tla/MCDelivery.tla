----------------------------- MODULE MCDelivery -----------------------------
(* Model-checking instance: three tasks, two of them in the same worker.   *)
EXTENDS Delivery, TLC

CONSTANTS t1, t2, t3, w1, w2

MCTasks   == {t1, t2, t3}
MCWorkers == {w1, w2}
MCOwnerOf == (t1 :> w1) @@ (t2 :> w1) @@ (t3 :> w2)
=============================================================================
