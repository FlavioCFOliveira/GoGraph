# Keys of nodes that Cypher creates

Design for rmp #4246 (sprint 388). **Status: implemented.**

**In short.** A node that Cypher creates has no stored key. When somebody asks for its key, the store builds one from its own
identity, the id of the node and the epoch of the node record. The layout on disk does not change, and older stores open as
they are.

## Why

Every node that `CREATE` or `MERGE` made got a hidden key `__cx_<hex>`, stored in the trees `ID_BY_KEY` and `KEY_BY_ID`. No Cypher
statement needs it. Creating a node with one label and one property took 5.15 us and 1,574 bytes of log with the key, and
2.99 us and 1,037 bytes without. Delete, purge, checkpoint, recovery, the files and the page cache paid too.

The key has users outside Cypher: the `lpg` calls by key, `store/txn`, `ReadView.Nodes` and `Neighbours`, and the exporters. So the node
must have one; it need not be stored.

## The key

```
__cx_n<store>_<id>_<epoch>        44 characters
```

`store` is the store id of the file headers in 16 digits, `id` the node id in 14, `epoch` the epoch of the node record (format §7.5) in 6.
All digits are lower-case hexadecimal, and no other spelling counts. Code: `internal/synthkey`, `store/record/derivedkeys.go`.

* **It is only for string keys.** In a graph with keys of another type, `paged.Tx.CreateNode` makes nodes without a key, as before.
* **Only a node without a stored key has one.** A node with a stored key is not found by the key that would be derived for it.
* **It is constant** as long as the node lives. An open, a recovery, a checkpoint and a backup keep the store id, the ids and the epochs.

## What it guarantees

**One key is never given to two nodes.** Each new life of an id takes the next epoch, and purge keeps the epoch in the free slot. The
epoch has 24 bits, so it would begin again after 16,777,215 lives of one id. Purge therefore does not free a node id whose epochs are used up.
The slot of 128 bytes is lost; no reader and no check misses it. Before this change such an id was used again. A minted key had
a counter of 64 bits, so without this rule the derived key would guarantee less.

**An old key is never a derived one.** After `__cx_`, a minted key has a hexadecimal digit or `merge_`, and a derived key has `n`.

**A stored key never equals the derived key of a live node.** The store id is a random number of 64 bits, so a derived key of another store is
just a string here, and is stored as one. A key with the id of this store can still come from outside: from a program, or from a file that was
exported from this store, from a backup of it, or from a copy of it. Two rules cover it:

1. `UserKeys.Intern` looks at the node first. When the node lives for the writer, it is the result, and nothing is stored. When another transaction
   is creating or deleting it, the writer conflicts, as with a stored key. Otherwise the key is stored for a new node.
2. The creation of a node without a stored key passes over an id whose new key would be a stored one.

The rules can run against one another in two transactions. The writer of the key raises a flag in memory, writes the entry and then looks at the node
again. The creator writes the node and then looks at the flag, and at the entry when it is raised. One of the two always sees the other, and its
transaction ends with a conflict that a new attempt cures. In a store without such keys the creator reads the flag and nothing else. The first
creation after an open sets it, by one search in `ID_BY_KEY`.

## Looking up a derived key

`UserKeys.Resolve` searches the stored keys first. When it finds none and the key has the form and the store id, it

1. reads the slot of the node id. It must be in use and have the epoch of the key;
2. reads `KEY_BY_ID`. The node must have no entry;
3. resolves the version of the node for the snapshot of the reader.

So a stale key finds nothing: the epoch of a later node differs, and a deleted node is not visible. A reader whose snapshot is older than the delete
still finds the node, because purge waits for that reader. The key of a dead node can be given to a new node with `AddNode` or an import, as the key of any
deleted node can. The older reader still finds the old one under it, and later readers the new one.

`UserKeys.KeyOf` reads `KEY_BY_ID`, and the epoch when there is no entry.

## What each part does

| Part | With a node without a stored key |
|---|---|
| `ReadView.Nodes`, `Neighbours`, `query` `Collect`, the `lpg` calls by key, `store/txn` | the derived key names it, in both directions. Before, a node of `paged.Tx.CreateNode` was left out |
| Deleting it and adding its key again | gives a new node with a new id and a stored key. A stored key gives the old id until purge has run, and a new one after it |
| Export | writes the derived key. `ErrUnkeyedNode` remains for a node that has none |
| Import into another store | stores the key. The graph is equal to the exported one |
| Import into the store of the export, or a copy of it | `ErrGeneratedKey` when a node of the file lives there, as before; else as into another store |
| Constraints | an error names the node by the derived key |
| Purge | removes the node record only. There is no key to remove, so it writes no record for one |
| Recovery | nothing: the epoch is part of the node record, and its redo and undo restore it |
| Backup, copy | the same store id, so the same keys. A copy that goes its own way can give a new node the key that the original gives another one, as with the counter before |
| Consistency check | accepts a live node without entries, as before. It reports a stored key that is the derived key of a live node |

## Older stores and older versions

* **A store with `__cx_` keys** opens without a conversion. Its keys stay, and resolve and export as before. Nodes that Cypher creates from now on have derived keys. Nodes without a
  stored key that are in it already get derived keys too.
* **The format version stays 2.0.** A node without a stored key was always a valid record: `paged.Tx.CreateNode` writes them, and the consistency check accepts them. The version before this change opens a new
  store, and its Cypher works. It does not know derived keys: its `lpg` views leave such nodes out, and its exporters stop with `ErrUnkeyedNode`. It also frees an id with a used-up
  epoch. A store that such a version has written to keeps every guarantee but one: a derived key can come back after 16,777,215 lives of one id.
* **Meta slot 6** (`synthKeyHighWater`), `record.SynthKeyCounter`, `lpg.KeySequence`, `paged.Tx.NextSynthKeyValue` and `cypher/exec.SynthKeyMinter` stay, and the Cypher engine uses none of
  them any more. The slot belongs to the format, and `lpg.KeySequence` to the API of v0.19.0. No release had the other three; to remove them is a decision of its own.

## Options rejected

| Option | Why not |
|---|---|
| `__cx_<id>_<epoch>` without the store id | the export of one store would hold the derived keys of another. Every import would meet them |
| Refuse every key with the id of this store that names no live node | the export of a store could not be imported again after its nodes were deleted, or into an empty copy of the store |
| Refuse only keys of lives to come | the same for an empty copy, such as a store that is kept as a template |
| A creation time or a random number in the node record | changes the layout |
| Search `ID_BY_KEY` at every creation | is half of the work that this change removes |
| Let the epoch wrap | one key would name two nodes, one after the other |
