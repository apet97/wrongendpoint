---------------------------- MODULE NamedTunnel ----------------------------
EXTENDS Naturals, TLC

CONSTANTS A, B, Mutate
Agents == {A, B}
VARIABLES holder, generation, revoked, now, lease, grant, sent, returned, bad
vars == <<holder, generation, revoked, now, lease, grant, sent, returned, bad>>
None == [owner |-> "none", epoch |-> 0, until |-> 0]
Init ==
    /\ holder = "none" /\ generation = 0 /\ revoked = FALSE
    /\ now = 0 /\ lease = 0 /\ grant = None
    /\ sent = FALSE /\ returned = FALSE /\ bad = FALSE

ActiveGrant == grant # None /\ now < grant.until
Current(a, g) == ~revoked /\ holder = a /\ generation = g /\ now < lease

Connect(a) ==
    /\ ~revoked /\ generation < 4 /\ (~ActiveGrant \/ Mutate)
    /\ holder' = a /\ generation' = generation + 1 /\ lease' = now + 3
    /\ UNCHANGED <<revoked, now, grant, sent, returned, bad>>

Reconnect(a, g) ==
    /\ holder = a /\ generation = g /\ now >= lease
    /\ Connect(a)

Renew(a, g) ==
    /\ Current(a, g) /\ lease' = now + 3
    /\ UNCHANGED <<holder, generation, revoked, now, grant, sent, returned, bad>>

Revoke ==
    /\ ~revoked /\ ~ActiveGrant
    /\ revoked' = TRUE /\ holder' = "none" /\ generation' = generation + 1
    /\ UNCHANGED <<now, lease, grant, sent, returned, bad>>

Reserve(a, g) ==
    /\ Current(a, g) /\ ~ActiveGrant /\ now + 2 < lease
    /\ grant' = [owner |-> a, epoch |-> g, until |-> now + 2]
    /\ sent' = FALSE /\ returned' = FALSE
    /\ UNCHANGED <<holder, generation, revoked, now, lease, bad>>

Transmit ==
    /\ ActiveGrant /\ ~sent
    \* The agent has a grant and its own shorter deadline. It cannot assume
    \* that it will observe a replacement it races with.
    /\ sent' = TRUE /\ bad' = (bad \/ ~Current(grant.owner, grant.epoch))
    /\ UNCHANGED <<holder, generation, revoked, now, lease, grant, returned>>

ConsumeReturn(a, g) ==
    /\ Current(a, g) /\ ActiveGrant /\ sent /\ ~returned
    /\ grant.owner = a /\ grant.epoch = g /\ returned' = TRUE
    /\ UNCHANGED <<holder, generation, revoked, now, lease, grant, sent, bad>>

Settle(a, g) ==
    /\ Current(a, g) /\ ActiveGrant /\ sent
    /\ grant.owner = a /\ grant.epoch = g
    /\ grant' = None /\ sent' = FALSE /\ returned' = FALSE
    /\ UNCHANGED <<holder, generation, revoked, now, lease, bad>>

Tick ==
    /\ now < 6 /\ now' = now + 1
    /\ UNCHANGED <<holder, generation, revoked, lease, grant, sent, returned, bad>>

Next == Revoke \/ Tick \/ Transmit \/ \E a \in Agents:
    Connect(a) \/ \E g \in 0..4: Reconnect(a,g) \/ Renew(a,g) \/ Reserve(a,g) \/ Settle(a,g) \/ ConsumeReturn(a,g)

Spec == Init /\ [][Next]_vars
FencedTransmission == ~bad
BoundedReturn == returned => sent
=============================================================================
