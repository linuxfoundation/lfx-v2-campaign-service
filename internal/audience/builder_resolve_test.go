// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package audience

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// kubeConTerms is the event most of these cases classify against: a real LF event name,
// with the "+" and the regional suffix that made the old contiguous-phrase search fail.
var kubeConTerms = NewLastSentTerms("KubeCon + CloudNativeCon North America 2026", "CNCF")

// TestMatchLastSent_AYearStrippedEventNameIsNotOneContiguousTerm pins the regression that
// emptied this endpoint. The event name was searched as ONE substring, so
// "KubeCon + CloudNativeCon North America" had to appear verbatim in an email's name or
// subject for it to be found — and no marketing email is ever named that. The sweep
// returned zero candidates for an event with a full history of sends, and the operator read
// the empty panel as "this event has never been emailed".
func TestMatchLastSent_AYearStrippedEventNameIsNotOneContiguousTerm(t *testing.T) {
	m := MatchLastSent("KubeCon NA 2026 — Registration Open", "", kubeConTerms)

	assert.True(t, m.Matched,
		"an email sharing the event's distinctive token was not found, because the whole event name was matched as one phrase")
	assert.False(t, m.BrandOnly, "the EVENT matched, so this is not a brand fallback")
	assert.Equal(t, 1, m.Overlap, `only "kubecon" overlaps: "na" is dropped as ≤2 chars and "2026" as a year`)
}

// TestMatchLastSent_ScoresSubjectAsWellAsName pins that either field can carry the event.
// The search matched name OR subject while the ranking scored the name ALONE, so a
// subject-only match scored zero and was truncated away behind emails that merely had
// wordier names. An email named "Registration Open" is the same send whichever field the
// event landed in.
func TestMatchLastSent_ScoresSubjectAsWellAsName(t *testing.T) {
	subjectOnly := MatchLastSent("Registration Open", "KubeCon closes Friday", kubeConTerms)
	require.True(t, subjectOnly.Matched, "the event is in the subject and must still count")
	assert.Positive(t, subjectOnly.Overlap,
		"a subject-only match scored zero and lost its place to any email with a wordier name")

	nameOnly := MatchLastSent("KubeCon closes Friday", "Registration Open", kubeConTerms)
	assert.Equal(t, nameOnly.Overlap, subjectOnly.Overlap,
		"the same words in the two fields swapped must rank identically; neither field is privileged")
}

// TestMatchLastSent_AGenericWordAloneIsNotAMatch is the false-positive guard on the
// tokenized rule. Tokenizing is what makes the endpoint find anything at all, but it also
// makes a single common word enough to match — and "summit" is shared by a dozen unrelated
// portfolio sends. A wrong row here is worse than a missing one: the operator builds the
// next audience from what this panel calls precedent.
func TestMatchLastSent_AGenericWordAloneIsNotAMatch(t *testing.T) {
	oss := NewLastSentTerms("Open Source Summit Europe 2026", "LinuxFoundation")

	recap := MatchLastSent("Summit Recap", "", oss)
	assert.False(t, recap.Matched, `"summit" alone is not evidence that an email belongs to this event`)
	assert.Equal(t, 1, recap.Overlap,
		"a generic token still RANKS — it is only barred from admitting a match by itself")

	assert.True(t, MatchLastSent("Open Source Summit EU", "", oss).Matched,
		"three overlapping tokens are an unambiguous match however each one is tiered")
	assert.True(t, MatchLastSent("Summit Europe agenda", "", oss).Matched,
		"two generic tokens together are specific enough, which is why Overlap>=2 also admits")
}

// TestMatchLastSent_AnOrdinaryEnglishWordInTheEventNameIsNotEvidence guards the tier that
// decides the rule, rather than the rule itself. "Distinctive" means nothing more than
// absent from genericEventWords, so an event whose name contains ordinary words —
// "Open Source Summit" — used to leave {open, source} admitting on ONE hit apiece. Every
// probe below came back as precedent for it.
//
// The damage does not stop at the wrong row. A false hit is a non-brand match, so it makes
// the caller drop the brand fallback rows entirely: a weak but honest answer is replaced by
// a confident wrong one, which is the opposite of what this panel is read for.
func TestMatchLastSent_AnOrdinaryEnglishWordInTheEventNameIsNotEvidence(t *testing.T) {
	oss := NewLastSentTerms("Open Source Summit Europe 2026", "LinuxFoundation")

	for _, name := range []string{
		"Registration Open",
		"Open Enrollment for Kubernetes Training",
		"Source Code Newsletter",
	} {
		m := MatchLastSent(name, "", oss)
		assert.False(t, m.Matched,
			"%q shares one ordinary word with the event name, which is not evidence it belongs to it", name)
		assert.Equal(t, 1, m.Overlap, "%q must still RANK on the shared token — it is only barred from admitting", name)
	}

	assert.True(t, MatchLastSent("Open Source Summit - Call for Proposals", "", oss).Matched,
		"the event's own sends must survive: several ordinary words together are specific again")

	// The motivating case must not be collateral damage. A distinctive token still admits on
	// its own, which is the whole reason admission is not a flat two-token minimum.
	kc := NewLastSentTerms("KubeCon + CloudNativeCon North America 2026", "CNCF")
	assert.True(t, MatchLastSent("KubeCon NA 2026 - Registration Open", "", kc).Matched,
		"one DISTINCTIVE token is still a match, even though the event name has two")
}

