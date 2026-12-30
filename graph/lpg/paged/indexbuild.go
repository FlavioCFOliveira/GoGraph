package paged

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/commitfate"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/waitstate"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// indexbuild.go — online index builds and constraint validation of the paged
// engine (sprint 382 task 3444; docs/storage-format-v1.md §12.3, §12.6,
// §15.6; decisions D9a, D10a, D17a, D25).
//
// # Property index ([Graph.CreateIndex], [Graph.PopulateIndex])
//
//  1. DDL transaction: the definition is created POPULATING with its backing
//     tree (Tx.CreateSchema: tree id allocated and named by the SCHEMA
//     version, then the empty tree created). Nothing registers it, so no
//     writer touches the tree.
//  1a. The index joins the graph's building set: from then on every writer
//     that replaces or removes a value it covers writes that version with
//     undo.FlagPurgeAction ([Tx.keyIndexed]), without inserting any entry.
//     A fence transaction (POPULATING → POPULATING) commits at F, and the
//     build waits until no snapshot older than F is registered: every
//     writer that decided its purge flag without the building set has
//     ended.
//  2. Bulk phase: one scan at one pinned snapshot S (see "Scans" below), the
//     entries externally sorted under the shared memory budget (indexsort.go),
//     the tree built bottom-up (btree.Tree.BulkLoad, PostgreSQL REL_18_7
//     nbtsort.c).
//  3. The index is registered as populating (index.Indexes.RegisterPopulating):
//     every writer whose maintenance runs after this maintains it
//     (indexmaint.go), unless the definition was dropped meanwhile; no reader seeks it (store/kernel FindIndex). S stays
//     pinned until the registration returns, then the index leaves the
//     building set.
//  4. A state transaction (POPULATING → POPULATING) commits at ts B; the
//     build waits until no snapshot older than B is registered
//     and all they committed is visible ([Graph.awaitSnapshotsFrom]). Every transaction
//     whose maintenance may have run before step 3 started before B, so it has ended: its
//     writes are rolled back, or committed and visible to any later snapshot.
//  5. Catch-up: a second scan, in bounded id-range transactions, inserts the
//     entry of every value the newest committed state holds; an entry the
//     bulk phase already wrote is not written again (PropIndex.Insert finds
//     it), and one a transaction in flight wrote is looked at again when that
//     transaction has ended ([Graph.addEntries]). This covers every write committed after S that step 3 did not
//     reach; PostgreSQL CREATE INDEX CONCURRENTLY's validation scan is the
//     prior art (insight only). The scan is left out when no commit timestamp but
//     that of step 4 was given out after S: whoever began before B has ended
//     without a commit, whoever began later maintains the index, and what the
//     newest committed state holds is what the bulk phase read (rmp #4019).
//  6. DDL transaction: the definition becomes ONLINE at commit ts O; once it
//     commits the populating mark is cleared and O is recorded
//     (index.Indexes.MarkOnline). Only readers whose snapshot starts at or
//     after O use the index (store/kernel FindIndex): step 5 inserted only the
//     newest committed value, so a version committed during the build and
//     superseded before O may have no entry, yet an older snapshot can see
//     it.
//
// The correctness of the result never depends on step 2: an index already
// registered — a populating index registered at open (Components.Start) or
// by its caller, whose writers maintain it — skips steps 1a–3, because
// BulkLoad must not run beside the tree's writers, and step 5 inserts
// everything; a tree that is not empty makes BulkLoad refuse
// (btree.ErrNotEmpty) and is likewise left to step 5.
//
// # Scans
//
// A build reads the entities that carry its label or relationship type at one
// snapshot, in ascending id order, in one of two ways that give the same
// entities ([Graph.byToken] takes the cheaper one, rmp #3583):
//
//   - through the token index (kernel.LabelScanCursor): the cost follows the
//     number of carriers. An entry of that index is only a candidate, which
//     the cursor rechecks against the version the snapshot sees; the index
//     holds an entry for every carrier at any snapshot in the horizon, because
//     a transaction adds it before it commits and only purge, or the rollback
//     of that transaction, removes it;
//   - through every entity (kernel NodeCursor/RelCursor.Scan, which read
//     through the page cache's BulkRead ring), testing the token of each: the
//     cost follows the size of the store, but each entity is read once.
//
// # Stale entries
//
// An entry the bulk load takes from a version V visible at S is stale once a
// writer T replaced V. T committed after S, so T started after F (step 1a)
// and wrote its version with FlagPurgeAction (a label removal and a delete
// always carry it); and T's purge cannot run before S is released, which is
// after the registration, so it finds the index in the registry and removes
// the entry once no version justifies it. Entries of later versions are
// purged like those of any registered index.
//
// # Constraint ([Graph.CreateConstraint])
//
// A constraint is put in force when its POPULATING definition commits
// (index.Constraints.Add, task 3441: writers running during validation
// already respect it; a UNIQUE backing index is registered populating
// first). After a fence commit that follows that registration, and the wait
// of step 4 for the fence, the pre-existing data is
// validated at the newest committed state: UNIQUE by inserting every value
// through index.Constraints.InsertUnique in bounded id-range transactions
// (a duplicate is a violation; a transaction it waits for is waited out by
// Graph.Update, which then re-runs the batch), NOT NULL and PROPERTY TYPE by
// index.Constraints.CheckEntity. The definition then becomes ONLINE. A
// violation, or any failure, drops the definition: a failed CREATE leaves no
// constraint and no index. When even the drop fails, the next schema statement or
// open drops it (resume.go).
//
// # A DROP during a build
//
// A build holds no transaction while it reads and waits, so another one can drop the
// definition. The DROP waits for a step of the build that is being committed and then
// commits; the build fails at its next step.
//
// # Bounds and blocking
//
// The sort's memory is charged to the store's budget (an overrun fails the
// build with the budget's typed error, wrapped); each catch-up or validation
// transaction covers at most buildBatchIDs ids, which bounds its undo. The
// builds block on page I/O, the budget's admission, the snapshot wait and
// the transactions' waits, all honouring ctx. A build must not be called
// while its caller holds a snapshot or a transaction of the same graph: the
// wait of step 4 would wait for the caller itself (until ctx ends).

