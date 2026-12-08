------------------------------- MODULE Fencing -------------------------------
(***************************************************************************)
(* Fencing of PostgreSQL writes under Redis locks, as done by Rubicon.     *)
(*                                                                         *)
(* A client thread takes a lock through a gateway. The Lua acquire script  *)
(* sets the key and bumps the ownership counter in one step; the epoch is  *)
(* <<generation, counter>>. Every owner transaction starts with            *)
(* fence.enter, which locks the fence_state row of the key and applies     *)
(* rule A13; the protection trigger re-checks each write. A gateway keeps  *)
(* only what it may lose on crash.                                         *)
(*                                                                         *)
(* Time is abstracted away: a lock may expire whenever its owner is paused *)
(* or no longer uses it. Redis replication is asynchronous, so a failover  *)
(* may lose the last grants. Ghost variables record the real order of      *)
(* grants and are used only to state the safety property.                  *)
(***************************************************************************)
EXTENDS Naturals, TLC

CONSTANTS
    Clients,             \* application threads that take the lock
    Gateways,
    Keys,
    Instance,            \* the ClientID of all threads if SharedClientID
    None,
    MaxAcquire,          \* bounds that keep the state space finite
    MaxFailovers,
    MaxCrashes,
    EnforceVia,          \* FR-13: the trigger rejects writes without fence.via
    RuleA13,             \* FALSE: accept any epoch not below the registered
    SharedClientID,      \* all threads come from one service instance
    EpochFromCache,      \* fence.enter epoch from Lua replies (contract 4.5)
    StickyGateway,       \* sidecar: change gateway only when it is down
    DetectBeforeAcquire, \* contract 4.4: replid checked before the acquire
    NoEpochRule          \* write without epoch: "owner" (contract 4.7) or
                         \* "pass" (only logged)

ASSUME
    /\ {MaxAcquire, MaxFailovers, MaxCrashes} \subseteq Nat
    /\ {EnforceVia, RuleA13, SharedClientID, EpochFromCache, StickyGateway,
        DetectBeforeAcquire} \subseteq BOOLEAN
    /\ NoEpochRule \in {"owner", "pass"}
    /\ None \notin Clients \cup Gateways \cup Keys \cup {Instance}
    /\ Instance \notin Clients

-----------------------------------------------------------------------------
Gens    == 0 .. MaxFailovers + 1
Replids == 1 .. MaxFailovers + 1
Epochs  == Gens \X (0 .. MaxAcquire)
NoEpoch == <<0, 0>>

Less(a, b) == a[1] < b[1] \/ (a[1] = b[1] /\ a[2] < b[2])

Max(a, b) == IF a > b THEN a ELSE b

\* What the gateway can tell apart: sidecar pod name or PROXY v2 address.
ClientIDs   == IF SharedClientID THEN {Instance} ELSE Clients
ClientID(c) == IF SharedClientID THEN Instance ELSE c

-----------------------------------------------------------------------------
VARIABLES
    \* Redis
    master,
    replica,     \* lags behind the master
    zombie,      \* old master cut off by a failover, still reachable
    replid,      \* master_replid of the current master
    \* gateways
    up,
    gwReplid,    \* master_replid the gateway has confirmed
    gwGen,       \* generation passed to the Lua script
    cache,       \* epochs from Lua replies per ClientID, lost on crash
    \* PostgreSQL
    genSeq,      \* fence.generation_seq
    pgReplid,    \* replid of the last fence.next_generation call
    minGen,      \* meta.min_generation
    fenceState,  \* fence_state: epoch and owner_client per key
    rowLock,     \* client whose open transaction locks the fence_state row
    undo,        \* what a rollback restores for the key
    \* client threads
    stage,       \* "idle", "locked", "txn" (entered), "wrote"
    paused,      \* GC, swap, preemption
    key,         \* key the thread believes it holds
    conn,        \* gateway the thread is connected to
    txnEp,       \* epoch the open transaction entered with
    \* ghost
    seq,         \* number of grants so far
    grant,       \* number of the latest grant of each thread
    newest,      \* newest grant that has accessed the data of a key
    lastCommit,  \* last committed write: its grant and the newest grant
    done,        \* the last transaction of the thread has committed
    failovers,
    crashes