// TestMatchLastSent_AGenericWordIsNoMoreAdmissibleViaTheBrand closes the same false positive
// on the tier that was still open to it. The brand tier admits on ONE token and reports the
// row as a fallback, so a brand_short carrying a generic word — "Linux Summit Series" — would
// make every portfolio email containing "summit" a brand-only candidate. That is offered
// precisely when the event itself matched nothing and the evidence is at its weakest, which
// is why NewLastSentTerms subtracts the generic set from Brand as well as from Event.
func TestMatchLastSent_AGenericWordIsNoMoreAdmissibleViaTheBrand(t *testing.T) {
	terms := NewLastSentTerms("KubeCon North America 2026", "Linux Summit Series")

	assert.NotContains(t, terms.Brand, "summit",
		"a generic token in brand_short must not survive into the fallback tier")
	assert.NotContains(t, terms.Brand, "series", "nor any other generic token")
	assert.Contains(t, terms.Brand, "linux",
		"the brand's own distinctive tokens must still be there, or the fallback stops working")

	assert.False(t, MatchLastSent("Summit Recap", "", terms).Matched,
		`"summit" reaching the rule through brand_short is the same false positive as through the event name`)
	assert.True(t, MatchLastSent("Linux Newsletter", "", terms).BrandOnly,
		"the brand fallback itself must be unharmed by the subtraction")
}

// TestMatchLastSent_ABrandOnlyHitIsFlaggedAsFallback pins that the brand is reported AS a
// fallback rather than as a match. brand_short is optional and deliberately broad — it
// matches every send in the portfolio — so the caller needs to know a row arrived on the
// brand alone in order to drop it when the event itself matched elsewhere.
func TestMatchLastSent_ABrandOnlyHitIsFlaggedAsFallback(t *testing.T) {
	m := MatchLastSent("CNCF Newsletter", "Monthly roundup", kubeConTerms)

	require.True(t, m.Matched, "the brand is a real last resort for a renamed or first-time event")
	assert.True(t, m.BrandOnly,
		"an unflagged brand hit is indistinguishable from an event match and cannot be demoted")
	assert.Zero(t, m.Overlap, "nothing in the event name matched, so there is nothing to rank on")
}

// TestMatchLastSent_AGenericOnlyHitIsFlaggedAsFallback pins the demotion this endpoint's
// headline defect turned on. An event named entirely in portfolio-common words has an EMPTY
// distinctive tier, so every hit it can ever produce arrives through the Overlap>=2 arm. Left
// unflagged, those hits counted as event matches -- and the caller's `if eventMatches > 0`
// partition then DELETED the brand fallback rows that were the honest answer, on exactly the
// event names that have no distinctive token to find.
func TestMatchLastSent_AGenericOnlyHitIsFlaggedAsFallback(t *testing.T) {
	oss := NewLastSentTerms("Open Source Summit", "LinuxFoundation")
	require.Empty(t, oss.Event,
		"precondition: an all-common name has no distinctive tier, so only the generic arm can admit")

	m := MatchLastSent("Open Source Newsletter", "Summit highlights", oss)

	require.True(t, m.Matched, "two generic tokens are specific enough to admit")
	assert.True(t, m.Fallback,
		"an unflagged generic hit counts as an event match and deletes the brand rows that were the real answer")
	assert.False(t, m.BrandOnly, "it arrived on the event's own generic tokens, not on the brand")
}