// Errors of index builds.
var (
	// ErrInvalidSchemaSpec reports an [IndexSpec] or [ConstraintSpec] the
	// store refuses.
	ErrInvalidSchemaSpec = errors.New("paged: invalid index or constraint specification")
	// ErrNotPopulating reports a [Graph.PopulateIndex] of a definition that
	// is not a POPULATING property index.
	ErrNotPopulating = errors.New("paged: schema definition is not a populating property index")
	// ErrBuildInProgress reports a [Graph.PopulateIndex] of an index whose
	// build another PopulateIndex is running.
	ErrBuildInProgress = errors.New("paged: the index build is already in progress")
)

const (
	// buildBatchIDs bounds the entity ids, or the carriers of the token, one
	// catch-up or validation transaction scans: its undo is at most that many
	// index inserts.
	buildBatchIDs = 1024
	// tokenScanFactor is how many times the carriers of a token must fit in
	// the entities of their kind for a build to read them through the token
	// index: an entity costs up to about twice as much there, where it is read
	// for the recheck and again for its properties.
	tokenScanFactor = 2
	// maxAside bounds the entities a build puts aside before it waits for their writers,
	// give or take one batch: 512 KiB of ids.
	maxAside = 1 << 16
	// buildCheckEvery is the scan stride between two ctx checks.
	buildCheckEvery = 1024
	// buildAdmissionWait bounds the wait for the build's memory admission.
	buildAdmissionWait = 5 * time.Second
	// snapshotWaitFloor and snapshotWaitCeiling bound the back-off of
	// [Graph.awaitSnapshotsFrom].
	snapshotWaitFloor = 50 * time.Microsecond
	// asidePauseFloor and asidePauseCeiling bound the pauses of [Graph.settleAside].
	asidePauseFloor     = time.Millisecond
	asidePauseCeiling   = 100 * time.Millisecond
	snapshotWaitCeiling = 10 * time.Millisecond
)

// IndexSpec describes an index to create: a property index (Token and
// PropKey set; one ordered tree serves every kind, D10a) or a lookup index
// (Token and PropKey empty: the token indexes, always maintained, serve it).
// It is a plain value.
type IndexSpec struct {
	// Name is the index name.
	Name string
	// Token is the label (nodes) or relationship type (relationships).
	Token string
	// PropKey is the indexed property key.
	PropKey string
	// Entity is the entity kind.
	Entity record.SchemaEntity
	// Kind is the index kind, numbered as cypher.IndexKind (§12.3 subKind:
	// 1 hash, 2 btree, 3 relationship hash, 4 relationship btree,
	// 5 relationship lookup, 6 BSI).
	Kind uint8
	// BeforeOnline: see [ConstraintSpec].
	BeforeOnline func(context.Context) (undo func(), err error)
}

// ConstraintSpec describes a constraint to create. It is a plain value.
type ConstraintSpec struct {
	// Name is the constraint name.
	Name string
	// Token is the label (nodes) or relationship type (relationships).
	Token string
	// PropKey is the constrained property key.
	PropKey string
	// TypeText is the declared type of a PROPERTY TYPE constraint.
	TypeText string
	// Entity is the entity kind.
	Entity record.SchemaEntity
	// Kind is the constraint kind.
	Kind index.ConstraintKind
	// BeforeOnline, when it is not nil, runs in the transaction that makes the definition ONLINE,
	// before it commits. Its error refuses the CREATE, which then leaves nothing. It runs again when
	// that transaction does, with the write-admission slot held, and must begin no transaction. The
	// undo it returned last, unless nil, runs when the transaction fails, before the definition is
	// dropped, which needs a slot again.
	//
	// It is for a caller that needs something of its own to go with the definition: once ONLINE a
	// definition is seen by others, and to take it back then would make their answers untrue.
	BeforeOnline func(context.Context) (undo func(), err error)
}

// CreateIndex creates the index spec describes and returns its schema id once
// it is ONLINE. A name that an index has already is refused with a [*SchemaExistsError]. A property index is built online (see the file comment):
// concurrent writers run throughout and maintain it; the DDL transactions
// and the catch-up transactions are bounded write transactions of
// [Graph.Update]. A lookup index is ONLINE at once. Tokens spec names are
// created when new (D22).
//
// On any failure — ctx, the budget, I/O, the store — the definition is
// dropped (a failed CREATE leaves nothing) and the error returned, joined
// with the drop's error when that fails too. A store-level failure — a
// poisoned WAL, a stopped page cache or undo store — fail-stops the store and
// is returned wrapping pagefile.ErrStoreUnavailable, as by a transaction
// (rmp #3743). It must not be called while the caller holds a snapshot or a
// transaction of g.
func (g *Graph[N, W]) CreateIndex(ctx context.Context, spec IndexSpec) (_ uint32, err error) {
	defer func() { err = g.stopIfFatal(err) }() // token creation, the bulk build and its registration run outside a Tx operation
	made, ended := uint32(0), false
	defer func() {
		if !ended && made != 0 { // a panic, or runtime.Goexit, of code of the host
			g.leaveToDrop(made)
		}
	}()
	id, err := g.createIndex(ctx, spec, &made)
	ended = true
	return id, err
}

// createIndex is [Graph.CreateIndex]. It sets made to the id of the definition as soon as it has one.
func (g *Graph[N, W]) createIndex(ctx context.Context, spec IndexSpec, made *uint32) (uint32, error) {
	g.dropLeftovers(ctx)
	def, err := g.indexDef(ctx, &spec)
	if err != nil {
		return 0, err
	}
	id, err := g.define(ctx, &def, made, spec.BeforeOnline)
	if err != nil {
		return 0, err
	}
	if def.State == record.SchemaOnline {
		return id, nil
	}
	if err := g.populateIndex(ctx, id, spec.BeforeOnline); err != nil {
		return 0, g.endFailedBuild(ctx, id, spec.Name, err)
	}
	return id, nil
}

