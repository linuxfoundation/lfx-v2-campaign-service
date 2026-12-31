// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package design — campaign audience-builder endpoints.
//
// These endpoints are the EXPLORATORY half of audience work, and they are deliberately
// separate from the audiences service in design/audience.go. That service manages the
// built-audience RECORD (a pointer + provenance under a brief, epic LFXV2-2770); this one
// answers "what could this audience be made of?" against the project's live HubSpot
// portal: which existing contact lists reference the event, which suppression lists
// apply, what a previous send targeted, how large the union would be, and — once the
// operator has reviewed all of that — creating the master list.
//
// Two consequences of that split shaped the DSL below.
//
// Scope is the PROJECT, not the brief. HubSpot credentials are stored per project as
// encrypted connections (internal/dispatch/creds.go), so every route needs a project_id
// to resolve a portal at all — but the builder is used BEFORE a brief's audience record
// exists, so requiring a brief_id would make the first, exploratory call impossible.
// compose-audience-master therefore creates lists and returns their ids; recording them
// against a brief is a separate create-audience/update-audience call by the caller.
//
// Nothing here streams. The UI renders discovery as a progress ticker and the LFX One BFF
// is what serves that as Server-Sent Events; Goa's HTTP transport has no SSE encoding, so
// discover-audience-lists is one synchronous request/response and the BFF adapts it.
// Keeping the adaptation in the BFF — rather than inventing a job_id + poll pair here —
// leaves this service's contract ordinary and the UI's event shape unchanged.
package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// ─── Shared audience-builder vocabularies ───

// audienceSignalEnum is the nine-value vocabulary for WHY an existing HubSpot list
// qualifies a contact for this event's audience. Seven are classifications the discovery
// pass assigns from a list's filterBranch; last_sent marks a list recovered from a
// previous send that matched no signal, and added marks one the operator attached by
// hand. They share one enum because a card carries exactly one of them.
//
// uncertain is a first-class value, NOT an error state. A list that references the event
// but whose filterBranch does not commit to a signal must surface for review rather than
// be dropped or guessed into a bucket — a wrongly classified list silently changes who
// receives an email, which is the failure the review step exists to prevent.
func audienceSignalEnum() {
	Enum(
		"last_sent",
		"event_registration",
		"event_speakers",
		"project_opt_in",
		"lf_newsletter_opt_in",
		"education_enrollment",
		"page_view",
		"uncertain",
		"added",
	)
}

// audienceSpeakerScopeEnum records which edition(s) of a recurring event a speaker list
// covers. Only meaningful when the signal is event_speakers: a "thanks for speaking"
// email targets past speakers and a logistics email current ones, so the scopes are
// independently selectable rather than one bucket.
//
// current_past is the safe default for an undeterminable list — it is a superset of
// either narrow scope, so an unknown list over-includes (visible, correctable) rather
// than silently dropping the speakers an operator meant to reach.
func audienceSpeakerScopeEnum() {
	Enum("current", "past", "current_past")
}

// audienceQaVerdictEnum is the per-check and overall QA verdict. "NEEDS VERIFY" is
// deliberately distinct from "FAIL": it marks a check whose inputs could not be resolved
// (a referenced list that no longer exists, say), which an operator must look at but
// which is not itself evidence of a wrong audience.
func audienceQaVerdictEnum() {
	Enum("PASS", "NEEDS VERIFY", "FAIL")
}

// audienceQaCheckVerdictEnum is ONE check's verdict: the three overall verdicts plus
// "NOT APPLICABLE", which a check reports when it ran but the question it asks does not apply to
// this send -- check 4 for a Post-Event send, whose intended audience IS this edition's
// attendees. It is a check-level verdict only: `overall` never carries it, because the roll-up
// ignores an inapplicable check exactly as it ignores one that did not run. Reported rather than
// omitted so the operator can see the check was deliberately set aside, not silently skipped.
// Only AudienceQaStageScopedCheck uses it.
func audienceQaCheckVerdictEnum() {
	Enum("PASS", "NEEDS VERIFY", "FAIL", "NOT APPLICABLE")
}

// ─── Audience-builder types ───

// AudienceBuilderCapabilities reports what the project's portal can actually support, so
// the UI can render one explanatory banner with actions disabled instead of letting the
// operator drive a tab whose every button will 503.
//
// It carries NO feature-flag field. The flag that gates the tab is an LFX One concern (a
// BFF env var); this service reports only what it can observe about the project — whether
// a usable HubSpot connection resolves. The BFF composes the two halves.
var AudienceBuilderCapabilities = Type("audience-builder-capabilities", func() {
	Attribute("hubspot_configured", Boolean, "Whether a usable HubSpot connection resolves for this project")
	Attribute("detail", String, "Human-readable reason when hubspot_configured is false", func() {
		Example("no HubSpot connection is configured for this project")
	})
	Required("hubspot_configured")
})

// AudienceEventIdentity is the event the discovery pass searched for. It is returned
// alongside the lists because every later call in the flow (suppression lists, last-sent,
// existing masters, the composed master's name) is keyed on these values, and the UI must
// not have to re-derive them from the page it already asked this service to read.
var AudienceEventIdentity = Type("audience-event-identity", func() {
	Attribute("event_name", String, "Event name as the page declares it", func() {
		Example("KubeCon Europe 2026")
	})
	Attribute("brand_short", String, "Short brand/family token used for list-name matching", func() {
		Example("KubeCon")
	})
	Attribute("event_dates", ArrayOf(String), "Event dates in ISO form; drives the master list's quarter segment")
	Required("event_name")
})

// AudienceDiscoveredList is one existing HubSpot list the discovery pass found and
// classified.
//
// size is optional and that is load-bearing: HubSpot exposes membership size on some list
// endpoints and not others, and a list whose size is genuinely unknown must render as
// unknown. Defaulting it to 0 would read as "this list is empty" — the one wrong answer
// an operator cannot distinguish from the truth.
var AudienceDiscoveredList = Type("audience-discovered-list", func() {
	Attribute("list_id", String, "HubSpot list id")
	Attribute("name", String, "HubSpot list name")
	Attribute("signal", String, "Why this list qualifies for the event's audience", audienceSignalEnum)
	Attribute("size", Int64, "Membership size, when HubSpot reported one")
	Attribute("reason", String, "Human-readable justification for the assigned signal")
	Attribute("list_type", String, "HubSpot processing type (DYNAMIC, MANUAL, SNAPSHOT)")
	Attribute("scope", String, "Speaker edition scope; set only when signal is event_speakers", audienceSpeakerScopeEnum)
	Attribute("hubspot_url", String, "Deep link to the list in the HubSpot UI")
	Required("list_id", "name", "signal", "reason", "list_type", "hubspot_url")
})

// AudienceDiscoveryResult is the whole outcome of one discovery pass.
//
// missing_signals is the complement of what was found, and it is returned rather than
// computed by the client so that the set of signals discovery ACTUALLY looks for stays
// defined in one place. A signal absent from a portal is normal and actionable (the
// operator creates the qualifying list); a signal absent because discovery never
// considered it is a bug, and only the server can tell the two apart.
var AudienceDiscoveryResult = Type("audience-discovery-result", func() {
	Attribute("event", AudienceEventIdentity, "The event identity discovery resolved from the URL")
	Attribute("lists", ArrayOf(AudienceDiscoveredList), "Classified lists, newest-matching first")
	Attribute("missing_signals", ArrayOf(String, audienceSignalEnum), "Signals with no qualifying list in this portal")
	Attribute("inspected", Int64, "How many candidate lists were inspected before the bound was reached")
	Attribute("hidden", Int, "Lists found but not offered for inclusion: suppressions, masters, test and staff lists")
	Required("lists", "missing_signals")
})

