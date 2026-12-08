package fixture

import (
	"math/rand/v2"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/bulkimport"
)

// The ldbc-snb generator (GenLDBCSNB) extends the ldbc fixture with the
// entities and relationships of the LDBC Social Network Benchmark schema that
// the Interactive complex reads IC1–IC14 traverse (LDBC SNB specification,
// "Data schema"; ldbc_snb_interactive_v1_impls cypher/queries, commit
// 11db98cc). Every ldbc node and edge is kept unchanged; each Person gains
// id, firstName, lastName, gender and birthday; and the generator adds:
//
//   - Country{id, name}; City-[:IS_PART_OF]->Country;
//     Company-[:IS_LOCATED_IN]->Country;
//   - University{id, name}-[:IS_LOCATED_IN]->City;
//     Person-[:STUDY_AT{classYear}]->University;
//   - TagClass{id, name}, a tree by -[:IS_SUBCLASS_OF]->; Tag{id, name}
//     -[:HAS_TYPE]->TagClass; Person-[:HAS_INTEREST]->Tag;
//   - Forum{id, title, creationDate}-[:HAS_MEMBER{joinDate}]->Person and
//     -[:CONTAINER_OF]->Post;
//   - Post and Comment nodes, both also labelled Message, with id,
//     creationDate and content (a Post has either content or imageFile);
//     Message-[:HAS_CREATOR]->Person, -[:HAS_TAG]->Tag and
//     -[:IS_LOCATED_IN]->Country; Comment-[:REPLY_OF]->Message (an earlier
//     Post or Comment);
//   - Person-[:LIKES{creationDate}]->Message.
//
// Dates are epoch milliseconds, as in the reference implementation's data:
// messages are created in the SNBDays days from SNBStartMillis, a Comment
// after the message it replies to, a like after the message it likes. The
// extension draws from its own PRNG stream, so the ldbc part is identical to
// the ldbc fixture of the same Spec.

// SNB date range: messages are created in [SNBStartMillis, SNBStartMillis +
// SNBDays days).
const (
	SNBStartMillis = 1262304000000 // 2010-01-01T00:00:00Z
	SNBDays        = 1095
	dayMillis      = 86_400_000
)

// SNBShape is the size of an ldbc-snb fixture's dictionary entities, a
// function of its Person count only, so a parameter generator can draw valid
// names without opening the fixture: Country "country-<i>" for i in
// [0, Countries), Tag "tag-<i>", TagClass "tagclass-<i>".
//
// An SNBShape is a plain value, safe for concurrent use.
type SNBShape struct {
	Countries, Universities, TagClasses, Tags, Forums int
}

// SNBShapeOf returns the dictionary sizes of an ldbc-snb fixture of persons
// Person nodes.
func SNBShapeOf(persons int) SNBShape {
	return SNBShape{
		Countries:    snbCountries,
		Universities: max(2, persons/100),
		TagClasses:   12,
		Tags:         max(16, persons/10),
		Forums:       max(4, persons/20),
	}
}

// snbCountries is the Country count at every scale. It is fixed, so the
// share of messages located in one country does not shrink as the fixture
// grows: IC3 needs friends with messages in two given countries.
const snbCountries = 8

// ldbcCities is the City count of an ldbc fixture of persons Person nodes.
func ldbcCities(persons int) int { return max(1, persons/50) }

// snbFirstNames and snbLastNames are the name pools of the Person
// extension: names repeat across persons, as in LDBC data.
var (
	snbFirstNames = []string{"Ana", "Bruno", "Carla", "Diogo", "Eva", "Filipe", "Gina", "Hugo", "Ines", "Joao", "Karla", "Luis", "Marta", "Nuno", "Olga", "Pedro"}
	snbLastNames  = []string{"Alves", "Brito", "Costa", "Dias", "Esteves", "Faria", "Gomes", "Henriques", "Lopes", "Martins", "Nunes", "Pinto"}
)

