// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package audience

import (
	"regexp"
	"strings"
)

// ---------------------------------------------------------------------------
// Name-search predicates (LFXV2-2770)
//
// Every one of these exists because HubSpot's list search matches LOOSELY and
// returns at most 20 hits with no recency ordering. A search for
// "KubeCon Suppression" happily returns a different event's list, and accepting it
// would exclude exactly the people the send is for. So each tier of list is probed
// by a pattern and then accepted only against an explicit predicate — the probe
// finds candidates, the predicate decides.
//
// The probes and predicates are separated from the searching so both can be tested
// without a HubSpot client, and so the reason a candidate was REJECTED is
// inspectable rather than buried in a filter chain.
// ---------------------------------------------------------------------------

// SharesKeyword reports whether a name shares at least one content word with the
// event — the weakest honest link between a search hit and this event.
//
// An EMPTY keyword set matches nothing. This differs from IsPlausibleCandidate's
// callers on purpose: with no event identity there is no evidence, and treating
// "no evidence" as "matches" would accept every suppression list in the portal for
// an event we could not name.
func SharesKeyword(name string, keywords map[string]struct{}) bool {
	if len(keywords) == 0 {
		return false
	}
	return IsPlausibleCandidate(name, keywords)
}

// MatchesStandardSuppression accepts a hit for one of the fixed portfolio-wide
// hygiene lists.
//
// The name must EQUAL the search term once both are normalised: lowercased, quarter
// codes ("26Q1", "Q1 2026") and years removed, separator runs ("-", "_", "|",
// brackets) collapsed to one space, and a trailing "list"/"lists" dropped.
//
// Equality rather than containment is deliberate in both directions. A verbatim
// substring test missed every real list whose separators or suffix drifted from the
// convention -- "LF Events GDPR Suppression - 26Q1" or "LF Master Exclusion List" --
// so four of the six rows reported "not found in this portal" for lists that exist.
// And containment is what would let "LF Global Opt-Outs - without Internal Emails",
// or "LF Events Suppression List" for the GDPR row, stand in for the real list, which
// an operator would then read as that hygiene list being applied when it is not.
func MatchesStandardSuppression(name, searchTerm string) bool {
	term := normaliseSuppressionName(searchTerm)
	return term != "" && normaliseSuppressionName(name) == term
}

var (
	suppressionQuarterRE = regexp.MustCompile(`\b(\d{2}q[1-4]|q[1-4]\s*(19|20)?\d{2})\b`)
	suppressionSepRE     = regexp.MustCompile(`[^a-z0-9]+`)
)

// normaliseSuppressionName reduces a list name to the words that identify it.
func normaliseSuppressionName(name string) string {
	lower := strings.ToLower(name)
	lower = suppressionQuarterRE.ReplaceAllString(lower, " ")
	lower = yearRE.ReplaceAllString(lower, " ")
	lower = strings.TrimSpace(suppressionSepRE.ReplaceAllString(lower, " "))
	for _, suffix := range []string{" lists", " list"} {
		lower = strings.TrimSuffix(lower, suffix)
	}
	return lower
}

// BrandOptOutProbe is the search for a brand's own global opt-out list, e.g.
// "CNCF Global Opt Out". Empty when there is no brand to probe with.
func BrandOptOutProbe(brandShort string) string {
	if brand := strings.TrimSpace(brandShort); brand != "" {
		return brand + " Global Opt"
	}
	return ""
}

// BrandOptOutLabel is the operator-facing label for that list.
func BrandOptOutLabel(brandShort string) string {
	return strings.TrimSpace(brandShort) + " Global Opt-Outs"
}

// MatchesBrandOptOut requires both the brand and "opt" in the name. The brand
// alone would match the brand's own audience lists; "opt" alone would match
// another brand's.
func MatchesBrandOptOut(name, brandShort string) bool {
	brand := strings.ToLower(strings.TrimSpace(brandShort))
	if brand == "" || TestOrStaffList(name) {
		return false
	}
	lower := strings.ToLower(name)
	return strings.Contains(lower, brand) && strings.Contains(lower, "opt")
}