// AudienceSuppressionList is one list offered as an exclusion.
//
// key is the stable identity of the ROW (the standard term that produced it, or the list
// id for a discovered one) and is what the UI's selection state is keyed on; label is
// display text. They are separate because a portal can resolve two different standard
// terms to the same list, and a selection keyed on the display label would collapse them.
var AudienceSuppressionList = Type("audience-suppression-list", func() {
	Attribute("key", String, "Stable row key for selection state")
	Attribute("label", String, "Display label")
	Attribute("list_id", String, "HubSpot list id")
	Attribute("name", String, "HubSpot list name")
	Attribute("size", Int64, "Membership size, when HubSpot reported one")
	Attribute("category", String, "Which group the row belongs to", func() {
		Enum("standard", "brand", "event_specific", "current_registrants")
	})
	Attribute("hubspot_url", String, "Deep link to the list in the HubSpot UI")
	Attribute("will_create", Boolean, "The list does not exist yet; an attach or compose that applies this row creates it by name (current_registrants only)")
	Required("key", "label", "list_id", "name", "category", "hubspot_url")
})

// AudienceListSearchResult is one typeahead hit.
var AudienceListSearchResult = Type("audience-list-search-result", func() {
	Attribute("list_id", String, "HubSpot list id")
	Attribute("name", String, "HubSpot list name")
	Attribute("size", Int64, "Membership size, when HubSpot reported one")
	Attribute("hubspot_url", String, "Deep link to the list in the HubSpot UI")
	Required("list_id", "name", "hubspot_url")
})

// AudienceBrandMasterComponent is one member list a brand's master list is built from.
var AudienceBrandMasterComponent = Type("audience-brand-master-component", func() {
	Attribute("role", String, "What the member list contributes", func() {
		Enum("opt-in", "education", "registrations")
	})
	Attribute("required", Boolean, "Whether the master cannot be built without it")
	Attribute("probe", String, "The name the portal was searched for; the name to create the list under when it is missing")
	Attribute("list", AudienceListSearchResult, "The member list found; absent when the portal has none")
	Required("role", "required", "probe")
})

// AudienceBrandMasterPlan is what a brand's standing master list would be built from.
var AudienceBrandMasterPlan = Type("audience-brand-master-plan", func() {
	Attribute("brand", String, "The brand, as given")
	Attribute("name", String, "The name the master would be created under")
	Attribute("existing", AudienceListSearchResult, "The brand's master that already exists; nothing is created while it does")
	Attribute("components", ArrayOf(AudienceBrandMasterComponent), "The member lists, in filter order")
	Attribute("ready", Boolean, "Whether it can be created: no master yet, every required member list found")
	Required("brand", "name", "components", "ready")
})

// AudienceBrandMasterResult is a brand master list after a create was asked for.
var AudienceBrandMasterResult = Type("audience-brand-master-result", func() {
	Attribute("list", AudienceListSearchResult, "The brand's master: created now, or the one that already existed")
	Attribute("created", Boolean, "Whether this call created it")
	Attribute("plan", AudienceBrandMasterPlan, "What it was built from")
	Required("list", "created", "plan")
})

// AudienceListBrief names a list referenced by a previous send.
//
// missing is REQUIRED and distinct from an absent name: a previous send can reference a
// list that has since been deleted, and the operator needs to see that the reference
// existed and no longer resolves. Omitting the row entirely would misreport the prior
// send's audience as smaller than it was.
//
// resolved_from_legacy_id records that the id on the email was a legacy (v1) list id that
// had to be translated to reach the v3 list. Surfaced because an operator comparing the
// two ids in HubSpot would otherwise see a mismatch and distrust the whole row.
//
// unresolved is REQUIRED alongside missing, and the two are never both true. missing means
// HubSpot answered "no such list"; unresolved means the read itself failed — a throttle, a
// 401/403, a 5xx — so the list may well still be there. Reporting the second as the first
// told an operator a list they still have had been deleted, which is the one conclusion
// they act on irreversibly.
var AudienceListBrief = Type("audience-list-brief", func() {
	Attribute("list_id", String, "HubSpot list id")
	Attribute("name", String, "HubSpot list name; empty when the list could not be read")
	Attribute("size", Int64, "Membership size, when HubSpot reported one")
	Attribute("missing", Boolean, "True when HubSpot reported no such list")
	Attribute("unresolved", Boolean,
		"True when the list could not be read for a reason other than its absence, so whether "+
			"it still exists is UNKNOWN. Never true together with missing.")
	Attribute("resolved_from_legacy_id", String, "Legacy list id this row was translated from")
	Attribute("hubspot_url", String, "Deep link to the list in the HubSpot UI; absent when the list is missing. "+
		"Present on an unresolved row, where checking the list by hand is the remedy — unless the row's "+
		"list_id is still the legacy id it was resolved_from, which this link's route cannot open. Absence "+
		"is never itself a statement about the list: read missing and unresolved for that")
	Required("list_id", "name", "missing", "unresolved")
	// TYPE-LEVEL so the published example is a possible one: Goa's synthesised example drew
	// each attribute independently and showed `missing: true` beside a populated name and
	// hubspot_url, which the descriptions above rule out. A resolved list is the common shape.
	Example(audienceIncludedListsExample[0])
})

// AudienceNewsletterBrand is a brand that has sent at least one HubSpot newsletter.
var AudienceNewsletterBrand = Type("audience-newsletter-brand", func() {
	Attribute("brand", String, "The brand as its newsletter names spell it", func() { Example("OpenSSF") })
	Attribute("latest_email_name", String, "Name of the brand's most recent sent newsletter", func() {
		Example("26Q2 - OpenSSF - Newsletter - October")
	})
	Attribute("latest_sent_at", String, "When that newsletter was sent, RFC 3339; absent when the portal reported no date")
	Attribute("issues", Int, "How many sent newsletters were found for the brand")
	Required("brand", "latest_email_name", "issues")
})

// AudienceUpcomingEvent is one upcoming Linux Foundation event, as the events site lists it.
var AudienceUpcomingEvent = Type("audience-upcoming-event", func() {
	Attribute("id", String, "The events site's id for the event", func() { Example("31") })
	Attribute("name", String, "Event name as the events site lists it, without a year", func() {
		Example("Open Source Summit Japan")
	})
	Attribute("url", String, "The event's page", func() {
		Example("https://events.linuxfoundation.org/open-source-summit-japan/")
	})
	Attribute("start_date", String, "First day, YYYY-MM-DD; absent when the site lists no date", func() {
		Example("2026-12-07")
	})
	Attribute("end_date", String, "Last day, YYYY-MM-DD; absent when the site lists no date", func() {
		Example("2026-12-09")
	})
	Attribute("city", String, "Host city; absent for a virtual event", func() { Example("Tokyo") })
	Attribute("country", String, "Host country; absent for a virtual event", func() { Example("Japan") })
	Attribute("virtual", Boolean, "Whether the site lists the event as virtual")
	Required("id", "name", "url", "virtual")
})

// AudienceHeaderImage is the image a newsletter issue opens with, as HubSpot hosts it.
var AudienceHeaderImage = Type("audience-header-image", func() {
	Attribute("src", String, "The image's hosted URL", func() {
		Example("https://8112310.fs1.hubspotusercontent-na1.net/hubfs/8112310/acme-newsletter-header.png")
	})
	Attribute("alt", String, "The image's alt text; may be empty", func() {
		Example("Acme Foundation newsletter")
	})
	Attribute("link", String, "Where the image links; may be empty", func() {
		Example("https://www.acme.example")
	})
	Required("src")
})

// AudienceContentImage is one image of a newsletter issue's content: the next issue's image slot.
var AudienceContentImage = Type("audience-content-image", func() {
	Attribute("src", String, "The image's hosted URL", func() {
		Example("https://8112310.fs1.hubspotusercontent-na1.net/hubfs/8112310/acme-october-photo.png")
	})
	Attribute("alt", String, "The image's alt text; may be empty", func() {
		Example("Attendees at the October meetup")
	})
	Attribute("link", String, "Where the image links; may be empty", func() {
		Example("https://www.acme.example/blog/october-meetup")
	})
	Attribute("position", Float64, "Where the image sat among the issue's text blocks: the share of blocks above it, 0 (above the first) to 1 (below the last)", func() {
		Minimum(0)
		Maximum(1)
		Example(0.5)
	})
	Required("src", "position")
})