// snbRecords generates an ldbc-snb fixture: the ldbc records of s, extended
// as the generator's documentation states.
func snbRecords(s Spec) ([]bulkimport.Node, []bulkimport.Edge[float64]) {
	nodes, edges := ldbcRecords(s)
	r := rand.New(rand.NewPCG(s.Seed, 0x534E420000000000)) //nolint:gosec // G404: pinned PRNG for benchmark determinism
	persons, cities, companies := s.Nodes, ldbcCities(s.Nodes), max(1, s.Nodes/20)
	sh := SNBShapeOf(persons)
	str, i64 := lpg.StringValue, lpg.Int64Value
	itoa := strconv.Itoa
	person := func(i int) string { return "person:" + itoa(i) }
	edge := func(src, dst, typ string, props map[string]lpg.PropertyValue) bulkimport.Edge[float64] {
		return bulkimport.Edge[float64]{Src: src, Dst: dst, Type: typ, Properties: props}
	}

	// Person attributes. ldbcRecords appends cities, companies, then persons.
	for i := range persons {
		p := nodes[cities+companies+i].Properties
		p["id"] = i64(int64(i))
		p["firstName"] = str(snbFirstNames[r.IntN(len(snbFirstNames))])
		p["lastName"] = str(snbLastNames[r.IntN(len(snbLastNames))])
		p["gender"] = str([]string{"female", "male"}[r.IntN(2)])
		// Born 1980-01-01 .. 1999-12-31 (7305 days), at midnight UTC.
		p["birthday"] = i64(315532800000 + int64(r.IntN(7305))*dayMillis)
	}

	for i := range sh.Countries {
		nodes = append(nodes, bulkimport.Node{Key: "country:" + itoa(i), Labels: []string{"Country"},
			Properties: map[string]lpg.PropertyValue{"id": i64(int64(i)), "name": str("country-" + itoa(i))}})
	}
	for i := range cities {
		edges = append(edges, edge("city:"+itoa(i), "country:"+itoa(i%sh.Countries), "IS_PART_OF", nil))
	}
	for i := range companies {
		edges = append(edges, edge("company:"+itoa(i), "country:"+itoa(i%sh.Countries), "IS_LOCATED_IN", nil))
	}
	for i := range sh.Universities {
		u := "university:" + itoa(i)
		nodes = append(nodes, bulkimport.Node{Key: u, Labels: []string{"University"},
			Properties: map[string]lpg.PropertyValue{"id": i64(int64(i)), "name": str("university-" + itoa(i))}})
		edges = append(edges, edge(u, "city:"+itoa(i%cities), "IS_LOCATED_IN", nil))
	}
	for i := range sh.TagClasses {
		tc := "tagclass:" + itoa(i)
		nodes = append(nodes, bulkimport.Node{Key: tc, Labels: []string{"TagClass"},
			Properties: map[string]lpg.PropertyValue{"id": i64(int64(i)), "name": str("tagclass-" + itoa(i))}})
		if i > 0 {
			edges = append(edges, edge(tc, "tagclass:"+itoa((i-1)/2), "IS_SUBCLASS_OF", nil))
		}
	}
	tag := func(i int) string { return "tag:" + itoa(i) }
	for i := range sh.Tags {
		nodes = append(nodes, bulkimport.Node{Key: tag(i), Labels: []string{"Tag"},
			Properties: map[string]lpg.PropertyValue{"id": i64(int64(i)), "name": str("tag-" + itoa(i))}})
		edges = append(edges, edge(tag(i), "tagclass:"+itoa(i%sh.TagClasses), "HAS_TYPE", nil))
	}
	// distinct draws k distinct values of [0, n), k <= n.
	distinct := func(k, n int) []int {
		out := make([]int, 0, k)
		for len(out) < k {
			v := r.IntN(n)
			dup := false
			for _, x := range out {
				dup = dup || x == v
			}
			if !dup {
				out = append(out, v)
			}
		}
		return out
	}
	for i := range persons {
		p := person(i)
		if r.IntN(5) != 0 {
			edges = append(edges, edge(p, "university:"+itoa(r.IntN(sh.Universities)), "STUDY_AT",
				map[string]lpg.PropertyValue{"classYear": i64(int64(2000 + r.IntN(15)))}))
		}
		for _, t := range distinct(1+r.IntN(3), sh.Tags) {
			edges = append(edges, edge(p, tag(t), "HAS_INTEREST", nil))
		}
	}

	// Forums and memberships.
	forum := func(i int) string { return "forum:" + itoa(i) }
	for i := range sh.Forums {
		nodes = append(nodes, bulkimport.Node{Key: forum(i), Labels: []string{"Forum"},
			Properties: map[string]lpg.PropertyValue{"id": i64(int64(i)), "title": str("forum-" + itoa(i)),
				"creationDate": i64(SNBStartMillis + int64(r.IntN(30))*dayMillis)}})
	}
	member := make([][]int, persons) // the forums of each person
	for i := range persons {
		member[i] = distinct(1+r.IntN(min(3, sh.Forums)), sh.Forums)
		for _, f := range member[i] {
			edges = append(edges, edge(forum(f), person(i), "HAS_MEMBER",
				map[string]lpg.PropertyValue{"joinDate": i64(SNBStartMillis + int64(r.IntN(SNBDays))*dayMillis + int64(r.IntN(dayMillis)))}))
		}
	}

	// Messages: every Post first, then every Comment, which replies to an
	// earlier message. id is unique across Posts and Comments.
	type message struct {
		key     string
		created int64
	}
	var msgs []message
	nextID := int64(1)
	addMessage := func(key, label, creator string, created int64, props map[string]lpg.PropertyValue) {
		props["id"] = i64(nextID)
		props["creationDate"] = i64(created)
		nextID++
		nodes = append(nodes, bulkimport.Node{Key: key, Labels: []string{label, "Message"}, Properties: props})
		edges = append(edges,
			edge(key, creator, "HAS_CREATOR", nil),
			edge(key, "country:"+itoa(r.IntN(sh.Countries)), "IS_LOCATED_IN", nil))
		msgs = append(msgs, message{key: key, created: created})
	}
	posts := 0
	for i := range persons {
		for range r.IntN(5) {
			key := "post:" + itoa(posts)
			posts++
			created := SNBStartMillis + int64(r.IntN(SNBDays))*dayMillis + int64(r.IntN(dayMillis))
			props := map[string]lpg.PropertyValue{}
			if r.IntN(4) == 0 {
				props["imageFile"] = str("photo" + itoa(posts) + ".jpg")
			} else {
				props["content"] = str("post " + itoa(posts) + " by " + itoa(i))
			}
			addMessage(key, "Post", person(i), created, props)
			edges = append(edges, edge(forum(member[i][r.IntN(len(member[i]))]), key, "CONTAINER_OF", nil))
			for _, t := range distinct(1+r.IntN(2), sh.Tags) {
				edges = append(edges, edge(key, tag(t), "HAS_TAG", nil))
			}
		}
	}
	comments := 0
	for i := range persons {
		for range r.IntN(6) {
			if len(msgs) == 0 {
				break
			}
			parent := msgs[r.IntN(len(msgs))]
			key := "comment:" + itoa(comments)
			comments++
			created := parent.created + 1 + int64(r.IntN(7*dayMillis))
			addMessage(key, "Comment", person(i), created, map[string]lpg.PropertyValue{"content": str("comment " + itoa(comments) + " by " + itoa(i))})
			edges = append(edges, edge(key, parent.key, "REPLY_OF", nil))
			if r.IntN(2) == 0 {
				edges = append(edges, edge(key, tag(r.IntN(sh.Tags)), "HAS_TAG", nil))
			}
		}
	}
	for i := range persons {
		if len(msgs) == 0 {
			break
		}
		for range r.IntN(5) {
			m := msgs[r.IntN(len(msgs))]
			edges = append(edges, edge(person(i), m.key, "LIKES",
				map[string]lpg.PropertyValue{"creationDate": i64(m.created + 1 + int64(r.IntN(30*dayMillis)))}))
		}
	}
	return nodes, edges
}