redisVars  == <<master, replica, zombie, replid>>
gwVars     == <<up, gwReplid, gwGen, cache>>
pgVars     == <<genSeq, pgReplid, minGen, fenceState, rowLock, undo>>
clientVars == <<stage, paused, key, conn, txnEp>>
ghostVars  == <<seq, grant, newest, lastCommit, done, failovers, crashes>>
vars == <<redisVars, gwVars, pgVars, clientVars, ghostVars>>

\* owner: value of the lock key; ep: fence:{T}:holder; ctr: fence:{T}:epoch.
RedisState == [owner : [Keys -> Clients \cup {None}],
               ep    : [Keys -> Epochs],
               ctr   : [Keys -> 0 .. MaxAcquire]]

EmptyRedis == [owner |-> [k \in Keys |-> None],
               ep    |-> [k \in Keys |-> NoEpoch],
               ctr   |-> [k \in Keys |-> 0]]

EmptyCache == [i \in ClientIDs |-> [k \in Keys |-> NoEpoch]]

FenceRow == [ep : Epochs, owner : ClientIDs \cup {None}]

TypeOK ==
    /\ master \in RedisState /\ replica \in RedisState
    /\ zombie \in RedisState \cup {None}
    /\ replid \in Replids
    /\ up \in [Gateways -> BOOLEAN]
    /\ gwReplid \in [Gateways -> Replids]
    /\ gwGen \in [Gateways -> Gens \ {0}]
    /\ cache \in [Gateways -> [ClientIDs -> [Keys -> Epochs]]]
    /\ genSeq \in Gens \ {0} /\ minGen \in Gens \ {0}
    /\ pgReplid \in Replids
    /\ fenceState \in [Keys -> FenceRow]
    /\ rowLock \in [Keys -> Clients \cup {None}]
    /\ undo \in [Keys -> [row : FenceRow, newest : 0 .. MaxAcquire] \cup {None}]
    /\ stage \in [Clients -> {"idle", "locked", "txn", "wrote"}]
    /\ paused \in [Clients -> BOOLEAN]
    /\ key \in [Clients -> Keys \cup {None}]
    /\ conn \in [Clients -> Gateways]
    /\ txnEp \in [Clients -> Epochs]
    /\ seq \in 0 .. MaxAcquire
    /\ grant \in [Clients -> 0 .. MaxAcquire]
    /\ newest \in [Keys -> 0 .. MaxAcquire]
    /\ lastCommit \in [grant : 0 .. MaxAcquire, newest : 0 .. MaxAcquire]
                      \cup {None}
    /\ done \in [Clients -> BOOLEAN]
    /\ failovers \in 0 .. MaxFailovers
    /\ crashes \in 0 .. MaxCrashes

Init ==
    /\ master = EmptyRedis /\ replica = EmptyRedis /\ zombie = None
    /\ replid = 1
    /\ up = [g \in Gateways |-> TRUE]
    /\ gwReplid = [g \in Gateways |-> 1]
    /\ gwGen = [g \in Gateways |-> 1]
    /\ cache = [g \in Gateways |-> EmptyCache]
    /\ genSeq = 1 /\ pgReplid = 1 /\ minGen = 1
    /\ fenceState = [k \in Keys |-> [ep |-> NoEpoch, owner |-> None]]
    /\ rowLock = [k \in Keys |-> None]
    /\ undo = [k \in Keys |-> None]
    /\ stage = [c \in Clients |-> "idle"]
    /\ paused = [c \in Clients |-> FALSE]
    /\ key = [c \in Clients |-> None]
    /\ conn \in [Clients -> Gateways]
    /\ txnEp = [c \in Clients |-> NoEpoch]
    /\ seq = 0
    /\ grant = [c \in Clients |-> 0]
    /\ newest = [k \in Keys |-> 0]
    /\ lastCommit = None
    /\ done = [c \in Clients |-> FALSE]
    /\ failovers = 0 /\ crashes = 0