// AudienceLastSentEmail is one previous marketing email, with the audience it targeted.
var AudienceLastSentEmail = Type("audience-last-sent-email", func() {
	Attribute("email_id", String, "HubSpot marketing email id")
	Attribute("email_name", String, "Email name")
	Attribute("sent_at", String, "When the email was published/sent, RFC 3339")
	Attribute("hubspot_url", String, "Deep link to the email in the HubSpot UI")
	Attribute("included_lists", ArrayOf(AudienceListBrief), "Lists the send included", func() {
		Example(audienceIncludedListsExample)
	})
	Attribute("suppression_lists", ArrayOf(AudienceListBrief), "Lists the send suppressed", func() {
		Example(audienceSuppressionListsExample)
	})
	// Without this, a failed selection read and a send that genuinely targeted nothing have the
	// IDENTICAL wire shape — two empty arrays — so a HubSpot 5xx renders as false precedent.
	// The email's name and link are still worth showing, so the row is kept and marked rather
	// than dropped or failing the whole listing.
	Attribute("lists_unavailable", Boolean,
		"True when this email's list selection could not be read. The two list arrays are then "+
			"empty because they are UNKNOWN, not because the send targeted nothing.")
	Attribute("subject", String, "The email's subject line")
	Attribute("match_reason", String, "Why this send is listed: event_name, subject, related_words or brand_only", func() {
		Enum("event_name", "subject", "related_words", "brand_only")
	})
	Attribute("source_url", String, "brand-newsletters only, on the newest issue: the brand site or blog the issue links to, where the next issue's offers and news are found", func() {
		Example("https://www.linuxfoundation.org/blog")
	})
	Attribute("header_image", AudienceHeaderImage, "brand-newsletters only, on the newest issue: the image module above its first text block, which a new issue keeps as its header unless replaced. Absent when the issue opens with text or the draft could not be read.")
	Attribute("body_images", ArrayOf(AudienceContentImage), "brand-newsletters only, on the newest issue: the image modules between its header and footer, in reading order. They are the next issue's image slots: a staged issue keeps each unless it supplies an image for that slot (hubspotConfig.bodyImages). Absent when the issue carries none or the draft could not be read.")
	Required("email_id", "email_name", "hubspot_url", "included_lists", "suppression_lists")
	// TYPE-LEVEL so the published example is a possible one. Composed from the attribute
	// examples, Goa published populated list arrays beside lists_unavailable=true, which this
	// type defines as "the arrays are empty because they are unknown". A readable selection
	// (lists_unavailable false) with populated lists is the ordinary row.
	Example(map[string]any{
		"email_id":          "184312345678",
		"email_name":        "KubeCon NA 2026 - Early Bird",
		"sent_at":           "2026-09-15T16:00:00Z",
		"hubspot_url":       "https://app.hubspot.com/email/8675309/details/184312345678",
		"included_lists":    audienceIncludedListsExample,
		"suppression_lists": audienceSuppressionListsExample,
		"lists_unavailable": false,
	})
})

// audienceIncludedListsExample / audienceSuppressionListsExample are resolved list rows (missing
// and unresolved both false, so name and hubspot_url are present), shared by the attribute and
// type examples above.
var audienceIncludedListsExample = []map[string]any{
	{"list_id": "4821", "name": "KubeCon NA 2025 attendees", "size": 18250, "missing": false, "unresolved": false, "hubspot_url": "https://app.hubspot.com/contacts/8675309/lists/4821"},
}

var audienceSuppressionListsExample = []map[string]any{
	{"list_id": "1022", "name": "Global unsubscribes", "size": 3120, "missing": false, "unresolved": false, "hubspot_url": "https://app.hubspot.com/contacts/8675309/lists/1022"},
}

// AudienceMasterListBrief is one previously composed master list for this event family.
var AudienceMasterListBrief = Type("audience-master-list-brief", func() {
	Attribute("list_id", String, "HubSpot list id")
	Attribute("name", String, "HubSpot list name")
	Attribute("size", Int64, "Membership size, when HubSpot reported one")
	Attribute("hubspot_url", String, "Deep link to the list in the HubSpot UI")
	Required("list_id", "name", "hubspot_url")
})

// AudienceRuleGroup is one group of a list's rules: a contact is in the group when EVERY
// condition holds. Conditions are rendered server-side, deterministically, from the list's
// HubSpot filter tree -- never by a model -- so they say exactly what the filter does.
var AudienceRuleGroup = Type("audience-rule-group", func() {
	Attribute("conditions", ArrayOf(String), "Plain-English conditions; all of them must hold")
	Required("conditions")
})

// AudienceListDescription says in plain English who a HubSpot contact list contains, so an
// operator can see what an audience means before sending to it.
//
// status separates the outcomes a caller must render differently:
//   - described: groups hold the list's rules.
//   - static: a MANUAL or SNAPSHOT list -- members were added by hand or import, so there are no
//     rules to describe, and saying "no rules" is the truth rather than a failure.
//   - not_found: HubSpot holds no list with this id.
//   - unreadable: the list could not be read (a throttle, a permission, a 5xx); it may exist.
//
// complete is false when at least one rule had a shape this service does not model and is
// described only generically ("a HubSpot FORM_SUBMISSION rule"), so the caller can say the
// description is partial rather than present it as everything.
var AudienceListDescription = Type("audience-list-description", func() {
	Attribute("list_id", String, "HubSpot list id")
	Attribute("name", String, "HubSpot list name; empty when the list could not be read")
	Attribute("size", Int64, "Membership size, when HubSpot reported one")
	Attribute("processing_type", String, "HubSpot processingType as reported: DYNAMIC, MANUAL or SNAPSHOT")
	Attribute("hubspot_url", String, "Deep link to the list in the HubSpot UI")
	Attribute("status", String, "Which outcome this description reports", func() {
		Enum("described", "static", "not_found", "unreadable")
	})
	Attribute("summary", String, "One plain-English sentence on who the list contains")
	Attribute("match", String, "How the groups combine: any (a contact in ANY group) or all (in EVERY group)", func() {
		Enum("any", "all")
	})
	Attribute("groups", ArrayOf(AudienceRuleGroup), "The list's rules; empty unless status is described")
	Attribute("complete", Boolean, "False when some rule is described only generically")
	Required("list_id", "name", "hubspot_url", "status", "summary", "match", "groups", "complete")
	Example(map[string]any{
		"list_id":         "31764",
		"name":            "KubeCon + CloudNativeCon North America 2026 - Current Registrants",
		"size":            914,
		"processing_type": "DYNAMIC",
		"hubspot_url":     "https://app.hubspot.com/contacts/8675309/objectLists/31764/filters",
		"status":          "described",
		"summary":         "Contacts who registered for KubeCon + CloudNativeCon North America 2026.",
		"match":           "any",
		"groups": []map[string]any{
			{"conditions": []string{"Completed an Event registration where event name is “KubeCon + CloudNativeCon North America 2026”"}},
		},
		"complete": true,
	})
})

// AudiencePreviewCount is the size of the union of the selected lists.
//
// exact is what makes this type honest. Computing a true union means paging every list's
// membership, which is bounded — above the bound the count is abandoned and exact=false.
// The one thing this must never do is return a fabricated precise number for a union it
// did not finish counting, so count is meaningful only when exact is true.
//
// When exact is false, estimate is the SUM of the selected lists' sizes, which is an UPPER
// bound on the union: every contact in more than one list is counted once per list, so the
// real union can only be smaller. It is not a floor. An earlier version of this comment and
// the estimate attribute below both said "lower bound", which inverts the guarantee — a
// client trusting that would read "25,000+" as "at least 25,000 people" when the true reach
// may be far less, and size a send around it.
var AudiencePreviewCount = Type("audience-preview-count", func() {
	Attribute("exact", Boolean, "True when the union was counted in full")
	// It CARRIES the estimate when exact is false (OverCapPreviewCount and
	// DegradedPreviewCount both set Count = Estimate), so a client that ignores it entirely
	// is told to discard a value the implementation deliberately emits. What it must not do
	// is read it as a counted figure: only `exact` says whether it was counted.
	Attribute("count", Int64,
		"Union size. COUNTED only when exact is true; when exact is false this mirrors estimate "+
			"(an upper bound), or is 0 when no reliable total exists. Read `exact` before trusting it.")
	Attribute("estimate", Int64, "Upper bound on the union size (the sum of list sizes) when exact is false; 0 when no reliable total exists")
	Attribute("reason", String, "Why the count is exact or bounded")
	Required("exact", "count", "estimate", "reason")
	// TYPE-LEVEL for the same reason: the synthesised example paired `exact: false` with a count
	// that neither mirrored estimate nor was 0. This is ExactPreviewCount's shape — a counted
	// union, at most the sum of the list sizes, with no reason to give.
	Example(map[string]any{"exact": true, "count": 19870, "estimate": 21370, "reason": ""})
})

