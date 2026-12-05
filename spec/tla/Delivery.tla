------------------------------ MODULE Delivery ------------------------------
EXTENDS Naturals, FiniteSets

CONSTANTS
    Tasks,
    Workers,
    OwnerOf,
    MaxAttempts,
    MaxManualRetries,
    RetentionEnabled,
    ConcurrencyLimit,
    None

ASSUME OwnerOf \in [Tasks -> Workers]
ASSUME MaxAttempts \in Nat \ {0}
ASSUME MaxManualRetries \in Nat
ASSUME RetentionEnabled \in BOOLEAN
ASSUME ConcurrencyLimit \in Nat

VARIABLES
    status,
    attempt,
    maxAttempts,
    owner,
    leaseExpired,
    tstate,
    tattempt,
    tresult,
    rowOpen,
    rowFresh,
    received,
    accepted,
    manualRetries,
    retention

vars == <<status, attempt, maxAttempts, owner, leaseExpired, tstate, tattempt,
          tresult, rowOpen, rowFresh, received, accepted, manualRetries, retention>>

Statuses == {"pending", "running", "succeeded", "dead", "cancelled", "deleted"}
Finished == {"succeeded", "dead", "cancelled"}
Terminal == Finished \cup {"deleted"}
Results  == {"ok", "retryable", "permanent"}

AttemptLimit == MaxAttempts * (MaxManualRetries + 1)

LimitRows == ConcurrencyLimit > 0

InFlightRows == {t \in Tasks : rowOpen[t] /\ rowFresh[t]}

TypeOK ==
    /\ status \in Statuses
    /\ attempt \in 0..AttemptLimit
    /\ maxAttempts \in 1..AttemptLimit
    /\ owner \in Workers \cup {None}
    /\ leaseExpired \in BOOLEAN
    /\ tstate \in [Tasks -> {"idle", "claimed", "sent"}]
    /\ tattempt \in [Tasks -> 0..AttemptLimit]
    /\ tresult \in [Tasks -> Results \cup {"none"}]
    /\ rowOpen \in [Tasks -> BOOLEAN]
    /\ rowFresh \in [Tasks -> BOOLEAN]
    /\ received \in 0..AttemptLimit
    /\ accepted \in 0..AttemptLimit
    /\ manualRetries \in 0..MaxManualRetries
    /\ retention \in {"idle", "saw", "locked"}

Init ==
    /\ status = "pending"
    /\ attempt = 0
    /\ maxAttempts = MaxAttempts
    /\ owner = None
    /\ leaseExpired = FALSE
    /\ tstate = [t \in Tasks |-> "idle"]
    /\ tattempt = [t \in Tasks |-> 0]
    /\ tresult = [t \in Tasks |-> "none"]
    /\ rowOpen = [t \in Tasks |-> FALSE]
    /\ rowFresh = [t \in Tasks |-> FALSE]
    /\ received = 0
    /\ accepted = 0
    /\ manualRetries = 0
    /\ retention = "idle"

Fence(t) == status = "running" /\ owner = OwnerOf[t] /\ attempt = tattempt[t]

Claim(t) ==
    /\ tstate[t] = "idle"
    /\ status = "pending"
    /\ LimitRows => Cardinality(InFlightRows) < ConcurrencyLimit
    /\ status' = "running"
    /\ attempt' = attempt + 1
    /\ owner' = OwnerOf[t]
    /\ leaseExpired' = FALSE
    /\ tstate' = [tstate EXCEPT ![t] = "claimed"]
    /\ tattempt' = [tattempt EXCEPT ![t] = attempt + 1]
    /\ IF LimitRows
         THEN rowOpen' = [rowOpen EXCEPT ![t] = TRUE] /\ rowFresh' = [rowFresh EXCEPT ![t] = TRUE]
         ELSE UNCHANGED <<rowOpen, rowFresh>>
    /\ UNCHANGED <<maxAttempts, tresult, received, accepted, manualRetries, retention>>