-----------------------------------------------------------------------------
(* Redis node a gateway talks to. Under contract 4.4 a gateway that has    *)
(* not confirmed the new replid can only be on a connection opened to the  *)
(* old master. Without it the gateway already reaches the new master but   *)
(* still passes the old generation.                                        *)

OnZombie(g) == DetectBeforeAcquire /\ gwReplid[g] # replid
Node(g)     == IF OnZombie(g) THEN zombie ELSE master

SetNode(g, s) ==
    IF OnZombie(g) THEN zombie' = s /\ UNCHANGED master
                   ELSE master' = s /\ UNCHANGED zombie

\* fence.next_generation(r): a new replid gets the next generation, which
\* also becomes the minimal accepted one.
NextGen(r) == IF r = pgReplid THEN genSeq ELSE genSeq + 1

ConfirmReplid(g) ==
    /\ gwReplid' = [gwReplid EXCEPT ![g] = replid]
    /\ gwGen' = [gwGen EXCEPT ![g] = NextGen(replid)]
    /\ genSeq' = NextGen(replid)
    /\ minGen' = NextGen(replid)
    /\ pgReplid' = replid

\* Contract 4.5: epoch from the holder hash if its client field is ours.
HolderEpoch(g, c, k) ==
    LET s == Node(g) IN
    IF s.owner[k] # None /\ ClientID(s.owner[k]) = ClientID(c)
    THEN s.ep[k] ELSE NoEpoch

\* The cache is empty after a restart; then the holder hash is read.
EnterEpoch(g, c, k) ==
    IF EpochFromCache /\ cache[g][ClientID(c)][k] # NoEpoch
    THEN cache[g][ClientID(c)][k]
    ELSE HolderEpoch(g, c, k)

\* Rule A13, shared by fence.enter and the trigger.
Accept(e, c, k) ==
    /\ e # NoEpoch
    /\ e[1] >= minGen
    /\ IF RuleA13
       THEN \/ Less(fenceState[k].ep, e)
            \/ e = fenceState[k].ep /\ fenceState[k].owner = ClientID(c)
       ELSE ~Less(e, fenceState[k].ep)

\* Contract 4.7 for a write without epoch: no other owner is named.
NoOtherOwner(c, k) == fenceState[k].owner \in {None, ClientID(c)}

\* Rollback of the open transactions of clients S: the fence_state update
\* of fence.enter goes away with them.
RollBack(S) ==
    LET Undone(k) == rowLock[k] \in S /\ undo[k] # None IN
    /\ fenceState' = [k \in Keys |->
                        IF Undone(k) THEN undo[k].row ELSE fenceState[k]]
    /\ newest' = [k \in Keys |->
                    IF Undone(k) THEN undo[k].newest ELSE newest[k]]
    /\ undo' = [k \in Keys |-> IF rowLock[k] \in S THEN None ELSE undo[k]]
    /\ rowLock' = [k \in Keys |-> IF rowLock[k] \in S THEN None ELSE rowLock[k]]
    /\ stage' = [c \in Clients |->
                   IF c \in S /\ stage[c] \in {"txn", "wrote"}
                   THEN "locked" ELSE stage[c]]
    /\ txnEp' = [c \in Clients |-> IF c \in S THEN NoEpoch ELSE txnEp[c]]

-----------------------------------------------------------------------------
(* Client threads *)

Ready(c) == ~paused[c] /\ up[conn[c]]

