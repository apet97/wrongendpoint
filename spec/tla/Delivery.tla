------------------------------ MODULE Delivery ------------------------------
(***************************************************************************)
(* The life of ONE delivery in the WrongEndpoint delivery engine.          *)
(*                                                                         *)
(* The model follows the SQL in internal/store/deliveries.go:              *)
(*                                                                         *)
(*   Claim      ClaimForDestination: pending -> running, attempt_count+1,  *)
(*              lease_owner set.                                           *)
(*   Send       The worker sends the HTTP request. It cannot check the     *)
(*              lease and send in one atomic step, so Send has no guard on *)
(*              the database state.                                        *)
(*   Complete   CompleteAttempt: an update fenced on                       *)
(*              (status = running, lease_owner, attempt_count), plus the   *)
(*              "late success" rule.                                       *)
(*   Crash      The worker loses its memory. The database does not change. *)
(*   Expire     Time passes and the lease expires.                         *)
(*   Reap       ReapExpiredLeases: running -> pending or dead.             *)
(*   Cancel     CancelDelivery: pending or running -> cancelled.           *)
(*   ManualRetry RetryDelivery: dead or cancelled -> pending with a new    *)
(*              attempt budget.                                            *)
(*                                                                         *)
(* A "task" is one goroutine that executes one claimed attempt. Several    *)
(* tasks can belong to the same worker process and then share one          *)
(* lease_owner value. The model allows this on purpose, because the fence  *)
(* must also hold between two tasks of the same process.                   *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Tasks,             \* goroutines that can execute an attempt
    Workers,           \* worker process identifiers (lease_owner values)
    OwnerOf,           \* OwnerOf[t] is the worker process of task t
    MaxAttempts,       \* retry budget of the destination retry policy
    MaxManualRetries,  \* bound on operator retries, to keep the model finite
    None

ASSUME OwnerOf \in [Tasks -> Workers]
ASSUME MaxAttempts \in Nat \ {0}
ASSUME MaxManualRetries \in Nat

VARIABLES
    status,         \* deliveries.status
    attempt,        \* deliveries.attempt_count
    maxAttempts,    \* deliveries.max_attempts
    owner,          \* deliveries.lease_owner
    leaseExpired,   \* lease_expires_at < now()
    tstate,         \* per task: "idle", "claimed" (not sent yet) or "sent"
    tattempt,       \* per task: the attempt number it claimed
    tresult,        \* per task: what the destination answered
    received,       \* how many times the destination received the request
    accepted,       \* how many times the destination answered 2xx
    manualRetries   \* operator retries used

vars == <<status, attempt, maxAttempts, owner, leaseExpired, tstate, tattempt,
          tresult, received, accepted, manualRetries>>

Statuses == {"pending", "running", "succeeded", "dead", "cancelled"}
Terminal == {"succeeded", "dead", "cancelled"}
Results  == {"ok", "retryable", "permanent"}

AttemptLimit == MaxAttempts * (MaxManualRetries + 1)

TypeOK ==
    /\ status \in Statuses
    /\ attempt \in 0..AttemptLimit
    /\ maxAttempts \in 1..AttemptLimit
    /\ owner \in Workers \cup {None}
    /\ leaseExpired \in BOOLEAN
    /\ tstate \in [Tasks -> {"idle", "claimed", "sent"}]
    /\ tattempt \in [Tasks -> 0..AttemptLimit]
    /\ tresult \in [Tasks -> Results \cup {"none"}]
    /\ received \in 0..AttemptLimit
    /\ accepted \in 0..AttemptLimit
    /\ manualRetries \in 0..MaxManualRetries

Init ==
    /\ status = "pending"
    /\ attempt = 0
    /\ maxAttempts = MaxAttempts
    /\ owner = None
    /\ leaseExpired = FALSE
    /\ tstate = [t \in Tasks |-> "idle"]
    /\ tattempt = [t \in Tasks |-> 0]
    /\ tresult = [t \in Tasks |-> "none"]
    /\ received = 0
    /\ accepted = 0
    /\ manualRetries = 0

(* The fence of CompleteAttempt. *)
Fence(t) == status = "running" /\ owner = OwnerOf[t] /\ attempt = tattempt[t]

Claim(t) ==
    /\ tstate[t] = "idle"
    /\ status = "pending"
    /\ status' = "running"
    /\ attempt' = attempt + 1
    /\ owner' = OwnerOf[t]
    /\ leaseExpired' = FALSE
    /\ tstate' = [tstate EXCEPT ![t] = "claimed"]
    /\ tattempt' = [tattempt EXCEPT ![t] = attempt + 1]
    /\ UNCHANGED <<maxAttempts, tresult, received, accepted, manualRetries>>

Send(t, r) ==
    /\ tstate[t] = "claimed"
    /\ tstate' = [tstate EXCEPT ![t] = "sent"]
    /\ tresult' = [tresult EXCEPT ![t] = r]
    /\ received' = received + 1
    /\ accepted' = IF r = "ok" THEN accepted + 1 ELSE accepted
    /\ UNCHANGED <<status, attempt, maxAttempts, owner, leaseExpired, tattempt, manualRetries>>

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
                \* Late success: the lease was lost, but the destination accepted the
                \* delivery. This holds even if a newer attempt is in flight.
                THEN status' = "succeeded" /\ owner' = None /\ leaseExpired' = FALSE
                ELSE UNCHANGED <<status, owner, leaseExpired>>
    /\ tstate' = [tstate EXCEPT ![t] = "idle"]
    /\ tresult' = [tresult EXCEPT ![t] = "none"]
    /\ UNCHANGED <<attempt, maxAttempts, tattempt, received, accepted, manualRetries>>

Crash(t) ==
    /\ tstate[t] # "idle"
    /\ tstate' = [tstate EXCEPT ![t] = "idle"]
    /\ tresult' = [tresult EXCEPT ![t] = "none"]
    /\ UNCHANGED <<status, attempt, maxAttempts, owner, leaseExpired, tattempt,
                   received, accepted, manualRetries>>

Expire ==
    /\ status = "running"
    /\ ~leaseExpired
    /\ leaseExpired' = TRUE
    /\ UNCHANGED <<status, attempt, maxAttempts, owner, tstate, tattempt, tresult,
                   received, accepted, manualRetries>>

Reap ==
    /\ status = "running"
    /\ leaseExpired
    /\ status' = IF attempt >= maxAttempts THEN "dead" ELSE "pending"
    /\ owner' = None
    /\ leaseExpired' = FALSE
    /\ UNCHANGED <<attempt, maxAttempts, tstate, tattempt, tresult, received,
                   accepted, manualRetries>>

Cancel ==
    /\ status \in {"pending", "running"}
    /\ status' = "cancelled"
    /\ owner' = None
    /\ leaseExpired' = FALSE
    /\ UNCHANGED <<attempt, maxAttempts, tstate, tattempt, tresult, received,
                   accepted, manualRetries>>

ManualRetry ==
    /\ status \in {"dead", "cancelled"}
    /\ manualRetries < MaxManualRetries
    /\ status' = "pending"
    /\ maxAttempts' = attempt + MaxAttempts
    /\ manualRetries' = manualRetries + 1
    /\ UNCHANGED <<attempt, owner, leaseExpired, tstate, tattempt, tresult,
                   received, accepted>>

Next ==
    \/ \E t \in Tasks : Claim(t) \/ Complete(t) \/ Crash(t)
    \/ \E t \in Tasks, r \in Results : Send(t, r)
    \/ Expire \/ Reap \/ Cancel \/ ManualRetry

(* Crash, Cancel and ManualRetry are not fair: they need not happen.       *)
Fairness ==
    /\ \A t \in Tasks : WF_vars(Claim(t))
    /\ \A t \in Tasks : WF_vars(\E r \in Results : Send(t, r))
    /\ \A t \in Tasks : WF_vars(Complete(t))
    /\ WF_vars(Expire)
    /\ WF_vars(Reap)

Spec == Init /\ [][Next]_vars /\ Fairness

-----------------------------------------------------------------------------
(* Safety *)

(* At most one task can pass the fence. Without this, the result of a      *)
(* stale attempt could be recorded as the result of the current attempt.   *)
FenceUnique ==
    Cardinality({t \in Tasks : tstate[t] # "idle" /\ Fence(t)}) <= 1

(* A delivery is never reported as succeeded unless the destination        *)
(* answered 2xx at least once.                                             *)
SuccessIsReal == status = "succeeded" => accepted >= 1

(* The lease owner is set exactly while the delivery is running.           *)
OwnerIffRunning == (status = "running") <=> (owner # None)

(* A queued delivery always has attempts left, so a claim never exceeds    *)
(* the budget.                                                             *)
PendingHasBudget == status = "pending" => attempt < maxAttempts
WithinBudget == attempt <= maxAttempts

(* The destination never receives more requests than attempts were         *)
(* claimed. Every request is accounted for by an attempt.                  *)
EveryRequestIsAnAttempt == received <= attempt

(* A stale task never moves the delivery to any state except "succeeded". *)
(* It cannot requeue, dead-letter or re-open a delivery that it lost.      *)
StaleOnlySucceeds ==
    [][\A t \in Tasks :
          (Complete(t) /\ ~Fence(t) /\ status' # status)
              => (tresult[t] = "ok" /\ status' = "succeeded")]_vars

(* A success that reaches the database while the delivery is still open is *)
(* never lost: the delivery becomes "succeeded" in that step.              *)
OpenSuccessIsRecorded ==
    [][\A t \in Tasks :
          (Complete(t) /\ tresult[t] = "ok" /\ status \in {"pending", "running"})
              => status' = "succeeded"]_vars

(* "succeeded" is final. No action, including a stale completion, a reap,  *)
(* a cancel or an operator retry, can change it.                           *)
SucceededIsFinal == [][status = "succeeded" => status' = "succeeded"]_vars

(* The attempt counter never decreases.                                    *)
AttemptMonotonic == [][attempt' >= attempt]_vars

-----------------------------------------------------------------------------
(* Liveness: with working workers, every delivery reaches a final state    *)
(* and stays there. This needs the bound on operator retries and does not  *)
(* cover a paused destination, which the model does not include.           *)
EventuallyFinal == <>[](status \in Terminal)

-----------------------------------------------------------------------------
(* NOT a property of the system. Delivery is at-least-once: the            *)
(* destination can accept (answer 2xx to) the same delivery more than once. The check     *)
(* script verifies that TLC finds a counterexample for this formula.       *)
AtMostOnce == accepted <= 1
=============================================================================