// AudienceComposedList is a list this service created, echoed back with its deep link so
// the operator can verify it in HubSpot immediately.
var AudienceComposedList = Type("audience-composed-list", func() {
	Attribute("list_id", String, "HubSpot list id")
	Attribute("name", String, "HubSpot list name")
	Attribute("hubspot_url", String, "Deep link to the list in the HubSpot UI")
	Attribute("size", Int64, "Membership size, when HubSpot reported one")
	Required("list_id", "name", "hubspot_url")
})

// AudienceComposeMasterInput is the compose payload.
//
// The naming inputs (brand_short, event_name, event_dates) are accepted rather than
// re-derived so the name reflects what the operator REVIEWED on screen. name overrides
// them outright, for the case where the derived name is wrong.
var AudienceComposeMasterInput = Type("audience-compose-master-input", func() {
	Attribute("list_ids", ArrayOf(String), "Lists whose union forms the master audience", func() {
		MinLength(1)
		// Same bound and reason as preview-count's list_ids: this becomes one AND branch
		// per id in the filter MasterListWithSuppressionFilter builds.
		MaxLength(200)
	})
	Attribute("exclude_list_ids", ArrayOf(String), "Lists to suppress from the master", func() {
		MaxLength(200)
	})
	Attribute("name", String, "Explicit master list name; overrides the derived name")
	Attribute("brand_short", String, "Short brand token for the derived name")
	Attribute("event_name", String, "Event name for the derived name")
	Attribute("event_dates", ArrayOf(String), "Event dates; drive the derived name's quarter segment")
	Attribute("current_registrants_event", String, "Edition (event name with year) whose current registrants the master also excludes, through a list found or created by name", func() {
		MaxLength(200)
	})
	Attribute("current_registrants_events", ArrayOf(String), "Further editions (event names with year, e.g. a co-located event) whose current registrants the master also excludes, one list found or created by name per edition", func() {
		MaxLength(20)
		Elem(func() { MaxLength(200) })
	})
	// brief_id turns compose from a pure create into a create-and-attach. It is optional
	// because the builder is also used exploratorily, with no campaign to attach to --
	// which is why these routes are scoped to the project rather than to a brief.
	Attribute("brief_id", String, "Record the composed master as this brief's built audience, stamped with the portal it was composed in", func() {
		Format(FormatUUID)
	})
	Attribute("inclusion_summary", String, "Operator-visible provenance for the recorded audience; derived from the source lists when omitted")
	Required("list_ids")
})

// AudienceComposeRecordedAudience is the audience row a compose created, when it was asked
// to record one.
//
// Deliberately slim: it carries what a caller needs to show the attachment and to address
// the row later, and NOT built_in_portal_id. The portal is provenance the service asserts
// against at dispatch; exposing it would invite a caller to send it back, and provenance a
// client can supply is provenance that proves nothing.
var AudienceComposeRecordedAudience = Type("audience-compose-recorded-audience", func() {
	Attribute("id", String, "Audience id")
	Attribute("status", String, "Audience status; always built for a recorded compose")
	Attribute("version", Int64, "Optimistic-concurrency version")
	Attribute("platform_master_list_id", String, "The master list this audience sends to; for a multi-list attach, the first of include_list_ids")
	Attribute("include_list_ids", ArrayOf(String), "Existing lists the send goes to directly, when the audience was attached to several lists instead of one master; absent for a single master")
	Required("id", "status", "version", "platform_master_list_id")
})

// AudienceComposeMasterResult reports what was created.
var AudienceComposeMasterResult = Type("audience-compose-master-result", func() {
	Attribute("master", AudienceComposedList, "The created master list")
	// CHANGED MEANING (LFXV2-2770), not additive: this was the per-compose combined suppression
	// list wrapping EVERY exclusion. Its only client, lfx-self-serve, moves to
	// suppression_list_ids in the same change.
	Attribute("suppression", AudienceComposedList, "The project's standing standard suppression list the master excludes, reused across composes; absent unless every resolved standard list was selected. Changed meaning in LFXV2-2770: it used to be a per-compose combined list covering every exclusion and now covers the standard lists only, so read suppression_list_ids for the full set of excluded lists")
	Attribute("source_list_ids", ArrayOf(String), "The inclusion lists the master unions")
	// Without it a caller sees only `suppression`, which is set for a full standard set alone,
	// and never learns the id of anything else the master excludes -- including a
	// current-registrants list this compose may just have created.
	Attribute("suppression_list_ids", ArrayOf(String), "Every list the master excludes, in the order attach-existing records them: the standing standard list first (when used), then each other excluded list, then the current-registrants list. Absent when the master excludes nothing")
	Attribute("audience", AudienceComposeRecordedAudience, "The audience row recorded for brief_id, when one was requested and written")
	// Required, and separate from `audience`, so no caller has to infer "attached" from an
	// absent object. An older client reading only `audience` and a newer one reading
	// `recorded` must never disagree about whether the send list is wired up.
	Attribute("recorded", Boolean, "Whether the master was recorded as the brief's audience; false when no brief_id was supplied")
	Required("master", "source_list_ids", "recorded")
})

// AudienceAttachExistingInput nominates lists that ALREADY exist as a brief's audience.
//
// The "use the same selections as this earlier send" path: the master a previous email
// sent to is reused as-is, so no new list is composed. The ids are client-supplied, which
// is why the service reads every one of them back from the project's portal before
// recording anything, and why the portal is still stamped server-side rather than taken
// from the caller.
//
// EXACTLY ONE of master_list_id or a non-empty include_list_ids is required, which the
// attribute types cannot express, so the service enforces it (400 otherwise).
// include_list_ids sends to several existing lists directly -- a HubSpot email's recipients
// are an array -- without composing a master that unions them; an id named in both
// include_list_ids and suppression_list_ids is refused 400 rather than resolved, because it
// would exclude that list's whole audience.
var AudienceAttachExistingInput = Type("audience-attach-existing-input", func() {
	Attribute("brief_id", String, "The brief to record the audience under", func() {
		Format(FormatUUID)
	})
	Attribute("master_list_id", String, "The existing contact list the send goes to. Exactly one of master_list_id or include_list_ids is required", func() {
		MinLength(1)
	})
	Attribute("include_list_ids", ArrayOf(String), "Several existing contact lists the send goes to directly, with no composed master. Exactly one of master_list_id or include_list_ids is required; the first id is recorded as platform_master_list_id", func() {
		MaxLength(200)
	})
	Attribute("suppression_list_ids", ArrayOf(String), "Existing lists the send suppresses", func() {
		MaxLength(200)
	})
	Attribute("current_registrants_event", String, "Edition (event name with year) whose current registrants the send also suppresses, through a list found or created by name", func() {
		MaxLength(200)
	})
	Attribute("current_registrants_events", ArrayOf(String), "Further editions (event names with year, e.g. a co-located event) whose current registrants the send also suppresses, one list found or created by name per edition", func() {
		MaxLength(20)
		Elem(func() { MaxLength(200) })
	})
	Attribute("inclusion_summary", String, "Operator-visible provenance for the recorded audience; derived from the master list when omitted")
	Required("brief_id")
	// An explicit example: exactly one of master_list_id / include_list_ids is accepted, and the
	// generated one filled in both, so the CLI usage it produced was a request the service refuses.
	Example(map[string]any{
		"brief_id":             "5b3c1f0e-8d2a-4c6b-9e1f-2a7d4c8b6e10",
		"include_list_ids":     []string{"31027", "31028"},
		"suppression_list_ids": []string{"201"},
		"inclusion_summary":    "2 lists: Prospects, Past attendees",
	})
})