\* SET K token NX PX ttl, INCR fence:{T}:epoch, HSET fence:{T}:holder.
Acquire(c, k) ==
    /\ Ready(c) /\ stage[c] = "idle"
    /\ seq < MaxAcquire
    /\ LET g == conn[c]
           s == Node(g)
           e == <<gwGen[g], s.ctr[k] + 1>>
       IN /\ s.owner[k] = None
          /\ SetNode(g, [owner |-> [s.owner EXCEPT ![k] = c],
                         ep    |-> [s.ep EXCEPT ![k] = e],
                         ctr   |-> [s.ctr EXCEPT ![k] = @ + 1]])
          /\ cache' = [cache EXCEPT ![g][ClientID(c)][k] = e]
    /\ stage' = [stage EXCEPT ![c] = "locked"]
    /\ key' = [key EXCEPT ![c] = k]
    /\ seq' = seq + 1
    /\ grant' = [grant EXCEPT ![c] = seq + 1]
    /\ UNCHANGED <<replica, replid, up, gwReplid, gwGen, pgVars, paused, conn,
                   txnEp, newest, lastCommit, done, failovers, crashes>>

\* The unlock script deletes the key only if it still holds our token.
Release(c) ==
    /\ Ready(c) /\ stage[c] = "locked"
    /\ LET g == conn[c]
           s == Node(g)
           k == key[c]
       IN /\ SetNode(g, IF s.owner[k] = c
                        THEN [s EXCEPT !.owner[k] = None] ELSE s)
          /\ cache' = [cache EXCEPT ![g][ClientID(c)][k] = NoEpoch]
    /\ stage' = [stage EXCEPT ![c] = "idle"]
    /\ key' = [key EXCEPT ![c] = None]
    /\ UNCHANGED <<replica, replid, up, gwReplid, gwGen, pgVars, paused, conn,
                   txnEp, ghostVars>>

\* fence.enter with an epoch. A rejected call (40001) changes nothing, so
\* only the accepted case is a step.
Enter(c) ==
    /\ Ready(c) /\ stage[c] = "locked"
    /\ LET k == key[c]
           e == EnterEpoch(conn[c], c, k)
       IN /\ rowLock[k] = None
          /\ Accept(e, c, k)
          /\ undo' = [undo EXCEPT ![k] = [row |-> fenceState[k],
                                          newest |-> newest[k]]]
          /\ fenceState' = [fenceState EXCEPT ![k] = [ep |-> e,
                                                      owner |-> ClientID(c)]]
          /\ rowLock' = [rowLock EXCEPT ![k] = c]
          /\ txnEp' = [txnEp EXCEPT ![c] = e]
          /\ newest' = [newest EXCEPT ![k] = Max(@, grant[c])]
    /\ stage' = [stage EXCEPT ![c] = "txn"]
    /\ done' = [done EXCEPT ![c] = FALSE]
    /\ UNCHANGED <<redisVars, gwVars, genSeq, pgReplid, minGen, paused, key,
                   conn, seq, grant, lastCommit, failovers, crashes>>

\* Redis does not name this ClientID as the holder: fence.enter registers
\* no epoch for the key and the trigger decides by NoEpochRule.
EnterNoEpoch(c) ==
    /\ Ready(c) /\ stage[c] = "locked"
    /\ EnterEpoch(conn[c], c, key[c]) = NoEpoch
    /\ stage' = [stage EXCEPT ![c] = "txn"]
    /\ done' = [done EXCEPT ![c] = FALSE]
    /\ UNCHANGED <<redisVars, gwVars, pgVars, paused, key, conn, txnEp, seq,
                   grant, newest, lastCommit, failovers, crashes>>

\* The FOR SHARE read of contract 4.7 is modelled as an exclusive lock:
\* writers without epoch of two ClientIDs both pass only while no owner is
\* named, that is, before any owner has accessed the data.
Write(c) ==
    /\ Ready(c) /\ stage[c] = "txn"
    /\ LET k == key[c] IN
       IF txnEp[c] # NoEpoch
       THEN Accept(txnEp[c], c, k) /\ UNCHANGED rowLock
       ELSE IF NoEpochRule = "pass"
       THEN UNCHANGED rowLock
       ELSE /\ rowLock[k] = None /\ NoOtherOwner(c, k)
            /\ rowLock' = [rowLock EXCEPT ![k] = c]
    /\ stage' = [stage EXCEPT ![c] = "wrote"]
    /\ UNCHANGED <<redisVars, gwVars, genSeq, pgReplid, minGen, fenceState,
                   undo, paused, key, conn, txnEp, ghostVars>>

