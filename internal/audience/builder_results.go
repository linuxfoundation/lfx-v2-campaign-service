// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package audience

// ---------------------------------------------------------------------------
// Transport-neutral results (LFXV2-2770)
//
// What the orchestration in internal/dispatch returns and the Goa handlers map to
// the wire. They are defined here rather than in either of those packages so the
// orchestration can be tested against them without the generated types, and so a
// change to the generated contract cannot silently change what the orchestration
// promises.
//
// `Size` is a *int64 throughout for one reason: HubSpot does not report a size on
// every endpoint, and an absent size is not zero. Rendering "0 contacts" for a list
// whose size was never returned tells an operator the list is empty when it may hold
// fifty thousand people.
// ---------------------------------------------------------------------------

// ExploreCapabilities reports whether this project can do audience work at all.
//
// Detail is non-empty exactly when HubSpotConfigured is false, and it is written for
// an operator rather than a log: the tab's whole degraded state is this one sentence,
// so "no active HubSpot connection for this project" has to be actionable as it
// stands.
type ExploreCapabilities struct {
	HubSpotConfigured bool
	Detail            string
}

// ListRow is a list as a picker shows it — the shape shared by typeahead hits and
// existing-master rows.
type ListRow struct {
	ListID     string
	Name       string
	Size       *int64
	HubSpotURL string
}

// DiscoveredList is a classified candidate: the list, plus WHY discovery believes it
// belongs in this event's audience.
//
// Reason is not decoration. Discovery infers a signal from filter shapes and naming
// convention, and an operator about to mail ten thousand people is entitled to see
// the evidence rather than a bare label — a wrong `event_registration` is obvious
// once its reason is read.
type DiscoveredList struct {
	ListRow
	Signal   Signal
	Reason   string
	ListType string
	// Scope is set only for SignalEventSpeakers, where "current", "past" and
	// "current + past" are genuinely different audiences.
	Scope SpeakerScope
}

// DiscoveryOutcome is one discovery run.
//
// Inspected is reported so a capped run is visible as capped. Discovery stops after
// DiscoveryMaxInspections candidates, and a silent cap looks exactly like a portal
// that holds nothing more.
type DiscoveryOutcome struct {
	// Hidden counts lists discovery found but did not offer for inclusion
	// (suppressions, masters, test and staff lists — see DiscoveryHidden).
	Hidden         int
	Event          EventIdentity
	Lists          []DiscoveredList
	MissingSignals []Signal
	Inspected      int
}

// SuppressionRow is one row of the suppression picker.
//
// Key is a stable identifier for the ROW, not the list: the standard rows keep their
// key even when nothing in the portal resolves for them, so an unresolved row can be
// shown as unavailable rather than omitted. A silently missing GDPR row is a
// suppression an operator never learns is unavailable.
type SuppressionRow struct {
	Key        string
	Label      string
	ListID     string
	Name       string
	Size       *int64
	Category   string
	HubSpotURL string
	// WillCreate marks a row whose list does not exist yet and is created, by name, when an
	// attach or compose applies it. Only the current-registrants row sets it: a read never
	// creates lists.
	WillCreate bool
}

// Suppression row categories, mirroring the picker's groups.
const (
	SuppressionCategoryStandard = "standard"
	SuppressionCategoryBrand    = "brand"
	// "event_specific", NOT "event": design/audience_builder.go declares
	// Enum("standard", "brand", "event_specific") and the UI's AudienceSuppressionCategory
	// matches it. Emitting "event" put every event-specific row outside the published enum,
	// so a consumer grouping on the generated contract dropped exactly the rows that outrank
	// the other two — the per-event suppression list is the highest-value exclusion here.
	SuppressionCategoryEvent = "event_specific"
	// SuppressionCategoryCurrentRegistrants is the current edition's registrants: a send
	// promoting registration should not reach people who already registered.
	SuppressionCategoryCurrentRegistrants = "current_registrants"
)

// ListBrief names a list referenced from somewhere else — a prior send's include or
// suppression selection.
//
// Missing is carried explicitly because a deleted list still leaves its id in the
// email's record. Dropping the row would silently understate what the last send
// targeted; showing the id with Missing set says what actually happened.
//
// Unresolved is the THIRD state, and it is not a shade of Missing: the read failed
// for a reason that is not "no such list" — a throttle, a 401/403, a 5xx — so whether
// the list exists is unknown. Folding it into Missing told an operator a list they
// still have was deleted, which is the one conclusion they act on irreversibly.
// At most one of Missing and Unresolved is ever set; a resolved row has neither.
type ListBrief struct {
	ListID               string
	Name                 string
	Size                 *int64
	Missing              bool
	Unresolved           bool
	ResolvedFromLegacyID string
	// HubSpotURL links to the list. An Unresolved row keeps its link on purpose, so the
	// operator can check the list by hand. It is empty on a Missing row, and on any row
	// whose ListID is still the ResolvedFromLegacyID it came in as: the link route takes
	// v3 (ILS) ids only, and a legacy id through it opens HubSpot on "list not found",
	// which reads as exactly the deletion an unresolved row is saying it cannot confirm.
	// An empty URL is never itself a statement about the list; read Missing and
	// Unresolved for that.
	HubSpotURL string
}