// EventSuppressionProbes are the searches for an event's own suppression list,
// carried over from a prior edition.
//
// The highest-value suppression pick when it exists: it already bundles that
// event's registrant and unsubscribe exclusions.
func EventSuppressionProbes(eventName string) []string {
	event := strings.TrimSpace(eventName)
	if event == "" {
		return nil
	}
	return []string{event + " Suppression", event + " Exclusion"}
}

// EventSuppressionLabel is the operator-facing label for that list.
func EventSuppressionLabel(eventName string) string {
	return strings.TrimSpace(eventName) + " Suppression"
}

// MatchesEventSuppression requires BOTH that the name is about this event and nothing else
// (namesOnlyTheEvent) AND a suppression word in the name.
//
// Either test alone matches the event's own AUDIENCE lists — and excluding those
// would suppress exactly the people the send is for, producing an empty or
// near-empty audience that still looks like a successful build.
func MatchesEventSuppression(name string, keywords map[string]struct{}) bool {
	return MatchesBrandEventSuppression(name, keywords, nil)
}

// MatchesBrandEventSuppression is MatchesEventSuppression for a caller that knows the event's
// brand: a list named under the "<quarter> - <brand> - <event>" convention carries the brand's
// words (brandWords), which are then allowed beside the event's. They never stand in for the
// event's own: at least one word of the name must be the EVENT's, so the brand's opt-out list
// ("CNCF Global Opt-Outs"), which has its own row, is not also the event's suppression row.
func MatchesBrandEventSuppression(name string, keywords, brandWords map[string]struct{}) bool {
	return namesOnlyTheEvent(name, keywords, brandWords) && hasGenericSuppressionHint(name) && !isStandingOrStandardName(name) && !TestOrStaffList(name)
}

// eventSuppressionNoise are the words of a suppression list's name that say what KIND of list it
// is, not WHICH event it is for, beyond the suppression wording itself: list-kind words and the
// portfolio's own labels. They are set aside when a name is held against the event's words. The
// suppression wording is NOT listed here: isEventSuppressionNoise reads it from
// suppressionNameHints, the vocabulary hasGenericSuppressionHint recognises, so a word that
// qualifies a list as a suppression ("unsubscribed", "bounced") can never also disqualify it as
// another event's. A second hand-written list did exactly that: "KubeCon - Bounced Contacts" was
// recognised as a suppression and then refused as not the event's, over "bounced" and "contacts".
var eventSuppressionNoise = map[string]struct{}{
	"exclude": {}, "outs": {}, "emails": {}, "casl": {}, "gdpr": {}, "list": {}, "lists": {}, "last": {}, "chance": {},
	"event": {}, "events": {}, "master": {}, "registrants": {}, "global": {}, "without": {}, "internal": {},
	"contact": {}, "contacts": {},
}

// suppressionHintWords are the single words of suppressionNameHints, so the words of a multiword
// hint ("do not email", "opt out") are noise one at a time where the hint itself, held against
// one word, would never match.
var suppressionHintWords = func() map[string]struct{} {
	out := map[string]struct{}{}
	for _, hint := range suppressionNameHints {
		for _, w := range nameTokens(hint) {
			out[w] = struct{}{}
		}
	}
	return out
}()

// isEventSuppressionNoise reports whether a word of a list's name says what kind of list it is
// rather than which event it is for: a word carrying a suppression hint ("suppressions",
// "unsubscribed", "bounced"), a word of a multiword hint, or one of eventSuppressionNoise.
func isEventSuppressionNoise(word string) bool {
	if _, ok := eventSuppressionNoise[word]; ok {
		return true
	}
	if _, ok := suppressionHintWords[word]; ok {
		return true
	}
	return containsAny(word, suppressionNameHints)
}