// AudienceAttachExistingResult reports the verified lists and the row recorded for them.
var AudienceAttachExistingResult = Type("audience-attach-existing-result", func() {
	Attribute("master", AudienceComposedList, "The existing master list, as read back from the portal")
	Attribute("suppression_list_ids", ArrayOf(String), "The suppression list ids recorded beside it. Not the input ids: a full standard set is recorded as the standing list's id, and the current-registrants list's id is appended")
	Attribute("suppression", AudienceComposedList, "The project's standing standard suppression list, reused across audiences, recorded in place of the standard lists; absent unless every resolved standard list was selected. It covers the standard lists only; suppression_list_ids holds every excluded list")
	Attribute("include_list_ids", ArrayOf(String), "Every include list the send goes to, when include_list_ids was supplied; absent for a single master_list_id")
	Attribute("audience", AudienceComposeRecordedAudience, "The audience row recorded for brief_id")
	Required("master", "suppression_list_ids", "audience")
})

// AudienceComposePartialError is the error body for a compose that created SOME platform
// state and then failed.
//
// It is a distinct error type rather than a message convention because the remedy differs
// from every other failure here: the caller must NOT retry (a retry would create a second
// contact list), and it must show the operator the list that DOES exist. A plain
// InternalServerError would leave an orphaned suppression list invisible.
var AudienceComposePartialError = Type("audience-compose-partial-error", func() {
	errorAttrs("500", "Compose failed after creating or possibly creating platform state that must be reconciled before retrying.")
	Attribute("suppression", AudienceComposedList, "The suppression list that WAS created and must be reconciled")
	Attribute("suppression_name", String,
		"The suppression list's deterministic name, set only when the suppression create itself is "+
			"unconfirmed (HubSpot may have created it) -- search for this name in HubSpot before composing again")
	Attribute("master_name", String,
		"The master list's deterministic name, set only when the master create itself is unconfirmed "+
			"(HubSpot may have created it) -- search for this name in HubSpot before composing again")
	// The fifth reachable shape: both lists exist and are usable, and only the attachment
	// failed. It is the one partial where the master can be named rather than merely
	// searched for, so it carries the list itself -- the operator can attach it by hand,
	// and must not compose again to get one they already have.
	Attribute("master", AudienceComposedList,
		"The master list that WAS created, set only when recording it as the brief's audience failed")
})

// AudienceQaFinding is one problem found by a QA check.
var AudienceQaFinding = Type("audience-qa-finding", func() {
	Attribute("severity", String, "How bad the finding is", func() {
		Enum("CRITICAL", "HIGH", "MEDIUM")
	})
	Attribute("message", String, "What is wrong")
	Attribute("fix", String, "What to do about it")
	Required("severity", "message", "fix")
})

// AudienceQaCheck is the base shape of every QA check: a verdict plus its findings.
var AudienceQaCheck = Type("audience-qa-check", func() {
	Attribute("verdict", String, "Check verdict", audienceQaVerdictEnum)
	Attribute("findings", ArrayOf(AudienceQaFinding), "Findings that produced the verdict")
	Required("verdict", "findings")
})

// AudienceQaStageScopedCheck is a check whose question depends on the send's stage, so it can
// also answer NOT APPLICABLE, with a note saying why. Only check 4 (current_registrants) is one:
// the other checks ask about consent and filter shape, which every send needs.
var AudienceQaStageScopedCheck = Type("audience-qa-stage-scoped-check", func() {
	Attribute("verdict", String, "Check verdict. NOT APPLICABLE means the check's question does not apply to this send's stage; it then carries no findings and does not affect overall.", audienceQaCheckVerdictEnum)
	Attribute("findings", ArrayOf(AudienceQaFinding), "Findings that produced the verdict")
	Attribute("note", String, "Why the check does not apply; set only when verdict is NOT APPLICABLE")
	Required("verdict", "findings")
})

// AudienceQaSuppressionCheck adds which regulatory suppressions were detected. The two
// booleans are reported separately from the verdict because a send that legitimately
// targets neither region should not read as a failed GDPR check.
var AudienceQaSuppressionCheck = Type("audience-qa-suppression-check", func() {
	Reference(AudienceQaCheck)
	Attribute("verdict")
	Attribute("findings")
	Attribute("applied_gdpr", Boolean, "A GDPR/EU suppression list was applied")
	Attribute("applied_opt_out", Boolean, "An opt-out/unsubscribe suppression list was applied")
	// OPTIONAL and additive (#399): absent when every exclusion was read, so the pair above
	// keeps its meaning for every existing client. Present, a false applied_* is NOT VERIFIED
	// rather than absent, and every absence finding is replaced by one "could not verify"
	// finding: CRITICAL (still FAIL) for an EU audience whose GDPR suppression is unverified,
	// NEEDS VERIFY otherwise. A check whose GDPR and opt-out suppressions were both read may
	// still PASS.
	Attribute("unverified_list_ids", ArrayOf(String), "Excluded list ids whose names (or, for a suppression wrapper, whose covered lists) could not be read from HubSpot (a non-404 failure). When present, applied_gdpr / applied_opt_out false means the suppression could not be verified, not that it is absent.")
	Required("verdict", "findings", "applied_gdpr", "applied_opt_out")
})

// AudienceQaExclusionCheck adds the number of exclusion branches found, so a PASS with
// zero exclusions is distinguishable from a PASS with several.
var AudienceQaExclusionCheck = Type("audience-qa-exclusion-check", func() {
	Reference(AudienceQaCheck)
	Attribute("verdict")
	Attribute("findings")
	Attribute("exclusion_count", Int64, "How many exclusions apply: the list's own plus send-time suppressions")
	Attribute("send_time_count", Int64, "How many of those are send-time suppression lists rather than filters on the list")
	Required("verdict", "findings", "exclusion_count")
})

// AudienceQaChecks is the full check set.
var AudienceQaChecks = Type("audience-qa-checks", func() {
	Attribute("signal_mapping", AudienceQaCheck, "Do the referenced lists map to recognisable signals?")
	Attribute("suppression", AudienceQaSuppressionCheck, "Are the expected regulatory suppressions applied?")
	Attribute("exclusion_completeness", AudienceQaExclusionCheck, "Are the exclusions present and well-formed?")
	// OPTIONAL in the result, because it is only produced when `event_name` was supplied.
	// Absent means the audit could not run, which is NOT the same as a pass -- a required
	// field carrying a zero-valued verdict would read as one.
	Attribute("current_registrants", AudienceQaStageScopedCheck, "Is this edition's own registration list suppressed rather than included? NOT APPLICABLE for a Post-Event send.")
	Required("signal_mapping", "suppression", "exclusion_completeness")
})

// AudienceQaCandidate is one list a resolution attempt matched.
var AudienceQaCandidate = Type("audience-qa-candidate", func() {
	Attribute("list_id", String, "HubSpot list id")
	Attribute("name", String, "HubSpot list name")
	Attribute("size", Int64, "Membership size, when HubSpot reported one")
	Required("list_id", "name")
})

// AudienceQaResult is the QA outcome.
//
// needs_disambiguation is REQUIRED and is the discriminator: when it is true the only
// other populated field is candidates, and none of the report fields are meaningful. Goa
// has no union type, so both arms share one struct — but the discriminator is mandatory
// precisely so a client cannot read an ambiguous result as if it carried verdicts. The
// BFF narrows this back into a real TypeScript discriminated union.
var AudienceQaResult = Type("audience-qa-result", func() {
	Attribute("needs_disambiguation", Boolean, "True when the list reference matched more than one list")
	Attribute("candidates", ArrayOf(AudienceQaCandidate), "Matches to choose between; set only when needs_disambiguation is true")
	Attribute("list_id", String, "The audited list's id")
	Attribute("name", String, "The audited list's name")
	Attribute("hubspot_url", String, "Deep link to the audited list")
	Attribute("checks", AudienceQaChecks, "Per-check results")
	Attribute("findings", ArrayOf(AudienceQaFinding), "Every finding across all checks, most severe first")
	Attribute("overall", String, "Worst verdict across the checks", audienceQaVerdictEnum)
	Required("needs_disambiguation")
})

// ─── Audience-builder service ───