// indexDef validates spec and returns its POPULATING (property index) or
// ONLINE (lookup index) definition, creating its tokens.
func (g *Graph[N, W]) indexDef(ctx context.Context, spec *IndexSpec) (record.SchemaDef, error) {
	def := record.SchemaDef{Name: spec.Name, Kind: record.SchemaIndex, Entity: spec.Entity, SubKind: spec.Kind, PropKeyID: record.NoPropKey}
	switch {
	case spec.Entity != record.SchemaNodes && spec.Entity != record.SchemaRelationships:
		return def, fmt.Errorf("%w: entity %d", ErrInvalidSchemaSpec, spec.Entity)
	case spec.Name == "":
		return def, fmt.Errorf("%w: an index needs a name", ErrInvalidSchemaSpec)
	case (spec.Token == "") != (spec.PropKey == "") && spec.PropKey != "":
		return def, fmt.Errorf("%w: a property index needs its label or relationship type", ErrInvalidSchemaSpec)
	}
	if err := g.schemaTokens(ctx, &def, spec.Token, spec.PropKey); err != nil {
		return def, err
	}
	def.State = record.SchemaOnline
	if def.PropKeyID != record.NoPropKey {
		def.State = record.SchemaPopulating
	}
	// The store's own checks (kind range, text bounds) run in CreateSchema.
	return def, nil
}

// schemaTokens sets def's scoping token and property key from their names,
// creating tokens when new (D22: never undone).
func (g *Graph[N, W]) schemaTokens(ctx context.Context, def *record.SchemaDef, token, propKey string) error {
	ts := g.c.Tokens
	if token != "" {
		kind := record.TokenLabel
		if def.Entity == record.SchemaRelationships {
			kind = record.TokenRelType
		}
		id, err := ts.Create(ctx, kind, token)
		if err != nil {
			return err
		}
		def.TokenID = id
	}
	if propKey != "" {
		id, err := ts.Create(ctx, record.TokenPropKey, propKey)
		if err != nil {
			return err
		}
		def.PropKeyID = id
	}
	return nil
}

// PopulateIndex builds the POPULATING property index schema id and makes it
// ONLINE (steps 1a–6 of the file comment). [Graph.CreateIndex] runs it, and
// a caller may run it for a POPULATING index it created itself
// ([Tx.CreateSchema]) in the same open; an open drops every POPULATING
// definition it finds instead of rebuilding it (resume.go). It fails with
// ErrNotPopulating for any other definition, with ErrBuildInProgress while another PopulateIndex of the same index runs,
// and with the errors of the scan, the sort, the budget, the tree and the
// transactions; the definition then stays POPULATING (unused by readers) for
// the caller to drop. A store-level failure fail-stops the
// store, as in [Graph.CreateIndex].
//
// After an error drop the definition and create it again, as [Graph.CreateIndex] does: a batch of
// the failed call may still be rolled back in the background, and it would remove entries that
// a second call on the same definition adds.
func (g *Graph[N, W]) PopulateIndex(ctx context.Context, id uint32) error {
	return g.populateIndex(ctx, id, nil)
}

// populateIndex is [Graph.PopulateIndex] with the BeforeOnline of the spec.
func (g *Graph[N, W]) populateIndex(ctx context.Context, id uint32, before func(context.Context) (func(), error)) (err error) {
	defer func() { err = g.stopIfFatal(err) }() // the bulk build and its registration run outside a Tx operation
	c := g.c
	def, ok, err := c.Schema.Committed(ctx, id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: %w", ErrNotPopulating, errDropped(id))
	}
	pd, hasTree := treeDefOf(&def)
	if def.Kind != record.SchemaIndex || def.State != record.SchemaPopulating || !hasTree {
		return fmt.Errorf("%w: schema id %d", ErrNotPopulating, id)
	}
	p, registered := c.Indexes.Property(pd.TreeID)
	var from uint64 // the snapshot the tree was loaded at, when loaded
	loaded := false
	switch {
	case !registered:
		if p, from, loaded, err = g.buildAndRegister(ctx, id, pd); err != nil {
			return err
		}
	case p.Def() != pd:
		// A tree id is used again once its tree is released, so the id alone does not say
		// that the registered index is this one (rmp #4040).
		return fmt.Errorf("%w: tree %d is registered as %+v, definition %d is %+v", index.ErrInvalidConfig, pd.TreeID, p.Def(), id, pd)
	}
	ts, err := g.UpdateTS(ctx, func(tx *Tx[N, W]) error {
		return tx.SetSchemaState(ctx, id, record.SchemaPopulating)
	})
	if err != nil {
		return err
	}
	if err := g.awaitSnapshotsFrom(ctx, ts); err != nil {
		return err
	}
	// Every commit takes the next timestamp. When the state transaction took the first one after
	// the snapshot, and still nobody has taken another, nothing was committed that the bulk
	// phase did not read (step 5).
	if !loaded || ts != from+1 || c.Clock.Allocated() != ts {
		if err := g.addEntries(ctx, id, pd, p); err != nil {
			return err
		}
	}
	return g.putOnline(ctx, id, before)
}

// buildAndRegister runs steps 1a–3 of the file comment for the unregistered
// index pd of definition id and returns the registered, populating index, and the timestamp of
// the snapshot its tree was loaded at; loaded is false when the bulk phase left the tree to the
// catch-up.
func (g *Graph[N, W]) buildAndRegister(ctx context.Context, id uint32, pd index.PropDef) (p *index.PropIndex, from uint64, loaded bool, err error) {
	if err := g.addBuilding(pd); err != nil {
		return nil, 0, false, fmt.Errorf("%w: schema id %d", err, id)
	}
	defer g.removeBuilding(pd.TreeID)
	// Before the fence, which fails when the definition is dropped already.
	g.enter(id)
	defer g.leave(id)
	fence, err := g.UpdateTS(ctx, func(tx *Tx[N, W]) error {
		return tx.SetSchemaState(ctx, id, record.SchemaPopulating)
	})
	if err != nil {
		return nil, 0, false, err
	}
	if err := g.awaitSnapshotsFrom(ctx, fence); err != nil {
		return nil, 0, false, err
	}
	// S stays pinned until the index is registered: no transaction that
	// committed after S is purged before purge can see the index.
	slot, snap := g.pin()
	defer g.unpin(slot)
	// Nothing held the tree before S: a definition dropped by then has lost it, and its tree
	// id may name the tree of another index already (rmp #4040).
	if !g.isEntering(id) {
		return nil, 0, false, errDropped(id)
	}
	if loaded, err = g.bulkPhase(ctx, pd, snap); err != nil {
		return nil, 0, false, err
	}
	tree, err := g.c.Indexes.OpenTree(ctx, pd)
	if err != nil {
		return nil, 0, false, err
	}
	registered, err := g.register(id, func() (err error) {
		p, err = g.c.Indexes.EnrolPopulating(pd, tree)
		return err
	})
	if err == nil && !registered {
		err = errDropped(id)
	}
	return p, snap.StartTS, loaded, err
}