// namesOnlyTheEvent reports whether every word of the name that says which event the list is
// for is a word of the event (keywords) or of its brand (brandWords, nil for none), and at least
// one is the event's. Quarter codes and years are set aside, as normaliseSuppressionName does, so
// an earlier edition's list is found; the suppression wording and the list-kind words are set
// aside as isEventSuppressionNoise says.
//
// One shared word was the test before, and "Open Source Forum" (ASWF) was handed the OpenSSF
// "European Open Source Security Forum - Last Chance Suppression List" as its own: every word of
// the event is in that name, with another event's words between them, and it was ticked by
// default. A sibling event's list always carries a word this event does not have ("openssf",
// "european", "security"); the event's own list, under any convention this portal has used,
// does not ("KubeCon - LF Events Suppression List", "OSS Korea 2026 - Do_Not_Email").
func namesOnlyTheEvent(name string, keywords, brandWords map[string]struct{}) bool {
	if len(keywords) == 0 {
		return false
	}
	shared := false
	for word := range EventKeywords(normaliseSuppressionName(name)) {
		if isEventSuppressionNoise(word) {
			continue
		}
		if _, ok := keywords[word]; ok {
			shared = true
			continue
		}
		if _, ok := brandWords[word]; !ok {
			return false
		}
	}
	return shared
}

// ExistingMasterProbes are the searches for master lists already built for this
// event. The "Master" probes find lists named under the earlier convention, which the brand
// appears in inconsistently; the bare probes find today's, which MasterListName names
// "<quarter> - <brand> - <event>" with no list-kind tag.
func ExistingMasterProbes(brandShort, eventName string) []string {
	event := strings.TrimSpace(eventName)
	if event == "" {
		return nil
	}
	probes := []string{event + " Master"}
	brand := strings.TrimSpace(brandShort)
	if brand != "" {
		probes = append(probes, brand+" "+event+" Master", brand+" - "+event)
	}
	return append(probes, event)
}

// MatchesExistingMaster reports whether a list found by ExistingMasterProbes is a master for
// this event family.
//
// A name under the earlier convention needs "master" plus a keyword overlap, so an unrelated
// event's master list cannot appear as this event's. A name under today's convention carries
// no such word, so it must instead BE a name MasterListName builds for this event: a quarter
// code, optionally the brand, then the event (years set aside, so last edition's master is
// found too), with at most the selection fingerprint resolveComposeNames appends. An ordinary
// list sharing the event's words ("26Q3 - KubeCon NA 2026 - Registrants") has another
// segment and stays out.
func MatchesExistingMaster(name, brandShort, eventName string, keywords map[string]struct{}) bool {
	if strings.Contains(strings.ToLower(name), "master") && SharesKeyword(name, keywords) {
		return true
	}
	return isComposedMasterName(name, brandShort, eventName)
}

// composedMasterRE splits a MasterListName with a blank suffix: the quarter code, the rest, and
// an optional "(<8 hex>)" SelectionFingerprint tag.
var composedMasterRE = regexp.MustCompile(`(?i)^\d{2}Q[1-4] - (.+?)(?: \([0-9a-f]{8}\))?$`)

func isComposedMasterName(name, brandShort, eventName string) bool {
	event := StripYear(eventName)
	if event == "" {
		return false
	}
	m := composedMasterRE.FindStringSubmatch(strings.TrimSpace(name))
	if m == nil {
		return false
	}
	rest := StripYear(m[1])
	if strings.EqualFold(rest, event) {
		return true
	}
	brand := strings.TrimSpace(brandShort)
	return brand != "" && strings.EqualFold(rest, StripYear(brand+" - "+event))
}

// ---------------------------------------------------------------------------
// Last-sent search terms
// ---------------------------------------------------------------------------

// StripYear removes every four-digit year from a search term.
//
// "KubeCon Europe 2026" finds only THIS year's emails — and this year's is exactly
// the one that has not been sent yet. Stripping the year is what surfaces last
// edition's send, which is the entire point of the last-sent section.
func StripYear(term string) string {
	return strings.Join(strings.Fields(yearRE.ReplaceAllString(term, " ")), " ")
}

