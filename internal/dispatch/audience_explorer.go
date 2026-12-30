// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/audience"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/eventurl"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
)

// ---------------------------------------------------------------------------
// Audience exploration (LFXV2-2770)
//
// The orchestration half of the audience builder: it reads the project's HubSpot
// portal, and for one endpoint writes two lists into it. The DECISIONS all live in
// internal/audience, which is pure — this file only sequences calls, applies the
// budgets, and decides what a partial failure is allowed to look like.
//
// It is a separate type from AudienceBuilder even though it borrows that type's
// credential resolution, because the two have different contracts. AudienceBuilder
// materialises the audience a BRIEF commits to and its failures fail the brief.
// Exploration is what an operator does BEFORE committing, so almost everything here
// degrades to a partial answer with the gap named, rather than failing.
//
// The exception is ComposeAudienceMaster, which creates real contact lists in a
// production portal and is NOT idempotent.
// ---------------------------------------------------------------------------

// eventPageReader fetches an event page's bytes. Narrow, and satisfied in production
// only by eventurl.Fetcher, which carries the SSRF guard: the URL here is typed by an
// operator, so nothing may reach this seam with an unguarded HTTP client.
type eventPageReader interface {
	Fetch(ctx context.Context, eventURL string) ([]byte, error)
}

// eventPageParser extracts event metadata deterministically from a fetched page.
type eventPageParser interface {
	Parse(body []byte) eventurl.EventDetails
}

// completer is the LLM seam, used for ONE thing: recovering the short brand token
// ("CNCF") that no amount of markup parsing yields reliably.
//
// It is optional, and nothing an operator acts on depends on it. Discovery's
// classification is entirely deterministic — the model never decides which list gets
// mailed, because a model that guesses that is a model that can silently mail the
// wrong ten thousand people.
type completer interface {
	Complete(ctx context.Context, systemPrompt, userPrompt string) (string, error)
}

// AudienceExplorer implements the audience-builder exploration methods against a
// project's real HubSpot portal.
type AudienceExplorer struct {
	// builder supplies per-project credential resolution and its per-build client
	// cache. Embedded by pointer rather than re-implemented so there is exactly one
	// place in this service that turns a project id into a HubSpot client.
	builder *AudienceBuilder
	fetcher eventPageReader
	parser  eventPageParser
	llm     completer
	// now is injected so the quarter segment of a derived list name is testable. It
	// is never nil after construction.
	now func() time.Time
	// sleep waits between re-lookups of a standing list whose create was refused or
	// unconfirmed (findOrCreateStanding). Injected so tests do not wait; never nil after
	// construction.
	sleep func(ctx context.Context, d time.Duration) error
	// brandsCache holds each project's newsletter walk for newsletterBrandsTTL: the walk reads
	// the portal's whole marketing-email history (tens of seconds on the LF portal) and backs
	// both the brand dropdown and the previous-issue listing behind it, which are read far more
	// often than a brand starts a newsletter. Zero value is ready to use.
	brandsMu    sync.Mutex
	brandsCache map[string]cachedNewsletterWalk
	// events recognises an event page among the upcoming events; nil when there is no listing.
	events eventLookup
	// pages holds recent readings of event pages; see readEventPage. Zero value is ready to use.
	pagesMu sync.Mutex
	pages   map[string]cachedEventPage
	// pageReads shares one uncached reading of a page among the callers asking for it at once
	// (the draft and its opt-in discovery start together). Zero value is ready to use.
	pageReads singleflight.Group
	// lookupTimeout overrides eventLookupTimeout when set. Tests use it.
	lookupTimeout time.Duration
}

// sleepCtx waits d, or until ctx is done.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// NewAudienceExplorer constructs the explorer. fetcher, parser and llm may each be
// nil: a deployment without them still serves every endpoint that does not read an
// event page, and Discover reports what it could not do rather than failing.
func NewAudienceExplorer(builder *AudienceBuilder, fetcher eventPageReader, parser eventPageParser, llm completer) *AudienceExplorer {
	// A nil *llm.Client (what the container returns when AI_PROXY_URL/AI_API_KEY are
	// unset) arrives here as a non-nil interface holding a nil pointer, so the
	// `x.llm == nil` guards downstream read false and call through to a nil receiver.
	// Normalising at the single construction site is what makes "llm may be nil" in
	// the doc comment above actually true for every guard, rather than each guard
	// having to re-derive it. Same for the other two optional dependencies, which
	// reach their guards by the identical path.
	if isNilIface(llm) {
		llm = nil
	}
	if isNilIface(fetcher) {
		fetcher = nil
	}
	if isNilIface(parser) {
		parser = nil
	}
	return &AudienceExplorer{builder: builder, fetcher: fetcher, parser: parser, llm: llm, now: time.Now, sleep: sleepCtx}
}

// isNilIface reports whether v is either an untyped nil interface or an interface
// holding a nil pointer. reflect is the only way to see the second case.
//
// Only llm reaches this with a typed nil today (the container's eventFetcher and
// NewParser never return nil), but all three arrive by the same route and are
// guarded by the same `== nil` test, so normalising one and not the others would
// leave the next nil-returning constructor to rediscover this panic.
func isNilIface(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	return rv.Kind() == reflect.Pointer && rv.IsNil()
}

// ---------------------------------------------------------------------------
// Capabilities
// ---------------------------------------------------------------------------

// systemScopedHubSpot tags a PERMISSION rejection that surfaced on a request made with an
// already-resolved client, mirroring CreateList and BuiltInPortalID in audience_builder.go.
//
// Resolution cannot see this class of defect: the client was built from a credential that
// decrypted cleanly, and the token was only refused when it was first used. Every explore
// endpoint issues its HubSpot requests after that point, so a 401/403 can only appear here.
//
// The origin half is what makes it worth tagging at all. A foundation with no HubSpot
// connection of its own now resolves the LF SYSTEM row — the ordinary case, not the exception —
// so one revoked shared token rejects every such foundation at once. Untagged, each of them is
// told to audit a HubSpot configuration that is correct, while nothing names the single row an
// operator could rotate.
//
// Non-permission errors pass through UNCHANGED. They carry classifications this must not
// flatten — hubspot.IsUnconfirmed's "a list may exist, go look" above all, which is how a
// duplicate contact list gets made — and a read timeout is not a credential to rotate.
func systemScopedHubSpot(err error, fromSystem bool) error {
	if err == nil || !hubspot.IsPermissionRejection(err) {
		return err
	}
	tagged := fmt.Errorf("%w: %w", domain.ErrConnectionNotUsable, err)
	if fromSystem {
		return fmt.Errorf("%w: %w", domain.ErrSystemConnectionNotUsable, tagged)
	}
	return tagged
}

// Capabilities reports whether this project has a usable HubSpot connection.
//
// It resolves a client and throws it away. That is the only LOCAL test available:
// "a connection row exists" is not the same as "a client can be built from it", and
// the difference (a connection deactivated, or an undecryptable credential) is
// exactly what leaves an operator staring at a tab whose every button fails.
//
// SCOPE, stated because the field name over-promises: `HubSpotConfigured: true` means
// "a client can be BUILT for this project", not "that client can talk to HubSpot". A
// syntactically valid but revoked or expired token passes this check — nothing here
// makes an authenticated call. That is deliberate: this endpoint gates whether the tab
// renders at all, so paying for a live round-trip on every page load to catch a case
// the first real request surfaces anyway is the wrong trade. The real requests DO fail
// closed on a revoked token now (the search paths propagate permission rejections
// rather than reporting an empty portal), so the operator gets a typed 503 on first use
// instead of a silent empty state.
//
// Never returns an error. An unresolvable connection is the ANSWER here, not a
// failure — this endpoint exists to drive a degraded UI, so failing it would leave
// the caller unable to render even the explanation.
func (x *AudienceExplorer) Capabilities(ctx context.Context, projectID string) audience.ExploreCapabilities {
	// resolveClient, not client: this answers without an authenticated call (see above), so it
	// must not pay for the link-portal lookup either.
	if _, _, err := x.builder.resolveClient(ctx, projectID); err != nil {
		// The underlying error is logged, not returned: it can name the connection
		// store and its failure modes, and this string is rendered to an operator.
		slog.WarnContext(ctx, "audience builder unavailable for project",
			"project_id", projectID, "error", err)
		return audience.ExploreCapabilities{
			HubSpotConfigured: false,
			Detail:            "No usable HubSpot connection resolves for this project. Connect HubSpot, or check that the existing connection is still active.",
		}
	}
	return audience.ExploreCapabilities{HubSpotConfigured: true}
}

// ---------------------------------------------------------------------------
// Discovery
// ---------------------------------------------------------------------------