\* The trigger raises an error and the transaction is rolled back.
RejectWrite(c) ==
    /\ Ready(c) /\ stage[c] = "txn"
    /\ LET k == key[c] IN
       IF txnEp[c] # NoEpoch
       THEN ~Accept(txnEp[c], c, k)
       ELSE NoEpochRule = "owner" /\ rowLock[k] = None /\ ~NoOtherOwner(c, k)
    /\ RollBack({c})
    /\ UNCHANGED <<redisVars, gwVars, genSeq, pgReplid, minGen, paused, key,
                   conn, seq, grant, lastCommit, done, failovers, crashes>>

Unlocked(c, f) == [k \in Keys |-> IF rowLock[k] = c THEN None ELSE f[k]]

Commit(c) ==
    /\ Ready(c) /\ stage[c] = "wrote"
    /\ rowLock' = Unlocked(c, rowLock)
    /\ undo' = Unlocked(c, undo)
    /\ lastCommit' = [grant |-> grant[c], newest |-> newest[key[c]]]
    /\ stage' = [stage EXCEPT ![c] = "locked"]
    /\ txnEp' = [txnEp EXCEPT ![c] = NoEpoch]
    /\ done' = [done EXCEPT ![c] = TRUE]
    /\ UNCHANGED <<redisVars, gwVars, genSeq, pgReplid, minGen, fenceState,
                   paused, key, conn, seq, grant, newest, failovers, crashes>>

\* The gateway is down and the service writes to PostgreSQL directly. With
\* FR-13 the trigger rejects it (missing_via), so there is no such step.
Bypass(c) ==
    /\ ~EnforceVia
    /\ ~paused[c] /\ ~up[conn[c]] /\ stage[c] = "locked"
    /\ rowLock[key[c]] = None
    /\ lastCommit' = [grant |-> grant[c], newest |-> newest[key[c]]]
    /\ UNCHANGED <<redisVars, gwVars, pgVars, clientVars, seq, grant, newest,
                   done, failovers, crashes>>

\* Between transactions; in sidecar mode only when the own gateway is down.
Reconnect(c) ==
    /\ ~up[conn[c]] \/ ~StickyGateway
    /\ stage[c] \in {"idle", "locked"}
    /\ \E g \in Gateways \ {conn[c]} : up[g] /\ conn' = [conn EXCEPT ![c] = g]
    /\ UNCHANGED <<redisVars, gwVars, pgVars, stage, paused, key, txnEp,
                   ghostVars>>

Pause(c) ==
    /\ ~paused[c] /\ stage[c] # "idle"
    /\ paused' = [paused EXCEPT ![c] = TRUE]
    /\ UNCHANGED <<redisVars, gwVars, pgVars, stage, key, conn, txnEp,
                   ghostVars>>

Resume(c) ==
    /\ paused[c]
    /\ paused' = [paused EXCEPT ![c] = FALSE]
    /\ UNCHANGED <<redisVars, gwVars, pgVars, stage, key, conn, txnEp,
                   ghostVars>>

-----------------------------------------------------------------------------
(* Environment *)

\* The TTL runs out while the owner sleeps or after it stopped using the key.
Stale(s, k) ==
    LET o == s.owner[k] IN o # None /\ (paused[o] \/ key[o] # k)

ExpireOn(s, k) == [s EXCEPT !.owner[k] = None]

Expire(k) ==
    /\ Stale(master, k)
    /\ master' = ExpireOn(master, k)
    /\ UNCHANGED <<replica, zombie, replid, gwVars, pgVars, clientVars,
                   ghostVars>>

ExpireZombie(k) ==
    /\ zombie # None /\ Stale(zombie, k)
    /\ zombie' = ExpireOn(zombie, k)
    /\ UNCHANGED <<master, replica, replid, gwVars, pgVars, clientVars,
                   ghostVars>>

Replicate ==
    /\ replica # master
    /\ replica' = master
    /\ UNCHANGED <<master, zombie, replid, gwVars, pgVars, clientVars,
                   ghostVars>>