// addBuilding adds pd to the building set; it fails with ErrBuildInProgress
// when pd's tree is already in it.
func (g *Graph[N, W]) addBuilding(pd index.PropDef) error {
	g.buildMu.Lock()
	defer g.buildMu.Unlock()
	var cur []index.PropDef
	if b := g.building.Load(); b != nil {
		cur = *b
	}
	for _, d := range cur {
		if d.TreeID == pd.TreeID {
			return ErrBuildInProgress
		}
	}
	next := make([]index.PropDef, len(cur), len(cur)+1)
	copy(next, cur)
	next = append(next, pd)
	g.building.Store(&next)
	return nil
}

// removeBuilding removes tree treeID from the building set.
func (g *Graph[N, W]) removeBuilding(treeID uint32) {
	g.buildMu.Lock()
	defer g.buildMu.Unlock()
	b := g.building.Load()
	if b == nil {
		return
	}
	next := make([]index.PropDef, 0, len(*b))
	for _, d := range *b {
		if d.TreeID != treeID {
			next = append(next, d)
		}
	}
	if len(next) == 0 {
		g.building.Store(nil)
		return
	}
	g.building.Store(&next)
}

// bulkPhase fills the empty tree of pd from one scan at snapshot snap, which
// the caller keeps pinned, sorted and bulk-loaded. A tree that is not empty
// is left to the catch-up, and loaded is then false.
func (g *Graph[N, W]) bulkPhase(ctx context.Context, pd index.PropDef, snap mvcc.Snapshot) (loaded bool, err error) {
	c := g.c
	tree, err := c.Directory.Open(ctx, pd.TreeID)
	if err != nil {
		return false, err
	}
	var (
		mem  *memtrack.Local
		pool *memtrack.Pool
	)
	chunk := int64(sortChunkBytes)
	if c.Budget != nil {
		pool = c.Budget.Pool()
		chunk = sortChunk(pool)
		bctx, stmt, berr := pool.Begin(ctx, chunk, buildAdmissionWait, 0)
		if berr != nil {
			return false, fmt.Errorf("paged: index build memory: %w", berr)
		}
		defer stmt.Close()
		ctx = bctx
		mem = new(memtrack.Local)
		mem.Bind(stmt)
		defer mem.Close()
	}
	s := newKeySorter(c.runStore(), mem, pool, int(chunk))
	defer func() {
		if rerr := s.release(); err == nil {
			err = rerr
		}
	}()
	var key []byte
	add := func(id uint64, v value.PropertyValue) error {
		var flags btree.EntryFlags
		var kerr error
		key, flags, kerr = index.AppendEntryKey(key[:0], v, id)
		if kerr != nil {
			return fmt.Errorf("paged: index entry of entity %d: %w", id, kerr)
		}
		return s.add(key, flags)
	}
	byToken, err := g.byToken(ctx, pd)
	if err != nil {
		return false, err
	}
	if byToken {
		_, err = g.scanCarriers(ctx, pd, snap, 0, 0, 0, add)
	} else {
		err = g.scanEntities(ctx, pd, snap, 0, 0, add)
	}
	if err != nil {
		return false, err
	}
	entries, err := s.sorted(ctx)
	if err != nil {
		return false, err
	}
	switch err := tree.BulkLoad(ctx, entries); {
	case errors.Is(err, btree.ErrNotEmpty):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("paged: bulk load index tree %d: %w", pd.TreeID, err)
	}
	return true, nil
}

// sortChunk returns the in-memory chunk an index build admits from pool: what
// the pool can grant now, at most sortChunkBytes and at least
// sortMinChunkBytes. The sort is external, so a smaller chunk only means more
// runs. Admitting a fixed sortChunkBytes instead could never succeed on a
// budget whose fixed reservations (WAL buffer, RAM metadata) leave less than
// that free: memtrack.Pool.Begin clamps a reservation to the pool's limit,
// not to its free bytes (task 3486, FINDING 5585). A tracking-only pool
// (limit 0) admits nothing and keeps the full chunk.
func sortChunk(pool *memtrack.Pool) int64 {
	limit := pool.Limit()
	if limit <= 0 {
		return sortChunkBytes
	}
	return min(max(limit-pool.Used(), sortMinChunkBytes), sortChunkBytes)
}

// byToken reports whether a build reads the entities of pd through the token
// index: when the durable counters give them as at most one in tokenScanFactor
// of the entities of their kind. It is a choice of cost alone, so the counters
// are read at the newest commit, whatever snapshot the scan has, and a counter
// that declines chooses the scan of every entity.
func (g *Graph[N, W]) byToken(ctx context.Context, pd index.PropDef) (bool, error) {
	cc := g.c.Kernel.Counts(mvcc.Snapshot{StartTS: g.c.Clock.ReadTS()}, nil)
	read := func(token uint32) (int64, bool, error) {
		if pd.Entity == index.EntityNode {
			return cc.Nodes(ctx, token)
		}
		return cc.Relationships(ctx, count.AnyLabel, token, count.AnyLabel)
	}
	carriers, exact, err := read(pd.Token)
	if err != nil || !exact {
		return false, err
	}
	all, exact, err := read(count.AnyLabel) // the same word as count.AnyType
	return exact && carriers <= all/tokenScanFactor, err
}

