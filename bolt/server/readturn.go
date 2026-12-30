package server

import (
	"bufio"
	"encoding/binary"
	"sync/atomic"
	"time"
)

// watchAfter is how long a message may run before somebody else reads the connection, or up
// to twice that. Until then a RESET, and the end of a client, wait in the socket: that is how
// much later than at once they stop a statement.
const watchAfter = time.Millisecond

// calmMessages is how many messages outside a transaction the reader delivers before the loop
// takes the read side back. The messages of a transaction pass through the reader (see
// readTurn), and taking the side back for the few between two of them would cost a wake-up
// for each transaction.
const calmMessages = 4

// longMessages is the same after a message that the timer took the turn from: statements that
// run long tend to come together, and each would pay for the ticks and for the change of hands.
const longMessages = 64

// storedGrace bounds the wait for the request of the result of a committed write when the
// server ends; see stored.go.
const storedGrace = 5 * time.Millisecond

// The holders of the read side of a connection.
const (
	turnReader   uint32 = iota // the reader goroutine
	turnLoop                   // the message loop, which runs no message
	turnLoopBusy               // the message loop, which runs one: watch can take it
)

// readTurn says who reads a connection: the message loop or the reader goroutine, never both
// (rmp #4189). Everything that a read uses (the framing readers, their buffer, the
// messageReader, the memory of a LOGOFF) belongs to the holder.
//
// The loop reads while nothing else can happen to it. A request is then read, run and answered
// on one goroutine. The reader exists for what the loop cannot see:
//
//   - a message that runs longer than watchAfter. The timer (tick) gives the reader the
//     turn, and a RESET interrupts the message, or the end of the client its statement (see
//     resetInterrupt);
//   - an open transaction, or a bound on idleness that runs. The loop has to hear an operator
//     and its own timer, and cannot while it waits in a read;
//   - the login, whose messages the loop answers one by one (readResultT.awaited).
//
// # How the turn passes
//
// To the reader: whoever moves holder to turnReader sends on toReader. From the loop that is
// give; from the timer it is tick, and only from a loop that runs a message.
//
// To the loop: with a message (readResultT.turn). The reader stops and hands the turn over
// when every message it delivered before has been handled (unsettled is 0) and the loop wants
// it. Only then is nothing between the two that the loop could run while nobody reads.
//
// # The timer
//
// Arming a timer for each message, and stopping it, can wake a thread that waits for the
// network: that is what the turn is there to save. So the timer is armed by a message that
// finds it still, runs on while it finds the loop at work, and stops when it finds it idle. A
// busy connection pays one tick for each watchAfter, one that asks now and then one for each
// message.
//
// # Concurrency
//
// The atomic fields say so. wanted is written by the loop before it lowers unsettled, and read
// by the reader after it has seen 0, when the loop has nothing to handle and so does not write
// it. seen belongs to whoever turned armed on, and to the tick that follows. own and calm belong
// to the loop.
type readTurn struct {
	watch     *time.Timer
	toReader  chan struct{} // holds the one turn, so a send never blocks
	holder    atomic.Uint32
	unsettled atomic.Int32  // messages read and not yet handled
	begun     atomic.Uint64 // messages the loop has begun
	armed     atomic.Bool   // a tick is to come
	seen      uint64        // begun, at the last tick or when the timer was armed
	wanted    bool          // the loop reads when it is idle
	own       bool          // the loop held the turn when it began the message
	calm      int           // messages since the loop had to leave the turn, below 0 for longer
}

// newReadTurn returns a turn that the reader holds.
func newReadTurn() *readTurn {
	t := &readTurn{toReader: make(chan struct{}, 1)}
	t.watch = time.AfterFunc(time.Hour, t.tick)
	t.watch.Stop()
	return t
}

// held reports whether the loop holds the turn. Called by the loop between two messages.
func (t *readTurn) held() bool { return t.holder.Load() == turnLoop }

// give hands the turn from the idle loop to the reader.
func (t *readTurn) give() {
	t.holder.Store(turnReader)
	t.toReader <- struct{}{}
}

// tick is what the timer does: it gives the turn to the reader when the loop still runs the
// message that it ran at the last tick.
func (t *readTurn) tick() {
	n := t.begun.Load()
	if t.holder.Load() == turnLoopBusy {
		if n != t.seen {
			t.seen = n
			t.watch.Reset(watchAfter)
			return
		}
		if t.holder.CompareAndSwap(turnLoopBusy, turnReader) {
			t.toReader <- struct{}{}
		}
	}
	// The loop raises begun and then looks at armed; this lowers armed and then looks at
	// begun. One of the two sees the other, so no message runs without a tick to come.
	t.armed.Store(false)
	if t.begun.Load() != n {
		t.arm()
	}
}

// arm sets the timer when no tick is to come.
func (t *readTurn) arm() {
	if !t.armed.Load() && t.armed.CompareAndSwap(false, true) {
		t.seen = t.begun.Load()
		t.watch.Reset(watchAfter)
	}
}

// begin is called by the loop before it runs a message; taken says that the turn came with it.
func (t *readTurn) begin(taken bool) {
	if t.own = taken || t.holder.Load() != turnReader; !t.own {
		return
	}
	t.holder.Store(turnLoopBusy)
	t.begun.Add(1)
	t.arm()
}

// end is called by the loop when it has handled a message. alone says that nothing but the
// client can have a word for the loop now.
func (t *readTurn) end(alone bool) {
	lost := !t.holder.CompareAndSwap(turnLoopBusy, turnLoop) && t.own
	switch {
	case lost:
		t.calm = calmMessages - longMessages
	case !alone:
		t.calm = min(t.calm, 0)
	case t.calm < calmMessages:
		t.calm++
	}
	t.wanted = t.calm == calmMessages
	t.unsettled.Add(-1)
}

// stop ends the timer with the connection.
func (t *readTurn) stop() {
	t.holder.CompareAndSwap(turnLoopBusy, turnLoop) // a tick that runs now is the last one
	t.watch.Stop()
}

// messageBuffered reports whether in holds a whole message, so that reading it cannot wait for
// the client.
func messageBuffered(in *bufio.Reader) bool {
	whole := false
	eachBuffered(in, func([]byte) bool {
		whole = true
		return false
	})
	return whole
}

// resetsBuffered returns the number of RESET requests that in holds in front of a LOGOFF. One
// behind it waits for the login that comes between, and so does one behind a message that is
// not looked at, which might be a LOGOFF.
func resetsBuffered(in *bufio.Reader) (n int) {
	eachBuffered(in, func(msg []byte) bool {
		if isReset(msg) {
			n++
		}
		return msg != nil && !isLogoff(msg)
	})
	return n
}

// eachBuffered calls yield with each whole message that in holds, until yield returns false,
// and reads none. A message of several chunks is passed as nil: nobody sends the two
// bytes of a RESET in parts, and such a one is only not seen early.
func eachBuffered(in *bufio.Reader, yield func(msg []byte) bool) {
	b, _ := in.Peek(in.Buffered()) // no more than there is: cannot fail
	var msg []byte
	chunks := 0
	for len(b) >= 2 {
		n := int(binary.BigEndian.Uint16(b))
		b = b[2:]
		if n > len(b) {
			return
		}
		if n > 0 {
			msg, b = b[:n], b[n:]
			chunks++
			continue
		}
		if chunks == 0 {
			continue // a chunk without content before a message keeps the connection alive
		}
		if chunks > 1 {
			msg = nil
		}
		if !yield(msg) {
			return
		}
		chunks = 0
	}
}