Send(t, r) ==
    /\ tstate[t] = "claimed"
    /\ LimitRows => rowFresh[t]
    /\ tstate' = [tstate EXCEPT ![t] = "sent"]
    /\ tresult' = [tresult EXCEPT ![t] = r]
    /\ received' = received + 1
    /\ accepted' = IF r = "ok" THEN accepted + 1 ELSE accepted
    /\ UNCHANGED <<status, attempt, maxAttempts, owner, leaseExpired, tattempt,
                   rowOpen, rowFresh, manualRetries, retention>>

Complete(t) ==
    /\ tstate[t] = "sent"
    /\ IF Fence(t)
         THEN /\ status' = CASE tresult[t] = "ok" -> "succeeded"
                             [] tresult[t] = "retryable" ->
                                    IF attempt < maxAttempts THEN "pending" ELSE "dead"
                             [] OTHER -> "dead"
              /\ owner' = None
              /\ leaseExpired' = FALSE
         ELSE IF tresult[t] = "ok" /\ status \in {"pending", "running"}
                THEN status' = "succeeded" /\ owner' = None /\ leaseExpired' = FALSE
                ELSE UNCHANGED <<status, owner, leaseExpired>>
    /\ tstate' = [tstate EXCEPT ![t] = "idle"]
    /\ tresult' = [tresult EXCEPT ![t] = "none"]
    /\ rowOpen' = [rowOpen EXCEPT ![t] = FALSE]
    /\ UNCHANGED <<attempt, maxAttempts, tattempt, rowFresh, received, accepted,
                   manualRetries, retention>>

Crash(t) ==
    /\ tstate[t] # "idle"
    /\ tstate' = [tstate EXCEPT ![t] = "idle"]
    /\ tresult' = [tresult EXCEPT ![t] = "none"]
    /\ UNCHANGED <<status, attempt, maxAttempts, owner, leaseExpired, tattempt,
                   rowOpen, rowFresh, received, accepted, manualRetries, retention>>

SkipExpiredSend(t) == LimitRows /\ tstate[t] = "claimed" /\ ~rowFresh[t] /\ Crash(t)

Expire ==
    /\ status = "running"
    /\ ~leaseExpired
    /\ leaseExpired' = TRUE
    /\ rowFresh' = [t \in Tasks |-> FALSE]
    /\ UNCHANGED <<status, attempt, maxAttempts, owner, tstate, tattempt, tresult,
                   rowOpen, received, accepted, manualRetries, retention>>

ExpireRow(t) ==
    /\ rowOpen[t] /\ rowFresh[t]
    /\ tattempt[t] < attempt \/ status # "running"
    /\ rowFresh' = [rowFresh EXCEPT ![t] = FALSE]
    /\ UNCHANGED <<status, attempt, maxAttempts, owner, leaseExpired, tstate, tattempt,
                   tresult, rowOpen, received, accepted, manualRetries, retention>>

Reap ==
    /\ status = "running"
    /\ leaseExpired
    /\ status' = IF attempt >= maxAttempts THEN "dead" ELSE "pending"
    /\ owner' = None
    /\ leaseExpired' = FALSE
    /\ UNCHANGED <<attempt, maxAttempts, tstate, tattempt, tresult, rowOpen, rowFresh,
                   received, accepted, manualRetries, retention>>

Cancel ==
    /\ status \in {"pending", "running"}
    /\ status' = "cancelled"
    /\ owner' = None
    /\ leaseExpired' = FALSE
    /\ UNCHANGED <<attempt, maxAttempts, tstate, tattempt, tresult, rowOpen, rowFresh,
                   received, accepted, manualRetries, retention>>

ManualRetry ==
    /\ status \in {"dead", "cancelled"}
    /\ retention # "locked"
    /\ manualRetries < MaxManualRetries
    /\ status' = "pending"
    /\ maxAttempts' = attempt + MaxAttempts
    /\ manualRetries' = manualRetries + 1
    /\ UNCHANGED <<attempt, owner, leaseExpired, tstate, tattempt, tresult, rowOpen,
                   rowFresh, received, accepted, retention>>

