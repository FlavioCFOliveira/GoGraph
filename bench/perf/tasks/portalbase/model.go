package portalbase

import (
	"math"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// Node labels of docs/benchmarks/portalbase-dataset.md § 5.2.
const (
	LContract              = "Contract"
	LProcedure             = "Procedure"
	LLot                   = "Lot"
	LAwardCriterion        = "AwardCriterion"
	LAnnouncement          = "Announcement"
	LAnnouncementLot       = "AnnouncementLot"
	LModification          = "Modification"
	LRegistryEntry         = "RegistryEntry"
	LEntity                = "Entity"
	LCPV                   = "CPV"
	LNutsRegion            = "NutsRegion"
	LCountry               = "Country"
	LDistrict              = "District"
	LMunicipality          = "Municipality"
	LProcedureType         = "ProcedureType"
	LContractType          = "ContractType"
	LFrameworkAgreement    = "FrameworkAgreement"
	LLegalGround           = "LegalGround"
	LLegalRegime           = "LegalRegime"
	LWrittenContractWaiver = "WrittenContractWaiver"
	LEndReason             = "EndReason"
	LSpecialMeasure        = "SpecialMeasure"
	LDirectAwardReason     = "DirectAwardReason"
	LContractStatus        = "ContractStatus"
	LEntityType            = "EntityType"
	LActivity              = "Activity"
	LAnnouncementActType   = "AnnouncementActType"
	LAnnouncementModel     = "AnnouncementModel"
	LModificationGround    = "ModificationGround"
	LModificationActType   = "ModificationActType"
	LAwardCriterionType    = "AwardCriterionType"
	LAwardFactorType       = "AwardFactorType"
	LWeightingMethod       = "WeightingMethod"
)

// Relationship types of § 5.3.
const (
	RInProcedure           = "IN_PROCEDURE"
	ROfProcedureType       = "OF_PROCEDURE_TYPE"
	ROfContractType        = "OF_CONTRACT_TYPE"
	ROfAnnouncementActType = "OF_ANNOUNCEMENT_ACT_TYPE"
	RAwardedBy             = "AWARDED_BY"
	RAwardedTo             = "AWARDED_TO"
	RHadBidder             = "HAD_BIDDER"
	RInvited               = "INVITED"
	RPublishedBy           = "PUBLISHED_BY"
	RSubcontractedTo       = "SUBCONTRACTED_TO"
	RDescribes             = "DESCRIBES"
	RInCountry             = "IN_COUNTRY"
	RLocatedIn             = "LOCATED_IN"
	ROfEntityType          = "OF_ENTITY_TYPE"
	RInActivity            = "IN_ACTIVITY"
	RClassifiedAs          = "CLASSIFIED_AS"
	RParent                = "PARENT"
	RExecutedIn            = "EXECUTED_IN"
	RPartOf                = "PART_OF"
	RInNuts                = "IN_NUTS"
	RUnderFramework        = "UNDER_FRAMEWORK"
	RGroundedOn            = "GROUNDED_ON"
	RUnderRegime           = "UNDER_REGIME"
	RWaivesWrittenContract = "WAIVES_WRITTEN_CONTRACT"
	REndedBy               = "ENDED_BY"
	RUnderSpecialMeasure   = "UNDER_SPECIAL_MEASURE"
	RHasDirectAwardReason  = "HAS_DIRECT_AWARD_REASON"
	RHasStatus             = "HAS_STATUS"
	RHasLot                = "HAS_LOT"
	RHasCriterion          = "HAS_CRITERION"
	ROfCriterionType       = "OF_CRITERION_TYPE"
	ROfFactorType          = "OF_FACTOR_TYPE"
	RWeightedBy            = "WEIGHTED_BY"
	RAnnouncedIn           = "ANNOUNCED_IN"
	ROfActType             = "OF_ACT_TYPE"
	ROfModel               = "OF_MODEL"
	RPrecededBy            = "PRECEDED_BY"
	RModifiedBy            = "MODIFIED_BY"
	RHasModificationGround = "HAS_MODIFICATION_GROUND"
)

// keyProps maps every label to its key property (§ 5.2, UNIQUE).
var keyProps = map[string]string{
	LContract: "contractId", LProcedure: "procedureId", LLot: "lotKey", LAwardCriterion: "criterionKey",
	LAnnouncement: "announcementId", LAnnouncementLot: "lotKey", LModification: "modificationKey",
	LRegistryEntry: "registryRow", LEntity: "key", LCPV: "code", LNutsRegion: "code", LCountry: "key",
	LDistrict: "key", LMunicipality: "key", LProcedureType: "name", LContractType: "name",
	LFrameworkAgreement: "number", LLegalGround: "text", LLegalRegime: "text", LWrittenContractWaiver: "text",
	LEndReason: "text", LSpecialMeasure: "text", LDirectAwardReason: "text", LContractStatus: "name",
	LEntityType: "name", LActivity: "name", LAnnouncementActType: "name", LAnnouncementModel: "name",
	LModificationGround: "text", LModificationActType: "name", LAwardCriterionType: "name",
	LAwardFactorType: "name", LWeightingMethod: "name",
}

// Labels returns the 33 labels in § 5.2 order.
func Labels() []string {
	return []string{LContract, LProcedure, LLot, LAwardCriterion, LAnnouncement, LAnnouncementLot, LModification,
		LRegistryEntry, LEntity, LCPV, LNutsRegion, LCountry, LDistrict, LMunicipality, LProcedureType, LContractType,
		LFrameworkAgreement, LLegalGround, LLegalRegime, LWrittenContractWaiver, LEndReason, LSpecialMeasure,
		LDirectAwardReason, LContractStatus, LEntityType, LActivity, LAnnouncementActType, LAnnouncementModel,
		LModificationGround, LModificationActType, LAwardCriterionType, LAwardFactorType, LWeightingMethod}
}

// RelTypes returns the 39 distinct relationship types of § 5.3 (the doc's
// 43 rows count a type once per endpoint pair).
func RelTypes() []string {
	return []string{RInProcedure, ROfProcedureType, ROfContractType, ROfAnnouncementActType, RAwardedBy, RAwardedTo,
		RHadBidder, RInvited, RPublishedBy, RSubcontractedTo, RDescribes, RInCountry, RLocatedIn, ROfEntityType,
		RInActivity, RClassifiedAs, RParent, RExecutedIn, RPartOf, RInNuts, RUnderFramework, RGroundedOn, RUnderRegime,
		RWaivesWrittenContract, REndedBy, RUnderSpecialMeasure, RHasDirectAwardReason, RHasStatus, RHasLot,
		RHasCriterion, ROfCriterionType, ROfFactorType, RWeightedBy, RAnnouncedIn, ROfActType, ROfModel, RPrecededBy,
		RModifiedBy, RHasModificationGround}
}

// Volumes is a graph's node count per label and relationship count per type.
//
// A Volumes is not safe for concurrent mutation; it is read-only once a load
// returns it.
type Volumes struct {
	Nodes map[string]int64
	Rels  map[string]int64
}

func newVolumes() Volumes {
	return Volumes{Nodes: make(map[string]int64, 40), Rels: make(map[string]int64, 48)}
}

// TotalNodes returns the sum of the node counts.
func (v Volumes) TotalNodes() int64 {
	var n int64
	for _, c := range v.Nodes {
		n += c
	}
	return n
}

// TotalRels returns the sum of the relationship counts.
func (v Volumes) TotalRels() int64 {
	var n int64
	for _, c := range v.Rels {
		n += c
	}
	return n
}

// DocVolumes returns the measured volumes of the full 2026-12-06 snapshot,
// docs/benchmarks/portalbase-dataset.md § 5.2 and § 5.3 (relationship rows of
// one type summed over their endpoint pairs).
func DocVolumes() Volumes {
	return Volumes{
		Nodes: map[string]int64{
			LContract: 2309350, LProcedure: 1950290, LLot: 2787819, LAwardCriterion: 3945999, LAnnouncement: 270207,
			LAnnouncementLot: 691691, LModification: 91467, LRegistryEntry: 218667, LEntity: 271911, LCPV: 7890,
			LNutsRegion: 682, LCountry: 182, LDistrict: 23, LMunicipality: 311, LProcedureType: 21, LContractType: 8,
			LFrameworkAgreement: 2994, LLegalGround: 287, LLegalRegime: 66, LWrittenContractWaiver: 19, LEndReason: 6,
			LSpecialMeasure: 10, LDirectAwardReason: 2, LContractStatus: 2, LEntityType: 19, LActivity: 10,
			LAnnouncementActType: 5, LAnnouncementModel: 17, LModificationGround: 51, LModificationActType: 4,
			LAwardCriterionType: 4, LAwardFactorType: 11, LWeightingMethod: 1,
		},
		Rels: map[string]int64{
			RInProcedure: 2309350, ROfProcedureType: 1950285, ROfContractType: 2331615 + 248622,
			ROfAnnouncementActType: 274710, RAwardedBy: 2313882, RAwardedTo: 2351518, RHadBidder: 3512384,
			RInvited: 3787910, RPublishedBy: 270374, RSubcontractedTo: 16437, RDescribes: 218667,
			RInCountry: 245918 + 215919, RLocatedIn: 28440, ROfEntityType: 935, RInActivity: 806,
			RClassifiedAs: 2352982 + 279109 + 509162, RParent: 7845 + 648, RExecutedIn: 2679033, RPartOf: 334,
			RInNuts: 917580, RUnderFramework: 276267, RGroundedOn: 2267268, RUnderRegime: 2309296,
			RWaivesWrittenContract: 727231 + 5147, REndedBy: 774765, RUnderSpecialMeasure: 7608,
			RHasDirectAwardReason: 755816, RHasStatus: 1434, RHasLot: 2787819 + 691691, RHasCriterion: 3945999,
			ROfCriterionType: 2722360, ROfFactorType: 2536547, RWeightedBy: 1203558, RAnnouncedIn: 272786,
			ROfActType: 270207 + 91467, ROfModel: 270207, RPrecededBy: 9604, RModifiedBy: 91467,
			RHasModificationGround: 91467,
		},
	}
}

// vkind is the kind of a model value.
type vkind uint8

const (
	vString vkind = iota + 1
	vInt
	vFloat
	vBool
	vDate
	vList
)

// val is one property value of the model, independent of lpg so the parse
// task can digest it without building graph values. A date is held as days
// since 1970-01-01; a list is a list of strings (the only list kind the
// model has).
type val struct {
	k vkind
	s string
	n int64
	f float64
	l []string
}

func vStr(s string) val       { return val{k: vString, s: s} }
func vI64(n int64) val        { return val{k: vInt, n: n} }
func vF64(f float64) val      { return val{k: vFloat, f: f} }
func vBoolean(b bool) val     { return val{k: vBool, n: b2i(b)} }
func vDays(d int64) val       { return val{k: vDate, n: d} }
func vStrings(l []string) val { return val{k: vList, l: l} }
func b2i(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// lpg converts v to a graph property value.
func (v val) lpg() lpg.PropertyValue {
	switch v.k {
	case vString:
		return lpg.StringValue(v.s)
	case vInt:
		return lpg.Int64Value(v.n)
	case vFloat:
		return lpg.Float64Value(v.f)
	case vBool:
		return lpg.BoolValue(v.n != 0)
	case vDate:
		return lpg.DateValue(time.Unix(v.n*86400, 0).UTC())
	default:
		elems := make([]lpg.PropertyValue, len(v.l))
		for i, s := range v.l {
			elems[i] = lpg.StringValue(s)
		}
		return lpg.ListValue(elems)
	}
}

// prop is one property of a node or relationship.
type prop struct {
	key string
	v   val
}

// digest is a 64-bit FNV-1a over everything a load emits, in emission order,
// so two loads of the same input give the same digest (determinism contract,
// docs/benchmark-framework.md § 5).
type digest uint64

const (
	fnvOffset = 14695981039346656037
	fnvPrime  = 1099511628211
)

func newDigest() digest { return fnvOffset }

func (d *digest) byte(b byte) { *d = (*d ^ digest(b)) * fnvPrime }

func (d *digest) str(s string) {
	h := *d
	for i := 0; i < len(s); i++ {
		h = (h ^ digest(s[i])) * fnvPrime
	}
	h = (h ^ 0xff) * fnvPrime // terminator: "ab"+"c" differs from "a"+"bc"
	*d = h
}

func (d *digest) u64(x uint64) {
	h := *d
	for i := 0; i < 8; i++ {
		h = (h ^ digest(byte(x>>(8*i)))) * fnvPrime //nolint:gosec // G115: byte extraction truncates by design
	}
	*d = h
}

func (d *digest) props(ps []prop) {
	d.u64(uint64(len(ps)))
	for i := range ps {
		d.str(ps[i].key)
		v := &ps[i].v
		d.byte(byte(v.k))
		switch v.k {
		case vString:
			d.str(v.s)
		case vInt, vBool, vDate:
			d.u64(uint64(v.n)) //nolint:gosec // G115: a bit pattern
		case vFloat:
			d.u64(math.Float64bits(v.f))
		case vList:
			d.u64(uint64(len(v.l)))
			for _, s := range v.l {
				d.str(s)
			}
		}
	}
}