// LastSentEmail is a prior send and the lists it used — the best available precedent
// for what this event's audience should be.
type LastSentEmail struct {
	EmailID   string
	EmailName string
	// Subject and MatchReason explain why the send is listed (see LastSentMatchReason).
	Subject          string
	MatchReason      string
	SentAt           string
	HubSpotURL       string
	IncludedLists    []ListBrief
	SuppressionLists []ListBrief
	// ListsUnavailable marks a row whose selection could not be read. Without it the two empty
	// arrays are indistinguishable from a send that genuinely targeted nothing — false precedent.
	ListsUnavailable bool
	// SourceURL is set on a brand newsletter's NEWEST issue only: the brand site or blog the issue
	// links to, where the next issue's offers and news are found. "" when it could not be read.
	SourceURL string
	// HeaderImage is set on brand newsletters only: the image module above the issue's first
	// text block, which an issue cloned from it keeps as its header unless the operator replaces it.
	// nil when the issue opens with text, or when the draft could not be read.
	HeaderImage *HeaderImage
	// BodyImages is set on brand newsletters only: the image modules between the issue's header
	// and footer, in reading order. They are the image slots of an issue cloned from it: each is
	// kept in the staged draft unless the new issue supplies an image for it. Empty when the issue
	// carries none, or when the draft could not be read.
	BodyImages []ContentImage
}

// HeaderImage is the image a newsletter opens with: its hosted source, alt text and link.
type HeaderImage struct {
	Src  string
	Alt  string
	Link string
}

// ContentImage is one image of a newsletter's content and where it sat: Position is the share
// of the content's text blocks above it, 0 (above the first) to 1 (below the last), so the next
// issue can put the image's slot at the same relative place in its own text.
type ContentImage struct {
	HeaderImage
	Position float64
}

// ComposeInput is what a master list is composed from.
type ComposeInput struct {
	ListIDs        []string
	ExcludeListIDs []string
	Name           string
	BrandShort     string
	EventName      string
	EventDates     []string
	// CurrentRegistrantsEvent, when set, is the edition (event name with year) whose current
	// registrants the master also excludes, through a list found or created by
	// CurrentRegistrantsName.
	CurrentRegistrantsEvent string
	// CurrentRegistrantsEvents are further editions treated like CurrentRegistrantsEvent: a
	// co-located event's registrants are kept off the send through that edition's own list.
	CurrentRegistrantsEvents []string
	// RecordUnderBriefID asks the caller's service layer to record the composed master as
	// this brief's built audience. It is empty for the exploratory use of the builder, which
	// composes lists without a campaign to attach them to.
	//
	// The orchestration itself records nothing — it only resolves the PORTAL when this is set,
	// because the portal must be read from the same build-scoped client the lists are created
	// with. Resolving it anywhere else would stamp provenance that does not provably describe
	// the ids it is attached to.
	RecordUnderBriefID string
}

// ComposedList is a list this service just created.
type ComposedList struct {
	ListRow
}

// ComposeOutcome is a successful composition: the master, and the suppression wrapper
// it excludes when exclusions were requested.
//
// SourceListIDs echoes the inclusions actually used, which is not always what was
// requested — ExclusionIDs resolves an id selected both ways in favour of inclusion,
// and an operator reading the result needs to see which ids the master really unions.
type ComposeOutcome struct {
	Master ComposedList
	// Suppression is the project's standing standard suppression list (StandardSuppressionName),
	// found or created and REUSED across audiences; nil when the selection did not include every
	// resolved standard list.
	Suppression   *ComposedList
	SourceListIDs []string
	// PortalID is the HubSpot portal both lists were created in, read from the token of the
	// build-scoped client that created them. It is set only when ComposeInput.RecordUnderBriefID
	// was set, because it is only ever needed to stamp provenance on a recorded audience — and
	// the lookup is a network round trip the exploratory path should not pay for.
	PortalID string
	// AttachedSuppressionIDs are the suppression lists recorded beside Suppression: every
	// selected list that is not one of the standard terms (brand, event, current registrants,
	// lists marked Exclude), plus the standard ones when only some were selected.
	AttachedSuppressionIDs []string
	// Attached marks an outcome that created nothing: the lists already existed and were
	// only verified. It changes the recorded row's default summary, nothing else.
	Attached bool
}

// QaCandidate is one of several lists a typed name matched.
type QaCandidate struct {
	ListID string
	Name   string
	Size   *int64
}

// QaChecks groups the three audits.
type QaChecks struct {
	SignalMapping         Check
	Suppression           SuppressionCheck
	ExclusionCompleteness ExclusionCheck
	// CurrentRegistrants is check 4, and is only populated when the caller supplied an event
	// name. Its zero value is an empty verdict, which CombineVerdicts ignores -- so an audit
	// that could not run neither passes nor fails the overall result.
	CurrentRegistrants Check
}

// QaOutcome is a QA run, or the disambiguation that prevented one.
//
// A discriminated result rather than a partly-filled one: when NeedsDisambiguation is
// true there is no audited list and no verdict, and a shape that carried a zero-valued
// verdict alongside the candidates could be read as a PASS on a list QA never looked
// at.
type QaOutcome struct {
	NeedsDisambiguation bool
	Candidates          []QaCandidate

	ListID     string
	Name       string
	HubSpotURL string
	Checks     QaChecks
	Findings   []Finding
	Overall    Verdict
}

// NewsletterBrand is a brand that has sent at least one HubSpot newsletter: the brand as its
// newsletter names spell it, and its most recent issue.
type NewsletterBrand struct {
	Brand           string
	LatestEmailName string
	// LatestSentAt is RFC 3339, or "" when the portal reported no send date.
	LatestSentAt string
	// Issues is how many sent newsletters were found for the brand.
	Issues int
}
