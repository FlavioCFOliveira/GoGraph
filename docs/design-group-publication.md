# Design: publish the commits of one fsync together

Answers rmp #4250. Commits that share an fsync are published by the leader of the round. The rules of
[the isolation contract](isolation-design.md) (§4, §11.1) do not change: durable before visible, visible
before acknowledged, a frontier without gaps.

## Problem

`SyncGroup` already shares the fsync. After it, each commit did the rest for itself: its owner woke, entered the
commit in the commit-status table and the count store, moved the frontier by one, and slept again when a lower
commit of the same round had not come so far. Measured with 8 writers that set one property each
(1 commit = 1 transaction, store on a RAM drive with real fsyncs):

| For each commit | one by one | by the leader |
|---|---:|---:|
| sleeps in the wait for the fsync | 0.93 | 0.99 |
| sleeps in the wait for lower commits | 0.43 | 0 |
| commits published out of order | 0.44 | 0 |

## The round

1. The leader writes the log and calls fsync, as before (`store/wal`, `pagedLog.leadLocked`).
2. It releases the write lock of the log and takes from the wait list every commit that the fsync covered
   (`pagedLog.endRound`, `takeMembers`).
3. It calls `GroupMember.PublishGroup` with them and its own (`graph/lpg/paged/groupcommit.go`): in the order of the
   timestamps, `CommitStatus.Commit`, `Clock.NoteTopologyCommit` for one that
   changes the topology, and `Counts.Apply` for each; then `Clock.PublishGroup`, which moves
   the frontier with one compare-and-swap for each run of timestamps without a gap.
4. It wakes the followers, and then the next leader.

A follower wakes with its commit published. It gives back its undo stream, wakes the writers that wait for it, and
returns. `Clock.AwaitVisible` is still called for every commit and costs one load when the commit is visible.

**The next leader is woken last.** To wake it before step 3 starts the next fsync some microseconds earlier, but the
followers then come too late for it: creations of nodes needed 0.246 fsyncs for a commit in place of 0.231,
and 4 % fewer were committed in a second. A committer that is running may lead without being woken.

## What a commit does itself

| Case | Why |
|---|---|
| It is alone in its round, or an fsync covered it before it began to wait | there is nobody to publish for |
| It changes the schema | it changes the registries of its transaction just before the publication |
| It changes more than 64 counters | the followers and the next leader would wait while the leader enters up to 524,288 count deltas |
| The graph is in memory | there is no fsync and no round. 8 writers sleep 0.015 times for a commit |
| A test hook sits between the fsync and the publication | the hook runs on the goroutine of the owner |

A lower commit can be in a later round: a commit takes its timestamp just before its place in the log. The higher ones are
then finished and not visible, and their owners wait for the frontier as before.

## Failures

The state of a member says how far its publication has come, and its owner finishes it from there
(`Tx.publishCommit`). A member is written by the leader while its owner sleeps, and by nobody else.

| Event | What happens |
|---|---|
| The fsync fails | no publication; every waiter gets the error, abandons its timestamp and stops the store |
| The commit-status table refuses one commit | the leader leaves it out. Its owner abandons the timestamp and stops the store with `ErrCommitted`. The others are published and acknowledged |
| The leader panics in the publication | the panic goes to the caller of the leader. The followers are woken all the same. One that was not reached publishes itself; one that was half entered stops the store, as a panic inside its own publication does |
| The process dies | every record of the round is durable; recovery decides from the log alone |

## The newest commit

A bookmark names the newest commit that its holder may have seen. Each commit raised two words for that, which all
writers share. The frontier tells it: a timestamp that has finished is a commit, unless it was abandoned or was made by
the end of a rollback (`Clock.Tick`). Those are noted before they finish (`graph/mvcc/voids.go`), and
`Clock.NewestCommit` passes over them. A commit writes nothing for it.

## The wait for lower commits in memory

An in-memory graph has no rounds, and 0.19 of the commits of 8 writers are published before a lower one. Their owners took a place in the
wait list, whose mutex the publications take too, and nearly all found the frontier at their commit as soon as they stood there. So
`Clock.AwaitFinishing` first looks at the frontier up to 500 times, for less than a microsecond, and only then waits.

| 8 writers, 8 rounds in turns | without | with | p |
|---|---:|---:|---:|
| property set, per second | 1.60 M | 1.67 M | < 0.001 |
| property set, p99 | 16.4 us | 11.2 us | < 0.001 |
| property set, CPU | 5.25 us | 5.17 us | 0.019 |
| node with label and property, CPU | 12.93 us | 13.09 us | 0.037 |

* **Only where the lower commits are finishing.** In memory a commit waits for no device between its timestamp and its publication. A store on a disk uses
  `Clock.AwaitVisible`, which does not look first: the lower commit may be in a later fsync.
* **Not with one processor**: the commit it waits for could not run meanwhile.
* One writer never comes there, since its commit is visible at the first look.

## Rejected

* **The write lock of the log is handed to the next leader.** It saves the second sleep of a leader that another
  committer overtakes, but a caller that waits for the lock itself (a very large COMMIT, `Close`) could wait for ever.
* **One timestamp for a group.** Each commit has a timestamp of its own in its record.
* **The leader ends the transactions of the others.** What follows the publication needs the undo handle, the wait
  table and the counters of each owner, and holds up nobody else.

Tests: `graph/mvcc/publish_group_4250_test.go`, `graph/mvcc/voids_4250_test.go`,
`store/wal/group_publish_4250_test.go`, `graph/lpg/paged/group_publish_4250_test.go`.