// Discover reads the event page, then finds and classifies the portal's existing
// lists that qualify for the event's audience. It creates nothing.
func (x *AudienceExplorer) Discover(ctx context.Context, projectID, eventURL string) (outcome *audience.DiscoveryOutcome, err error) {
	client, fromSystem, err := x.builder.client(ctx, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { err = systemScopedHubSpot(err, fromSystem) }()

	identity, err := x.eventIdentity(ctx, eventURL)
	if err != nil {
		return nil, err
	}

	keywords := audience.EventKeywords(identity.Name)
	candidates, serr := x.searchCandidates(ctx, client, identity, keywords)
	if serr != nil {
		return nil, serr
	}
	// The page named no brand: take the one this event's own lists are filed under.
	// Resolved BEFORE classification, which reads the brand: a brand-scoped list
	// (an education child filed under the brand) is only recognised with it.
	if strings.TrimSpace(identity.BrandShort) == "" {
		names := make([]string, 0, len(candidates))
		for _, c := range candidates {
			names = append(names, c.Name)
		}
		identity.BrandShort = audience.DominantBrand(names, identity.Name)
	}

	// Newest quarter first, so the inspection budget is spent on the lists most
	// likely to be the current edition's rather than on whatever the search returned
	// first (HubSpot's list search has no recency ordering at all).
	sort.SliceStable(candidates, func(i, j int) bool { return audience.NewerFirst(candidates[i], candidates[j]) })

	out := &audience.DiscoveryOutcome{Event: identity, Lists: []audience.DiscoveredList{}}
	found := map[audience.Signal]struct{}{}
	seenClassified := map[string]struct{}{}
	cache := map[string]*hubspot.List{}

	for _, candidate := range candidates {
		// No dedup guard here, deliberately: searchCandidates already dedupes its hits by
		// list id, so a repeated top-level candidate cannot reach this loop. The rollup
		// child loop below DOES need one — children come from RollupChildIDs, not from the
		// search, so two rollups naming the same child collide.
		if out.Inspected >= audience.DiscoveryMaxInspections {
			break
		}
		out.Inspected++
		list, filters, gerr := x.listWithFilters(ctx, client, cache, candidate.ListID)
		if gerr != nil {
			// One unreadable list must not lose the other thirty-nine. The list simply
			// does not appear, which is the same outcome as it not matching.
			slog.WarnContext(ctx, "audience discovery could not read a candidate list",
				"project_id", projectID, "list_id", candidate.ListID, "error", gerr)
			continue
		}

		// A rollup list selects purely by membership of OTHER lists, so classifying it
		// would yield `uncertain` while discarding the children that carry the real
		// evidence. Its children are inspected instead — and they count against the
		// budget, because each one is a HubSpot round-trip.
		//
		// An exclusion-only rollup (every filter is NOT_IN_LIST) has no INCLUDED
		// children at all: RollupChildIDs skips exclusion references by design, so
		// childIDs comes back empty here even though IsRollup is true. That must not
		// silently drop the list from the outcome -- classify the list itself instead
		// of falling through to the loop's `continue`, which would leave it neither
		// classified nor reported.
		// A rollup named as a suppression, test or staff list is never expanded: its
		// children are what it suppresses (or tests), and offering one would include the
		// very contacts the parent exists to keep out. It is classified, and hidden, as
		// itself. A master rollup is still expanded; its children are real signals.
		parentHidden := false
		if reason, hidden := audience.DiscoveryHidden(list.Name, false); hidden && reason != "master" {
			parentHidden = true
		}
		if childIDs := audience.RollupChildIDs(filters); !parentHidden && audience.IsRollup(filters) && len(childIDs) > 0 {
			for _, childID := range childIDs {
				// Same reason as the outer loop: two rollups can name the same child, and
				// the second costs no read but would still spend a budget slot.
				if _, dup := seenClassified[childID]; dup {
					continue
				}
				if out.Inspected >= audience.DiscoveryMaxInspections {
					break
				}
				out.Inspected++
				child, childFilters, cerr := x.listWithFilters(ctx, client, cache, childID)
				if cerr != nil {
					slog.WarnContext(ctx, "audience discovery could not read a rollup child list",
						"project_id", projectID, "list_id", childID, "error", cerr)
					continue
				}
				x.classifyInto(out, found, seenClassified, child, childFilters, identity)
			}
			continue
		}

		x.classifyInto(out, found, seenClassified, list, filters, identity)
	}

	out.MissingSignals = audience.MissingSignals(found)
	return out, nil
}

// classifyInto classifies one list and appends it to the outcome, de-duplicating by
// list id (a list can be reached both directly and as a rollup child).
func (x *AudienceExplorer) classifyInto(
	out *audience.DiscoveryOutcome,
	found map[audience.Signal]struct{},
	seen map[string]struct{},
	list *hubspot.List,
	filters []audience.ListFilter,
	identity audience.EventIdentity,
) {
	if list == nil {
		return
	}
	if _, dup := seen[list.ListID]; dup {
		return
	}
	seen[list.ListID] = struct{}{}

	classification := audience.ClassifyList(list.Name, filters, identity)
	// Never offered for inclusion: a suppression would put an opt-out audience into the
	// send, and masters, test and staff lists each belong elsewhere or nowhere.
	if _, hide := audience.DiscoveryHidden(list.Name, classification.Signal == audience.SignalUncertain); hide {
		out.Hidden++
		return
	}
	// `uncertain` is recorded as a visible row but NOT as a signal found. Counting it
	// would suppress the missing-signal section for a portal where nothing was
	// actually identified — the one case where that section matters most.
	if classification.Signal != audience.SignalUncertain {
		found[classification.Signal] = struct{}{}
	}
	out.Lists = append(out.Lists, audience.DiscoveredList{
		ListRow:  listRow(list),
		Signal:   classification.Signal,
		Reason:   classification.Reason,
		ListType: list.ProcessingType,
		Scope:    classification.Scope,
	})
}

// searchCandidates runs discovery's searches and returns the plausible hits,
// de-duplicated by list id.
//
// Returns an error ONLY for a credential rejection. Every other per-query failure is
// absorbed, because one bad query must not lose the hits the others returned — but a
// revoked token fails every query alike, and absorbing those would turn a broken
// connection into a confident "this portal has no lists".
func (x *AudienceExplorer) searchCandidates(ctx context.Context, client *hubspot.Client, identity audience.EventIdentity, keywords map[string]struct{}) ([]audience.ListCandidate, error) {
	seen := map[string]struct{}{}
	out := make([]audience.ListCandidate, 0, 32)
	for _, query := range audience.DiscoveryQueries(identity) {
		hits, err := client.SearchLists(ctx, query)
		if err != nil {
			// A revoked token fails EVERY query, so continuing past them all reports an
			// empty portal for what is really a credential problem — and bypasses the
			// deferred systemScopedHubSpot classifier that would make it a typed 503.
			if hubspot.IsPermissionRejection(err) {
				return nil, err
			}
			// A failed search narrows the candidate set; it does not invalidate the
			// hits the other queries returned. Discovery reports what it found.
			slog.WarnContext(ctx, "audience discovery search failed", "query_len", len(query), "error", err)
			continue
		}
		for i := range hits {
			hit := &hits[i]
			if _, dup := seen[hit.ListID]; dup {
				continue
			}
			if !audience.IsPlausibleCandidate(hit.Name, keywords) {
				continue
			}
			seen[hit.ListID] = struct{}{}
			out = append(out, listCandidate(hit))
		}
	}
	return out, nil
}

// eventIdentity resolves the event's name, brand token and dates from its page.
//
// The parse is deterministic and authoritative for the name and dates. The LLM is
// asked only to improve on it — for the brand token, which markup does not carry —
// and its answer is accepted only where it does not contradict the parse.
func (x *AudienceExplorer) eventIdentity(ctx context.Context, eventURL string) (audience.EventIdentity, error) {
	page, err := x.readEventPage(ctx, eventURL)
	if err != nil {
		return audience.EventIdentity{}, err
	}
	return page.identity, nil
}

// enrichIdentity asks the model for the brand token, and for a name or dates only
// where the parse produced none. It reports whether the reading is complete: true when
// there is no model to ask or the model answered, false when the model failed and a later
// call could do better.
func (x *AudienceExplorer) enrichIdentity(ctx context.Context, identity *audience.EventIdentity, details eventurl.EventDetails) bool {
	if x.llm == nil {
		return true
	}
	// The page is third-party content an operator merely pointed at, so it is delimited and
	// declared untrusted rather than concatenated in raw. The markers are what the system prompt
	// tells the model to treat as data; `sanitizePromptField` keeps the content from closing them
	// early or spanning lines, so injected text cannot escape the block it is quoted in.
	prompt := strings.Join([]string{
		"BEGIN PAGE METADATA",
		"name: " + sanitizePromptField(details.Name),
		"description: " + sanitizePromptField(details.Description),
		"location: " + sanitizePromptField(details.Location),
		"start: " + sanitizePromptField(details.StartDate),
		"end: " + sanitizePromptField(details.EndDate),
		"END PAGE METADATA",
	}, "\n")
	raw, err := x.llm.Complete(ctx, audience.EventExtractionSystemPrompt, prompt)
	if err != nil {
		// Degrading is correct: without a brand token the brand-scoped suppression
		// probes are skipped and the standard ones still run. Nothing is
		// misclassified, only fewer rows are offered.
		slog.WarnContext(ctx, "audience discovery could not extract an event brand", "error", err)
		return false
	}
	var extracted struct {
		EventName  string   `json:"eventName"`
		BrandShort string   `json:"brandShort"`
		EventDates []string `json:"eventDates"`
	}
	if err := json.Unmarshal([]byte(stripJSONFence(raw)), &extracted); err != nil {
		slog.WarnContext(ctx, "audience discovery got an unparseable event extraction", "error", err)
		return false
	}
	// The model's reply is derived from untrusted page content, so it is bounded on the way out
	// as well as on the way in. BrandShort reaches EventKeywords and MasterListName, and Name is
	// used the same way — a multi-line or unbounded value there would carry injected text into a
	// produced list name. Neither is interpreted as an instruction anywhere, so collapsing and
	// truncating is enough; nothing here needs to reject a merely odd-looking brand.
	identity.BrandShort = sanitizeExtractedField(extracted.BrandShort)
	if identity.Name == "" {
		identity.Name = sanitizeExtractedField(extracted.EventName)
	}
	if len(identity.Dates) == 0 {
		identity.Dates = audience.SanitizeEventDates(extracted.EventDates)
	}
	return true
}

// extractedFieldMaxLen bounds a model-returned identity field. Real event names and brand
// tokens are far shorter; this only has to stop an unbounded one reaching a list name.
const extractedFieldMaxLen = 200

// sanitizeExtractedField collapses whitespace and bounds a value the model returned.
func sanitizeExtractedField(v string) string {
	out := strings.Join(strings.Fields(v), " ")
	if len(out) > extractedFieldMaxLen {
		out = out[:extractedFieldMaxLen]
	}
	return out
}

// promptFieldMaxLen bounds a single scraped field in the prompt. A page can carry an
// arbitrarily long description, and the budget matters less than the fact that a very long
// field is where injected text hides.
const promptFieldMaxLen = 500

// sanitizePromptField makes one scraped value safe to quote inside the delimited block.
//
// Newlines are collapsed because the block is line-oriented: a value containing "\nEND PAGE
// METADATA" would otherwise close the block early and everything after it would read as
// instructions rather than data. The marker words are neutralised for the same reason, since
// collapsing lines alone still lets a value end the block if the model is lenient about
// surrounding whitespace. Truncation bounds the rest.
func sanitizePromptField(v string) string {
	out := strings.Join(strings.Fields(v), " ")
	out = strings.ReplaceAll(out, "BEGIN PAGE METADATA", "[removed]")
	out = strings.ReplaceAll(out, "END PAGE METADATA", "[removed]")
	if len(out) > promptFieldMaxLen {
		out = out[:promptFieldMaxLen]
	}
	return out
}

// stripJSONFence unwraps a fenced code block around a model's JSON reply, matching
// parseEmailCopyResponse in internal/service — the same model behind the same LiteLLM
// proxy answers both, and it fences often enough that not handling it here would drop
// the brand token on a reply that is otherwise perfectly good.
func stripJSONFence(raw string) string {
	out := strings.TrimSpace(raw)
	out = strings.TrimPrefix(out, "```json")
	out = strings.TrimPrefix(out, "```")
	out = strings.TrimSuffix(out, "```")
	return strings.TrimSpace(out)
}

// ---------------------------------------------------------------------------
// Search, suppression, last-sent, existing masters
// ---------------------------------------------------------------------------

// SearchLists is the typeahead over the portal's contact lists, for attaching a list
// by hand. Unfiltered by any predicate on purpose: the operator is the filter.
func (x *AudienceExplorer) SearchLists(ctx context.Context, projectID, query string) (rows []audience.ListRow, err error) {
	// MinLength(1) at the edge accepts "   ", which the HubSpot client then trims to an empty
	// query and answers by walking every list page — turning a typeahead keystroke into the
	// endpoint's worst-case fan-out. Rejected here as the invalid request it is.
	if strings.TrimSpace(query) == "" {
		return nil, fmt.Errorf("%w: a list search needs a non-whitespace query", audience.ErrInvalidRequest)
	}
	client, fromSystem, err := x.builder.client(ctx, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { err = systemScopedHubSpot(err, fromSystem) }()

	hits, err := client.SearchLists(ctx, query)
	if err != nil {
		return nil, err
	}
	out := make([]audience.ListRow, 0, len(hits))
	for i := range hits {
		out = append(out, listRow(&hits[i]))
	}
	return out, nil
}

// StrictStandardSuppressions resolves every standard suppression term with the strict lookup the
// write path uses: a failed search is an error, never an unresolved row. A term with an empty ListID
// in the result was searched and genuinely not found. The email configuration reads its mandatory
// set through this, because the lenient read cannot tell a missing standard list from a failed
// search, and an incomplete set passed to attach-existing is recorded as a deliberate selection.
func (x *AudienceExplorer) StrictStandardSuppressions(ctx context.Context, projectID string) (rows []audience.SuppressionRow, err error) {
	client, fromSystem, err := x.builder.client(ctx, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { err = systemScopedHubSpot(err, fromSystem) }()
	return x.standardRows(ctx, client, true)
}

// SuppressionLists resolves the suppression rows an operator chooses from: the fixed
// portfolio-wide hygiene lists, the brand's own opt-out list, the event's own suppression
// list carried over from a prior edition, and -- when registrantsEvent names the current
// edition -- that edition's current registrants. standing is the project's standing
// standard suppression list when it already exists, for the picker to link to.
//
// A standard row whose list does not resolve is returned with an empty ListID rather than
// dropped. An operator who cannot see that the GDPR row is unavailable will assume it
// was applied. It creates nothing: a registrants list that does not exist yet comes back
// with WillCreate set and is created when an attach or compose applies it.
func (x *AudienceExplorer) SuppressionLists(ctx context.Context, projectID, brandShort, eventName, registrantsEvent string) (rows []audience.SuppressionRow, standing *audience.ListRow, err error) {
	client, fromSystem, err := x.builder.client(ctx, projectID)
	if err != nil {
		return nil, nil, err
	}
	defer func() { err = systemScopedHubSpot(err, fromSystem) }()

	out, err := x.standardRows(ctx, client, false)
	if err != nil {
		return nil, nil, err
	}

	optional, err := x.brandAndEventRows(ctx, client, brandShort, eventName)
	if err != nil {
		return nil, nil, err
	}
	out = append(out, optional...)

	// No row for an edition without its year: its list would match nobody (see
	// audience.RegistrantsEditionOK), and offering it ticked would read as applied.
	if edition := strings.TrimSpace(registrantsEvent); audience.RegistrantsEditionOK(edition) {
		name := audience.CurrentRegistrantsName(edition)
		row := audience.SuppressionRow{
			Key:      "current_registrants",
			Label:    "Current registrants - " + edition,
			Category: audience.SuppressionCategoryCurrentRegistrants,
			Name:     name,
		}
		// Lenient like the standard rows: a failed search leaves the row with no list id and
		// WillCreate unset (the picker cannot say whether it exists) rather than failing the
		// whole picker. A permission rejection still fails it -- see standardRows.
		hit, lerr := exactList(ctx, client, name)
		switch {
		case lerr != nil && hubspot.IsPermissionRejection(lerr):
			return nil, nil, lerr
		case lerr != nil:
			slog.WarnContext(ctx, "current registrants list search failed", "error", lerr)
		case hit != nil:
			row.ListID, row.Size, row.HubSpotURL = hit.ListID, sizeOf(hit), hit.AppURL
		default:
			row.WillCreate = true
		}
		out = append(out, row)
	}

	// The standing list is a link for the picker, never a gate: a failed search omits it.
	hit, lerr := exactList(ctx, client, audience.StandardSuppressionName(projectID))
	switch {
	case lerr != nil && hubspot.IsPermissionRejection(lerr):
		return nil, nil, lerr
	case lerr != nil:
		slog.WarnContext(ctx, "standing standard suppression list search failed", "error", lerr)
	case hit != nil:
		row := listRow(hit)
		standing = &row
	}

	// The brand and event rows are APPENDED rather than resolved-or-placeheld,
	// because unlike the fixed set they are not expected to exist: most events have
	// no prior edition's suppression list, and an empty row for one would read as a
	// missing required suppression.
	return out, standing, nil
}

// OptionalSuppressionLists resolves only the brand's own opt-out list and the event's own
// suppression list, the rows SuppressionLists adds to the standard set. It is for a caller that
// already read the standard set strictly (StrictStandardSuppressions) and would discard a second,
// lenient read of it. A list that is not there has no row.
func (x *AudienceExplorer) OptionalSuppressionLists(ctx context.Context, projectID, brandShort, eventName string) (rows []audience.SuppressionRow, err error) {
	client, fromSystem, err := x.builder.client(ctx, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { err = systemScopedHubSpot(err, fromSystem) }()
	return x.brandAndEventRows(ctx, client, brandShort, eventName)
}

// brandAndEventRows looks up the brand's opt-out list and the event's suppression list with the
// lenient match: a failed search leaves its row out, and a permission rejection is an error.
func (x *AudienceExplorer) brandAndEventRows(ctx context.Context, client *hubspot.Client, brandShort, eventName string) ([]audience.SuppressionRow, error) {
	var out []audience.SuppressionRow
	if probe := audience.BrandOptOutProbe(brandShort); probe != "" {
		hit, berr := x.bestMatch(ctx, client, []string{probe}, func(name string) bool {
			return audience.MatchesBrandOptOut(name, brandShort)
		})
		if berr != nil {
			return nil, berr
		}
		if hit != nil {
			out = append(out, audience.SuppressionRow{
				Key:        "brand_global_opt_outs",
				Label:      audience.BrandOptOutLabel(brandShort),
				Category:   audience.SuppressionCategoryBrand,
				ListID:     hit.ListID,
				Name:       hit.Name,
				Size:       sizeOf(hit),
				HubSpotURL: hit.AppURL,
			})
		}
	}

	if probes := audience.EventSuppressionProbes(eventName); len(probes) > 0 {
		keywords := audience.EventKeywords(eventName)
		// The brand's words are allowed beside the event's: a list named under the "<quarter> -
		// <brand> - <event>" convention carries them, and the match refuses any other word the
		// event does not have (a sibling event's list).
		brandWords := audience.EventKeywords(brandShort)
		hit, berr := x.bestMatch(ctx, client, probes, func(name string) bool {
			return audience.MatchesBrandEventSuppression(name, keywords, brandWords)
		})
		if berr != nil {
			return nil, berr
		}
		if hit != nil {
			out = append(out, audience.SuppressionRow{
				Key:        "event_suppression",
				Label:      audience.EventSuppressionLabel(eventName),
				Category:   audience.SuppressionCategoryEvent,
				ListID:     hit.ListID,
				Name:       hit.Name,
				Size:       sizeOf(hit),
				HubSpotURL: hit.AppURL,
			})
		}
	}
	return out, nil
}

// ExistingMasterLists finds master lists already composed for this event family,
// newest quarter first — so an operator can reuse last edition's rather than compose
// a near-duplicate under a slightly different name.
func (x *AudienceExplorer) ExistingMasterLists(ctx context.Context, projectID, eventName, brandShort string) (masters []audience.ListRow, err error) {
	client, fromSystem, err := x.builder.client(ctx, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { err = systemScopedHubSpot(err, fromSystem) }()

	keywords := audience.EventKeywords(eventName)
	seen := map[string]struct{}{}
	matches := make([]audience.ListCandidate, 0, 8)
	rows := map[string]audience.ListRow{}
	// Holds the last ordinary probe failure so an all-failed sweep cannot answer "none exists".
	var probeErr error

	for _, probe := range audience.ExistingMasterProbes(brandShort, eventName) {
		hits, serr := client.SearchLists(ctx, probe)
		if serr != nil {
			// A credential rejection fails every probe alike; swallowing them all would
			// report "no master lists exist" for a broken connection.
			if hubspot.IsPermissionRejection(serr) {
				return nil, serr
			}
			// Remembered, not just logged: this lookup exists to REVEAL an existing master
			// so the operator does not compose a second one. If every probe fails, an empty
			// result is read as "none exists" and the next compose — which is not
			// idempotent — creates a duplicate. Same reasoning as LastSent's incomplete sweep.
			slog.WarnContext(ctx, "existing-master search failed", "project_id", projectID, "error", serr)
			probeErr = serr
			continue
		}
		for i := range hits {
			hit := &hits[i]
			if _, dup := seen[hit.ListID]; dup {
				continue
			}
			if !audience.MatchesExistingMaster(hit.Name, brandShort, eventName, keywords) {
				continue
			}
			seen[hit.ListID] = struct{}{}
			matches = append(matches, listCandidate(hit))
			rows[hit.ListID] = listRow(hit)
		}
	}

	// Nothing matched AND a probe failed: no evidence establishes that no master exists, and
	// that is the answer the caller acts on by composing a new one.
	if len(matches) == 0 && probeErr != nil {
		return nil, probeErr
	}

	sort.SliceStable(matches, func(i, j int) bool { return audience.NewerFirst(matches[i], matches[j]) })
	out := make([]audience.ListRow, 0, len(matches))
	for _, m := range matches {
		out = append(out, rows[m.ListID])
	}
	return out, nil
}

// LastSent reports the most recent marketing emails for this event family and the
// lists each one targeted.
//
// Only emails that actually WENT OUT count. A draft's selection is what someone was in
// the middle of deciding, and presenting it as precedent would recommend an audience
// nobody ever approved.
//
// ONE portal walk, not one per search term. The query SearchEmails takes is never sent
// upstream -- matching is client-side over rows the walk already holds -- so the previous
// two-term loop re-read identical pages and bought nothing but round trips. The tiered
// token rule that replaced those terms lives in audience.MatchLastSent.
func (x *AudienceExplorer) LastSent(ctx context.Context, projectID, eventName, brandShort string, limit int) (sent []audience.LastSentEmail, err error) {
	client, fromSystem, err := x.builder.client(ctx, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { err = systemScopedHubSpot(err, fromSystem) }()

	if limit <= 0 {
		limit = 3
	}
	terms := audience.NewLastSentTerms(eventName, brandShort)
	now := x.now()

	// No terms, no lookup. The design constrains event_name only with MinLength(1), so a
	// name that year-strips to nothing ("2026"), or whose every token is dropped as ≤2
	// characters ("NA EU"), empties the event's own two tiers. The gate is IsEmpty across all
	// three, though, so this short-circuits only when brand_short is degenerate or absent too:
	// a usable brand still sweeps and can still answer from the brand fallback, which is the
	// same thing a real event name gets when nothing matches the event. Handing genuinely
	// empty terms to the walk would match no row, reach the scan bound with nothing accepted
	// and come back as ErrSearchIncomplete -- a 503 for a request that carries nothing to
	// search on. With no evidence there is nothing to look up, which is the reasoning
	// SharesKeyword already applies to an empty keyword set.
	if terms.IsEmpty() {
		slog.WarnContext(ctx, "last-sent event name yielded no searchable terms",
			"project_id", projectID)
		return []audience.LastSentEmail{}, nil
	}

	// The predicate is the TOKEN RULE ALONE; the state and future-date gates run in the loop
	// below. That split matters because walkEmails cannot tell "no row matched this event"
	// from "rows matched but none of them had gone out" -- a bound reached with zero ACCEPTED
	// rows is reported as ErrSearchIncomplete. Gating inside the predicate therefore turned a
	// TRUE absence, an event whose only emails are drafts, into a 503 on any portal past the
	// scan bound. Accepting the draft here and rejecting it below keeps the walk's
	// false-absence guard measuring the thing it exists to measure.
	emails, searchBounded, serr := client.SearchEmailsMatchingBounded(ctx, func(e hubspot.Email) bool {
		return audience.MatchLastSent(e.Name, e.Subject, terms).Matched
	})
	if serr != nil {
		// EVERY failure propagates, including a plain transport error that the old
		// per-term loop logged and swallowed. With one walk there is no second term to
		// fall through to, and "no prior sends" is the single most misleading thing this
		// endpoint can say: an operator reads an empty panel as "this event has never
		// been emailed" and builds the next audience from scratch. A recoverable failure
		// is the honest answer -- the same trade hubspot.ErrSearchIncomplete makes one
		// layer down, which also reaches the caller through here unwrapped.
		return nil, serr
	}

	seen := map[string]struct{}{}
	candidates := make([]ranked, 0, 8)
	for _, email := range emails {
		// A single walk cannot repeat an id through a stalled cursor (the client refuses
		// one), but a portal mutating BETWEEN pages can legitimately surface a row twice.
		if _, dup := seen[email.ID]; dup {
			continue
		}
		seen[email.ID] = struct{}{}
		// Only a send is precedent. Rejected HERE rather than in the predicate so that the
		// walk still reports having found candidate rows -- see the predicate's comment above.
		if !isPublished(email.State) || sentInTheFuture(string(email.PublishDate), now) {
			continue
		}
		// Re-classify rather than smuggling the verdict out of the predicate: a filter a
		// client calls should be pure, and the rule is a map over two strings.
		m := audience.MatchLastSent(email.Name, email.Subject, terms)
		candidates = append(candidates, ranked{
			email:     email,
			sentAt:    hubspot.ParseEmailTime(string(email.PublishDate)),
			overlap:   m.Overlap,
			fallback:  m.Fallback,
			brandOnly: m.BrandOnly,
		})
	}

	// A bounded walk whose candidates were ALL rejected here is a false absence, and the
	// layer below cannot see it. `ErrSearchIncomplete` fires on a bound reached with nothing
	// ACCEPTED BY THE PREDICATE -- and the predicate deliberately admits drafts so that the
	// guard keeps measuring "nothing matched this event" rather than "nothing had gone out".
	// The cost of that split is this case: 2000 matching drafts past the bound satisfied the
	// walk, emptied here, and returned `(empty, nil)` -- the operator reads "this event has
	// never been emailed" while the portal holds 2000 matching rows it never finished reading.
	//
	// Only when the walk was INCOMPLETE. A walk that read the portal to the end and whose rows
	// were all drafts is a TRUE absence: there is genuinely no prior send, and that is the very
	// case the predicate split exists to report honestly rather than as a 503.
	if searchBounded && len(candidates) == 0 {
		return nil, fmt.Errorf("last-sent: the email search stopped at its scan bound and every row it matched was a draft or a scheduled send, so an empty history cannot be distinguished from an unread one: %w", hubspot.ErrSearchIncomplete)
	}

	// The brand tier and a generic-only hit are both FALLBACK, admissible only when nothing
	// matched the event DISTINCTIVELY. Gating on brand-only alone left the generic case
	// counting as an event match, so for an event whose whole name is portfolio-common every
	// row was a full match and the brand rows were deleted by rows no stronger than they were.
	//
	// This replaces the old loop's break-on-first-matching-term, and is strictly stronger than
	// it: the break only suppressed the brand when an EARLIER term had already matched, whereas
	// this suppresses brand-only rows whenever an event match exists anywhere in the sweep,
	// regardless of which page it landed on.
	// NOT partitioned here, deliberately. The classification is settled, but whether a row is
	// a real SEND is not: the loop above could only consult the PROJECTED date, and
	// `sentInTheFuture` treats an ABSENT one as "not future" on purpose. So on a portal that
	// omits publishDate, a PUBLISHED_OR_SCHEDULED row booked for next month survives as an
	// event match — and partitioning on it here would DELETE every fallback row permanently,
	// only for the authoritative re-check below to then drop that same row as future. The
	// operator is left with nothing: the false empty history this endpoint exists to prevent,
	// reintroduced through the one gate that cannot yet see the truth.
	//
	// Fallback rows therefore ride through the shortlist, so they are still available to be
	// promoted if the event matches evaporate. `keepStrongestTier` does the partition below,
	// on the survivors.

	// Most recently SENT first -- the published contract, and previously not what happened.
	// Ranking was keyword overlap alone, so a wordy old email outranked a recent send, and the
	// send date was not even read until after the truncation below.
	//
	// Keyword overlap is the TIEBREAK, not the key: it measures how well a name matches, which
	// says nothing about when the email went out. A row whose date the portal did not report
	// sorts LAST rather than first -- an unknown date must not outrank a known one, and must
	// never be read as an instant in 1970. Remaining ties keep the walk's newest-edited-first
	// order, which SliceStable preserves.
	sort.SliceStable(candidates, func(i, j int) bool {
		return beforeInSendOrder(candidates[i], candidates[j])
	})

	// A SHORTLIST, not the answer: read the authoritative date for more rows than will be
	// returned. The sort above can only see the PROJECTED date, so on a portal that ignores
	// includedProperties every candidate is undated and that order degenerates to the walk's
	// newest-EDITED-first. Truncating to limit there would choose the survivors by edit date,
	// and no later sort could bring back a send already cut -- re-sorting reorders what is in
	// hand, it cannot recover what is not. Widening the date read fixes SELECTION as well as
	// order, and it is the cheap half of the fan-out: one GET per row against listBriefs'
	// GetList-per-referenced-list, which stays at the limit survivors.
	// limit PLUS a fixed headroom, not a multiple of it. `3*limit` capped at 12 collapsed
	// exactly where the protection matters most: at the design's maximum limit of 10 the
	// shortlist was 12, leaving two rows of slack, so on an undated portal selection was
	// once again being made by edit date. A fixed headroom keeps the same slack at every
	// limit instead of spending it all at the small ones.
	shortlist := limit + shortlistHeadroom
	if shortlist > maxSendDateReads {
		shortlist = maxSendDateReads
	}
	// Tiered BEFORE the truncation, so the shortlist's scarce slots are not spent on evidence
	// a stronger tier already outranks. A busy `brand_short` publishes far more often than any
	// one event, so date order alone filled all `limit+12` slots with recent portfolio mail and
	// the event's own older send never reached the authoritative read at all — the operator
	// got newsletters as "last sent" precedent for their event.
	//
	// This is provisional, exactly like the sort above: it runs on the projected date and may
	// promote a tier that the authoritative read then empties. That is why the partition runs
	// AGAIN below, on the survivors. Doing it only here would reinstate the defect this
	// ordering exists to fix; doing it only below lets the shortlist evict the answer before
	// anything can see it. Both, and for different reasons.
	candidates = shortlistAcrossTiers(candidates, shortlist)

	shortlisted := make([]sendDateRead, 0, len(candidates))
	for _, c := range candidates {
		r := sendDateRead{row: c}
		sendLists, lerr := client.GetEmailSendLists(ctx, c.email.ID)
		switch {
		case lerr != nil:
			// The email is still worth showing: its name and link are the operator's route
			// into HubSpot to read the selection by hand. Its projected date also stands --
			// when an email went out and who it targeted are independent facts, and one
			// failing does not unknow the other.
			slog.WarnContext(ctx, "could not read a last-sent email's lists",
				"project_id", projectID, "email_id", c.email.ID, "error", lerr)
			r.unread = true
		default:
			r.lists = sendLists
			// The single-email read is the AUTHORITATIVE date; the projected one is an
			// optimization that makes a date available for selection above.
			if authoritative := hubspot.ParseEmailTime(sendLists.PublishDate); !authoritative.IsZero() {
				// The future gate runs AGAIN, here. In the loop it could only see the
				// projected date, which is blank on a portal that ignores
				// includedProperties -- so a PUBLISHED_OR_SCHEDULED row booked for next
				// month passed it, and ranking by date would then put that unapproved send
				// FIRST in a panel an operator reads as "what we sent last time".
				if authoritative.After(now) {
					continue
				}
				r.row.sentAt = authoritative
			}
		}
		shortlisted = append(shortlisted, r)
	}

	// The bounded guard AGAIN, now that the authoritative read has had its say. The check at
	// the top of this function runs before the fan-out, so it cannot see a shortlist emptied
	// HERE — every row dropped as a booked send at the future gate above. A bounded walk that
	// ends that way is the same false absence for the same reason: the portal was never read
	// to the end, so "no prior send" is a claim this function has not earned.
	if searchBounded && len(shortlisted) == 0 {
		return nil, fmt.Errorf("last-sent: the email search stopped at its scan bound and every row it matched proved not to be a send, so an empty history cannot be distinguished from an unread one: %w", hubspot.ErrSearchIncomplete)
	}

	// The fallback partition, run HERE because only now is it known which candidates are real,
	// non-future sends. Three tiers, strongest first: a distinctive event match, then the
	// brand, then a generic-only hit.
	//
	// Brand ABOVE generic-only, not merged with it. Both are demoted, but they are not equal
	// evidence: the brand is a deliberate last resort chosen by the operator's own
	// `brand_short`, while a generic-only hit is an accident of an event name made entirely of
	// portfolio-common words and may be an unrelated email. Ranking the two together by date
	// let a newer "Registration Open Now" outrank the brand precedent that was the honest
	// answer — the same inversion this endpoint's headline defect produced, one tier down.
	if kept := keepStrongestTier(shortlisted); len(kept) > 0 {
		shortlisted = kept
	}

	// Re-ranked on the authoritative dates the fan-out has now read, THEN truncated. Ordering
	// and selection are both correct here for any portal, projected dates or not, as long as
	// the most recent send was inside the shortlist; past maxSendDateReads candidates a portal
	// that withholds publishDate can still shortlist by edit date. That residue is why the
	// projection is worth requesting, and why the live check on it is worth doing.
	sort.SliceStable(shortlisted, func(i, j int) bool {
		return beforeInSendOrder(shortlisted[i].row, shortlisted[j].row)
	})
	if len(shortlisted) > limit {
		shortlisted = shortlisted[:limit]
	}

	out := make([]audience.LastSentEmail, 0, len(shortlisted))
	for _, r := range shortlisted {
		row := audience.LastSentEmail{
			EmailID:          r.row.email.ID,
			EmailName:        r.row.email.Name,
			Subject:          r.row.email.Subject,
			MatchReason:      audience.LastSentMatchReason(r.row.email.Name, r.row.email.Subject, terms),
			HubSpotURL:       sendDetailsURL(client, r.row.email),
			IncludedLists:    []audience.ListBrief{},
			SuppressionLists: []audience.ListBrief{},
		}
		if r.unread {
			// Marked, not silently empty: two empty arrays otherwise say "this send targeted
			// nobody", which an operator reads as precedent for their own selection.
			row.ListsUnavailable = true
		} else {
			// listBriefs is the EXPENSIVE half of the fan-out -- one GetList per referenced
			// list id, plus a legacy lookup on a miss -- so it runs only for the survivors.
			row.IncludedLists = x.listBriefs(ctx, client, r.lists.Include, r.lists.LegacyInclude)
			row.SuppressionLists = x.listBriefs(ctx, client, r.lists.Exclude, r.lists.LegacyExclude)
		}
		// NORMALISED, not passed through: the design documents sent_at as RFC 3339, and HubSpot
		// renders marketing-email dates in more than one shape. A value that could not be
		// parsed is reported as absent rather than as a string no client can read.
		if !r.row.sentAt.IsZero() {
			row.SentAt = r.row.sentAt.Format(time.RFC3339)
		}
		out = append(out, row)
	}
	return out, nil
}

// shortlistAcrossTiers picks which candidates get their authoritative send date read.
//
// Strongest tier first, but NEVER to the exclusion of the others. Three failures have to be
// avoided at once, and each is the fix for the previous one taken too far:
//
//   - Take the strongest tier ONLY, and a PROVISIONAL classification decides the answer. The
//     rows here carry the projected date, and `sentInTheFuture` passes an absent one, so a
//     scheduled-but-unsent event match still looks like an event match. Dropping the fallback
//     rows on its word leaves nothing once the authoritative read discards it.
//   - Take rows in DATE ORDER only, and a busy `brand_short` -- which publishes far more often
//     than any one event — fills every slot with recent portfolio mail, so the event's own
//     older send is never read at all.
//   - Give the strongest tier every slot it ASKS FOR, and a large enough top tier starves the
//     others outright: an event with a multi-email scheduled campaign produces `shortlist`
//     provisional event matches that all evaporate at the authoritative gate, and the brand
//     row that was the honest answer never got a slot to be promoted from.
//
// So each weaker tier holds a reserved FLOOR that the tiers above it cannot spend, and the
// floor is returned to the pool when the tier cannot fill it. The floor is deliberately small:
// it buys one round-trip's worth of insurance against the strongest tier evaporating, not a
// fair split — when the event tier is genuine it should still take nearly the whole budget.
// Within a tier the incoming date order is preserved, which SliceStable established above.
func shortlistAcrossTiers(rows []ranked, shortlist int) []ranked {
	if shortlist <= 0 || len(rows) <= shortlist {
		return rows
	}
	tiers := [3][]ranked{}
	for _, r := range rows {
		switch {
		case !r.fallback:
			tiers[0] = append(tiers[0], r)
		case r.brandOnly:
			tiers[1] = append(tiers[1], r)
		default:
			tiers[2] = append(tiers[2], r)
		}
	}

	// What each tier may take: everything not reserved for the weaker tiers below it.
	budget := [3]int{}
	remaining := shortlist
	for i := range tiers {
		reservedBelow := 0
		for j := i + 1; j < len(tiers); j++ {
			if len(tiers[j]) > 0 {
				reservedBelow += min(fallbackFloor, len(tiers[j]))
			}
		}
		budget[i] = max(0, remaining-reservedBelow)
		budget[i] = min(budget[i], len(tiers[i]))
		remaining -= budget[i]
	}

	out := make([]ranked, 0, shortlist)
	for i, tier := range tiers {
		out = append(out, tier[:budget[i]]...)
	}
	// Any floor a tier could not fill is spent on whatever is left, strongest first.
	for i, tier := range tiers {
		for _, r := range tier[budget[i]:] {
			if len(out) == shortlist {
				return out
			}
			out = append(out, r)
		}
	}
	return out
}

// keepStrongestTier reduces the shortlist to the best evidence tier present: a distinctive
// event match if any, else the brand fallback, else generic-only hits.
//
// Returns nil when there is nothing to choose between — an empty shortlist, or one already
// uniform — so the caller can leave its slice untouched rather than rebuild it.
func keepStrongestTier(rows []sendDateRead) []sendDateRead {
	var event, brand, generic []sendDateRead
	for _, r := range rows {
		switch {
		case !r.row.fallback:
			event = append(event, r)
		case r.row.brandOnly:
			brand = append(brand, r)
		default:
			generic = append(generic, r)
		}
	}
	for _, tier := range [][]sendDateRead{event, brand, generic} {
		if len(tier) > 0 {
			return tier
		}
	}
	return nil
}

// ranked is one last-sent candidate with the two things it is ordered by.
type ranked struct {
	email    hubspot.Email
	sentAt   time.Time
	overlap  int
	fallback bool
	// brandOnly separates the two FALLBACK tiers. Both are demoted, but they are not
	// equal: the brand is a deliberate last resort, while a generic-only hit is an
	// accident of an event name made of portfolio-common words and may be an unrelated
	// email entirely. Ranking the two together by date lets a newer unrelated row
	// outrank the brand precedent that was the honest answer.
	brandOnly bool
}

// sendDateRead is a shortlisted candidate after its send-list read, which supplies both the
// authoritative send date and the selection itself. `unread` records that the read failed,
// which marks the row rather than emptying it.
type sendDateRead struct {
	row    ranked
	lists  *hubspot.EmailSendLists
	unread bool
}

// beforeInSendOrder is the last-sent order: newest send first, an UNKNOWN date last, and
// keyword overlap only as a tiebreak between sends of the same date.
//
// One comparator for both passes, deliberately. The shortlist pass orders by the projected
// date and the final pass by the authoritative one, and a second spelling of "newest first"
// is how the two passes drift apart -- which is the class of defect this whole change fixes.
func beforeInSendOrder(a, b ranked) bool {
	if a.sentAt.IsZero() != b.sentAt.IsZero() {
		return !a.sentAt.IsZero()
	}
	if !a.sentAt.Equal(b.sentAt) {
		return a.sentAt.After(b.sentAt)
	}
	return a.overlap > b.overlap
}

// shortlistHeadroom is how many candidates past `limit` have their authoritative send date
// read, and maxSendDateReads is the absolute ceiling on that read. This is the cheap half of
// the fan-out (one GET per row), widened past `limit` so that SELECTION does not depend on
// the projected date arriving; listBriefs, the expensive half, stays at the `limit`
// survivors. The design caps `limit` at 10, so the worst case is 22 single-email GETs.
//
// fallbackFloor is how many slots each weaker tier holds against the tiers above it, so a
// large provisional top tier cannot starve them outright — see shortlistAcrossTiers. Two,
// not one: a single reserved row is lost the moment that row is itself unreadable, and the
// floor exists precisely for the case where the tier above turns out not to be sends.
// Unfilled floor is returned to the pool, so a genuine event tier still takes nearly the
// whole budget.
const (
	shortlistHeadroom = 12
	maxSendDateReads  = 22
	fallbackFloor     = 2
)

// isPublished reports whether an email state means it actually went out.
//
// An explicit ALLOWLIST, never a prefix or substring test. Substring matching inverted the
// answer on the negative states: "UNPUBLISHED" contains "PUBLISHED", so a withdrawn email
// counted as a send, and "NOT_SENT" contains "SENT". Prefix matching fixed those and
// introduced its own: "AUTOMATED" is a prefix of AUTOMATED_DRAFT, AUTOMATED_SENDING and
// AUTOMATED_AB_VARIANT, so a draft and an in-flight send both counted.
//
// The allowlist is drawn from HubSpot's marketing-email state enum and has NOT been
// confirmed against a live portal. AUTOMATED_SENT in particular could not be substantiated;
// it is kept because dropping a state on a reading of the docs is the same guess in the other
// direction, and the live check below settles it.
//
// AUTOMATED_AB is admitted and AUTOMATED_AB_VARIANT is not, which is a deliberate split
// rather than an oversight: the first reads as a live A/B automation, the second as one
// arm of it that may never have been the one that went out. Neither spelling is confirmed,
// so the pair stays on the safe side of the rule below -- an unrecognised variant omits a
// row rather than presenting an audience nobody approved. The live enum check settles this
// too, and if AUTOMATED_AB_VARIANT turns out to be a real send it belongs in the case list.
//
// Those are exactly the states that must not become precedent -- an operator reads this
// list as "what we sent last time" and builds the next audience from it. An unrecognised
// state is NOT a send: a new spelling should omit a row a human can still find in HubSpot,
// rather than present an unapproved audience as precedent.
func isPublished(state string) bool {
	switch strings.ToUpper(strings.TrimSpace(state)) {
	case "PUBLISHED", "PUBLISHED_OR_SCHEDULED", "SENT", "AUTOMATED", "AUTOMATED_SENT",
		// A/B and form-automation spellings of the SAME live states. Prefix matching admitted
		// these as a side effect; an allowlist has to name them, and omitting them silently
		// reported "no prior sends" for any event whose last send was an A/B test.
		// LOSER_AB is included deliberately: the losing variant still went out, and what it
		// targeted is exactly the precedent an operator is looking for.
		"PUBLISHED_AB", "PUBLISHED_OR_SCHEDULED_AB", "LOSER_AB",
		"AUTOMATED_AB", "AUTOMATED_FOR_FORM":
		return true
	default:
		return false
	}
}

// sentInTheFuture reports that an email's date is present and still ahead of now.
//
// It is the second half of the state check, for the one allowed state that does not settle
// the question: PUBLISHED_OR_SCHEDULED covers a send that has gone out AND one merely
// booked (as does its _AB spelling), and a scheduled send has no audience precedent because
// nobody has approved it yet -- it is a draft with a date.
//
// An ABSENT date never excludes, and the asymmetry is deliberate. Only a date the portal
// actually reported can disqualify a row; treating a blank as disqualifying would empty
// this endpoint entirely on a portal that ignores includedProperties.
func sentInTheFuture(publishDate string, now time.Time) bool {
	at := hubspot.ParseEmailTime(publishDate)
	return !at.IsZero() && at.After(now)
}

// listBriefs resolves referenced list ids to names, v3 ids first and legacy ids
// second.
//
// A marketing email records each send list under BOTH its ILS id and its legacy id, so
// resolving the two sides independently listed every list twice -- the second copy
// "size unknown", because the legacy API reports no size. A legacy id is therefore mapped
// to its ILS id first and dropped when that list is already present; one HubSpot has no
// mapping for is still dropped when its name duplicates a list already listed.
func (x *AudienceExplorer) listBriefs(ctx context.Context, client *hubspot.Client, ids, legacyIDs []string) []audience.ListBrief {
	out := make([]audience.ListBrief, 0, len(ids)+len(legacyIDs))
	seenIDs := map[string]struct{}{}
	seenNames := map[string]struct{}{}
	add := func(brief audience.ListBrief) {
		// An UNRESOLVED row keeps its link on purpose: the read failed, so the operator's
		// next step is to open the list themselves, and only a confirmed deletion makes
		// the link pointless.
		//
		// Linked by the id ListURL's route can actually resolve. That route is objectLists,
		// which takes v3 (ILS) ids only, so a row still carrying its LEGACY id -- one that
		// never mapped, or that resolved by legacy name alone -- has no v3 id to link to,
		// and putting the legacy id through this route opens HubSpot on a "list not found"
		// page. On an unresolved row that reads as exactly the deletion the row is saying it
		// cannot confirm, so no link beats a wrong one.
		if !brief.Missing && brief.ListID != brief.ResolvedFromLegacyID {
			brief.HubSpotURL = client.ListURL(brief.ListID)
		}
		// The name-based drop applies ONLY to a brief resolved from a legacy id, which is what
		// it was for: the same list reached through both the v3 and legacy APIs appears twice
		// under one name. Applied to every brief it also collapsed two DISTINCT v3 lists that
		// happen to share a display name -- legal in HubSpot -- and under-reported the prior
		// send's real selection. v3 ids are deduped by id alone, above.
		if name := strings.ToLower(strings.TrimSpace(brief.Name)); name != "" {
			if _, dup := seenNames[name]; dup && brief.ResolvedFromLegacyID != "" {
				return
			}
			seenNames[name] = struct{}{}
		}
		seenIDs[brief.ListID] = struct{}{}
		out = append(out, brief)
	}
	for _, id := range audience.UniqueIDs(ids) {
		brief := audience.ListBrief{ListID: id, Missing: true}
		list, err := client.GetList(ctx, id)
		if err == nil && list != nil {
			brief.Name, brief.Size, brief.Missing = list.Name, sizeOf(list), false
		} else if name, _ := client.LegacyListName(ctx, id); name != "" {
			// A v3 id that only resolves under the legacy API still names a real list.
			brief.Name, brief.Missing = name, false
		} else if err != nil && !hubspot.IsNotFound(err) {
			// Only a 404 is evidence the list is gone. A throttle, a 401/403 or a 5xx says
			// the READ failed and the list's existence is still unknown -- reporting that as
			// deleted sends an operator to rebuild a list they still have. Decided on the v3
			// error alone: the legacy lookup above is enrichment for an id this API already
			// answered about, and it is only reached when that answer was not a usable list.
			brief.Missing, brief.Unresolved = false, true
		}
		add(brief)
	}
	for _, id := range audience.UniqueIDs(legacyIDs) {
		// readFailed carries the same distinction as the v3 loop across the fallback below:
		// only a 404 is evidence the list is gone, and a non-404 failure ANYWHERE on this
		// path -- the id mapping, the mapped read, or the legacy name lookup -- leaves the
		// list's existence unknown. It is set for a failed MAPPING too: a throttled or
		// 401'd idmapping call reports nothing about whether the list exists, and shipping
		// that row as `missing` is the #238 failure through a second door.
		mapped, mapErr := client.ListIDForLegacy(ctx, id)
		readFailed := mapErr != nil && !hubspot.IsNotFound(mapErr)
		// listID is what the recovery link is built from. ListURL's objectLists route takes
		// v3 (ILS) ids only -- a legacy id opens HubSpot on a "list not found" page, which
		// reads as exactly the deletion this row is saying it cannot confirm -- so a row
		// that reaches the unresolved branch holding a mapping links to the MAPPED id.
		listID := id
		if mapped != "" {
			if _, dup := seenIDs[mapped]; dup {
				continue
			}
			list, err := client.GetList(ctx, mapped)
			if err == nil && list != nil {
				add(audience.ListBrief{ListID: mapped, ResolvedFromLegacyID: id, Name: list.Name, Size: sizeOf(list)})
				continue
			}
			// mapped != "" means the mapping call itself answered, so mapErr was nil and
			// this is the first read failure on the row rather than an overwrite.
			readFailed = err != nil && !hubspot.IsNotFound(err)
			if readFailed {
				listID = mapped
			}
		}
		brief := audience.ListBrief{ListID: listID, ResolvedFromLegacyID: id, Missing: !readFailed, Unresolved: readFailed}
		if name, err := client.LegacyListName(ctx, id); name != "" {
			brief.Name, brief.Missing, brief.Unresolved = name, false, false
		} else if err != nil && !hubspot.IsNotFound(err) {
			// The name lookup is the last word on this path, so its failure decides the row
			// the same way the v3 error does above: unknown, not deleted.
			brief.Missing, brief.Unresolved = false, true
		}
		add(brief)
	}
	return out
}

// bestMatch runs each probe until one yields a list the predicate accepts, and
// returns the largest such list.
//
// Largest, not first: these probes resolve HYGIENE lists, and where a portal holds
// both "GDPR Suppression" and an abandoned "GDPR Suppression (old)", the one with
// more members is the live one. Under-applying a suppression is the failure that
// reaches a contact who asked not to be reached, so the tie is broken towards
// excluding more people.
//
// A probe whose search fails is skipped: the next probe may still resolve the row,
// and a row that resolves to nothing is rendered as unavailable rather than as an
// error.
// newerSuppression ranks two candidate suppression lists: newest quarter first, size as the
// same-quarter tiebreak. Mirrors audience.NewerFirst, which takes a ListCandidate rather than
// the *hubspot.List this path carries.
//
// The size tiebreak goes through sizeOf, not the raw Size field: a hit with a known size
// always outranks one HubSpot reported no size for, and reported "no size" must never be
// read as zero (see sizeOf) — comparing raw ints would let an unranked hit tie or beat a
// hit with a genuinely known (even zero) size.
func newerSuppression(a, b *hubspot.List) bool {
	aYear, aQuarter := audience.QuarterRank(a.Name)
	bYear, bQuarter := audience.QuarterRank(b.Name)
	if aYear != bYear {
		return aYear > bYear
	}
	if aQuarter != bQuarter {
		return aQuarter > bQuarter
	}
	aSize, bSize := sizeOf(a), sizeOf(b)
	switch {
	case aSize == nil && bSize == nil:
		// Neither hit carries a resolvable size (e.g. a directly-constructed
		// candidate that never went through resolveSize) -- fall back to the raw,
		// already-normalized Size field rather than treating both as unranked.
		return a.Size > b.Size
	case aSize == nil:
		return false
	case bSize == nil:
		return true
	default:
		return *aSize > *bSize
	}
}

// Returns an error ONLY for a credential rejection. Every other per-probe failure is absorbed,
// because one failed probe must not lose the others — but a revoked token fails every probe
// alike, and absorbing those made SuppressionLists return 200 with every hygiene row marked
// "unavailable": an authentication outage rendered as "this portal has no GDPR lists", which is
// the one answer that must never be guessed.
func (x *AudienceExplorer) bestMatch(ctx context.Context, client *hubspot.Client, probes []string, accept func(name string) bool) (*hubspot.List, error) {
	return x.bestMatchWith(ctx, client, probes, accept, false)
}

// bestMatchStrict is bestMatch for a caller that WRITES from the answer: any failed search is
// returned rather than read as "no such list", because a missed list would then be written out
// of a shared list (see resolveSuppressions).
func (x *AudienceExplorer) bestMatchStrict(ctx context.Context, client *hubspot.Client, probes []string, accept func(name string) bool) (*hubspot.List, error) {
	return x.bestMatchWith(ctx, client, probes, accept, true)
}

func (x *AudienceExplorer) bestMatchWith(ctx context.Context, client *hubspot.Client, probes []string, accept func(name string) bool, strict bool) (*hubspot.List, error) {
	var best *hubspot.List
	for _, probe := range probes {
		hits, err := client.SearchLists(ctx, probe)
		if err != nil {
			// A revoked token fails EVERY probe, so absorbing them all reported an empty
			// hygiene set for what is really a credential problem — and bypassed the
			// deferred systemScopedHubSpot classifier that turns it into a typed 503.
			if strict || hubspot.IsPermissionRejection(err) {
				return nil, err
			}
			slog.WarnContext(ctx, "suppression list search failed", "error", err)
			continue
		}
		for i := range hits {
			hit := &hits[i]
			if !accept(hit.Name) {
				continue
			}
			// Newest QUARTER first, size only as the same-quarter tiebreak — mirroring
			// audience.NewerFirst. Ranking by size alone let a larger stale list beat the
			// current quarter's, which contradicts StandardSuppressionTerms' invariant that
			// recurring hygiene lists select the highest YYQN — and can omit contacts who
			// were only ever added to the current list.
			//
			// Ranked across ALL probes, not within each one. Returning on the first probe
			// that matched anything meant the synonyms were an ordered fallback rather than
			// alternate spellings of one list: a stale "... Suppression" won outright even
			// when the later "... Exclusion" probe held the current quarter's list, which is
			// the same stale-list selection the newest-quarter rule exists to prevent.
			if best == nil || newerSuppression(hit, best) {
				best = hit
			}
		}
	}
	return best, nil
}

// ---------------------------------------------------------------------------
// Preview count
// ---------------------------------------------------------------------------

// previewCountTimeout bounds the whole preview sweep: up to PreviewMaxLists GetList
// calls plus, below the cap, paginated membership reads. It must be shorter than the
// gateway's patience -- the failure this replaces was a 504 with nothing in this
// service's log -- yet long enough that a legitimate selection completes. It is also
// deliberately far below the HubSpot client's own retryMax*maxRetryWait (180s): under
// sustained throttling the retry policy alone would outlast any request budget, and a
// preview must degrade to a stated over-count rather than hang.
const previewCountTimeout = 25 * time.Second

// PreviewCount answers "how many people would this reach" for a selection of lists.
//
// Four answers, and which one is given matters as much as the number: an EXACT
// union, when the selection is small enough to enumerate; the SUM as a stated
// OVER-count, when it is not (the union can only be smaller) or when the live
// sweep failed or was truncated; and the SUM as a stated UNDER-count, when one
// or more lists did not report a size at all (that sum omits them entirely).
// See audience.PreviewCount's doc for which caveat direction each case carries.
//
// A truncated membership sweep is never folded into an exact answer: a partial
// union under-counts, and telling an operator an email reaches fewer people
// than it does is the one error direction with no recovery after the send.
func (x *AudienceExplorer) PreviewCount(ctx context.Context, projectID string, listIDs []string) (count audience.PreviewCount, err error) {
	ids := audience.UniqueIDs(listIDs)
	if len(ids) == 0 {
		return audience.EmptyPreviewCount(), nil
	}
	// Defence in depth behind the design's MaxLength: that bound guards the HTTP
	// edge, this one guards every caller of the method (a future internal one
	// included) and is what the budget comment on PreviewMaxLists actually promises.
	if len(ids) > audience.PreviewMaxLists {
		return audience.PreviewCount{}, audience.ErrTooManyPreviewLists
	}
	client, fromSystem, err := x.builder.client(ctx, projectID)
	if err != nil {
		return audience.PreviewCount{}, err
	}
	defer func() { err = systemScopedHubSpot(err, fromSystem) }()

	// The sweep below is up to 2*PreviewMaxLists sequential round-trips. Without a
	// deadline the request runs until the gateway kills it, which surfaces to the
	// operator as a bare 504 and leaves no line in this service's log saying why.
	// Bounding it here turns that into a degraded-but-honest answer.
	ctx, cancel := context.WithTimeout(ctx, previewCountTimeout)
	defer cancel()

	sizes := make([]*int64, 0, len(ids))
	for _, id := range ids {
		list, gerr := client.GetList(ctx, id)
		if gerr != nil {
			if hubspot.IsNotFound(gerr) {
				return audience.PreviewCount{}, fmt.Errorf("audience preview: list %s: %w", id, audience.ErrListNotFound)
			}
			return audience.PreviewCount{}, fmt.Errorf("audience preview: read list %s: %w", id, gerr)
		}
		// `list.Size` is a plain int, so an OMITTED size is indistinguishable from a
		// genuinely empty list -- `sizeOf` exists precisely to keep them apart. Summing
		// an omitted size as 0 makes the total short by that whole list, and if the
		// membership sweep below then fails, that short sum is returned as the "safe"
		// over-count. Understating reach is the one direction with no recovery after a
		// send, so an unknown size stops the estimate rather than silently shrinking it.
		sizes = append(sizes, sizeOf(list))
	}
	estimate, known := sumKnownSizes(sizes)
	if !known {
		return audience.UnknownSizePreviewCount(), nil
	}
	if audience.ExceedsExactCap(estimate) {
		return audience.OverCapPreviewCount(estimate), nil
	}

	union := make(map[string]struct{}, estimate)
	for _, id := range ids {
		members, truncated, merr := client.ListMembershipIDs(ctx, id)
		if merr != nil || truncated {
			if merr != nil {
				slog.WarnContext(ctx, "audience preview membership sweep failed",
					"project_id", projectID, "list_id", id, "error", merr)
			}
			return audience.DegradedPreviewCount(estimate), nil
		}
		for _, member := range members {
			union[member] = struct{}{}
		}
	}
	return audience.ExactPreviewCount(len(union), estimate), nil
}

// sumKnownSizes totals the selected lists' sizes, reporting whether every one was known.
//
// A nil entry is a size HubSpot did not report. `hubspot.List.Size` is a plain int, so an
// omitted size is indistinguishable from a genuinely empty list; `sizeOf` returns *int64
// to keep them apart, and this is where that distinction has to be honoured. Summing a nil
// as zero makes the total short by that entire list, and PreviewCount then hands the short
// sum back as the "safe" over-count when the membership sweep fails — understating reach,
// which is the one direction with no recovery after a send.
//
// Extracted from PreviewCount so the decision is reachable in a unit test: the call site
// needs a live portal and an encrypted connection to exercise, and a guard no test can
// reach is a guard that silently stops working.
func sumKnownSizes(sizes []*int64) (total int, allKnown bool) {
	for _, size := range sizes {
		if size == nil {
			return 0, false
		}
		total += int(*size)
	}
	return total, true
}

// ---------------------------------------------------------------------------
// Compose
// ---------------------------------------------------------------------------

// ComposeMaster creates the master list in the project's portal, excluding the selected
// suppressions through standing lists (see resolveSuppressions).
//
// Ordering is fixed and load-bearing: the standing suppression lists must exist before the
// master can reference their ids inside every branch of the union. They are reused by name,
// so only the master create can leave state to reconcile -- the unconfirmed create
// ComposePartialError describes.
func (x *AudienceExplorer) ComposeMaster(ctx context.Context, projectID string, in audience.ComposeInput) (*audience.ComposeOutcome, error) {
	// Reject blank EXCLUSIONS on the raw input, before ExclusionIDs drops them. Dropping one
	// silently composed a master with NO suppression even though the caller asked for one — on a
	// create path that is not idempotent, quietly building something different is worse than a
	// 400. Inclusions keep their existing path: an all-blank selection is still
	// ErrNoInclusionLists below, which is the wrapped sentinel the handler maps to a 400.
	for _, id := range in.ExcludeListIDs {
		if strings.TrimSpace(id) == "" {
			return nil, audience.ErrBlankExclusionID
		}
	}

	include := audience.UniqueIDs(in.ListIDs)
	if len(include) == 0 {
		return nil, audience.ErrNoInclusionLists
	}
	if err := audience.ValidateInclusionIDs(include); err != nil {
		return nil, err
	}
	exclude := audience.ExclusionIDs(in.ExcludeListIDs, include)

	// One resolved client for the whole composition. Both lists must land in the SAME
	// portal, or the master references a suppression id that does not exist beside it.
	ctx = x.builder.BeginBuild(ctx)
	client, fromSystem, cerr := x.builder.cachedClient(ctx, projectID)
	if cerr != nil {
		return nil, cerr
	}

	// When the composition will be RECORDED as a brief's audience, resolve the portal here:
	// after the build-scoped client is cached, and before the first list exists.
	//
	// Both halves of that placement are load-bearing. Reading it from the cached client is
	// what makes the stamp provably describe the ids about to be created — a lookup made
	// afterwards resolves a fresh credential, so a connection rotated mid-compose would
	// stamp the new portal onto lists that live in the old one, which is worse than not
	// stamping at all. Reading it BEFORE any create means an unavailable lookup fails with
	// zero upstream state and a clean retry, rather than leaving a `built` row with empty
	// provenance that assertAudiencePortal refuses permanently. This mirrors, and is
	// mirrored by, the same inversion argued at length in service/audience_build.go.
	//
	// The exploratory path (no brief to record under) skips it entirely and keeps its
	// existing behaviour byte for byte: no extra round trip, no new failure mode.
	var portalID string
	if in.RecordUnderBriefID != "" {
		id, perr := x.builder.BuiltInPortalID(ctx, projectID)
		if perr != nil {
			return nil, fmt.Errorf("audience compose: resolve portal: %w", perr)
		}
		if strings.TrimSpace(id) == "" {
			return nil, audience.ErrComposePortalUnconfirmed
		}
		portalID = id
	}

	identity := audience.EventIdentity{Name: in.EventName, BrandShort: in.BrandShort, Dates: in.EventDates}
	// The operator's name is used as given; the derived one is only the fallback for a blank
	// field, and carries no "Master" tag: the name is the audience's, not the list kind's.
	masterName := strings.TrimSpace(in.Name)
	if masterName == "" {
		masterName = audience.MasterListName(identity, "", x.now())
	}

	// The exclusions resolve to STANDING lists the master excludes directly: the project's
	// standard suppression list (reused, never one per compose) and each other selected list,
	// plus the edition's current registrants when asked. They are resolved before the master
	// exists, so a failure here leaves nothing to reconcile -- both are found by name on a retry.
	// The master repeats every exclusion on every inclusion branch, so its size is checked
	// against MaxMasterFilterConditions from the resolved counts before anything is written.
	standard, others, rerr := x.resolveSuppressions(ctx, client, projectID, include, exclude, append([]string{in.CurrentRegistrantsEvent}, in.CurrentRegistrantsEvents...),
		func(exclusions int) error { return audience.CheckMasterExpansion(len(include), exclusions) })
	if rerr != nil {
		return nil, fmt.Errorf("audience compose: %w", systemScopedHubSpot(rerr, fromSystem))
	}
	excludeIDs := make([]string, 0, 1+len(others))
	if standard != nil {
		excludeIDs = append(excludeIDs, standard.ListID)
	}
	excludeIDs = append(excludeIDs, others...)

	// HubSpot list names are unique per portal and the derived name repeats for every compose
	// against one event, so a second compose was refused upstream and surfaced as an opaque 500
	// ("master lists are not building"). Resolve the name BEFORE creating: when the derived name
	// is taken, it is tagged with the selection's fingerprint, and a tagged master that already
	// exists is THIS selection's earlier compose -- reused rather than duplicated or refused.
	//
	// The fingerprint covers the RESOLVED exclusions (excludeIDs: the standing list's id, each
	// other list, the registrants list's id), not the requested ones. A reused master excludes
	// exactly the ids it was built with, so its identity must be those ids: the same requested
	// selection resolves to a DIFFERENT standing list in another project sharing the portal, or
	// after a standing or registrants list is recreated, and reusing on the request alone would
	// hand back a master excluding lists this compose no longer reports.
	names, nerr := x.resolveComposeNames(ctx, client, masterName, "", false,
		audience.SelectionFingerprint(include, excludeIDs))
	if nerr != nil {
		return nil, fmt.Errorf("audience compose: check list names: %w", systemScopedHubSpot(nerr, fromSystem))
	}
	masterName = names.master
	outcome := &audience.ComposeOutcome{
		Suppression:            standard,
		AttachedSuppressionIDs: others,
		SourceListIDs:          include,
		PortalID:               portalID,
	}
	if names.existingMaster != nil {
		outcome.Master = audience.ComposedList{ListRow: listRow(names.existingMaster)}
		return outcome, nil
	}

	var filter json.RawMessage
	var err error
	if len(excludeIDs) > 0 {
		filter, err = audience.MasterListWithSuppressionsFilter(include, excludeIDs)
	} else {
		filter, err = audience.MasterListFilter(include)
	}
	if err != nil {
		return nil, err
	}

	master, cerr := x.createList(ctx, projectID, masterName, filter)
	if cerr != nil {
		wrapped := fmt.Errorf("audience compose: create master list: %w", cerr)
		if hubspot.IsUnconfirmed(cerr) {
			return nil, &audience.ComposePartialError{MasterName: masterName, Err: wrapped}
		}
		return nil, wrapped
	}
	outcome.Master = *master
	return outcome, nil
}

// AttachExisting verifies lists that ALREADY exist and returns them as a compose outcome
// that can be recorded as a brief's audience: the "send to the same lists as this earlier
// email" path. It composes no master. The selected suppressions go through
// resolveSuppressions: a full set of standard lists is replaced by the project's standing
// standard list (the outcome's Suppression), and every other list -- plus the current
// registrants of registrantsEvent, when set -- is attached as is. Those two standing lists are
// the only lists an attach may create.
//
// Every id is caller-supplied, so each is read back from the project's portal: a mistyped or
// foreign id is a 404 now rather than a send that fails at dispatch. The portal is resolved
// from the same build-scoped client that did the reads, for the reason ComposeMaster gives.
//
// includeIDs are the lists the send goes to: one (the master_list_id form) or several (the
// include_list_ids form, sent to directly with no composed master). The first is reported as
// the outcome's Master, which the audience records as its platform_master_list_id.
func (x *AudienceExplorer) AttachExisting(ctx context.Context, projectID string, includeIDs, suppressionIDs []string, registrantsEvents []string) (outcome *audience.ComposeOutcome, err error) {
	include := audience.UniqueIDs(includeIDs)
	if len(include) == 0 {
		return nil, audience.ErrNoInclusionLists
	}
	for _, id := range suppressionIDs {
		if strings.TrimSpace(id) == "" {
			return nil, audience.ErrBlankExclusionID
		}
	}
	suppress := audience.ExclusionIDs(suppressionIDs, include)

	ctx = x.builder.BeginBuild(ctx)
	client, fromSystem, cerr := x.builder.cachedClient(ctx, projectID)
	if cerr != nil {
		return nil, cerr
	}
	defer func() { err = systemScopedHubSpot(err, fromSystem) }()

	read := func(id string) (*hubspot.List, error) {
		l, gerr := client.GetList(ctx, id)
		if gerr != nil {
			if hubspot.IsNotFound(gerr) {
				return nil, fmt.Errorf("audience attach: list %s: %w", id, audience.ErrListNotFound)
			}
			return nil, fmt.Errorf("audience attach: read list %s: %w", id, gerr)
		}
		// A company or deal list cannot be an email send list; refuse it as absent rather
		// than record an audience dispatch would reject.
		if l.ObjectTypeID != "" && l.ObjectTypeID != "0-1" {
			return nil, fmt.Errorf("audience attach: list %s is not a contact list: %w", id, audience.ErrListNotFound)
		}
		return l, nil
	}
	master, merr := read(include[0])
	if merr != nil {
		return nil, merr
	}
	// The ids HubSpot returned, not the caller's spelling: the recorded include set must name the
	// same lists the master column does, id for id.
	sourceIDs := []string{readBackID(master, include[0])}
	for _, id := range include[1:] {
		l, ierr := read(id)
		if ierr != nil {
			return nil, ierr
		}
		sourceIDs = append(sourceIDs, readBackID(l, id))
	}
	for _, id := range suppress {
		if _, serr := read(id); serr != nil {
			return nil, serr
		}
	}

	portalID, perr := x.builder.BuiltInPortalID(ctx, projectID)
	if perr != nil {
		return nil, fmt.Errorf("audience attach: resolve portal: %w", perr)
	}
	if strings.TrimSpace(portalID) == "" {
		return nil, audience.ErrComposePortalUnconfirmed
	}
	outcome = &audience.ComposeOutcome{
		Master:        audience.ComposedList{ListRow: listRow(master)},
		SourceListIDs: sourceIDs,
		PortalID:      portalID,
		Attached:      true,
	}
	standard, rest, rerr := x.resolveSuppressions(ctx, client, projectID, sourceIDs, suppress, registrantsEvents, nil)
	if rerr != nil {
		return nil, fmt.Errorf("audience attach: %w", rerr)
	}
	outcome.Suppression = standard
	outcome.AttachedSuppressionIDs = rest
	return outcome, nil
}

// composeNames is the outcome of resolveComposeNames.
type composeNames struct {
	master, suppression string
	// existingMaster is set when the fingerprinted master already exists: the same
	// selection was composed before, and its lists are reused instead of recreated.
	existingMaster, existingSuppression *hubspot.List
}

// resolveComposeNames picks names HubSpot will accept for a compose.
//
// The derived names are kept when neither is taken. Otherwise BOTH are tagged with the
// selection fingerprint — together, so a reused master is always found beside the
// suppression it excludes — and an existing tagged master is returned for reuse.
func (x *AudienceExplorer) resolveComposeNames(ctx context.Context, client *hubspot.Client, master, suppression string, withSuppression bool, tag string) (composeNames, error) {
	out := composeNames{master: master, suppression: suppression}
	taken, err := exactList(ctx, client, master)
	if err != nil {
		return out, err
	}
	if taken == nil && withSuppression {
		if taken, err = exactList(ctx, client, suppression); err != nil {
			return out, err
		}
	}
	if taken == nil {
		return out, nil
	}
	out.master = audience.WithFingerprint(master, tag)
	out.suppression = audience.WithFingerprint(suppression, tag)
	if out.existingMaster, err = exactList(ctx, client, out.master); err != nil {
		return out, err
	}
	if out.existingMaster != nil && withSuppression {
		if out.existingSuppression, err = exactList(ctx, client, out.suppression); err != nil {
			return out, err
		}
	}
	return out, nil
}

// exactList is the contact list whose name equals name (case-insensitively), or nil.
//
// HubSpot's list search is a fuzzy token match, so its hits are filtered here; case is
// ignored because a name differing only in case is still refused as a duplicate.
func exactList(ctx context.Context, client *hubspot.Client, name string) (*hubspot.List, error) {
	name = strings.TrimSpace(name)
	lists, err := client.SearchLists(ctx, name)
	if err != nil {
		return nil, err
	}
	for i := range lists {
		if strings.EqualFold(strings.TrimSpace(lists[i].Name), name) {
			l := lists[i]
			return &l, nil
		}
	}
	return nil, nil
}

// createList creates one list and reads it back for its size and link.
func (x *AudienceExplorer) createList(ctx context.Context, projectID, name string, filter json.RawMessage) (*audience.ComposedList, error) {
	client, fromSystem, err := x.builder.cachedClient(ctx, projectID)
	if err != nil {
		return nil, err
	}
	// Only a PERMISSION rejection is tagged, and only with its origin — 401/403 creates
	// nothing, so there is no unconfirmed state to preserve and the operator arm needs to
	// know whose credential was refused.
	//
	// Everything else is passed through unwrapped so an UNCONFIRMED create keeps its
	// "verify before retrying" classification rather than flattening into a failure a
	// caller would retry into a duplicate list.
	created, cerr := client.CreateList(ctx, name, filter)
	if cerr != nil {
		return nil, systemScopedHubSpot(cerr, fromSystem)
	}
	if created == nil {
		return nil, fmt.Errorf("hubspot: create list %q returned no list", name)
	}
	return &audience.ComposedList{ListRow: listRow(created)}, nil
}

// ---------------------------------------------------------------------------
// QA
// ---------------------------------------------------------------------------

// RunQA audits one composed list: whether it selects on real engagement, whether the
// consent suppressions are applied, and whether it excludes anything at all.
//
// It creates and changes nothing, and its verdict is evidence for a human decision
// rather than a gate — see internal/audience/builder_qa.go.
//
// sendSuppressionIDs are suppression lists the send will apply on top of the list
// (HubSpot's send-time exclusions). They are read like the list's own exclusions —
// by name, one hop into a combined suppression — and count toward the suppression
// and completeness checks. One that cannot be read counts for nothing, so a
// mistyped id can never turn a FAIL into a PASS.
//
// stage is the send's email stage, or "" when the caller did not say; only Post-Event changes
// anything (see audience.CheckCurrentRegistrantsForStage).
func (x *AudienceExplorer) RunQA(ctx context.Context, projectID, listRef, eventName, stage string, targetsEU, targetsCA bool, sendSuppressionIDs []string) (outcome *audience.QaOutcome, err error) {
	client, fromSystem, err := x.builder.client(ctx, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { err = systemScopedHubSpot(err, fromSystem) }()

	cache := map[string]*hubspot.List{}

	listID, isName := audience.ParseListRef(listRef)
	if isName {
		hits, serr := client.SearchLists(ctx, listRef)
		if serr != nil {
			return nil, serr
		}
		candidates := make([]audience.ListCandidate, 0, len(hits))
		rows := map[string]*hubspot.List{}
		for i := range hits {
			candidates = append(candidates, listCandidate(&hits[i]))
			// rows is name/size-only, from SearchLists -- NOT the filter cache. A
			// search hit never carries FilterBranch (only GetList's includeFilters=true
			// does), so seeding the filter cache from it would make listWithFilters
			// return an empty filter set for the chosen candidate instead of fetching
			// its real filters, silently blanking every downstream QA check.
			rows[hits[i].ListID] = &hits[i]
		}
		chosen, ambiguous := audience.PickNameMatches(listRef, candidates)
		switch {
		case len(ambiguous) > 0:
			out := &audience.QaOutcome{NeedsDisambiguation: true, Candidates: make([]audience.QaCandidate, 0, len(ambiguous))}
			for _, c := range ambiguous {
				out.Candidates = append(out.Candidates, audience.QaCandidate{
					ListID: c.ListID, Name: c.Name, Size: sizeOf(rows[c.ListID]),
				})
			}
			return out, nil
		case chosen == nil:
			return nil, fmt.Errorf("%w: %q", audience.ErrListNotFound, listRef)
		default:
			listID = chosen.ListID
		}
	}
	if strings.TrimSpace(listID) == "" {
		return nil, fmt.Errorf("%w: a list id or name is required", audience.ErrInvalidRequest)
	}

	list, filters, gerr := x.listWithFilters(ctx, client, cache, listID)
	if gerr != nil {
		if hubspot.IsNotFound(gerr) {
			return nil, fmt.Errorf("%w: %q", audience.ErrListNotFound, listID)
		}
		return nil, gerr
	}

	// Names of every list referenced in EITHER direction. The names are what the
	// checks classify on — "IN_LIST 12345" carries no signal, while "LF Events GDPR
	// Suppression" carries all of it.
	//
	// unreadable holds the ids whose name could not be READ (a non-404 failure), as
	// opposed to a list that genuinely has no name to read. Both leave "" in nameByID;
	// only the first is missing evidence, which the checks must report as unverified
	// rather than classify as absent (#399).
	nameByID := map[string]string{}
	unreadable := map[string]bool{}
	resolveName := func(id string) {
		name, unread := x.listName(ctx, client, cache, id)
		nameByID[id] = name
		if unread {
			unreadable[id] = true
		}
	}
	for _, operator := range []string{"IN_LIST", "NOT_IN_LIST"} {
		for _, id := range audience.ReferencedListIDs(filters, operator) {
			if _, done := nameByID[id]; done {
				continue
			}
			resolveName(id)
		}
	}

	excludedIDs := audience.ReferencedListIDs(filters, "NOT_IN_LIST")
	alreadyExcluded := make(map[string]bool, len(excludedIDs))
	for _, id := range excludedIDs {
		alreadyExcluded[id] = true
	}
	// The audited list, or a list EVERY branch of it requires membership of, sent as a
	// "suppression" would exclude the audience itself; it is no suppression and must not
	// count toward check 3. A list only some branches include ("A OR B") is a real
	// exclusion at send time: B minus A remains.
	notSuppression := map[string]bool{strings.TrimSpace(listID): true}
	if list != nil {
		for _, id := range audience.RequiredInListIDs(list.FilterBranch) {
			notSuppression[id] = true
		}
	}
	// Every send-time id is VERIFIED first (readable, a contact list, not the audience
	// itself), independently of whether the list's own filters already exclude it: that
	// dedup is for check 3's count only, and a flattened NOT_IN_LIST can be local to one
	// branch. sentAway is what the send provably does not reach, for check 4: each
	// verified suppression, plus every list its own filter tree fully covers (one hop:
	// ComposeMaster's combined suppression is "R OR OptOut").
	sendTimeIDs := make([]string, 0, len(sendSuppressionIDs))
	unverifiedSendTime := make([]string, 0)
	sentAway := map[string]bool{}
	// editionsAway are registration editions a verified suppression's own tree excludes
	// whole (an inline "registered for KubeCon 2026" predicate), for check 4.
	editionsAway := map[string]bool{}
	for _, id := range audience.UniqueIDs(sendSuppressionIDs) {
		if notSuppression[id] {
			continue
		}
		l, _, rerr := x.listWithFilters(ctx, client, cache, id)
		if rerr != nil {
			// Never credited: an unread list is no verified suppression. But only a 404
			// says it is not there; any other failure leaves it possibly the GDPR or
			// opt-out list, so check 3 reports it unverified rather than absent (#399).
			if !errors.Is(rerr, audience.ErrListNotFound) {
				unverifiedSendTime = append(unverifiedSendTime, id)
			}
			continue
		}
		// A company or deal list cannot exclude a contact, so it is no suppression
		// (AttachExisting refuses one on the same test).
		if l != nil && l.ObjectTypeID != "" && l.ObjectTypeID != "0-1" {
			continue
		}
		// A wrapper that fully covers the audience itself (the audited list, or a list
		// every branch requires) excludes every contact: it is no suppression either.
		var covered []string
		if l != nil {
			covered = audience.CoveredListIDs(l.FilterBranch)
		}
		if slices.ContainsFunc(covered, func(c string) bool { return notSuppression[c] }) {
			continue
		}
		// Nor is one whose covered lists together cover every path through the audience
		// ("1 OR 2" suppressed by a "1 OR 2" wrapper leaves nobody to send to).
		if list != nil && audience.TreeCoveredBy(list.FilterBranch, covered) {
			continue
		}
		sentAway[id] = true
		for _, c := range covered {
			sentAway[c] = true
		}
		if l != nil {
			for _, e := range audience.CoveredEditions(l.FilterBranch) {
				editionsAway[strings.ToLower(strings.TrimSpace(e))] = true
			}
		}
		if alreadyExcluded[id] {
			continue
		}
		if _, done := nameByID[id]; !done {
			resolveName(id)
		}
		sendTimeIDs = append(sendTimeIDs, id)
	}
	// Each suppression alone may leave recipients while all of them together leave
	// none ("A OR B" suppressed by separate A and B). Then the set is no suppression,
	// as a single wrapper covering the audience is not: its credit is withheld.
	if list != nil && len(sentAway) > 0 {
		union := make([]string, 0, len(sentAway))
		for id := range sentAway {
			union = append(union, id)
		}
		// An audience made only of exact registrations is empty, too, when the verified
		// suppressions' inline predicates exclude every one of its editions.
		editions, exclusive := audience.RegistrationEvidence(list.FilterBranch)
		allEditionsAway := exclusive && len(editions) > 0
		for _, e := range editions {
			if !editionsAway[strings.ToLower(strings.TrimSpace(e))] {
				allEditionsAway = false
			}
		}
		if audience.TreeCoveredBy(list.FilterBranch, union) || allEditionsAway {
			sendTimeIDs = sendTimeIDs[:0]
			sentAway = map[string]bool{}
			editionsAway = map[string]bool{}
		}
	}
	exclusionNames, unverifiedExclusions := x.exclusionNames(ctx, client, cache, append(excludedIDs, sendTimeIDs...), nameByID, unreadable)

	// The names this list INCLUDES, for check 4. One hop is not needed here, unlike the
	// exclusions: ComposeMaster wraps exclusions in a single Combined-Suppression list whose
	// own name says nothing, whereas inclusions are referenced directly.
	//
	// The audited list's OWN name counts too. A list used directly as the send — this
	// edition's registrants picked with "use an existing list" — includes no other list,
	// so judging only its references passed the very list check 4 exists to catch
	// (seen live on AgntCon Japan's registrants list).
	inclusionNames := make([]string, 0, 4)
	// When the list's own registration predicates name the editions it selects, they are
	// the evidence, not its display name: "26Q4 - KubeCon 2026 - Event Registration" built
	// for registered_for ["KubeCon 2025"] holds only 2025's registrants. The name is the
	// fallback for a static or otherwise opaque list.
	// A list the audited list excludes on EVERY path is no recipient either, exactly as a
	// send-time suppression is: a composed master's combined suppression clears the
	// registrants it covers (as a list or inline), so they are not current-registrant
	// evidence. A branch-local NOT_IN_LIST excludes only from that branch and is ignored.
	for _, id := range audience.ExcludedOnEveryPathIDs(list.FilterBranch) {
		sentAway[id] = true
		if ex, _, xerr := x.listWithFilters(ctx, client, cache, id); xerr == nil && ex != nil {
			for _, c := range audience.CoveredListIDs(ex.FilterBranch) {
				sentAway[c] = true
			}
			for _, e := range audience.CoveredEditions(ex.FilterBranch) {
				editionsAway[strings.ToLower(strings.TrimSpace(e))] = true
			}
		}
	}

	// Every edition a registration branch explicitly includes is evidence, less any a
	// verified suppression excludes whole; the display name is evidence too unless those
	// branches are the list's whole membership.
	// emptied are lists whose whole membership is excluded: in sentAway, or made only of
	// registrations whose every edition is away. Used below to tell an audience its
	// exclusions leave nobody, which check 4 must not report as a pass.
	emptied := map[string]bool{}
	for id := range sentAway {
		emptied[id] = true
	}
	// localAway are the editions an included list excludes on every one of its own
	// paths. That exclusion clears the list's own registration branches, but not the
	// master's other branches, so it is credited to that list alone.
	localAway := func(raw json.RawMessage) map[string]bool {
		away := map[string]bool{}
		for _, id := range audience.ExcludedOnEveryPathIDs(raw) {
			if ex, _, xerr := x.listWithFilters(ctx, client, cache, id); xerr == nil && ex != nil {
				for _, e := range audience.CoveredEditions(ex.FilterBranch) {
					away[strings.ToLower(strings.TrimSpace(e))] = true
				}
			}
		}
		return away
	}
	addEvidence := func(raw json.RawMessage, name string, local map[string]bool) (allAway bool) {
		editions, exclusive := audience.RegistrationEvidence(raw)
		allAway = exclusive && len(editions) > 0
		for _, e := range editions {
			if key := strings.ToLower(strings.TrimSpace(e)); !editionsAway[key] && !local[key] {
				allAway = false
				inclusionNames = append(inclusionNames, e+" Registrants")
			}
		}
		if !exclusive {
			if name = strings.TrimSpace(name); name != "" {
				inclusionNames = append(inclusionNames, name)
			}
		}
		return allAway
	}
	auditedAllAway := addEvidence(list.FilterBranch, list.Name, nil)
	// A list the send itself suppresses (sentAway, verified above) is not sent to: this
	// edition's registrants included as "A OR B" and excluded at send time leave only B.
	// A flattened NOT_IN_LIST reference may be local to one branch, so it is no proof
	// the list is excluded from the whole audience and is not used here.
	for _, id := range audience.ReferencedListIDs(filters, "IN_LIST") {
		if sentAway[id] {
			continue
		}
		// A referenced list is judged the same way: its registration branches' editions
		// (less any suppressed whole), and its name unless they are its whole membership.
		if ref, _, rerr := x.listWithFilters(ctx, client, cache, id); rerr == nil && ref != nil {
			// A read that failed earlier has answered now: its name and filters are evidence
			// after all, so the list is no longer unverified for check 1 or check 4.
			if unreadable[id] {
				nameByID[id] = ref.Name
				delete(unreadable, id)
			}
			if addEvidence(ref.FilterBranch, nameByID[id], localAway(ref.FilterBranch)) {
				emptied[id] = true
			}
			continue
		}
		if name := nameByID[id]; name != "" {
			inclusionNames = append(inclusionNames, name)
		}
	}

	signalMapping := audience.CheckSignalMapping(filters, nameByID, unreadable)
	// A send-time id whose read failed may have been read since AS ONE OF THE LIST'S OWN
	// EXCLUSIONS: exclusionNames then judged it by name, so it is evidence (the cache holds
	// only lists that were read). Read anywhere else -- the inclusion walk, say -- it was
	// never judged as a suppression, so it stays unverified.
	unverifiedSendTime = slices.DeleteFunc(unverifiedSendTime, func(id string) bool { return alreadyExcluded[id] && cache[id] != nil })
	suppression := audience.CheckSuppression(exclusionNames, append(unverifiedExclusions, unverifiedSendTime...), targetsEU, targetsCA)
	completeness := audience.CheckExclusionCompleteness(filters, len(sendTimeIDs), unverifiedSendTime)
	// stage gates check 4: a Post-Event send is FOR this edition's attendees, so it reports
	// NOT APPLICABLE there instead of a false CRITICAL (#244). Absent runs it as before.
	currentRegistrants := audience.CheckCurrentRegistrantsForStage(eventName, stage, inclusionNames)
	// A PASS says no included list is this edition's registrants, and an included list
	// whose name could not be read is evidence that PASS never saw: it may be exactly that
	// list (#399). Only a PASS is replaced; a verdict reached on names that WERE read
	// stands on its own.
	if currentRegistrants.Verdict == audience.VerdictPass {
		if ids := unreadableIncluded(filters, sentAway, unreadable); len(ids) > 0 {
			currentRegistrants = audience.Check{
				Verdict: audience.VerdictNeedsVerify,
				Findings: []audience.Finding{{
					Severity: audience.SeverityHigh,
					Message:  fmt.Sprintf("Could not read included list(s) %s from HubSpot, so whether this list includes this edition's own registrants could not be verified.", strings.Join(ids, ", ")),
					Fix:      "Re-run the QA once HubSpot answers for these lists, or confirm in HubSpot that none of them is this edition's registration list before sending.",
				}},
			}
		}
	}
	// When the list's own exclusions (and the send's) leave nobody, removing this
	// edition's registrants is not a pass: the send would reach no one. Reported so the
	// operator sees it before sending, as the send-time credit guard does for check 3.
	// It overrides NOT APPLICABLE too: a Post-Event send that suppresses the attendees it
	// includes reaches no one, which is worth knowing whatever the stage.
	if strings.TrimSpace(eventName) != "" {
		ids := make([]string, 0, len(emptied))
		for id := range emptied {
			ids = append(ids, id)
		}
		if auditedAllAway || audience.TreeCoveredBy(list.FilterBranch, ids) {
			currentRegistrants = audience.Check{
				Verdict: audience.VerdictNeedsVerify,
				Findings: []audience.Finding{{
					Severity: audience.SeverityHigh,
					Message:  "This list's exclusions remove every contact it includes, so the send would reach no one.",
					Fix:      "Check the list's inclusions and exclusions: remove the exclusion that covers the whole audience, or include contacts it does not cover.",
				}},
			}
		}
	}

	findings := make([]audience.Finding, 0, 7)
	findings = append(findings, signalMapping.Findings...)
	findings = append(findings, suppression.Findings...)
	findings = append(findings, completeness.Findings...)
	findings = append(findings, currentRegistrants.Findings...)
	findings = audience.OrderFindings(findings)

	return &audience.QaOutcome{
		ListID:     list.ListID,
		Name:       list.Name,
		HubSpotURL: list.AppURL,
		Checks: audience.QaChecks{
			SignalMapping:         signalMapping,
			Suppression:           suppression,
			ExclusionCompleteness: completeness,
			CurrentRegistrants:    currentRegistrants,
		},
		Findings: findings,
		Overall:  audience.CombineVerdicts(signalMapping.Verdict, suppression.Verdict, completeness.Verdict, currentRegistrants.Verdict),
	}, nil
}

// unreadableIncluded are the lists the audited list includes (IN_LIST, less those the send
// provably does not reach) whose names could not be read, in first-seen order.
func unreadableIncluded(filters []audience.ListFilter, sentAway, unreadable map[string]bool) []string {
	ids := make([]string, 0)
	for _, id := range audience.ReferencedListIDs(filters, "IN_LIST") {
		if unreadable[id] && !sentAway[id] {
			ids = append(ids, id)
		}
	}
	return ids
}

// exclusionNames collects the names of everything the list excludes, following ONE
// hop into each excluded list's own inclusions.
//
// The hop is required, not defensive: a master composed by this service excludes the
// project's standing "LFX Standard Suppressions - <project>" list (and older ones a
// "… - Combined Suppression" list), whose name says nothing about GDPR or opt-outs.
// Without the hop, every list this service creates would fail its own suppression check.
//
// Exactly one hop. Suppression lists reference each other, and an unbounded walk
// across a portal's exclusion graph would spend the request's deadline reading lists
// whose bearing on this audience is already indirect.
//
// The second result is the exclusions that could not be READ (#399): an id whose name
// is in unreadable, a wrapper whose own filters failed for any reason but a 404, and a
// covered child whose name could not be read. Each may be the GDPR or opt-out
// suppression, so check 3 reports them as unverified instead of as absent. unreadable
// is updated in place for the children resolved here.
func (x *AudienceExplorer) exclusionNames(ctx context.Context, client *hubspot.Client, cache map[string]*hubspot.List, excludedIDs []string, nameByID map[string]string, unreadable map[string]bool) ([]string, []string) {
	out := make([]string, 0, 8)
	// unverified keeps first-seen order; pending is what is still unverified, because a
	// list met first as an unreadable wrapper child can be read later as a direct
	// exclusion, and the answer must not depend on which came first.
	unverified := make([]string, 0)
	pending := map[string]bool{}
	mark := func(id string) {
		unverified = append(unverified, id)
		pending[id] = true
	}
	for _, id := range excludedIDs {
		wrapper, _, err := x.listWithFilters(ctx, client, cache, id)
		// A name read that failed earlier and a read that answers now: the name is
		// evidence after all, so the list is credited by it and is no longer unverified.
		if err == nil && wrapper != nil && unreadable[id] {
			nameByID[id] = wrapper.Name
			delete(unreadable, id)
			delete(pending, id)
		}
		if name := nameByID[id]; name != "" {
			out = append(out, name)
		} else if unreadable[id] {
			mark(id)
		}
		if err != nil || wrapper == nil {
			// An unreadable exclusion is reported by its own name only. Failing the
			// whole audit would withhold the two checks that did complete. A 404 is
			// an answer (no such list, so nothing behind it to credit); any other
			// failure leaves what the wrapper covers unknown.
			if err != nil && !errors.Is(err, audience.ErrListNotFound) && !unreadable[id] {
				mark(id)
			}
			continue
		}
		// Only the children the wrapper FULLY covers are credited: an "A OR B" wrapper
		// excludes everyone in A and in B, but "GDPR AND Opt-Outs" excludes only the
		// contacts in both, so neither protection is applied by it.
		for _, childID := range audience.CoveredListIDs(wrapper.FilterBranch) {
			if _, done := nameByID[childID]; !done {
				name, unread := x.listName(ctx, client, cache, childID)
				nameByID[childID] = name
				if unread {
					unreadable[childID] = true
				}
			}
			if name := nameByID[childID]; name != "" {
				out = append(out, name)
			} else if unreadable[childID] {
				mark(childID)
			}
		}
	}
	still := make([]string, 0, len(unverified))
	for _, id := range unverified {
		if pending[id] {
			still = append(still, id)
		}
	}
	return out, audience.UniqueIDs(still)
}

// listName resolves a list id to a name via the cache, falling back to the legacy
// API when the id is not a current v3 list at all.
//
// A referenced list can predate the v3 Lists API while still being referenced by a
// current list's filters — and for QA a name that cannot be read is a suppression
// that cannot be credited.
//
// unreadable reports that the name could not be READ: neither API produced one and at
// least one of them failed with something other than a 404 (a throttle, a 401/403, a
// 5xx). That is missing evidence, and the QA checks must say "could not verify" for
// it rather than classify the list as absent (#399). A 404 from both, or a list that
// answers with no name, is a genuine "" and unreadable is false: that list is
// provably not a suppression this audience applies. Classified on hubspot.IsNotFound
// exactly as listWithFilters and listBriefs are.
func (x *AudienceExplorer) listName(ctx context.Context, client *hubspot.Client, cache map[string]*hubspot.List, listID string) (name string, unreadable bool) {
	if list, ok := cache[listID]; ok && list != nil {
		return list.Name, false
	}
	list, err := client.GetList(ctx, listID)
	if err == nil && list != nil {
		cache[listID] = list
		return list.Name, false
	}
	legacy, lerr := client.LegacyListName(ctx, listID)
	if legacy != "" {
		return legacy, false
	}
	failed := func(e error) bool { return e != nil && !hubspot.IsNotFound(e) }
	return "", failed(err) || failed(lerr)
}

// listWithFilters fetches a list with its filters and flattens them, consulting
// cache first — RunQA and exclusionNames both resolve names and filters for
// overlapping list ids, and a cache miss here is a HubSpot round-trip a prior
// lookup in the same request may have already paid for.
//
// A list with NO filterBranch is not an error: a manual/static list selects by
// membership rather than by condition, and the checks have specific things to say
// about that.
func (x *AudienceExplorer) listWithFilters(ctx context.Context, client *hubspot.Client, cache map[string]*hubspot.List, listID string) (*hubspot.List, []audience.ListFilter, error) {
	list, ok := cache[listID]
	if !ok {
		fetched, err := client.GetList(ctx, listID)
		if err != nil {
			// A 404 means the portal holds no such list, which the contract declares as a 404.
			// Passing the raw API error up sends it to audienceExploreErr's default arm and a
			// generic 500, telling the operator the service broke when the real answer is that
			// the id they gave does not exist.
			if hubspot.IsNotFound(err) {
				return nil, nil, fmt.Errorf("hubspot: list %s: %w", listID, audience.ErrListNotFound)
			}
			return nil, nil, err
		}
		list = fetched
		if list != nil {
			cache[listID] = list
		}
	}
	if list == nil {
		return nil, nil, fmt.Errorf("hubspot: list %s returned no list", listID)
	}
	branch, perr := audience.ParseFilterBranch(list.FilterBranch)
	if perr != nil {
		// An unparseable branch is reported as NO filters rather than as a failure:
		// HubSpot's filter schema is a growing union, and an unmodelled member must
		// fall through to "could not determine", never break the read.
		slog.WarnContext(ctx, "could not parse a list's filter branch", "list_id", listID, "error", perr)
		return list, nil, nil
	}
	return list, audience.CollectFilters(branch), nil
}

// ---------------------------------------------------------------------------
// Mapping helpers
// ---------------------------------------------------------------------------

// listRow maps a HubSpot list to the row shape the pickers render.
func listRow(l *hubspot.List) audience.ListRow {
	if l == nil {
		return audience.ListRow{}
	}
	return audience.ListRow{ListID: l.ListID, Name: l.Name, Size: sizeOf(l), HubSpotURL: l.AppURL}
}

// listCandidate maps a HubSpot list to the ranking shape.
//
// An UNREPORTED size becomes -1, which is the whole reason this conversion exists:
// hubspot.List collapses "no size reported" into 0, and ranking a list of unknown
// size as the smallest match would push the real current-quarter list below an
// abandoned draft.
func listCandidate(l *hubspot.List) audience.ListCandidate {
	candidate := audience.ListCandidate{ListID: l.ListID, Name: l.Name, Size: -1}
	if size := sizeOf(l); size != nil {
		candidate.Size = int(*size)
	}
	return candidate
}

// sizeOf reports a list's membership size, or nil when HubSpot reported none.
//
// nil and 0 are different answers and must stay different all the way to the wire: a
// list whose size was never returned rendered as "0 contacts" tells an operator the
// list is empty when it may hold fifty thousand people.
func sizeOf(l *hubspot.List) *int64 {
	if l == nil {
		return nil
	}
	if l.TopLevelSize != nil {
		size := int64(*l.TopLevelSize)
		return &size
	}
	raw, present := l.AdditionalProperties[hsListSizePropKey]
	if !present {
		return nil
	}
	parsed, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return nil
	}
	size := int64(parsed)
	return &size
}

// hsListSizePropKey mirrors the hubspot package's unexported additionalProperties
// key for a search hit's size. Duplicated rather than exported because it is a
// property name in HubSpot's schema, not part of this service's contract — and this
// is the only caller that needs to tell "absent" from "zero".
const hsListSizePropKey = "hs_list_size"

// sendDetailsURL links a past send to its performance page, falling back to the edit link the
// email read carried when the portal id is unknown.
func sendDetailsURL(client *hubspot.Client, email hubspot.Email) string {
	if u := client.EmailDetailsURL(email.ID); u != "" {
		return u
	}
	return email.AppURL
}

// readBackID is the id HubSpot returned for a list, falling back to the requested id when the
// response carried none.
func readBackID(l *hubspot.List, requested string) string {
	if id := strings.TrimSpace(l.ListID); id != "" {
		return id
	}
	return requested
}