// genericEventWords are event-name tokens too COMMON to admit a match on their own.
//
// They are not stopwords -- they carry real meaning and they still RANK (see
// LastSentMatch.Overlap). What they cannot do is establish that a candidate belongs to
// this event: "Summit Recap" shares "summit" with "Open Source Summit" and with a dozen
// unrelated portfolio sends, and an operator reads the last-sent panel as precedent for
// the audience they are about to build.
//
// Kept deliberately small, in the same shape as stopwords and suppressionNameHints. A
// token belongs here only when it recurs across DIFFERENT events in the portfolio.
//
// Membership in this set is the WHOLE definition of "distinctive", and the second row is
// what that costs if it is read as a list of event-format words. "Open Source Summit"
// leaves {open, source} as distinctive, one of which admits alone -- so "Registration
// Open", "Open Enrollment for Kubernetes Training" and "Source Code Newsletter" were all
// returned as precedent for it, and each one, being a non-brand match, also DELETED the
// brand fallback rows that were the honest answer. They recur across LF events exactly as
// the rule above requires, so they belong here; they are listed apart only because nothing
// about them looks like an event format.
//
// Brand words are deliberately NOT here even when they recur. Subtracting "linux" would
// empty the fallback tier for every Linux Foundation event, and the fallback is what
// answers a renamed or first-time edition.
var genericEventWords = map[string]struct{}{
	"summit": {}, "conference": {}, "con": {}, "forum": {}, "expo": {}, "festival": {},
	"world": {}, "international": {}, "annual": {}, "virtual": {}, "online": {},
	"day": {}, "days": {}, "north": {}, "america": {}, "europe": {}, "asia": {},
	"emea": {}, "apac": {}, "event": {}, "events": {}, "series": {},
	"open": {}, "source": {}, "cloud": {}, "native": {}, "tech": {},
	// Places. An edition's location is the LEAST distinctive thing in its name: "Japan" is
	// shared by AGNTCon Japan, Open Source Summit Japan and PyTorch Day Japan, and admitting
	// on it alone made the last-sent panel for one of them list all three. Where an edition
	// is held is judged separately, by editionRegions.
	"japan": {}, "china": {}, "india": {}, "korea": {}, "latin": {}, "latam": {},
	"africa": {}, "australia": {}, "tokyo": {},
}

// editionRegionAliases maps a location token to the edition region it names.
//
// Not region.go's countryToRegion: that table groups countries into MARKETING regions for
// widening an audience, where Japan and China are both APAC. An edition is finer than
// that -- AGNTCon Japan and a China edition are different events -- so this map keeps
// each edition location apart. Two-letter
// tokens ("na", "eu") are here on purpose: EventKeywords drops them, but "KubeCon NA" is
// how the portfolio names the North America edition in almost every send.
var editionRegionAliases = map[string]string{
	"japan": "japan", "tokyo": "japan", "yokohama": "japan", "jp": "japan",
	"china": "china", "shanghai": "china", "beijing": "china", "hong": "china",
	"india": "india", "bangalore": "india", "bengaluru": "india", "mumbai": "india", "delhi": "india",
	"korea": "korea", "seoul": "korea",
	"europe": "europe", "eu": "europe", "emea": "europe", "amsterdam": "europe", "paris": "europe",
	"london": "europe", "dublin": "europe", "vienna": "europe", "berlin": "europe", "bilbao": "europe",
	"prague": "europe",
	"na":     "north_america", "usa": "north_america", "america": "north_america",
	"latam": "latam", "latin": "latam",
	"africa":    "africa",
	"australia": "australia", "anz": "australia", "sydney": "australia",
}

var regionWordRE = regexp.MustCompile(`[a-z]+`)

// editionRegions is the set of edition regions a piece of text names. "Latin America" is
// LATAM, not North America, so "america" counts only when "latin" (or "south") does not.
func editionRegions(text string) map[string]struct{} {
	words := regionWordRE.FindAllString(strings.ToLower(text), -1)
	southern := false
	for _, w := range words {
		if w == "latin" || w == "south" {
			southern = true
		}
	}
	out := make(map[string]struct{})
	for _, w := range words {
		region, ok := editionRegionAliases[w]
		if !ok || (w == "america" && southern) {
			continue
		}
		out[region] = struct{}{}
	}
	return out
}

