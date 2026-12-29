package server

import (
	"errors"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
)

// stored.go: no answer lets a driver repeat a write that is stored (rmp #4147).
//
// An autocommit write has ended before its RUN is answered. One that failed, while it ran or at its
// commit, fails the RUN; so the SUCCESS of the RUN says that it is committed. Its PULL or DISCARD only
// fetches the rows and counters, which are in memory by then. A driver takes a TransientError for "nothing has
// happened, try again". So, once RUN has succeeded:
//
//   - its PULL and DISCARD are served whatever became of the context: the end of the server, whose
//     drain timeout still bounds them, and a pool of inbound memory without room do not refuse them;
//   - a failure all the same, of a value that PackStream cannot carry or of a request at fault, has a
//     code that no driver repeats and says that the writes are stored ([Session.failure]);
//   - when the server ends before the request for the rows is there, the connection ends without an
//     answer. A driver does not repeat an autocommit statement then.
//
// The errors of the engine say for themselves whether the writes are stored
// ([cypher.ErrCommitted], [cypher.ErrCommitUnknown], [cypher.InTransactionsError]).

// codeStored is the code of a failure behind the commit. It is a DatabaseError, which no driver
// repeats.
const codeStored = "Neo.DatabaseError.Statement.ExecutionFailed"

// failure returns f, or, while the result of an autocommit write that is committed is open, the
// failure that says so. Every FAILURE that a request can meet while a result is open goes through it.
func (s *Session) failure(f *proto.Failure) *proto.Failure {
	if !s.stored {
		return f
	}
	s.stored = false // told once: the session has failed, and its next requests are ignored
	code := f.Code
	if !strings.HasPrefix(code, "Neo.ClientError.") {
		code = codeStored
	}
	return &proto.Failure{Code: code, Message: "the statement is committed, do not repeat it; its result could not be delivered: " + f.Message}
}

// mayBeStored reports whether err leaves writes behind, or may.
func mayBeStored(err error) bool {
	if ite, ok := errors.AsType[*cypher.InTransactionsError](err); ok && ite.CommittedBatches > 0 {
		return true
	}
	return errors.Is(err, cypher.ErrCommitted) || errors.Is(err, cypher.ErrCommitUnknown)
}

// isResultRequest reports whether raw is a PULL or a DISCARD of the size that drivers send. Decoded
// it takes less than 20 KiB, whatever its bytes are.
func isResultRequest(raw []byte) bool {
	return len(raw) >= 2 && len(raw) <= 32 && raw[0] == 0xB1 && (raw[1] == proto.TagPull || raw[1] == proto.TagDiscard)
}