// scanCarriers calls fn as [Graph.scanEntities] does, reading only the entities
// the token index names. It stops after limit carriers of the token (0: no
// limit), with or without the property, and returns the id from which another
// call goes on, or to when no carrier is left.
func (g *Graph[N, W]) scanCarriers(ctx context.Context, pd index.PropDef, s mvcc.Snapshot, from, to uint64, limit int, fn func(id uint64, v value.PropertyValue) error) (next uint64, err error) {
	k := g.c.Kernel
	pc := k.PropertyCursor()
	defer pc.Close()
	lc := k.LabelScanCursor()
	defer lc.Close()
	var read func(id uint64) (bool, error) // positions pc on the properties of id
	if pd.Entity == index.EntityNode {
		nc := k.NodeCursor()
		defer nc.Close()
		lc.InitLabel(ctx, s, pd.Token, from, to)
		read = func(id uint64) (bool, error) {
			ok, err := nc.Single(ctx, s, id)
			if err != nil || !ok {
				return false, err
			}
			return true, nc.Properties(pc)
		}
	} else {
		rc := k.RelCursor()
		defer rc.Close()
		lc.InitRelType(ctx, s, pd.Token, from, to)
		read = func(id uint64) (bool, error) {
			ok, err := rc.Single(ctx, s, id)
			if err != nil || !ok {
				return false, err
			}
			return true, rc.Properties(pc)
		}
	}
	for n := 1; lc.Next(); n++ { // Next checks ctx
		id := lc.ID()
		ok, err := read(id)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, fmt.Errorf("%w: entity %d of the token index is absent at the snapshot that admitted it", record.ErrCorrupt, id)
		}
		if err := visitProperty(pc, pd.PropKey, id, fn); err != nil {
			return 0, err
		}
		if n == limit {
			return id + 1, nil
		}
	}
	return to, lc.Err()
}

// visitProperty calls fn with the value of property key of entity id, whose
// properties pc holds, when it has one.
func visitProperty(pc *kernel.PropertyCursor, key uint32, id uint64, fn func(id uint64, v value.PropertyValue) error) error {
	found, err := pc.Find(key)
	if err != nil || !found {
		return err
	}
	v, err := pc.Value()
	if err != nil {
		return err
	}
	return fn(id, v)
}

// scanEntities calls fn for every entity of pd's kind, with id in
// [from, to) (to = 0: no bound), that carries pd's token and holds pd's
// property at snapshot s, in ascending id order. Nodes and relationships
// are read through the kernel's scan cursors (BulkRead ring).
func (g *Graph[N, W]) scanEntities(ctx context.Context, pd index.PropDef, s mvcc.Snapshot, from, to uint64, fn func(id uint64, v value.PropertyValue) error) error {
	k := g.c.Kernel
	pc := k.PropertyCursor()
	defer pc.Close()
	n := 0
	tick := func() error {
		n++
		if n%buildCheckEvery == 0 {
			return ctx.Err()
		}
		return nil
	}
	if pd.Entity == index.EntityNode {
		nc := k.NodeCursor()
		defer nc.Close()
		nc.Scan(ctx, s, from, to)
		for nc.Next() {
			if err := tick(); err != nil {
				return err
			}
			has, err := nc.HasLabel(pd.Token)
			if err != nil {
				return err
			}
			if !has {
				continue
			}
			if err := nc.Properties(pc); err != nil {
				return err
			}
			if err := visitProperty(pc, pd.PropKey, nc.ID(), fn); err != nil {
				return err
			}
		}
		return nc.Err()
	}
	rc := k.RelCursor()
	defer rc.Close()
	rc.Scan(ctx, s, from, to)
	for rc.Next() {
		if err := tick(); err != nil {
			return err
		}
		if rc.Type() != pd.Token {
			continue
		}
		if err := rc.Properties(pc); err != nil {
			return err
		}
		if err := visitProperty(pc, pd.PropKey, rc.ID(), fn); err != nil {
			return err
		}
	}
	return rc.Err()
}

// addEntries inserts into p, registered for schema definition id, the entry of every value
// of pd the newest committed state holds, up to the id high-water read now (an id allocated
// later belongs to a transaction that maintains p itself): the catch-up of an index and the validation of a UNIQUE
// constraint. The scan runs in bounded write transactions of [Graph.Update], each over at
// most buildBatchIDs ids, or carriers of the token, at its own snapshot; a transaction that
// conflicts runs its range again.
//
// An entry that is there because a transaction in flight wrote the same value is not
// relied on, since the rollback of that transaction removes it (rmp #4035). Its entity is
// put aside, and read again once every transaction of that time has ended
// ([Graph.settleAside]); so are the entities of an attempt that was rolled back
// ([Graph.entryBatch]).
func (g *Graph[N, W]) addEntries(ctx context.Context, id uint32, pd index.PropDef, p *index.PropIndex) error {
	hw := g.c.Kernel.NodeIDHighWater()
	if pd.Entity == index.EntityRel {
		hw = g.c.RelIDs.HighWater()
	}
	byToken, err := g.byToken(ctx, pd)
	if err != nil {
		return err
	}
	mem, release, err := g.asideMemory(ctx)
	if err != nil {
		return err
	}
	defer release()
	var aside []uint64
	for from := uint64(0); from < hw; {
		var next uint64
		if err := g.entryBatch(ctx, id, p, &aside, func(s mvcc.Snapshot, visit entryVisitor) (err error) {
			if byToken {
				next, err = g.scanCarriers(ctx, pd, s, from, hw, buildBatchIDs, visit)
				return err
			}
			next = min(from+buildBatchIDs, hw)
			return g.scanEntities(ctx, pd, s, from, next, visit)
		}); err != nil {
			return err
		}
		from = next
		if err := chargeAside(mem, cap(aside)); err != nil {
			return err
		}
		if len(aside) >= maxAside {
			if aside, err = g.settleAside(ctx, id, pd, p, aside); err != nil {
				return err
			}
		}
	}
	_, err = g.settleAside(ctx, id, pd, p, aside)
	return err
}

// asideMemory returns the account of the entities a build puts aside, and what closes it. It
// reserves nothing: a build without such entities is not held up.
func (g *Graph[N, W]) asideMemory(ctx context.Context) (*memtrack.Local, func(), error) {
	mem := new(memtrack.Local)
	if g.c.Budget == nil {
		return mem, func() {}, nil
	}
	_, stmt, err := g.c.Budget.Pool().Begin(ctx, 0, buildAdmissionWait, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("paged: index build memory: %w", err)
	}
	mem.Bind(stmt)
	return mem, func() { mem.Close(); stmt.Close() }, nil
}

