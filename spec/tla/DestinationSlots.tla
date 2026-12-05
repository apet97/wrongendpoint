-------------------------- MODULE DestinationSlots --------------------------
EXTENDS FiniteSets, Naturals
CONSTANTS Deliveries, Workers, Destinations, Slow, None
VARIABLES target, delivery, state, inFlight
vars == <<target, delivery, state, inFlight>>
Capacity(d) == IF d = Slow THEN 1 ELSE 2
Holds(w) == state[w] \in {"claimed", "sent", "lost"}
At(d) == {w \in Workers : delivery[w] \in Deliveries /\ target[delivery[w]] = d}
Init == /\ target \in [Deliveries -> Destinations]
        /\ delivery = [w \in Workers |-> None]
        /\ state = [w \in Workers |-> "idle"]
        /\ inFlight = {}
Claim(w, e) ==
    /\ state[w] = "idle"
    /\ ~\E x \in Workers : delivery[x] = e /\ state[x] \in {"claimed", "sent"}
    /\ Cardinality({x \in At(target[e]) : Holds(x)}) < Capacity(target[e])
    /\ delivery' = [delivery EXCEPT ![w] = e]
    /\ state' = [state EXCEPT ![w] = "claimed"]
    /\ UNCHANGED <<target, inFlight>>
Send(w) == /\ state[w] = "claimed"
           /\ state' = [state EXCEPT ![w] = "sent"]
           /\ inFlight' = inFlight \cup {w}
           /\ UNCHANGED <<target, delivery>>
Supersede(w) == /\ state[w] \in {"claimed", "sent"}
                /\ state' = [state EXCEPT ![w] = "lost"]
                /\ UNCHANGED <<target, delivery, inFlight>>
OutcomeOrExpiry(w) == /\ state[w] # "idle"
                      /\ delivery' = [delivery EXCEPT ![w] = None]
                      /\ state' = [state EXCEPT ![w] = "idle"]
                      /\ inFlight' = inFlight \ {w}
                      /\ UNCHANGED target
Next == \E w \in Workers : (\E e \in Deliveries : Claim(w, e)) \/ Send(w) \/ Supersede(w) \/ OutcomeOrExpiry(w)
Spec == Init /\ [][Next]_vars
InFlightWithinLimit == \A d \in Destinations : Cardinality(inFlight \cap At(d)) <= Capacity(d)
ReservedWithinLimit == \A d \in Destinations : Cardinality({w \in At(d) : Holds(w)}) <= Capacity(d)
=============================================================================