// TestNewLastSentTerms_DropsTheYearAndTheStopwords pins what the tiers are built from. The
// year has to go: "KubeCon Europe 2026" would otherwise find only THIS year's emails, and
// this year's is precisely the edition that has not been sent yet.
func TestNewLastSentTerms_DropsTheYearAndTheStopwords(t *testing.T) {
	terms := NewLastSentTerms("KubeCon Europe 2026", "CNCF")

	assert.Equal(t, map[string]struct{}{"kubecon": {}}, terms.Event,
		"only the distinctive token belongs to the tier that can admit a match alone")
	assert.Equal(t, map[string]struct{}{"europe": {}}, terms.Generic,
		"a region recurs across the portfolio and must rank without admitting")
	assert.Equal(t, map[string]struct{}{"cncf": {}}, terms.Brand)
	assert.False(t, MatchLastSent("KubeCon Europe 2026", "", terms).Overlap > 2,
		"the year must not be a term of its own, or only the unsent edition would match")

	// A brand token that is ALSO an event token is the event match, not a second tier of
	// evidence — otherwise the fallback claims credit for a hit the event name explains,
	// and every event-matching row would be demoted as brand-only.
	shared := NewLastSentTerms("CNCF Project Update", "CNCF")
	assert.NotContains(t, shared.Brand, "cncf")
	assert.False(t, MatchLastSent("CNCF Project Update", "", shared).BrandOnly)
}

// TestNewLastSentTerms_AnEmptyEventNameMatchesNothing pins that no evidence is not a match.
// An event with no name and no brand yields empty tiers, and an empty term set must reject
// every candidate rather than accept every one — the same rule the resolvers above hold to.
func TestNewLastSentTerms_AnEmptyEventNameMatchesNothing(t *testing.T) {
	terms := NewLastSentTerms("", "")

	assert.Empty(t, terms.Event)
	assert.Empty(t, terms.Generic)
	assert.Empty(t, terms.Brand)
	assert.False(t, MatchLastSent("KubeCon NA 2026", "Registration Open", terms).Matched,
		"empty terms accepted an arbitrary email, which would present an unrelated send as precedent")
}

// TestStripYear_RemovesTheEditionAndClosesTheGap pins the helper both tiers are built on.
// It is not only a delete: leaving the double space behind would tokenize the same but
// reads as a different name everywhere the term is logged or displayed.
func TestStripYear_RemovesTheEditionAndClosesTheGap(t *testing.T) {
	assert.Equal(t, "KubeCon Europe", StripYear("KubeCon Europe 2026"))
	assert.Equal(t, "KubeCon Europe", StripYear("KubeCon 2026 Europe"))
	assert.Equal(t, "KubeCon Europe", StripYear("KubeCon Europe"), "a name with no year is unchanged")
	assert.Equal(t, "Room 404 Sessions", StripYear("Room 404 Sessions"),
		"only a four-digit 19xx/20xx year is an edition; an arbitrary number is part of the name")
}

// agntconJapan is the event behind the report that motivated edition matching: its
// last-sent panel listed AGNTCon NA, Open Source Summit Japan and PyTorch Day Japan.
var agntconJapan = NewLastSentTerms("AGNTCon + MCPCon Japan 2026", "LF")

// TestMatchLastSent_ALocationAloneIsNotEvidence pins that sharing "Japan" does not make
// another event's send precedent for this one.
func TestMatchLastSent_ALocationAloneIsNotEvidence(t *testing.T) {
	for _, name := range []string{
		"Open Source Summit Japan 2025 - Registration Open",
		"PyTorch Day Japan - Save the Date",
	} {
		assert.False(t, MatchLastSent(name, "", agntconJapan).Matched,
			"%q shares only the location with AGNTCon Japan", name)
	}
	assert.True(t, MatchLastSent("AGNTCon Japan - Early Bird Ends", "", agntconJapan).Matched,
		"the event's own send must still match")
	assert.True(t, MatchLastSent("MCPCon speakers announced", "", agntconJapan).Matched,
		"a send that names no region is not evidence of another edition")
}

// TestMatchLastSent_AnotherEditionOfTheSameSeriesIsRejected pins that a distinctive
// series token does not carry a send across editions.
func TestMatchLastSent_AnotherEditionOfTheSameSeriesIsRejected(t *testing.T) {
	for _, name := range []string{
		"AGNTCon North America - Registration Open",
		"AGNTCon NA 2026 - Last Chance",
		"AGNTCon + MCPCon Europe CFP",
	} {
		assert.False(t, MatchLastSent(name, "", agntconJapan).Matched,
			"%q is a different edition of AGNTCon", name)
	}
	assert.True(t, MatchLastSent("KubeCon NA 2026 - Registration Open", "", kubeConTerms).Matched,
		"NA is the event's own region for KubeCon North America")
	assert.False(t, MatchLastSent("KubeCon Latin America CFP", "", kubeConTerms).Matched,
		"Latin America is LATAM, not North America")

	unplaced := NewLastSentTerms("AGNTCon 2026", "LF")
	assert.True(t, MatchLastSent("AGNTCon NA - Registration Open", "", unplaced).Matched,
		"an event with no region has no edition to protect")
}