// LastSentTerms is the token evidence a last-sent candidate is judged against.
//
// THREE tiers rather than one search string, because the search string was the bug. A
// marketing email named "KubeCon NA 2026 - Registration Open" does not contain the phrase
// "KubeCon + CloudNativeCon North America" anywhere, so matching the event name as one
// contiguous term found nothing at all -- for an event with a full history of sends. What
// identifies the email is that it shares the event's DISTINCTIVE tokens.
type LastSentTerms struct {
	// Event tokens distinctive enough that ONE of them is evidence ("kubecon").
	Event map[string]struct{}
	// Generic tokens from the same name: they rank, but never admit alone.
	Generic map[string]struct{}
	// Brand tokens. A brand-only hit is a FALLBACK for a renamed or first-time event,
	// never a match on the event itself -- the caller demotes it accordingly.
	Brand map[string]struct{}
	// Regions are the edition regions the event name carries ("japan" for
	// "AGNTCon + MCPCon Japan"). A candidate that names a DIFFERENT region is another
	// edition of the same event series and is not precedent for this one.
	Regions map[string]struct{}
}

// IsEmpty reports that no tier carries a single token, so there is nothing to match on.
//
// It is reachable from ordinary input: the design constrains event_name only with
// MinLength(1), and brand_short is optional, so "2026" or "NA EU" year-strips and
// token-filters down to nothing. A caller must treat that as "no evidence" rather than
// searching -- an empty rule matches no row, which a bounded walk reports as an
// unestablished absence rather than an empty one.
func (t LastSentTerms) IsEmpty() bool {
	return len(t.Event) == 0 && len(t.Generic) == 0 && len(t.Brand) == 0
}

// NewLastSentTerms splits an event name into its distinctive and generic tokens, and
// keeps the brand apart as the fallback tier.
//
// The year is stripped from both: "KubeCon Europe 2026" would otherwise find only THIS
// year's emails, and this year's is exactly the one that has not been sent yet.
func NewLastSentTerms(eventName, brandShort string) LastSentTerms {
	out := LastSentTerms{
		Event:   make(map[string]struct{}),
		Generic: make(map[string]struct{}),
		Brand:   EventKeywords(StripYear(brandShort)),
		Regions: editionRegions(eventName),
	}
	for token := range EventKeywords(StripYear(eventName)) {
		if _, generic := genericEventWords[token]; generic {
			out.Generic[token] = struct{}{}
			continue
		}
		out.Event[token] = struct{}{}
	}
	// A brand token that is ALSO an event token is not a separate tier of evidence --
	// it is the event match. Leaving it in Brand would let the brand fallback claim
	// credit for a hit the event name already explains.
	for token := range out.Event {
		delete(out.Brand, token)
	}
	for token := range out.Generic {
		delete(out.Brand, token)
	}
	// And a GENERIC token is no more admissible for arriving via the brand. The brand
	// tier admits on ONE token, so a brand_short like "LF Summit Series" would make
	// every portfolio email carrying "summit" a brand-only candidate -- offered as
	// precedent precisely when the event itself matched nothing and the evidence is
	// weakest. Subtracting the generic set here is what keeps "Summit Recap" out of
	// the fallback tier as well as out of the event tier.
	for token := range genericEventWords {
		delete(out.Brand, token)
	}
	return out
}

// LastSentMatch is the verdict on one candidate email.
type LastSentMatch struct {
	// Overlap is how many event tokens (distinctive AND generic) the candidate carries.
	// It is a RANKING signal only; Matched decides admission.
	Overlap int
	// Matched reports that the candidate plausibly belongs to this event or brand.
	Matched bool
	// BrandOnly reports that nothing in the EVENT name matched and only the brand did.
	BrandOnly bool
	// Fallback reports that no DISTINCTIVE token matched, so the row is admissible only
	// while nothing better exists. It covers the brand tier AND a generic-only admission,
	// which is the case BrandOnly alone missed: an event name made ENTIRELY of portfolio
	// words ("Open Source Summit") has an empty distinctive tier, so every hit on it comes
	// through the Overlap>=2 arm -- and reported as a full event match, such a row counted
	// as evidence the event was found and DELETED the brand rows that were the honest
	// answer. Widening genericEventWords does not fix that; it moves more event names into
	// exactly this state, which is why the demotion has to be on the tier, not the list.
	Fallback bool
}