// ---------------------------------------------------------------------------
// Custom audiences
//
// A free-text request is interpreted by a model into DRAFT criteria; the operator
// edits them; preview validates them against the portal; create builds the list.
// The criteria are the whole contract: no endpoint accepts filter JSON, so the
// shape HubSpot receives is always the one the service builds and tests.
// ---------------------------------------------------------------------------

// AudienceCustomPropertyFilter is one extra condition ANDed into every branch.
var AudienceCustomPropertyFilter = Type("audience-custom-property-filter", func() {
	Attribute("property", String, "HubSpot internal contact property name; verified against the portal", func() {
		MinLength(1)
		MaxLength(100)
		Pattern(`^[A-Za-z0-9_]+$`)
	})
	Attribute("operator", String, "Comparison", func() {
		Enum("is_equal_to", "contains", "is_any_of", "is_not_any_of", "is_known", "is_unknown")
	})
	Attribute("values", ArrayOf(String), "Values; ignored for is_known/is_unknown", func() { MaxLength(25) })
	Required("property", "operator")
})

// AudienceCustomSpeakers restricts the audience to event speakers.
var AudienceCustomSpeakers = Type("audience-custom-speakers", func() {
	Attribute("scope", String, "Which editions' speakers", audienceSpeakerScopeEnum)
	Attribute("list_id", String, "An existing speakers list; preferred over event_names when set")
	Attribute("event_names", ArrayOf(String), "Exact event_name values, including co-located tracks", func() { MaxLength(25) })
	Required("scope")
})

// AudienceCustomCriteria is the reviewed definition of a custom audience.
var AudienceCustomCriteria = Type("audience-custom-criteria", func() {
	Attribute("cities", ArrayOf(String), "Cities, matched on city and ip_city", func() { MaxLength(25) })
	Attribute("countries", ArrayOf(String), "Countries; broadens location to country_dropdown and ip_country", func() { MaxLength(25) })
	Attribute("contact_location", Boolean, "Include the contact-location branches (always gated by gate_list_id)")
	Attribute("event_registered", Boolean, "Include contacts who registered for an event held in the location")
	Attribute("education_enrolled", Boolean, "Include contacts who enrolled in education from the location")
	Attribute("registered_for", ArrayOf(String), "Exact event names: contacts registered for any of them", func() { MaxLength(25) })
	Attribute("gate_event_history", Boolean, "Also gate the event-history branches by gate_list_id")
	Attribute("gate_list_id", String, "The brand master list gated branches must be in")
	Attribute("property_filters", ArrayOf(AudienceCustomPropertyFilter), "Extra conditions ANDed into every branch", func() { MaxLength(10) })
	Attribute("speakers", AudienceCustomSpeakers, "Restrict to event speakers")
	Attribute("ambassadors", Boolean, "Restrict to community ambassadors")
	Attribute("education_topics", ArrayOf(String), "Course/topic keywords narrowing education enrolment to the brand's own courses", func() { MaxLength(25) })
	Attribute("education_topic_property", String, "The education event's course/topic property. On input, honoured only when it is one of the portal's candidates; otherwise the service picks the best one")
	Attribute("page_view_urls", ArrayOf(String), "Contacts who viewed a page whose URL contains any of these", func() { MaxLength(10) })
	Attribute("label", String, "The event(s) the audience is for; feeds the list name", func() { MaxLength(200) })
})

// AudienceCustomSimilarList is an existing list that may already be the requested audience.
var AudienceCustomSimilarList = Type("audience-custom-similar-list", func() {
	Attribute("list", AudienceListSearchResult, "The existing list")
	Attribute("recommendation", String, "The model's suggestion; absent when it could not assess the list", func() {
		Enum("reuse", "update", "unrelated")
	})
	Attribute("reason", String, "Why")
	Required("list")
})

// AudienceCustomAnswer answers one question from a previous interpretation.
var AudienceCustomAnswer = Type("audience-custom-answer", func() {
	Attribute("question_id", String, "The question's id")
	Attribute("question", String, "The question text, echoed back")
	Attribute("answer", String, "The chosen option or the operator's own words", func() { MaxLength(500) })
	Required("answer")
})

// AudienceCustomQuestion blocks the draft until answered.
var AudienceCustomQuestion = Type("audience-custom-question", func() {
	Attribute("id", String, "Stable id to send back with the answer")
	Attribute("question", String, "The question")
	Attribute("why", String, "Why it blocks the draft")
	Attribute("options", ArrayOf(String), "Clickable options; free text is also accepted")
	Required("id", "question", "options")
})

// AudienceCustomInterpretResult is the model's draft plus the portal lists resolved for it.
var AudienceCustomInterpretResult = Type("audience-custom-interpret-result", func() {
	Attribute("criteria", AudienceCustomCriteria, "Draft criteria for the operator to review")
	Attribute("brand_short", String, "The brand the model inferred")
	Attribute("gate", AudienceListSearchResult, "The brand master list found for the gate, already filled into criteria")
	Attribute("speakers_list", AudienceListSearchResult, "An existing speakers list, already filled into criteria")
	Attribute("questions", ArrayOf(AudienceCustomQuestion), "Questions that still block the draft")
	Attribute("notes", ArrayOf(String), "Caveats about the draft")
	Attribute("similar", ArrayOf(AudienceCustomSimilarList), "Existing lists that may already be this audience, found by name search and ranked by the model; it never adds one")
	Attribute("event", AudienceEventIdentity, "The event an event audience was planned from; absent for a plain custom request")
	Required("criteria", "questions", "notes", "similar")
})

// AudienceCustomInput is the preview/create payload.
var AudienceCustomInput = Type("audience-custom-input", func() {
	Attribute("criteria", AudienceCustomCriteria, "The reviewed criteria")
	// 200, not 250: HubSpot's list search refuses a longer name, so the taken-name check could
	// never see it (audience.CustomNameMaxLen).
	Attribute("name", String, "Explicit list name, at most 200 characters (HubSpot cannot search a longer one); derived from the criteria when omitted. A taken name is versioned, never reused", func() { MaxLength(200) })
	Required("criteria")
	// An explicit example: the generated one filled page_view_urls with prose sentences, which
	// the service refuses, so the CLI usage it produced was a request that returns a 400.
	Example(map[string]any{
		"criteria": map[string]any{
			"cities":           []string{"Seoul"},
			"countries":        []string{"South Korea"},
			"contact_location": true,
			"gate_list_id":     "26716",
			"label":            "OSS Korea",
		},
	})
})

// AudienceCustomPreviewResult is what create would build. Nothing is written.
var AudienceCustomPreviewResult = Type("audience-custom-preview-result", func() {
	Attribute("name", String, "The name the list would be created under")
	Attribute("criteria", AudienceCustomCriteria, "The criteria as they would be built")
	Attribute("branch_count", Int, "Filter branches after expanding roles")
	Attribute("education_topic_candidates", ArrayOf(String), "The education event's properties that could hold a course topic, best first")
	Attribute("gate", AudienceListSearchResult, "The gate list, as read from the portal")
	Attribute("upper_bound", Int, "The gate list's size when every branch is gated; absent otherwise")
	Attribute("warnings", ArrayOf(String), "Things that may make the list smaller than intended")
	Required("name", "criteria", "branch_count", "warnings")
	// An explicit example: the generated one set upper_bound beside ungated page-view and
	// registration branches, which the field's own description rules out. Here every branch
	// is a gated contact-location one, so upper_bound is the gate's size.
	Example(map[string]any{
		"name": "26Q4 - Seoul and South Korea - Mailable Contacts - OSS Korea",
		"criteria": map[string]any{
			"cities":           []string{"Seoul"},
			"countries":        []string{"South Korea"},
			"contact_location": true,
			"gate_list_id":     "26716",
			"label":            "OSS Korea",
		},
		"branch_count": 4,
		"gate": map[string]any{
			"list_id":     "26716",
			"name":        "26Q2 - The Linux Foundation - Master-list",
			"size":        2500000,
			"hubspot_url": "https://app.hubspot.com/contacts/8675309/lists/26716",
		},
		"upper_bound": 2500000,
		"warnings":    []string{},
	})
})