\* The replica is promoted and whatever it had not received is lost.
Failover ==
    /\ failovers < MaxFailovers
    /\ master' = replica
    /\ zombie' = IF DetectBeforeAcquire THEN master ELSE None
    /\ replid' = replid + 1
    /\ failovers' = failovers + 1
    /\ UNCHANGED <<replica, gwVars, pgVars, clientVars, seq, grant, newest,
                   lastCommit, done, crashes>>

\* INFO replication or +switch-master shows a new master_replid.
DetectFailover(g) ==
    /\ up[g] /\ gwReplid[g] # replid
    /\ ConfirmReplid(g)
    /\ UNCHANGED <<redisVars, up, cache, fenceState, rowLock, undo,
                   clientVars, ghostVars>>

\* Sessions of the gateway break and their transactions roll back.
Crash(g) ==
    /\ up[g] /\ crashes < MaxCrashes
    /\ up' = [up EXCEPT ![g] = FALSE]
    /\ cache' = [cache EXCEPT ![g] = EmptyCache]
    /\ RollBack({c \in Clients : conn[c] = g})
    /\ crashes' = crashes + 1
    /\ UNCHANGED <<redisVars, gwReplid, gwGen, genSeq, pgReplid, minGen,
                   paused, key, conn, seq, grant, lastCommit, done,
                   failovers>>

Restart(g) ==
    /\ ~up[g]
    /\ up' = [up EXCEPT ![g] = TRUE]
    /\ ConfirmReplid(g)
    /\ UNCHANGED <<redisVars, cache, fenceState, rowLock, undo, clientVars,
                   ghostVars>>

-----------------------------------------------------------------------------
Next ==
    \/ \E c \in Clients :
          \/ \E k \in Keys : Acquire(c, k)
          \/ Release(c) \/ Enter(c) \/ EnterNoEpoch(c)
          \/ Write(c) \/ RejectWrite(c) \/ Commit(c)
          \/ Bypass(c) \/ Reconnect(c) \/ Pause(c) \/ Resume(c)
    \/ \E k \in Keys : Expire(k) \/ ExpireZombie(k)
    \/ Replicate \/ Failover
    \/ \E g \in Gateways : DetectFailover(g) \/ Crash(g) \/ Restart(g)

Spec == Init /\ [][Next]_vars

\* Pauses, expiry, failover and crashes stay unconstrained.
Fairness ==
    /\ \A c \in Clients :
          /\ WF_vars(Resume(c)) /\ WF_vars(Reconnect(c))
          /\ SF_vars(Enter(c)) /\ SF_vars(Write(c)) /\ SF_vars(Commit(c))
    /\ \A g \in Gateways : WF_vars(Restart(g))

LiveSpec == Spec /\ Fairness

-----------------------------------------------------------------------------
(* Properties *)

\* NFR-02: once a newer owner has accessed the data, no write of an older
\* owner commits. Grant numbers are the real order of grants, so the check
\* does not trust the epochs it is meant to test.
NoStaleWrite ==
    lastCommit = None \/ lastCommit.grant >= lastCommit.newest

\* Until commit the row is locked by its transaction, so only the
\* committed epoch counts.
CommittedEp(k) == IF undo[k] = None THEN fenceState[k].ep ELSE undo[k].row.ep

EpochMonotonic ==
    [][\A k \in Keys : ~Less(CommittedEp(k)', CommittedEp(k))]_pgVars

\* Checked without failover: after it the owners of old generation epochs
\* get 40001 until they take the lock again.
LockLost(c) == stage[c] = "idle" \/ master.owner[key[c]] # c

OwnerCommits ==
    \A c \in Clients : (stage[c] = "txn") ~> (done[c] \/ LockLost(c))

\* A pause timed before every chance to take the row lock starves a thread,
\* so liveness is checked for behaviours in which pauses stop.
PausesStop == <>[][\A c \in Clients : ~Pause(c)]_vars

OwnerCommitsIfPausesStop == PausesStop => OwnerCommits

Symmetry == Permutations(Clients) \cup Permutations(Gateways)

=============================================================================