// MatchLastSent classifies a candidate marketing email against an event's terms.
//
// The name AND the subject are read, because either can carry the event: an email named
// "Registration Open" with the subject "KubeCon NA closes Friday" is the same send as one
// named the other way round. Scoring the name alone gave such a row an overlap of zero and
// truncated it away behind emails that merely had wordier names.
//
// Admission needs ONE distinctive token, or TWO tokens of any kind. A flat "two tokens"
// rule was rejected: it rejects "KubeCon NA 2026" for a KubeCon event, which overlaps on
// exactly one token and is the precise case this exists to find. Distinctiveness, not
// count, is what separates "kubecon" from "summit".
//
// A candidate naming a different edition region from the event's is rejected outright,
// whatever it shares: "AGNTCon North America - Registration Open" carries the distinctive
// "agntcon", and is still not a send for AGNTCon Japan. A candidate naming no region at all
// is kept -- most sends never say where the event is, and that is not evidence either way.
func MatchLastSent(name, subject string, t LastSentTerms) LastSentMatch {
	words := EventKeywords(name + " " + subject)
	if isOtherEdition(name+" "+subject, t.Regions) {
		return LastSentMatch{}
	}

	distinctive := 0
	for token := range t.Event {
		if _, ok := words[token]; ok {
			distinctive++
		}
	}
	generic := 0
	for token := range t.Generic {
		if _, ok := words[token]; ok {
			generic++
		}
	}

	m := LastSentMatch{Overlap: distinctive + generic}
	if distinctive >= 1 {
		m.Matched = true
		return m
	}
	if m.Overlap >= 2 {
		// Two generic tokens are specific enough to ADMIT -- "Summit Europe" is not a
		// coincidence -- but not to outrank a distinctive hit, and not to stand as proof
		// the event was found.
		m.Matched, m.Fallback = true, true
		return m
	}

	// Nothing in the event name matched. The brand is the last resort, and it is reported
	// AS a last resort so the caller can drop it when the event itself matched elsewhere.

	for token := range t.Brand {
		if _, ok := words[token]; ok {
			m.Matched, m.BrandOnly, m.Fallback = true, true, true
			return m
		}
	}
	return m
}

// isOtherEdition reports that text names at least one edition region and none of them is
// the event's own. An event with no region ("KubeCon 2026") has no edition to protect.
func isOtherEdition(text string, eventRegions map[string]struct{}) bool {
	if len(eventRegions) == 0 {
		return false
	}
	named := editionRegions(text)
	if len(named) == 0 {
		return false
	}
	for region := range named {
		if _, ok := eventRegions[region]; ok {
			return false
		}
	}
	return true
}

// Last-sent match reasons, shown beside each prior send so an operator can see why
// it is listed — a brand-only row ("CNCF Newsletter") is precedent of a weaker kind
// than a send named for the event, and without the reason the two look alike.
const (
	LastSentReasonName    = "event_name"
	LastSentReasonSubject = "subject"
	LastSentReasonRelated = "related_words"
	LastSentReasonBrand   = "brand_only"
)

// LastSentMatchReason says which evidence admitted a prior send: an event word in
// its name, an event word only in its subject, only generic event words, or only
// the brand. "" when it does not match at all.
func LastSentMatchReason(name, subject string, t LastSentTerms) string {
	m := MatchLastSent(name, subject, t)
	switch {
	case !m.Matched:
		return ""
	case m.BrandOnly:
		return LastSentReasonBrand
	case m.Fallback:
		return LastSentReasonRelated
	}
	inName := EventKeywords(name)
	for token := range t.Event {
		if _, ok := inName[token]; ok {
			return LastSentReasonName
		}
	}
	return LastSentReasonSubject
}
