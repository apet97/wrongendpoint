------------------------------- MODULE Gateway -------------------------------
EXTENDS Naturals, FiniteSets, TLC

Events == 1..4
Key(e) == IF e \in {1, 3} THEN "a" ELSE "b"
Priority(e) == IF e % 2 = 0 THEN 2 ELSE 0
Keys == {"a", "b"}
VARIABLES admitted, done, busy, time, closed, snapshot, delivered
vars == <<admitted,done,busy,time,closed,snapshot,delivered>>
Init ==
    /\ admitted = {}
    /\ done = {}
    /\ busy = {}
    /\ time = 0
    /\ closed = {}
    /\ snapshot = [k \in Keys |-> {}]
    /\ delivered = {}
Pending == admitted \ (done \cup busy)
Ready == {e \in Pending : ~\E p \in admitted \ done : Key(e)=Key(p) /\ p<e}
Score(e) == e + (2-Priority(e))
Admit(e) ==
    /\ e \notin admitted /\ Key(e) \notin closed
    /\ \A p \in Events : p<e /\ Key(p)=Key(e) => p\in admitted
    /\ admitted' = admitted \cup {e}
    /\ UNCHANGED <<done,busy,time,closed,snapshot,delivered>>
Claim(e) ==
    /\ e \in Ready /\ \A p \in Ready : Score(e)<=Score(p)
    /\ busy' = busy \cup {e}
    /\ UNCHANGED <<admitted,done,time,closed,snapshot,delivered>>
Settle(e) ==
    /\ e \in busy
    /\ busy' = busy \ {e}
    /\ done' = done \cup {e}
    /\ UNCHANGED <<admitted,time,closed,snapshot,delivered>>
Lose(e) ==
    /\ e \in busy
    /\ busy' = busy \ {e}
    /\ UNCHANGED <<admitted,done,time,closed,snapshot,delivered>>
Tick ==
    /\ time<3 /\ time'=time+1 /\ UNCHANGED <<admitted,done,busy,closed,snapshot,delivered>>
Close(k) ==
    /\ k \notin closed
    /\ time=3 \/ Cardinality({e\in admitted:Key(e)=k})=2
    /\ closed'=closed\cup{k}
    /\ snapshot'=[snapshot EXCEPT ![k]={e\in admitted:Key(e)=k}]
    /\ UNCHANGED <<admitted,done,busy,time,delivered>>
Dispatch(k) ==
    /\ k \in closed \ delivered
    /\ delivered'=delivered \cup {k}
    /\ UNCHANGED <<admitted,done,busy,time,closed,snapshot>>
Next ==
    Tick
    \/ \E e\in Events: Admit(e) \/ Claim(e) \/ Settle(e) \/ Lose(e)
    \/ \E k\in Keys: Close(k) \/ Dispatch(k)
Spec == Init /\ [][Next]_vars
Ordered == \A e \in busy\cup done : \A p \in admitted : Key(p)=Key(e) /\ p<e => p\in done
ClosedMembership == \A k \in closed : snapshot[k]={e\in admitted:Key(e)=k}
ClosedDispatch == delivered \subseteq closed
PriorityBound == \A p,e \in Events : p+2<e => Score(p)<Score(e)
=============================================================================
