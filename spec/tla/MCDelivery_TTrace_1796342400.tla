---- MODULE MCDelivery_TTrace_1796342400 ----
EXTENDS Sequences, TLCExt, MCDelivery, Toolbox, Naturals, TLC

_expression ==
    LET MCDelivery_TEExpression == INSTANCE MCDelivery_TEExpression
    IN MCDelivery_TEExpression!expression
----

_trace ==
    LET MCDelivery_TETrace == INSTANCE MCDelivery_TETrace
    IN MCDelivery_TETrace!trace
----

_inv ==
    ~(
        TLCGet("level") = Len(_TETrace)
        /\
        tattempt = ((t1 :> 2 @@ t2 :> 1 @@ t3 :> 0))
        /\
        owner = (w1)
        /\
        tresult = ((t1 :> "ok" @@ t2 :> "ok" @@ t3 :> "none"))
        /\
        tstate = ((t1 :> "sent" @@ t2 :> "sent" @@ t3 :> "idle"))
        /\
        maxAttempts = (2)
        /\
        leaseExpired = (FALSE)
        /\
        accepted = (2)
        /\
        received = (2)
        /\
        manualRetries = (0)
        /\
        attempt = (2)
        /\
        status = ("running")
    )
----

_init ==
    /\ tattempt = _TETrace[1].tattempt
    /\ accepted = _TETrace[1].accepted
    /\ tresult = _TETrace[1].tresult
    /\ tstate = _TETrace[1].tstate
    /\ maxAttempts = _TETrace[1].maxAttempts
    /\ received = _TETrace[1].received
    /\ leaseExpired = _TETrace[1].leaseExpired
    /\ status = _TETrace[1].status
    /\ manualRetries = _TETrace[1].manualRetries
    /\ attempt = _TETrace[1].attempt
    /\ owner = _TETrace[1].owner
----

_next ==
    /\ \E i,j \in DOMAIN _TETrace:
        /\ \/ /\ j = i + 1
              /\ i = TLCGet("level")
        /\ tattempt  = _TETrace[i].tattempt
        /\ tattempt' = _TETrace[j].tattempt
        /\ accepted  = _TETrace[i].accepted
        /\ accepted' = _TETrace[j].accepted
        /\ tresult  = _TETrace[i].tresult
        /\ tresult' = _TETrace[j].tresult
        /\ tstate  = _TETrace[i].tstate
        /\ tstate' = _TETrace[j].tstate
        /\ maxAttempts  = _TETrace[i].maxAttempts
        /\ maxAttempts' = _TETrace[j].maxAttempts
        /\ received  = _TETrace[i].received
        /\ received' = _TETrace[j].received
        /\ leaseExpired  = _TETrace[i].leaseExpired
        /\ leaseExpired' = _TETrace[j].leaseExpired
        /\ status  = _TETrace[i].status
        /\ status' = _TETrace[j].status
        /\ manualRetries  = _TETrace[i].manualRetries
        /\ manualRetries' = _TETrace[j].manualRetries
        /\ attempt  = _TETrace[i].attempt
        /\ attempt' = _TETrace[j].attempt
        /\ owner  = _TETrace[i].owner
        /\ owner' = _TETrace[j].owner

\* Uncomment the ASSUME below to write the states of the error trace
\* to the given file in Json format. Note that you can pass any tuple
\* to `JsonSerialize`. For example, a sub-sequence of _TETrace.
    \* ASSUME
    \*     LET J == INSTANCE Json
    \*         IN J!JsonSerialize("MCDelivery_TTrace_1796342400.json", _TETrace)

=============================================================================

 Note that you can extract this module `MCDelivery_TEExpression`
  to a dedicated file to reuse `expression` (the module in the 
  dedicated `MCDelivery_TEExpression.tla` file takes precedence 
  over the module `MCDelivery_TEExpression` below).

---- MODULE MCDelivery_TEExpression ----
EXTENDS Sequences, TLCExt, MCDelivery, Toolbox, Naturals, TLC

expression == 
    [
        \* To hide variables of the `MCDelivery` spec from the error trace,
        \* remove the variables below.  The trace will be written in the order
        \* of the fields of this record.
        tattempt |-> tattempt
        ,accepted |-> accepted
        ,tresult |-> tresult
        ,tstate |-> tstate
        ,maxAttempts |-> maxAttempts
        ,received |-> received
        ,leaseExpired |-> leaseExpired
        ,status |-> status
        ,manualRetries |-> manualRetries
        ,attempt |-> attempt
        ,owner |-> owner
        
        \* Put additional constant-, state-, and action-level expressions here:
        \* ,_stateNumber |-> _TEPosition
        \* ,_tattemptUnchanged |-> tattempt = tattempt'
        
        \* Format the `tattempt` variable as Json value.
        \* ,_tattemptJson |->
        \*     LET J == INSTANCE Json
        \*     IN J!ToJson(tattempt)
        
        \* Lastly, you may build expressions over arbitrary sets of states by
        \* leveraging the _TETrace operator.  For example, this is how to
        \* count the number of times a spec variable changed up to the current
        \* state in the trace.
        \* ,_tattemptModCount |->
        \*     LET F[s \in DOMAIN _TETrace] ==
        \*         IF s = 1 THEN 0
        \*         ELSE IF _TETrace[s].tattempt # _TETrace[s-1].tattempt
        \*             THEN 1 + F[s-1] ELSE F[s-1]
        \*     IN F[_TEPosition - 1]
    ]