RetentionSnapshot ==
    /\ RetentionEnabled
    /\ retention = "idle"
    /\ status \in Finished
    /\ retention' = "saw"
    /\ UNCHANGED <<status, attempt, maxAttempts, owner, leaseExpired, tstate, tattempt,
                   tresult, rowOpen, rowFresh, received, accepted, manualRetries>>

RetentionLock ==
    /\ retention = "saw"
    /\ retention' = "locked"
    /\ UNCHANGED <<status, attempt, maxAttempts, owner, leaseExpired, tstate, tattempt,
                   tresult, rowOpen, rowFresh, received, accepted, manualRetries>>

RetentionDelete ==
    /\ retention = "locked"
    /\ status' = IF status \in Finished THEN "deleted" ELSE status
    /\ retention' = "idle"
    /\ UNCHANGED <<attempt, maxAttempts, owner, leaseExpired, tstate, tattempt,
                   tresult, rowOpen, rowFresh, received, accepted, manualRetries>>

Next ==
    \/ \E t \in Tasks : Claim(t) \/ Complete(t) \/ Crash(t) \/ ExpireRow(t)
    \/ \E t \in Tasks, r \in Results : Send(t, r)
    \/ Expire \/ Reap \/ Cancel \/ ManualRetry
    \/ RetentionSnapshot \/ RetentionLock \/ RetentionDelete

Fairness ==
    /\ \A t \in Tasks : WF_vars(Claim(t))
    /\ \A t \in Tasks : WF_vars(\E r \in Results : Send(t, r))
    /\ \A t \in Tasks : WF_vars(Complete(t))
    /\ \A t \in Tasks : WF_vars(SkipExpiredSend(t))
    /\ \A t \in Tasks : WF_vars(ExpireRow(t))
    /\ WF_vars(Expire)
    /\ WF_vars(Reap)
    /\ WF_vars(RetentionLock)
    /\ WF_vars(RetentionDelete)

Spec == Init /\ [][Next]_vars /\ Fairness

-----------------------------------------------------------------------------

FenceUnique ==
    Cardinality({t \in Tasks : tstate[t] # "idle" /\ Fence(t)}) <= 1

SuccessIsReal == status = "succeeded" => accepted >= 1

OwnerIffRunning == (status = "running") <=> (owner # None)

PendingHasBudget == status = "pending" => attempt < maxAttempts
WithinBudget == attempt <= maxAttempts

EveryRequestIsAnAttempt == received <= attempt

InFlightWithinLimit == LimitRows => Cardinality(InFlightRows) <= ConcurrencyLimit

TasksInFlightWithinLimit ==
    LimitRows => Cardinality({t \in Tasks : tstate[t] # "idle" /\ rowFresh[t]}) <= ConcurrencyLimit

SlotHeldUntilOutcomeOrExpiry ==
    [][\A t \in Tasks :
          (rowOpen[t] /\ rowFresh[t] /\ ~rowOpen'[t]) => (Complete(t))]_vars

StaleOnlySucceeds ==
    [][\A t \in Tasks :
          (Complete(t) /\ ~Fence(t) /\ status' # status)
              => (tresult[t] = "ok" /\ status' = "succeeded")]_vars

OpenSuccessIsRecorded ==
    [][\A t \in Tasks :
          (Complete(t) /\ tresult[t] = "ok" /\ status \in {"pending", "running"})
              => status' = "succeeded"]_vars

SucceededIsFinal == [][status = "succeeded" => status' \in {"succeeded", "deleted"}]_vars

NoOpenDeliveryDeleted == [][(status # "deleted" /\ status' = "deleted") => status \in Finished]_vars

AttemptMonotonic == [][attempt' >= attempt]_vars

-----------------------------------------------------------------------------
EventuallyFinal == <>[](status \in Terminal)

-----------------------------------------------------------------------------
AtMostOnce == accepted <= 1
=============================================================================
