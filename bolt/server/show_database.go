package server

import (
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
)

// showDefaultDatabaseQuery answers SHOW DEFAULT DATABASE with the one database of the
// server, in the columns Neo4j 5 gives this statement.
const showDefaultDatabaseQuery = `RETURN $name AS name, 'standard' AS type, [] AS aliases, ` +
	`'read-write' AS access, $address AS address, 'primary' AS role, true AS writer, ` +
	`'online' AS requestedStatus, 'online' AS currentStatus, '' AS statusMessage, [] AS constituents`

// showDefaultDatabaseWords are the words of the statement.
var showDefaultDatabaseWords = [...]string{"SHOW", "DEFAULT", "DATABASE"}

// isShowDefaultDatabase reports whether query is SHOW DEFAULT DATABASE, which the
// official Java driver sends in Driver.verifyAuthentication (InternalDriver.java). It is
// the only statement about databases that is served: the name and the address of the
// database belong to the server, and the engine knows neither. No clause may follow it.
func isShowDefaultDatabase(query string) bool {
	if len(query) > 64 { // no text of the statement is longer
		return false
	}
	// Every RUN asks, and the first word answers for nearly all (rmp #4179).
	n := 0
	for word := range strings.FieldsSeq(strings.TrimSuffix(strings.TrimSpace(query), ";")) {
		if n == len(showDefaultDatabaseWords) || !strings.EqualFold(word, showDefaultDatabaseWords[n]) {
			return false
		}
		n++
	}
	return n == len(showDefaultDatabaseWords)
}

// showDefaultDatabaseParams are the parameters of [showDefaultDatabaseQuery].
func (s *Session) showDefaultDatabaseParams() map[string]packstream.Value {
	name := s.serverDatabase
	if name == "" {
		name = DefaultDatabaseName
	}
	return map[string]packstream.Value{"name": name, "address": s.advertisedAddr(nil)}
}
