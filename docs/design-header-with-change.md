# Design: log the transaction header with the first change

Answers rmp #4252. The TXHDR of a transaction is appended and logged together with its first undo record.
**No record type, no field and no format revision is new.**

## Problem

A transaction that sets one property logged three records: TX_BEGIN with the TXHDR, WRITE, and COMMIT. TX_BEGIN and WRITE
append to the same undo page one after the other, each with its own latch, checks, encoding and CRC.

| One property set, durable store | before | after |
|---|---:|---:|
| log records | 3 | 2 |
| log bytes, purge included | 564 | 460 |
| of these for the TXHDR | 155 | 51 |

## The rule

* `undo.Store.Begin` takes the stream and logs nothing. The first undo record reserves room for the TXHDR on its own page,
  and its block of the undo page has two `APPEND` ops: the TXHDR, then the undo record.
* **An undo record that lies directly behind the TXHDR of its transaction begins the transaction.** Recovery reads this from
  the ops, or from the image of the page when the record carries one (`store/recovery`, `beginsTx`). It notes the
  begin and then the undo record, so a transaction is known before its first undo record, as before.
* In an image the bytes before the undo record are the end of the record before it, which can be the before-image of an UPDATE
  with any bytes of a user. The trailer decides: the record before is a TXHDR only if its size is 48 bytes and its first byte is that kind.
* The first record can be a WRITE, or a SYS record that writes a chain page: any that appends undo.
* `undo.Tx.LogHeader` still logs a TX_BEGIN record, for a transaction that commits without an undo record. That is one that only made
  tokens. The commit calls it before it takes its timestamp.
* A transaction that ends before its first undo record has no TXHDR, and no END record (`RollbackPool.endUnbegun`). What it may leave in the log is the
  `UNDO_PAGE_INIT` of a page it linked for a record that it did not write; the next transaction of the stream uses the page. Its commit-status entry is removed at once, as purge would find it only by the TXHDR (rmp #3973).

## Logs of both forms

* **An older log replays.** TX_BEGIN has kept its meaning. Under an image of the undo page nothing tells whether the TXHDR came with this
  record or just before it; recovery then begins the transaction a second time, before its first undo record is noted, which
  changes nothing.
* **Every released build refuses the store** by bit 0 of `incompat` ([storage format § 3.4](storage-format-v1.md), rmp #4247), which none of
  them knows. Development builds from `8b4b8d8c` up to this change know the bit and open the store; a log tail in
  the new form is damage to them, and they refuse it. None of these was released, so the bit is shared.
* **The bit is durable before the first record of the new form.** The open of a store without it publishes the control file, with its fsync and that of
  the directory, before the log accepts a record (`wal.OpenCtx`). The first open of a copy keeps the old control file until its checkpoint at the end of
  recovery, which it always runs. Until then only recovery logs: system records, and the checkpoint. The rollback of unfinished transactions, purge, and the writes of
  the host start after that (`Components.Start`); and a rollback logs CLR and END records, which have not changed.

## Rejected

* **A flag in the main data of WRITE.** The reserved word could carry it, but SYS has no such word, and the position of the record says the
  same.
* **A new record type.** It needs all the rules of WRITE and of SYS a second time.
* **The TXHDR with the COMMIT record.** A crash before the commit would leave undo records that no TXHDR leads to; recovery and rollback
  walk back to it.

Tests: `store/recovery/header_with_change_4252_internal_test.go` compares both forms over random histories; the crash
tests of `store/recovery` cut the log after every record. `graph/lpg/paged/feature_flag_4252_test.go` cuts the power before each change of the disk during the first open of an older store,
and `false_begin_4252_test.go` puts a forged TXHDR into a value.