// chargeAside charges mem for a list with room for n ids, and for as much again:
// settleAside makes a second list, of the entities another round is left for.
func chargeAside(mem *memtrack.Local, n int) error {
	need := 2 * 8 * int64(n)
	if need <= mem.Used() {
		return nil
	}
	if err := mem.Grow(need - mem.Used()); err != nil {
		return fmt.Errorf("paged: index build memory: %w", err)
	}
	return nil
}

// entryVisitor receives the value of an entity a build reads.
type entryVisitor = func(id uint64, v value.PropertyValue) error

// entryBatch runs scan in one transaction, inserts the entry of each value it visits into
// p, and appends to aside the entities whose entry is not settled ([Tx.buildEntry]).
//
// Between two batches a build holds no snapshot, so definition id can be dropped, its tree
// released and the tree id given to another index. Each batch therefore begins with a look at
// the registry: p still there means that no drop was published before the snapshot of the
// batch, and that snapshot then keeps purge from the tree until the batch has ended (rmp #4040).
//
// The transaction of a batch may meet a conflict, roll back and run again. The rollback takes away the
// entries it added, also one that a writer has found there meanwhile and relies on; and the next attempt
// may not see that writer yet. So every entity that an attempt visited which did not commit is put aside
// too (rmp #4160).
//
// A rollback that meets an error which passes, such as a cache without a free frame, goes on in the pool
// of the undo store. Until it ends the entries are there, and would be taken for settled: the batch waits
// for it.
func (g *Graph[N, W]) entryBatch(ctx context.Context, id uint32, p *index.PropIndex, aside *[]uint64, scan func(s mvcc.Snapshot, visit entryVisitor) error) error {
	n := len(*aside)
	var (
		visited, undone []uint64 // by this attempt, and by those before it
		writer          uint64   // the txid of this attempt, once it writes
		refused         []uint64 // those of the attempts before it
	)
	err := g.Update(ctx, func(tx *Tx[N, W]) error {
		*aside = (*aside)[:n]
		undone = append(undone, visited...)
		if len(undone) > 2*buildBatchIDs {
			slices.Sort(undone)
			undone = slices.Compact(undone)
		}
		if writer != 0 {
			refused = append(refused, writer)
		}
		visited, writer = visited[:0], 0
		if now, ok := g.c.Indexes.Property(p.Def().TreeID); !ok || now != p {
			return errDropped(id)
		}
		return scan(tx.Snapshot(), func(ent uint64, v value.PropertyValue) error {
			visited = append(visited, ent)
			settled, err := tx.buildEntry(ctx, p, v, ent)
			writer = tx.txid.Load()
			if err == nil && !settled {
				*aside = append(*aside, ent)
			}
			return err
		})
	})
	for _, txid := range refused {
		for err == nil {
			if st, _ := g.c.Status.Resolve(txid); st != mvcc.StatusActive && st != mvcc.StatusAborting {
				break
			}
			err = g.pause(ctx, asidePauseFloor)
		}
	}
	if len(undone) > 0 {
		*aside = append(*aside, undone...)
		slices.Sort((*aside)[n:])
		*aside = append((*aside)[:n], slices.Compact((*aside)[n:])...)
	}
	return err
}

// pause waits for d, or returns the error of ctx or of a store that closes.
func (g *Graph[N, W]) pause(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-g.c.ended:
		return ErrClosed
	case <-time.After(d):
		return nil
	}
}

