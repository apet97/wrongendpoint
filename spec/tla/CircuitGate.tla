----------------------------- MODULE CircuitGate -----------------------------
EXTENDS FiniteSets, Naturals
CONSTANT Workers
VARIABLES phase, ordinary, probes
vars == <<phase, ordinary, probes>>
Init == /\ phase = "closed" /\ ordinary = {} /\ probes = {}
Claim(w) == /\ w \notin ordinary \cup probes
            /\ \/ /\ phase = "closed"
                  /\ ordinary' = ordinary \cup {w} /\ UNCHANGED probes
               \/ /\ phase = "half_open" /\ ordinary = {} /\ probes = {}
                  /\ probes' = probes \cup {w} /\ UNCHANGED ordinary
            /\ UNCHANGED phase
FinishOrdinary(w) == /\ w \in ordinary /\ ordinary' = ordinary \ {w}
                     /\ (IF phase = "closed" THEN phase' \in {"closed", "open"} ELSE phase' = phase)
                     /\ UNCHANGED probes
Cooldown == /\ phase = "open" /\ phase' = "half_open" /\ UNCHANGED <<ordinary,probes>>
FinishProbe(w) == /\ w \in probes /\ probes' = probes \ {w}
                  /\ phase' \in {"closed", "open", "half_open"} /\ UNCHANGED ordinary
Next == Cooldown \/ \E w \in Workers : Claim(w) \/ FinishOrdinary(w) \/ FinishProbe(w)
Spec == Init /\ [][Next]_vars
ProbeSafety == /\ Cardinality(probes) <= 1
               /\ (probes # {} => phase = "half_open" /\ ordinary = {})
=============================================================================
