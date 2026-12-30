package server

import (
	"net"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
)

// maxAdvertisedAddrLen bounds an address taken from a client: a DNS name has at most 253
// bytes, an IPv6 address needs two brackets, and the port six bytes more.
const maxAdvertisedAddrLen = 261

// advertisedAddr returns the address of the routing table: where a client reaches this
// server.
//
// The address of the listener comes first, when the host chose one. A listener on every
// interface (":7687", "0.0.0.0:7687", "[::]:7687") has an address nobody can connect to
// (rmp #4161). The client knows a better one, the one it connected to, and sends it as
// "address" in the routing map of ROUTE and of HELLO; Neo4j also gives it back. Without
// it the local address of the connection serves. routing is the map of the ROUTE, or nil.
func (s *Session) advertisedAddr(routing map[string]packstream.Value) string {
	if !unspecifiedAddr(s.localAddr) {
		return s.localAddr
	}
	if addr := clientAddr(routing); addr != "" {
		return addr
	}
	if s.routingAddr != "" {
		return s.routingAddr
	}
	return s.connAddr
}

// routedDatabase returns the database of the routing table of a ROUTE: the one it asked for, or
// that of the server. db is the last field of the message, the name, or from Bolt 4.4 on a map
// with the name under "db". Neo4j answers with the name too, and a driver that asked for a
// database looks its table up by the name in the answer (rmp #4161).
func (s *Session) routedDatabase(db packstream.Value) string {
	name, _ := db.(string)
	if extra, ok := db.(map[string]packstream.Value); ok {
		name, _ = extractString(extra, "db")
	}
	switch {
	case name != "":
		return name
	case s.serverDatabase != "":
		return s.serverDatabase
	}
	return DefaultDatabaseName
}

// unspecifiedAddr reports whether addr names a port of no host in particular.
func unspecifiedAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false // not a TCP address
	}
	ip := net.ParseIP(host)
	return host == "" || ip != nil && ip.IsUnspecified()
}

// clientAddr returns the address in the routing map of a client, or "" when there is none
// that another connection could use.
func clientAddr(routing map[string]packstream.Value) string {
	addr, _ := extractString(routing, "address")
	if len(addr) > maxAdvertisedAddrLen || unspecifiedAddr(addr) {
		return ""
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return ""
	}
	return addr
}

// RoutingTable returns the single-host routing table for the server at addr.
// The TTL is hardcoded to 300 seconds. All three roles (WRITE, READ, ROUTE)
// point to the same single-host address.
//
// The returned map matches the Bolt v5 routing table format expected inside a
// SUCCESS metadata "rt" key.
func RoutingTable(addr string) map[string]packstream.Value {
	servers := []packstream.Value{
		map[string]packstream.Value{
			"addresses": []packstream.Value{addr},
			"role":      "WRITE",
		},
		map[string]packstream.Value{
			"addresses": []packstream.Value{addr},
			"role":      "READ",
		},
		map[string]packstream.Value{
			"addresses": []packstream.Value{addr},
			"role":      "ROUTE",
		},
	}

	return map[string]packstream.Value{
		"rt": map[string]packstream.Value{
			"ttl":     int64(300),
			"db":      "",
			"servers": servers,
		},
	}
}
