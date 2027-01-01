package server

import (
	"fmt"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
)

// notifications.go — the notifications of a statement on the wire: the filter a
// client sets in HELLO, BEGIN and RUN (bolt/message.adoc, Bolt 5.2), and the
// `statuses` that replace `notifications` from Bolt 5.6 on (rmp #4161).

// Extras of HELLO, BEGIN and RUN that filter notifications. Bolt 5.6 renamed the
// list; the specification calls the older name the same field, so both are read.
const (
	extraMinSeverity     = "notifications_minimum_severity"
	extraDisabledClasses = "notifications_disabled_classifications"
	extraDisabledLegacy  = "notifications_disabled_categories"
)

// severityRank orders the values of notifications_minimum_severity. The zero rank
// stands for a filter that names none.
type severityRank uint8

const (
	severityUnset severityRank = iota
	severityInformation
	severityWarning
	severityOff
)

// severityRankOf returns the rank of a severity, ignoring case as Neo4j does.
func severityRankOf(name string) (severityRank, bool) {
	switch strings.ToUpper(name) {
	case "INFORMATION":
		return severityInformation, true
	case "WARNING":
		return severityWarning, true
	case "OFF":
		return severityOff, true
	}
	return severityUnset, false
}

// classMask is a set of the notification classifications this server knows. It holds no
// string of the client: HELLO is read before anybody is logged in.
type classMask uint16

// notificationClasses are the classifications Neo4j defines, one bit of a [classMask]
// each.
var notificationClasses = [...]string{
	"HINT", "UNRECOGNIZED", "UNSUPPORTED", "PERFORMANCE", "DEPRECATION",
	"GENERIC", "SECURITY", "TOPOLOGY", "SCHEMA",
}

// classMaskOf returns the bit of a classification, 0 for one that is not known.
func classMaskOf(name string) classMask {
	for i, c := range notificationClasses {
		if strings.EqualFold(c, name) {
			return 1 << i
		}
	}
	return 0
}

// notificationFilter says which notifications a client wants. The zero value lets every
// one pass.
type notificationFilter struct {
	minSeverity severityRank
	disabled    classMask
	// disabledSet tells an empty list, which disables nothing, from an absent one, which
	// leaves the filter of the connection in force.
	disabledSet bool
}

// notificationFilterOf reads the filter in the extras of HELLO, BEGIN or RUN. What the
// extras leave out is taken from parent, the filter of the connection. Bolt versions
// before 5.2 define no filter.
//
// A severity that is not known is an error: it does not say what to leave out. A
// classification that is not known leaves out nothing this server sends, and is ignored.
func notificationFilterOf(v proto.Version, extra map[string]packstream.Value, parent notificationFilter) (notificationFilter, error) {
	f := parent
	if !versionAtLeast(v, 5, 2) {
		return f, nil
	}
	if raw := extra[extraMinSeverity]; raw != nil {
		name, _ := raw.(string)
		rank, ok := severityRankOf(name)
		if !ok {
			return parent, fmt.Errorf("the extra `%s` accepts only \"OFF\", \"WARNING\" or \"INFORMATION\"", extraMinSeverity)
		}
		f.minSeverity = rank
	}
	key := extraDisabledClasses
	raw := extra[key]
	if raw == nil {
		key = extraDisabledLegacy
		raw = extra[key]
	}
	if raw != nil {
		list, ok := raw.([]packstream.Value)
		if !ok {
			return parent, fmt.Errorf("the extra `%s` must be a list of strings, got %T", key, raw)
		}
		f.disabled, f.disabledSet = 0, true
		for _, e := range list {
			name, ok := e.(string)
			if !ok {
				return parent, fmt.Errorf("the extra `%s` must be a list of strings, got an element of type %T", key, e)
			}
			f.disabled |= classMaskOf(name)
		}
	}
	return f, nil
}

// apply returns the notifications of ns that pass f. It does not change ns, which the
// plan cache shares between the runs of a statement.
func (f notificationFilter) apply(ns []cypher.Notification) []cypher.Notification {
	if len(ns) == 0 || f.minSeverity == severityOff {
		return nil
	}
	if f.minSeverity <= severityInformation && f.disabled == 0 {
		return ns
	}
	var out []cypher.Notification
	for i := range ns {
		rank, _ := severityRankOf(ns[i].Severity)
		if rank < f.minSeverity || classMaskOf(ns[i].Category)&f.disabled != 0 {
			continue
		}
		out = append(out, ns[i])
	}
	return out
}