=============================================================================



Parsing and semantic processing can take forever if the trace below is long.
 In this case, it is advised to uncomment the module below to deserialize the
 trace from a generated binary file.

\*
\*---- MODULE MCDelivery_TETrace ----
\*EXTENDS IOUtils, MCDelivery, TLC
\*
\*trace == IODeserialize("MCDelivery_TTrace_1796342400.bin", TRUE)
\*
\*=============================================================================
\*

---- MODULE MCDelivery_TETrace ----
EXTENDS MCDelivery, TLC

trace == 
    <<
    ([tattempt |-> (t1 :> 0 @@ t2 :> 0 @@ t3 :> 0),owner |-> None,tresult |-> (t1 :> "none" @@ t2 :> "none" @@ t3 :> "none"),tstate |-> (t1 :> "idle" @@ t2 :> "idle" @@ t3 :> "idle"),maxAttempts |-> 2,leaseExpired |-> FALSE,accepted |-> 0,received |-> 0,manualRetries |-> 0,attempt |-> 0,status |-> "pending"]),
    ([tattempt |-> (t1 :> 0 @@ t2 :> 1 @@ t3 :> 0),owner |-> w1,tresult |-> (t1 :> "none" @@ t2 :> "none" @@ t3 :> "none"),tstate |-> (t1 :> "idle" @@ t2 :> "claimed" @@ t3 :> "idle"),maxAttempts |-> 2,leaseExpired |-> FALSE,accepted |-> 0,received |-> 0,manualRetries |-> 0,attempt |-> 1,status |-> "running"]),
    ([tattempt |-> (t1 :> 0 @@ t2 :> 1 @@ t3 :> 0),owner |-> w1,tresult |-> (t1 :> "none" @@ t2 :> "none" @@ t3 :> "none"),tstate |-> (t1 :> "idle" @@ t2 :> "claimed" @@ t3 :> "idle"),maxAttempts |-> 2,leaseExpired |-> TRUE,accepted |-> 0,received |-> 0,manualRetries |-> 0,attempt |-> 1,status |-> "running"]),
    ([tattempt |-> (t1 :> 0 @@ t2 :> 1 @@ t3 :> 0),owner |-> None,tresult |-> (t1 :> "none" @@ t2 :> "none" @@ t3 :> "none"),tstate |-> (t1 :> "idle" @@ t2 :> "claimed" @@ t3 :> "idle"),maxAttempts |-> 2,leaseExpired |-> FALSE,accepted |-> 0,received |-> 0,manualRetries |-> 0,attempt |-> 1,status |-> "pending"]),
    ([tattempt |-> (t1 :> 2 @@ t2 :> 1 @@ t3 :> 0),owner |-> w1,tresult |-> (t1 :> "none" @@ t2 :> "none" @@ t3 :> "none"),tstate |-> (t1 :> "claimed" @@ t2 :> "claimed" @@ t3 :> "idle"),maxAttempts |-> 2,leaseExpired |-> FALSE,accepted |-> 0,received |-> 0,manualRetries |-> 0,attempt |-> 2,status |-> "running"]),
    ([tattempt |-> (t1 :> 2 @@ t2 :> 1 @@ t3 :> 0),owner |-> w1,tresult |-> (t1 :> "ok" @@ t2 :> "none" @@ t3 :> "none"),tstate |-> (t1 :> "sent" @@ t2 :> "claimed" @@ t3 :> "idle"),maxAttempts |-> 2,leaseExpired |-> FALSE,accepted |-> 1,received |-> 1,manualRetries |-> 0,attempt |-> 2,status |-> "running"]),
    ([tattempt |-> (t1 :> 2 @@ t2 :> 1 @@ t3 :> 0),owner |-> w1,tresult |-> (t1 :> "ok" @@ t2 :> "ok" @@ t3 :> "none"),tstate |-> (t1 :> "sent" @@ t2 :> "sent" @@ t3 :> "idle"),maxAttempts |-> 2,leaseExpired |-> FALSE,accepted |-> 2,received |-> 2,manualRetries |-> 0,attempt |-> 2,status |-> "running"])
    >>
----


=============================================================================

---- CONFIG MCDelivery_TTrace_1796342400 ----
CONSTANTS
    t1 = t1
    t2 = t2
    t3 = t3
    w1 = w1
    w2 = w2
    None = None
    Tasks <- MCTasks
    Workers <- MCWorkers
    OwnerOf <- MCOwnerOf
    MaxAttempts = 2
    MaxManualRetries = 0
    t2 = t2
    w2 = w2
    w1 = w1
    t3 = t3
    None = None
    t1 = t1

INVARIANT
    _inv

CHECK_DEADLOCK
    \* CHECK_DEADLOCK off because of PROPERTY or INVARIANT above.
    FALSE

INIT
    _init

NEXT
    _next

CONSTANT
    _TETrace <- _trace

ALIAS
    _expression
=============================================================================
\* Generated on Fri Dec 04 01:00:00 CET 2026