var _ = Service("lfx-v2-campaign-service-audience-builder", func() {
	Description("Explore a project's HubSpot portal to assemble, size, compose and QA a campaign audience.")

	Security(JWTAuth)

	Method("get-audience-builder-capabilities", func() {
		Description("Report whether this project's portal can support audience building.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(AudienceBuilderCapabilities)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/audience-builder/capabilities")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("list-audience-upcoming-events", func() {
		Description("List the Linux Foundation's upcoming events, soonest first, for the event picker. " +
			"Read from the events site's public listing and cached for an hour, the same for every project. " +
			"When the site cannot be reached and an earlier copy is held, that copy is returned with " +
			"stale set; with no copy held the answer is a 503. Needs no HubSpot connection.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(func() {
			Attribute("events", ArrayOf(AudienceUpcomingEvent), "Upcoming events, soonest first")
			Attribute("stale", Boolean, "True when the events site could not be re-read and an earlier copy is returned")
			Required("events", "stale")
		})
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/audience-builder/events")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("discover-audience-lists", func() {
		Description("Read an event page, then find and classify the portal's existing contact lists that qualify for its audience. Creates nothing.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("event_url", String, "Event page URL to read the identity from", func() {
				Example("https://events.linuxfoundation.org/kubecon-europe/")
			})
			Required("project_id", "event_url")
		})
		Result(AudienceDiscoveryResult)
		commonBriefErrors()
		HTTP(func() {
			POST("/projects/{project_id}/audience-builder/discover")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("search-audience-lists", func() {
		Description("Typeahead over the portal's contact lists, for attaching a list by hand.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("q", String, "Search query", func() { MinLength(1) })
			Required("project_id", "q")
		})
		Result(func() {
			Attribute("lists", ArrayOf(AudienceListSearchResult), "Matching lists")
			Required("lists")
		})
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/audience-builder/lists/search")
			Header("bearer_token:Authorization")
			Param("q")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("get-audience-suppression-lists", func() {
		Description("Resolve the standard suppression terms plus any brand or event-specific suppression lists in the portal.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("brand_short", String, "Short brand token to match brand suppression lists")
			Attribute("event_name", String, "Event name to match event-specific suppression lists")
			Attribute("registrants_event", String, "Edition (event name with year) whose current-registrants row to add", func() {
				MaxLength(200)
			})
			Required("project_id")
		})
		Result(func() {
			Attribute("lists", ArrayOf(AudienceSuppressionList), "Suppression rows, standard first")
			Attribute("standard_list", AudienceComposedList, "The project's standing standard suppression list, when it already exists")
			Required("lists")
		})
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/audience-builder/suppression-lists")
			Header("bearer_token:Authorization")
			Param("brand_short")
			Param("event_name")
			Param("registrants_event")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("get-audience-last-sent", func() {
		Description("Find the most recent marketing emails for this event family and report the lists each one targeted.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("event_name", String, "Event name to search emails for", func() { MinLength(1) })
			Attribute("brand_short", String, "Short brand token, used as a fallback search term")
			Attribute("limit", Int, "How many emails to report", func() {
				Minimum(1)
				Maximum(10)
				Default(3)
			})
			Required("project_id", "event_name")
		})
		Result(func() {
			Attribute("emails", ArrayOf(AudienceLastSentEmail), "Emails, most recently sent first")
			Required("emails")
		})
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/audience-builder/last-sent")
			Header("bearer_token:Authorization")
			Param("event_name")
			Param("brand_short")
			Param("limit")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("get-audience-newsletter-brands", func() {
		Description("List the brands that have SENT a HubSpot newsletter in this project's portal, most recently " +
			"sent first, for the newsletter surface's brand picker. A brand is read from the email name " +
			"(\"<YY>Q<N> - <Brand> - Newsletter - <Month>\"). Drafts and scheduled sends do not count. " +
			"The listing reads the portal's most recently updated emails up to a scan bound, so on a large " +
			"portal a brand whose newsletters are all older than that is not listed. A bounded read that " +
			"finds no sent newsletter at all is a recoverable failure, not an empty list. Cached per " +
			"project for 15 minutes.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(func() {
			Attribute("brands", ArrayOf(AudienceNewsletterBrand), "Brands, most recently sent first")
			Required("brands")
		})
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/audience-builder/newsletter-brands")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("get-audience-brand-newsletters", func() {
		Description("Find the brand's most recently SENT HubSpot newsletters and report the lists each one targeted. " +
			"A newsletter is a sent email whose NAME names the brand the way get-audience-newsletter-brands " +
			"reads it: the brand parsed from the name must EQUAL the given brand, ignoring case. It is " +
			"equality, not containment, so \"LF\" does not match an \"LF Education\" newsletter and " +
			"\"PyTorch\" does not match a \"PyTorch Foundation\" one; pass a brand exactly as that listing " +
			"returned it. The newest is the template a new issue clones; the rest are content " +
			"references. Drafts and scheduled sends are never returned.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("brand", String, "Brand as it appears in the newsletter's HubSpot email name", func() {
				MinLength(1)
				MaxLength(120)
				Example("OpenSSF")
			})
			Attribute("limit", Int, "How many newsletters to report", func() {
				Minimum(1)
				Maximum(10)
				Default(3)
			})
			Required("project_id", "brand")
		})
		Result(func() {
			Attribute("emails", ArrayOf(AudienceLastSentEmail), "Newsletters, most recently sent first")
			Required("emails")
		})
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/audience-builder/brand-newsletters")
			Header("bearer_token:Authorization")
			Param("brand")
			Param("limit")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("get-existing-audience-master-lists", func() {
		Description("Find master lists already composed for this event family, newest quarter first.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("event_name", String, "Event name to match", func() { MinLength(1) })
			Attribute("brand_short", String, "Short brand token to match")
			Required("project_id", "event_name")
		})
		Result(func() {
			Attribute("lists", ArrayOf(AudienceMasterListBrief), "Master lists, newest quarter first")
			Required("lists")
		})
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/audience-builder/existing-master-lists")
			Header("bearer_token:Authorization")
			Param("event_name")
			Param("brand_short")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("preview-audience-count", func() {
		Description("Count the union of the selected lists' memberships — exactly when that is within bounds, as an UPPER-bound estimate (the sum of list sizes, which double-counts overlap) when it is not, and as no number at all when any selected list did not report a size. Creates nothing.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			// MaxLength bounds a fan-out, not a form field: the sweep is two
			// sequential HubSpot round-trips per id, so an unbounded array is a
			// slow-request lever. Mirrors audience.PreviewMaxLists; rejecting here
			// costs one 400 instead of a gateway timeout with nothing in the log.
			Attribute("list_ids", ArrayOf(String), "Lists to union", func() {
				MinLength(1)
				MaxLength(50)
			})
			Required("project_id", "list_ids")
		})
		Result(AudiencePreviewCount)
		commonBriefErrors()
		HTTP(func() {
			POST("/projects/{project_id}/audience-builder/preview-count")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("describe-audience-lists", func() {
		Description("Describe in plain English who each list contains, from its HubSpot filter rules, so an operator " +
			"can see what an audience means before sending to it. Read-only: creates and changes nothing. " +
			"Rules are rendered deterministically from the filter tree; referenced lists, contact properties and " +
			"event types are named from the portal where the lookup budget allows, and fall back to their ids. " +
			"A list that cannot be read is reported with status not_found or unreadable rather than failing the " +
			"batch; the request fails only when NO list could be read.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			// MaxLength bounds a fan-out, as preview-count's does: one GetList per id plus the
			// name and label lookups their rules need.
			Attribute("list_ids", ArrayOf(String), "Lists to describe, in the order to return them", func() {
				MinLength(1)
				MaxLength(25)
			})
			Required("project_id", "list_ids")
		})
		Result(func() {
			Attribute("lists", ArrayOf(AudienceListDescription), "One description per requested id, in request order")
			Required("lists")
		})
		commonBriefErrors()
		HTTP(func() {
			// POST, like preview-count: the ids are a body, not a cache key, and a GET with 25
			// repeated query params is a URL that proxies log in full.
			POST("/projects/{project_id}/audience-builder/lists/describe")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("compose-audience-master", func() {
		Description("Create the master list in the project's HubSpot portal, excluding the requested suppressions directly through the project's standing standard suppression list and, when asked, the edition's current-registrants list (both found by name and reused), and when brief_id is supplied record the master as that brief's built audience. NOT idempotent.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("compose", AudienceComposeMasterInput, "What to compose the master list from")
			Required("project_id", "compose")
		})
		Result(AudienceComposeMasterResult)
		commonBriefErrors()
		// ComposePartial is separate from InternalServerError because the caller must NOT
		// retry it: the master create is unconfirmed upstream, and a retry could create a second
		// one. It carries the master's name so the UI can show what to reconcile. (Compose no
		// longer creates a suppression list of its own; the suppression fields stay in the
		// contract for older deployments.)
		Error("ComposePartial", AudienceComposePartialError, "Platform state was partially created; do not retry")
		HTTP(func() {
			POST("/projects/{project_id}/audience-builder/compose-master")
			Header("bearer_token:Authorization")
			// 201 rather than 200: the successful outcome is a new upstream resource, not a
			// computed answer.
			Response(StatusCreated)
			briefErrorResponses()
			Response("ComposePartial", StatusInternalServerError)
		})
	})

	Method("attach-existing-audience", func() {
		Description("Record lists that already exist in the project's HubSpot portal as a brief's built audience, without composing a new master. Every id is read back from the portal first. When every resolved standard suppression list is supplied they are recorded as the project's standing standard suppression list, and with current_registrants_event the edition's current-registrants list is recorded too; those two lists, found by name and reused, are the only lists HubSpot may create here, so an attach creates at most two. The recorded and returned suppression_list_ids are therefore not the input ids: the standing list's id replaces the standard ids, and the registrants list's id is appended. A list already holding either name that cannot safely be reused is a 409 naming it.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("attach", AudienceAttachExistingInput, "The existing lists to attach")
			Required("project_id", "attach")
		})
		Result(AudienceAttachExistingResult)
		commonBriefErrors()
		HTTP(func() {
			POST("/projects/{project_id}/audience-builder/attach-existing")
			Header("bearer_token:Authorization")
			// 201: a new audience row is the outcome.
			Response(StatusCreated)
			briefErrorResponses()
		})
	})

	Method("run-audience-qa", func() {
		Description("Audit a composed master list's filters: signal mapping, regulatory suppression, exclusion completeness, and whether this edition's own registrants are included. Creates nothing.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("list_ref", String, "List id or name to audit", func() { MinLength(1) })
			Attribute("targets_eu", Boolean, "The send targets the EU, so a GDPR suppression is expected")
			Attribute("targets_ca", Boolean, "The send targets Canada, so a CASL opt-out suppression is expected")
			// Custom lists and directly attached lists carry no suppression of their own: the
			// send applies it. Without these ids QA judged such a list on its own filters and
			// failed every one of them.
			Attribute("send_suppression_list_ids", ArrayOf(String), "Suppression lists the send applies on top of this list; counted like the list's own exclusions", func() {
				MaxLength(200)
			})
			// OPTIONAL, and the check it enables is OMITTED without it rather than guessed.
			//
			// A registration list names its own edition ("26Q2 AGNTCon + MCPCon North America
			// 2026 Event Registration"), so deciding whether an INCLUDED registration list is
			// THIS event's needs the event's name. Absent, `current_registrants` is omitted
			// entirely and `overall` is unaffected -- see the godoc on the result attribute.
			// Reporting NEEDS VERIFY instead, which this comment used to describe, flipped every
			// existing caller's audit: no client sends `event_name` yet, so every previously
			// PASSing audit would have become NEEDS VERIFY and trained operators to ignore the
			// verdict.
			Attribute("event_name", String, "This edition's event name, so an included registration list for THIS event can be told from another event's", func() {
				MinLength(1)
			})
			// OPTIONAL, and absent keeps today's behaviour exactly: check 4 runs whenever
			// `event_name` is set. Only `Post-Event` changes anything -- its intended audience IS
			// this edition's attendees, so check 4 reports NOT APPLICABLE instead of a false
			// CRITICAL (#244). The same vocabulary as a brief's stage, so a client sends the
			// stage it already holds rather than translating it.
			Attribute("stage", String, "The send's email stage. Post-Event marks check 4 (current_registrants) NOT APPLICABLE, since this edition's attendees are that send's intended audience; absent or any other stage runs it as before.", func() {
				briefStageEnum()
				Example("Post-Event")
			})
			Required("project_id", "list_ref")
		})
		Result(AudienceQaResult)
		commonBriefErrors()
		HTTP(func() {
			POST("/projects/{project_id}/audience-builder/qa/run")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("interpret-custom-audience", func() {
		Description("Interpret a free-text audience request into draft criteria and blocking questions. Uses a model; creates nothing.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("request", String, "The audience, described in plain words", func() {
				MinLength(1)
				MaxLength(2000)
			})
			Attribute("answers", ArrayOf(AudienceCustomAnswer), "Answers to earlier questions", func() { MaxLength(12) })
			Attribute("event_url", String, "An event page: makes this an event audience, planned from the page's name, brand, location and dates", func() {
				MaxLength(2048)
			})
			Required("project_id", "request")
		})
		Result(AudienceCustomInterpretResult)
		commonBriefErrors()
		HTTP(func() {
			POST("/projects/{project_id}/audience-builder/custom/interpret")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("preview-custom-audience", func() {
		Description("Validate custom criteria against the portal and return the list that would be created. Creates nothing.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("custom", AudienceCustomInput, "What to preview")
			Required("project_id", "custom")
		})
		Result(AudienceCustomPreviewResult)
		commonBriefErrors()
		HTTP(func() {
			POST("/projects/{project_id}/audience-builder/custom/preview")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("create-custom-audience", func() {
		Description("Create one custom contact list in the project's HubSpot portal from reviewed criteria. NOT idempotent.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("custom", AudienceCustomInput, "What to create")
			Required("project_id", "custom")
		})
		Result(AudienceComposedList)
		commonBriefErrors()
		// Same reason compose has it: an unconfirmed create may already exist upstream,
		// and a retry would make a second list.
		Error("ComposePartial", AudienceComposePartialError, "The create is unconfirmed; do not retry")
		HTTP(func() {
			POST("/projects/{project_id}/audience-builder/custom/create")
			Header("bearer_token:Authorization")
			Response(StatusCreated)
			briefErrorResponses()
			Response("ComposePartial", StatusInternalServerError)
		})
	})

	Method("list-audience-master-lists", func() {
		Description("The portal's standing brand master lists, newest quarter first: the choices for a custom audience's mailability gate when the brand's own was not found.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Required("project_id")
		})
		Result(func() {
			Attribute("lists", ArrayOf(AudienceListSearchResult), "Standing master lists")
			Required("lists")
		})
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/audience-builder/master-lists")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("plan-audience-brand-master", func() {
		Description("What a brand's standing master list would be built from: its opt-in list, the education enrollees and every event registration. Creates nothing.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("brand", String, "The brand the master is for", func() {
				MinLength(1)
				MaxLength(64)
			})
			Required("project_id", "brand")
		})
		Result(AudienceBrandMasterPlan)
		commonBriefErrors()
		HTTP(func() {
			GET("/projects/{project_id}/audience-builder/master-lists/plan")
			Header("bearer_token:Authorization")
			Param("brand")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("create-audience-brand-master", func() {
		Description("Create a brand's standing master list in the project's HubSpot portal from its member lists. A master the brand already has is returned as it is; otherwise NOT idempotent.")
		Payload(func() {
			bearerToken()
			projectIDAttr()
			Attribute("brand", String, "The brand the master is for", func() {
				MinLength(1)
				MaxLength(64)
			})
			Required("project_id", "brand")
		})
		Result(AudienceBrandMasterResult)
		commonBriefErrors()
		// Same reason the custom create has it: an unconfirmed create may already exist
		// upstream, and a retry would make a second list.
		Error("ComposePartial", AudienceComposePartialError, "The create is unconfirmed; do not retry")
		HTTP(func() {
			POST("/projects/{project_id}/audience-builder/master-lists")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
			Response("ComposePartial", StatusInternalServerError)
		})
	})
})