// settleAside adds the entries of the entities addEntries put aside, and returns aside
// emptied. In each round it commits a fence, waits until every transaction that began
// before it has ended, the writers of the entities among them, and reads the entities at
// the newest committed state. Those another writer holds by then go into the next round;
// writers of other entities do not hold it up. While it waits it holds no transaction,
// snapshot or lock, so the writers can end; the wait is that of the other steps of a build
// ([Graph.awaitSnapshotsFrom]), without a limit but ctx.
//
// That wait does not cover a writer that is rolling back: a rollback whose context has
// ended goes on in the pool of the undo store, without a snapshot, and may take long. So a
// round that leaves entities is followed by batches of half the size, so that a conflict
// makes fewer others wait, in the end none, and by a pause, twice as long each time up to
// asidePauseCeiling: a build commits a few fences beside such a rollback, not one after
// the other.
func (g *Graph[N, W]) settleAside(ctx context.Context, id uint32, pd index.PropDef, p *index.PropIndex, aside []uint64) ([]uint64, error) {
	size := buildBatchIDs
	for pause := asidePauseFloor; len(aside) > 0; pause = min(2*pause, asidePauseCeiling) {
		fence, err := g.UpdateTS(ctx, func(tx *Tx[N, W]) error {
			return tx.SetSchemaState(ctx, id, record.SchemaPopulating)
		})
		if err != nil {
			return nil, err
		}
		if err := g.awaitSnapshotsFrom(ctx, fence); err != nil {
			return nil, err
		}
		var left []uint64
		for ids := range slices.Chunk(aside, size) {
			if err := g.entryBatch(ctx, id, p, &left, func(s mvcc.Snapshot, visit entryVisitor) error {
				for _, ent := range ids {
					if err := g.scanEntities(ctx, pd, s, ent, ent+1, visit); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return nil, err
			}
		}
		if aside = left; len(aside) == 0 {
			break
		}
		if err := g.pause(ctx, pause); err != nil {
			return nil, err
		}
		size = max(size/2, 1)
	}
	return aside, nil
}

// awaitSnapshotsFrom waits until no snapshot that started before ts is
// registered in the horizon, and what those transactions committed is visible to every later
// snapshot: every transaction that began before the commit at ts was published has ended by then.
// It polls the horizon with a bounded
// back-off and returns ctx's error when ctx ends first, or [ErrClosed] when Close
// gives up waiting for them.
//
// The second half is a wait of its own. A transaction releases its snapshot once its commit is
// published, and that commit is visible only when all those with an earlier timestamp have ended too.
// Without it a build read the value before that commit and never the one of it (rmp #4160).
//
// When ctx carries a waitstate.Session (the isolation harness), the wait is
// reported parked while the horizon is below ts.
func (g *Graph[N, W]) awaitSnapshotsFrom(ctx context.Context, ts uint64) error {
	if err := g.awaitHorizon(ctx, ts); err != nil {
		return err
	}
	// Each of them took its timestamp before it released its snapshot.
	return g.c.Clock.AwaitVisible(ctx, g.c.Clock.Allocated())
}

// awaitHorizon is the first half of [Graph.awaitSnapshotsFrom].
func (g *Graph[N, W]) awaitHorizon(ctx context.Context, ts uint64) error {
	if g.c.Horizon.Oldest(g.c.Clock.ReadTS()) >= ts {
		return nil
	}
	if ws := waitstate.From(ctx); ws != nil {
		ws.Park(func() bool { return g.c.Horizon.Oldest(g.c.Clock.ReadTS()) < ts })
		defer ws.Unpark()
	}
	delay := snapshotWaitFloor
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		if g.c.Horizon.Oldest(g.c.Clock.ReadTS()) >= ts {
			return nil
		}
		if timer == nil {
			timer = time.NewTimer(delay)
		} else {
			timer.Reset(delay)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-g.c.ended:
			return ErrClosed
		case <-timer.C:
		}
		delay = min(2*delay, snapshotWaitCeiling)
	}
}

// CreateConstraint creates the constraint spec describes and returns its
// schema id once the pre-existing data is validated and the definition is
// ONLINE (see the file comment). A name or a rule that is there already is refused with a
// [*SchemaExistsError]. A violation by the pre-existing data is
// returned as the *index.ConstraintError of the store (or the error of the
// UNIQUE insert); the definition is then dropped, as on any failure. A
// store-level failure fail-stops the store, as in [Graph.CreateIndex]. It must
// not be called while the caller holds a snapshot or a transaction of g.
func (g *Graph[N, W]) CreateConstraint(ctx context.Context, spec ConstraintSpec) (_ uint32, err error) { //nolint:gocritic // hugeParam: the spec is a value of the published API, and a CREATE is rare
	defer func() { err = g.stopIfFatal(err) }() // token creation runs outside a Tx operation
	made, ended := uint32(0), false
	defer func() {
		if !ended && made != 0 { // a panic, or runtime.Goexit, of code of the host
			g.leaveToDrop(made)
		}
	}()
	id, err := g.createConstraint(ctx, spec, &made)
	ended = true
	return id, err
}

// createConstraint is [Graph.CreateConstraint]. It sets made to the id of the definition as soon as it has one.
func (g *Graph[N, W]) createConstraint(ctx context.Context, spec ConstraintSpec, made *uint32) (uint32, error) { //nolint:gocritic // hugeParam: the spec is a value of the published API, and a CREATE is rare
	switch {
	case spec.Entity != record.SchemaNodes && spec.Entity != record.SchemaRelationships:
		return 0, fmt.Errorf("%w: entity %d", ErrInvalidSchemaSpec, spec.Entity)
	case spec.Name == "" || spec.Token == "" || spec.PropKey == "":
		return 0, fmt.Errorf("%w: a constraint needs a name, a label or relationship type and a property key", ErrInvalidSchemaSpec)
	case spec.Kind != index.ConstraintUnique && spec.Kind != index.ConstraintNotNull && spec.Kind != index.ConstraintPropertyType:
		return 0, fmt.Errorf("%w: constraint kind %d", ErrInvalidSchemaSpec, spec.Kind)
	case (spec.TypeText != "") != (spec.Kind == index.ConstraintPropertyType):
		return 0, fmt.Errorf("%w: a type text belongs to a PROPERTY TYPE constraint only", ErrInvalidSchemaSpec)
	}
	def := record.SchemaDef{
		Name: spec.Name, TypeText: spec.TypeText, Kind: record.SchemaConstraint, Entity: spec.Entity,
		SubKind: uint8(spec.Kind), State: record.SchemaPopulating, PropKeyID: record.NoPropKey,
	}
	g.dropLeftovers(ctx)
	if err := g.schemaTokens(ctx, &def, spec.Token, spec.PropKey); err != nil {
		return 0, err
	}
	id, err := g.define(ctx, &def, made, nil)
	if err != nil {
		return 0, err
	}
	if err := g.validateConstraint(ctx, id, spec.BeforeOnline); err != nil {
		return 0, g.endFailedBuild(ctx, id, spec.Name, err)
	}
	return id, nil
}

// validateConstraint validates the pre-existing data against constraint id,
// put in force by its creating commit, then makes it ONLINE.
func (g *Graph[N, W]) validateConstraint(ctx context.Context, id uint32, before func(context.Context) (func(), error)) error {
	c := g.c
	k, ok := c.Constraints.ByID(id)
	if !ok {
		return fmt.Errorf("paged: constraint %d is not in force", id)
	}
	// The creating commit puts the constraint (and its backing index) in
	// force after its timestamp is published (Tx.applySchema), so a
	// transaction that started in between neither respects nor maintains
	// it, and waiting for snapshots older than that timestamp misses it. A
	// fence commit after the registration bounds every such transaction.
	fence, err := g.UpdateTS(ctx, func(tx *Tx[N, W]) error {
		return tx.SetSchemaState(ctx, id, record.SchemaPopulating)
	})
	if err != nil {
		return err
	}
	if err := g.awaitSnapshotsFrom(ctx, fence); err != nil {
		return err
	}
	pd := index.PropDef{Token: k.Token, PropKey: k.PropKey, Entity: k.Entity}
	if k.Kind == index.ConstraintUnique {
		pd.TreeID = k.Index.Def().TreeID
		if err := g.addEntries(ctx, id, pd, k.Index); err != nil {
			return err
		}
	} else if err := g.checkExisting(ctx, k); err != nil {
		return err
	}
	return g.putOnline(ctx, id, before)
}

// checkExisting checks every entity carrying k's token at a pinned snapshot
// of the newest committed state against the NOT NULL and PROPERTY TYPE
// constraints of its tokens (index.Constraints.CheckEntity). An entity that
// lacks the property is checked too: NOT NULL requires it.
func (g *Graph[N, W]) checkExisting(ctx context.Context, k *index.Constraint) error {
	c := g.c
	slot, snap := g.pin()
	defer g.unpin(slot)
	kc := c.Kernel
	n := 0
	check := func(id uint64) error {
		n++
		if n%buildCheckEvery == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		return c.Constraints.CheckEntity(ctx, k.Entity, id, snap)
	}
	if k.Entity == index.EntityNode {
		cur := kc.LabelScanCursor()
		defer cur.Close()
		cur.InitLabel(ctx, snap, k.Token, 0, 0)
		for cur.Next() {
			if err := check(cur.ID()); err != nil {
				return err
			}
		}
		return cur.Err()
	}
	cur := kc.LabelScanCursor()
	defer cur.Close()
	cur.InitRelType(ctx, snap, k.Token, 0, 0)
	for cur.Next() {
		if err := check(cur.ID()); err != nil {
			return err
		}
	}
	return cur.Err()
}

// SchemaExistsError reports a CREATE refused because a definition of its name is there, or for a
// constraint one of the same rule. That definition may still be POPULATING, and gone when its own CREATE
// fails.
type SchemaExistsError struct {
	// Name and State are those of the definition that is there.
	Name  string
	State record.SchemaState
}

// Error implements error.
func (e *SchemaExistsError) Error() string {
	return fmt.Sprintf("paged: the schema definition %q exists", e.Name)
}

// putOnline commits definition id ONLINE, after before when there is one.
func (g *Graph[N, W]) putOnline(ctx context.Context, id uint32, before func(context.Context) (func(), error)) error {
	_, err := g.updateOnline(ctx, before, func(tx *Tx[N, W]) (bool, error) {
		return true, tx.SetSchemaState(ctx, id, record.SchemaOnline)
	})
	return err
}

// updateOnline is [Graph.UpdateTS] of f, with before behind it when f says that it made a definition
// ONLINE, and the undo of before when the transaction fails.
func (g *Graph[N, W]) updateOnline(ctx context.Context, before func(context.Context) (func(), error), f func(*Tx[N, W]) (online bool, err error)) (uint64, error) {
	var undo func()
	ts, err := g.UpdateTS(ctx, func(tx *Tx[N, W]) error {
		online, err := f(tx)
		if err == nil && online && before != nil {
			undo, err = before(ctx)
		}
		return err
	})
	if err != nil && undo != nil {
		undo()
	}
	return ts, err
}

// define commits def and returns its id, which it also stores in made as soon as there is one. It
// refuses def with a [*SchemaExistsError]; no other CREATE commits between that look and the commit.
// before is for a definition that is ONLINE from the first ([ConstraintSpec]).
func (g *Graph[N, W]) define(ctx context.Context, def *record.SchemaDef, made *uint32, before func(context.Context) (func(), error)) (uint32, error) {
	select {
	case g.defineTurn <- struct{}{}:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	defer func() { <-g.defineTurn }()
	for d, err := range g.c.Schema.All(ctx) {
		if err != nil {
			return 0, err
		}
		sameRule := def.Kind == record.SchemaConstraint && d.Entity == def.Entity && d.SubKind == def.SubKind && d.TokenID == def.TokenID && d.PropKeyID == def.PropKeyID
		if d.Kind == def.Kind && (d.Name == def.Name || sameRule) {
			return 0, &SchemaExistsError{Name: d.Name, State: d.State}
		}
	}
	ts, err := g.updateOnline(ctx, before, func(tx *Tx[N, W]) (online bool, cerr error) {
		*made, cerr = tx.CreateSchema(ctx, *def)
		return def.State == record.SchemaOnline, cerr
	})
	if err != nil && (ts != 0 || errors.Is(err, ErrCommitted)) {
		// Committed, but not put in force: drop it.
		return 0, g.endFailedBuild(ctx, *made, def.Name, err)
	}
	if err != nil {
		return 0, err
	}
	return *made, nil
}

// endFailedBuild drops definition id, named name, whose build or validation failed with
// err, and returns err, joined with the drop's error when that fails too.
//
// A CREATE takes several transactions, and err may be of one that committed. Once the definition is
// dropped nothing of the statement is stored, and its error matches neither [ErrCommitted] nor
// [ErrCommitUnknown] ([commitfate.Undone]).
func (g *Graph[N, W]) endFailedBuild(ctx context.Context, id uint32, name string, err error) error {
	derr := g.dropFailed(context.WithoutCancel(ctx), id) // a failed CREATE leaves nothing, whatever ctx's state
	if derr != nil {
		derr = fmt.Errorf("paged: drop failed schema definition %q (the next schema statement or open tries again): %w", name, derr)
	}
	return commitfate.Undone(err, derr)
}

// dropFailed drops definition id after a failed build or validation, unless another
// transaction has dropped it. The drop is not refused for undo space
// ([Tx.pastLimit]): what filled the space is often what failed the build. When it fails for
// another reason, such as commit-status rings that an open snapshot keeps full, the
// definition joins those that [Graph.DropUnacknowledgedSchema] drops (rmp #4038).
func (g *Graph[N, W]) dropFailed(ctx context.Context, id uint32) error {
	if _, live, err := g.c.Schema.Committed(ctx, id); err == nil && !live {
		return nil
	}
	err := g.Update(ctx, func(tx *Tx[N, W]) error {
		if _, live, err := g.c.Schema.Committed(ctx, id); err != nil || !live {
			return err
		}
		tx.pastLimit = true
		return tx.DropSchema(ctx, id)
	})
	if err != nil {
		g.leaveToDrop(id)
	}
	return err
}

// leaveToDrop lists definition id for [Graph.DropUnacknowledgedSchema], which skips it when it is not
// there or ONLINE.
func (g *Graph[N, W]) leaveToDrop(id uint32) {
	g.unackedMu.Lock()
	g.unacked = append(g.unacked, populatingDef{id: id})
	g.unackedMu.Unlock()
}

// dropLeftovers drops the definitions whose own CREATE failed and could not drop them. A
// failure leaves them listed for the next schema statement; the one that calls goes on, as
// it does not need them gone. The counter paged.schema.leftover.drop_failures counts it, and
// [Graph.DropUnacknowledgedSchema] returns the error to a caller that wants it.
func (g *Graph[N, W]) dropLeftovers(ctx context.Context) {
	if err := g.DropUnacknowledgedSchema(ctx); err != nil {
		cmetrics.IncCounter(metricLeftoverFailures, 1)
	}
}