// TestMatchesStandardSuppression_NormalisesSeparatorsQuartersAndSuffix pins the fix for
// four of six hygiene rows reporting "not found" for lists that exist in the portal.
func TestMatchesStandardSuppression_NormalisesSeparatorsQuartersAndSuffix(t *testing.T) {
	accept := map[string]string{
		"LF Events GDPR Suppression - 26Q1":    "LF Events GDPR Suppression",
		"LF Europe GDPR Suppression (Q2 2026)": "LF Europe GDPR Suppression",
		"LF Master Exclusion List":             "LF Master Exclusion",
		"LF_Events_Suppression_List":           "LF Events Suppression List",
		"LF Global Opt Outs":                   "LF Global Opt-Outs",
		"lf europe global opt-outs":            "LF Europe Global Opt-Outs",
		"26Q2-Kernel-Domain-Contacts":          "Kernel Domain Contacts",
		"Persona Linux Kernel":                 "Persona Linux Kernel",
		"Q1 2026 - LF - kernel.org Contacts":   "LF kernel.org Contacts",
	}
	for name, term := range accept {
		assert.True(t, MatchesStandardSuppression(name, term), "%q should satisfy %q", name, term)
	}
	reject := map[string]string{
		"LF Events Suppression List":                   "LF Events GDPR Suppression",
		"LF Global Opt-Outs - without Internal Emails": "LF Global Opt-Outs",
		"AAIF LF Global Opt-Outs":                      "LF Global Opt-Outs",
		"LF Training Global Opt-Outs":                  "LF Global Opt-Outs",
		"Kernel Domain Contacts - Registrants":         "Kernel Domain Contacts",
		"Open Source Summit kernel.org Contacts":       "LF kernel.org Contacts",
		"anything":                                     "   ",
	}
	for name, term := range reject {
		assert.False(t, MatchesStandardSuppression(name, term), "%q must not satisfy %q", name, term)
	}
}

func TestLastSentMatchReason(t *testing.T) {
	terms := NewLastSentTerms("AGNTCon + MCPCon Japan", "CNCF")
	assert.Equal(t, LastSentReasonName, LastSentMatchReason("Complimentary Ticket to AGNTCon + MCPCon Japan", "", terms))
	assert.Equal(t, LastSentReasonSubject, LastSentMatchReason("26Q3 - CNCF - Newsletter Pytorch emailer", "Join us at AGNTCon Japan", terms),
		"a newsletter that promoted the event is listed for its subject, and says so")
	assert.Equal(t, LastSentReasonBrand, LastSentMatchReason("CNCF Monthly Newsletter", "Roundup", terms))
	assert.Empty(t, LastSentMatchReason("Unrelated", "Nothing", terms))
}

// A master composed under today's default name, which carries no "Master" tag, is found again
// by the existing-master lookup; the earlier "Master" names still are; an ordinary list sharing
// the event's words, or another event's composed name, is not.
func TestMatchesExistingMaster_RecognisesTodaysAndEarlierNames(t *testing.T) {
	now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
	const brand, event = "CNCF", "KubeCon Europe"
	keywords := EventKeywords(event)
	identity := EventIdentity{Name: event, BrandShort: brand, Dates: []string{"2026-03-17"}}
	composed := MasterListName(identity, "", now)
	require.Equal(t, "26Q1 - CNCF - KubeCon Europe", composed, "precondition: today's default name")

	for _, name := range []string{
		composed,
		WithFingerprint(composed, SelectionFingerprint([]string{"1"}, []string{"2"})),
		MasterListName(EventIdentity{Name: event, Dates: identity.Dates}, "", now),
		"25Q1 - CNCF - KubeCon Europe 2025",
		"26q1 - cncf - kubecon europe",
		"26Q1 - CNCF - KubeCon Europe - Master",
		"KubeCon Europe Master",
	} {
		assert.True(t, MatchesExistingMaster(name, brand, event, keywords), name)
	}
	for _, name := range []string{
		"26Q1 - CNCF - KubeCon Europe - Registrants",
		"26Q1 - CNCF - KubeCon Europe - Combined Suppression",
		"26Q1 - CNCF - KubeCon China",
		"KubeCon Europe 2026 Speakers",
		"CNCF - KubeCon Europe",
	} {
		assert.False(t, MatchesExistingMaster(name, brand, event, keywords), name)
	}

	probes := ExistingMasterProbes(brand, event)
	assert.Contains(t, probes, "KubeCon Europe Master", "earlier names are still searched for")
	assert.Contains(t, probes, "CNCF - KubeCon Europe", "today's names are searched for too")
}