// versionAtLeast reports whether v is Bolt major.minor or later.
func versionAtLeast(v proto.Version, major, minor uint8) bool {
	return v.Major > major || v.Major == major && v.Minor >= minor
}

// statusesSupported reports whether the terminal SUCCESS of a stream carries `statuses`
// in the place of `notifications` (bolt/message.adoc, "Introduced in bolt 5.6").
func statusesSupported(v proto.Version) bool { return versionAtLeast(v, 5, 6) }

// notificationStatus is the GQLSTATUS of a notification, and the condition and
// subcondition that its status_description begins with, as Neo4j defines them
// (GqlStatusInfoCodes.java, release 5.26).
type notificationStatus struct{ gqlStatus, condition string }

// notificationStatusOf returns the status of n. The codes 01N42 and 03N42 stand for a
// notification that has none of its own.
func notificationStatusOf(n *cypher.Notification) notificationStatus {
	switch n.Code {
	case "Neo.ClientNotification.Statement.CartesianProductWarning":
		return notificationStatus{"03N90", "info: cartesian product. "}
	case "Neo.ClientNotification.Schema.HintedIndexNotFound":
		return notificationStatus{"01N31", "warn: hinted index does not exist. "}
	case "Neo.ClientNotification.Statement.JoinHintUnfulfillableWarning":
		return notificationStatus{"01N30", "warn: join hint unfulfillable. "}
	}
	if rank, _ := severityRankOf(n.Severity); rank == severityWarning {
		return notificationStatus{"01N42", "warn: unknown warning. "}
	}
	return notificationStatus{"03N42", "info: unknown notification. "}
}

// The status objects of a finished statement, each as the whole list of a statement
// without notifications. Nearly every reply has one of the three, so they are made once
// (rmp #4179). Never written after that: every connection encodes the same ones.
var (
	statusesSuccess = statusList("00000", "note: successful completion")
	statusesOmitted = statusList("00001", "note: successful completion - omitted result")
	statusesNoData  = statusList("02000", "note: no data")
)

func statusList(code, description string) []packstream.Value {
	return []packstream.Value{map[string]packstream.Value{"gql_status": code, "status_description": description}}
}

// resultStatuses returns the list with the status object every finished statement has:
// whether it returns rows at all, and whether there were any. An EXPLAIN runs nothing
// and is always an omitted result. The list is shared and read-only.
func resultStatuses(columns int, hadRows, explained bool) []packstream.Value {
	switch {
	case columns == 0 || explained:
		return statusesOmitted
	case !hadRows:
		return statusesNoData
	}
	return statusesSuccess
}

// statusValues renders the `statuses` of a finished statement: its result status and
// one object for each notification, in the order GQL gives them, no data before a
// warning before a success before information. A diagnostic_record holds only what
// differs from the defaults of the specification, and is left out when nothing does;
// the drivers fill in the rest. result is one of [resultStatuses], and is what is
// returned when there are no notifications.
func statusValues(result []packstream.Value, noData bool, ns []cypher.Notification) []packstream.Value {
	if len(ns) == 0 {
		return result
	}
	out := make([]packstream.Value, 0, len(ns)+1)
	if noData {
		out = append(out, result...)
	}
	add := func(class string) {
		for i := range ns {
			n := &ns[i]
			st := notificationStatusOf(n)
			if !strings.HasPrefix(st.gqlStatus, class) {
				continue
			}
			out = append(out, map[string]packstream.Value{
				"gql_status":         st.gqlStatus,
				"status_description": st.condition + n.Description,
				"neo4j_code":         n.Code,
				"title":              n.Title,
				"description":        n.Description,
				"diagnostic_record": map[string]packstream.Value{
					"_classification": n.Category,
					"_severity":       n.Severity,
				},
			})
		}
	}
	add("01")
	if !noData {
		out = append(out, result...)
	}
	add("03")
	return out
}

// notificationMeta adds to meta what a terminal SUCCESS says of the notifications of the
// active stream: `statuses` from Bolt 5.6 on, `notifications` before. The caller calls it
// before it closes the stream.
func (s *Session) notificationMeta(meta map[string]packstream.Value) {
	ns := s.filter.apply(s.result.Notifications())
	if statusesSupported(s.boltVersion) {
		explained := s.result.Plan() != nil
		result := resultStatuses(len(s.columns), s.hadRows, explained)
		meta["statuses"] = statusValues(result, &result[0] == &statusesNoData[0], ns)
		return
	}
	if len(ns) > 0 {
		meta["notifications"] = notificationsToValues(ns)
	}
}
