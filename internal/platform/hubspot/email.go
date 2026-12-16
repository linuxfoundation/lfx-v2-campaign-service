// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package hubspot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Marketing-email operations (LFXV2-2779)
//
// These build on doRequest. Reads are idempotent (retry a 429); creates/clones and
// PATCHes are NOT (no idempotency key -> a retried 429 could double-create), so they
// pass idempotent=false and, on an ambiguous outcome, surface a reconcilable partial
// rather than a blind retry.
// ---------------------------------------------------------------------------

const emailsPath = "/marketing/v3/emails"

// Email is the subset of a HubSpot marketing email this client consumes.
type Email struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Subject string `json:"subject"`
	State   string `json:"state"`
	// UpdatedAt is the last-modified timestamp (ISO-8601). Used only to order
	// SearchEmails results most-recently-updated first — sortEmailsByUpdatedDesc PARSES
	// it (a raw lexical compare is unreliable when offsets or fractional precision
	// differ).
	UpdatedAt string `json:"updatedAt"`
	// PublishDate is when the email went out (or is scheduled to). Unlike the `to`
	// object GetEmailSendLists deliberately refuses to project, this is a PLAIN
	// TOP-LEVEL SCALAR — a sibling of `id`, the same shape as State — so naming it in
	// includedProperties returns it rather than emptying it.
	//
	// "" means UNKNOWN, never the zero time: a portal that ignores includedProperties
	// leaves every row blank, and reading that as 1970 would sort real sends behind
	// nothing at all. Callers must treat blank as "no date reported" and rank it LAST.
	//
	// The TYPE is EmailTime, not string, because the wire shape is not settled --
	// see EmailTime for why a plain string field here would be a decode hazard for
	// every caller of the shared walk rather than merely a blank date.
	PublishDate EmailTime `json:"publishDate"`
	// From is the sender (v3 `from`: fromName + replyTo; replyTo is also the from address
	// recipients see), read by the email configuration to inherit a template's sender. Filled
	// ONLY by GetEmail, and json:"-" in both directions on purpose: an Email is embedded whole
	// in the dispatch result blob (campaignFromHubSpot), which get-job returns, and a reply-to
	// address must not land in an API-visible snapshot. Nil when the email had none.
	From *EmailFrom `json:"-"`
	// AppURL is a human-facing edit link (built client-side, never from the API).
	AppURL string `json:"-"`
}

// EmailFrom is a marketing email's sender.
type EmailFrom struct {
	FromName string `json:"fromName"`
	ReplyTo  string `json:"replyTo"`
}

// EmailTime is a HubSpot marketing-email timestamp as it arrived on the wire, held as
// text and interpreted by ParseEmailTime. Empty means NO DATE REPORTED.
//
// It exists because the JSON shape is not settled: these timestamps come back QUOTED
// (RFC 3339) on the shapes we have seen, and HubSpot renders date properties elsewhere as
// a bare epoch-millis NUMBER. A plain `string` field cannot receive the numeric spelling
// -- encoding/json fails with "cannot unmarshal number into Go struct field ... of type
// string" -- and because walkEmails decodes a whole page in ONE json.Unmarshal and
// returns on ANY error, a single numeric value would fail the ENTIRE page. SearchEmails
// shares that walk, so the blast radius includes the template picker: a property that is
// only an optimization for last-sent would take a working endpoint down.
//
// Accepting both spellings is therefore not tolerance for its own sake. It keeps an
// unsettled upstream detail from turning a projected convenience into an outage.
type EmailTime string

// UnmarshalJSON accepts a JSON string, a JSON number or null, keeping the raw text for
// ParseEmailTime to interpret. Any other shape is a real error and is reported as one.
func (t *EmailTime) UnmarshalJSON(b []byte) error {
	switch raw := strings.TrimSpace(string(b)); {
	case raw == "" || raw == "null":
		*t = ""
	case raw[0] == '"':
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*t = EmailTime(s)
	default:
		// A bare number: carry the digits through as text, which ParseEmailTime reads as
		// epoch milliseconds.
		var n json.Number
		if err := json.Unmarshal(b, &n); err != nil {
			return err
		}
		*t = EmailTime(n)
	}
	return nil
}

// ParseEmailTime parses a HubSpot marketing-email timestamp, returning the ZERO time
// for anything it cannot read.
//
// RFC3339Nano parses BOTH plain and subsecond timestamps (HubSpot sends millisecond
// `.000Z` values); plain RFC3339 would fail on those and treat a valid timestamp as the
// zero time, corrupting any order built on it. A POSITIVE all-digit value is accepted as
// epoch MILLISECONDS, which is how some marketing-email shapes render a date; `0` and
// negatives are read as UNKNOWN, because `0` is the ordinary "unset" spelling for such a
// field and time.UnixMilli(0) is a real instant whose IsZero() is false.
//
// The zero return is deliberately ambiguous between "absent" and "malformed": both mean
// the same thing to a caller, which is that no date was established. Callers decide what
// an unknown date ranks as -- it must never be treated as an instant in 1970.
func ParseEmailTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	// A NON-POSITIVE epoch value is unknown, not 1970. `0` is the ordinary "unset"
	// spelling for an epoch-millis field, and time.UnixMilli(0) is a perfectly valid
	// instant whose IsZero() is FALSE -- so admitting it would rank a dateless row
	// above every row whose date the portal honestly did not report, and render
	// sent_at as "1970-01-01T00:00:00Z". That is the one outcome the doc above
	// promises cannot happen.
	if ms, err := strconv.ParseInt(s, 10, 64); err == nil && ms > 0 {
		return time.UnixMilli(ms).UTC()
	}
	return time.Time{}
}

// sortEmailsByUpdatedDesc orders emails most-recently-updated first, in place. The
// updatedAt values go through ParseEmailTime, which reads RFC 3339 (including subsecond)
// AND positive epoch millis, so an all-digit updatedAt sorts as a real instant rather
// than as the zero time. They are PARSED rather than compared as text — a raw lexical
// compare is wrong because equivalent instants can carry different offsets and optional
// fractional seconds (e.g. `2026-01-01T00:30:00+01:00` is OLDER than
// `2026-01-01T00:00:00Z` but sorts lexically after it). A missing/malformed timestamp is
// treated as the zero time (sorts last), and ties fall back to the id for determinism.
func sortEmailsByUpdatedDesc(emails []Email) {
	sort.SliceStable(emails, func(i, j int) bool {
		ti, tj := ParseEmailTime(emails[i].UpdatedAt), ParseEmailTime(emails[j].UpdatedAt)
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return emails[i].ID > emails[j].ID
	})
}

// emailListResponse is the shape of GET /marketing/v3/emails. HubSpot cursor-
// paginates: paging.next.after carries the next page's cursor (absent on the last).
type emailListResponse struct {
	Results []Email `json:"results"`
	Paging  *paging `json:"paging"`
}

// paging is HubSpot's standard cursor envelope (paging.next.after).
type paging struct {
	Next *struct {
		After string `json:"after"`
	} `json:"next"`
}

// maxListPages caps how many pages any paginated list-walk follows, so a portal with
// a runaway result set (or an API that never stops returning a cursor) can't loop
// unbounded. 200 pages × 100/page = 20k records, well past any realistic portal.
const maxListPages = 200

// maxUnfilteredEmails bounds the UNFILTERED walk (an empty query — the picker's default
// first screen). Without it the default screen is the worst case: every row in the portal
// matches, so a large portal returns an enormous response or spends the orchestrator's
// deadline mid-walk and 503s, precisely on the portals that most need a picker.
//
// It applies ONLY when there is no needle. A filtered search is bounded far more generously --
// maxFilteredScan rows or maxFilteredPages pages, not 500 rows -- because truncating it early
// would answer "no such email" about an email sitting on page 50, and the callers of a lookup act
// on that absence. An unfiltered walk has no such failure mode: nothing is being looked UP, and
// the contract is already "the most recent ones".
//
// The filtered walk is not UNBOUNDED, though, and an earlier revision of this comment said it
// was. Unbounded, a query matching nothing walked the whole portal and died on the request
// deadline, so the caller saw a connection error rather than "no matches" -- trading a rare false
// absence for a guaranteed failure on exactly the large portals this exists to serve.
//
// WHICH rows the bounded walk returns depends on the server honouring `sort=-updatedAt`,
// and that dependency is real rather than hedged. An earlier revision over-collected 3×
// the cap before truncating and claimed this "kept the ordering ours"; it does not. Extra
// slack only re-sorts what was FETCHED, so if the server ignores the sort the newest rows
// can sit on a page the walk never reaches — no multiple of the cap fixes that, it only
// moves the cliff. Under a bounded walk the two guarantees are exclusive: stop early and
// you depend on server order, scan every page and you have no bound.
//
// Depending on it is the right trade HERE, and only here. This is the unfiltered default
// screen, whose contract is "recent emails to pick from" — a degraded order shows the
// user a less useful list, not a wrong answer. The client still re-sorts what it fetched
// (sortEmailsByUpdatedDesc), so the returned page is correctly ordered within itself even
// if the server's selection was not. Nothing that must be CORRECT depends on the hint: a
// filtered search, where a miss is a false absence, reads far more of them (maxFilteredScan).
const maxUnfilteredEmails = 500

// maxFilteredScan bounds how many emails a FILTERED search reads before giving up on finding
// more. Without it a query matching nothing walked every page in the portal and the request died
// on its deadline, so the picker reported a connection problem for what was really "no matches".
//
// 2000 is 20 full pages: comfortably inside a request deadline at ~0.8s per page, and far more
// than a user scanning a name-or-subject match needs, since the server returns newest-first.
//
// Bounded by PAGES as well, because a provider that ignores `limit` and returns a handful of rows
// per page would otherwise still walk to maxListPages before the row bound was reached -- the
// runaway this exists to stop.
const maxFilteredScan = 2000

// maxFilteredPages caps the same walk in pages, for the small-page case described above.
const maxFilteredPages = 20

// ErrSearchIncomplete reports that a FILTERED search hit its scan bound having matched nothing.
//
// It is deliberately an error rather than an empty result. `(nil-error, empty-slice)` states that
// the portal authoritatively holds no such email, and the caller acts on that by telling an
// operator the template does not exist — about a template that may sit on the next unread page.
// The published contract for the emails endpoint prefers a recoverable failure to that claim.
//
// Only the ZERO-match case qualifies. A bounded walk that found rows returns them: the caller has
// something true to show, and the listing is documented as bounded.
var ErrSearchIncomplete = errors.New("hubspot: email search reached its scan bound before finding any match; the result would be indistinguishable from an authoritative absence")

// SearchEmails returns marketing emails whose name or subject contains query
// (case-insensitive), most-recently-updated first. Read-only (idempotent). A FILTERED
// search follows paging.next.after across pages, so a match beyond the first page is not
// missed, up to maxFilteredScan rows or maxFilteredPages pages -- past which the walk stops
// and logs that its results may be incomplete. An UNFILTERED one (empty query) is bounded to maxUnfilteredEmails rows taken
// in server order — see that constant for why the two cases differ and what the bound does
// and does not promise.
//
// The walk itself lives in walkEmails, shared with SearchEmailsMatching. This function is
// now only the substring MATCH RULE expressed over it, which is deliberate: the rule is
// published contract for the template picker, so re-expressing it as a predicate keeps that
// caller's behaviour identical by construction rather than by inspection.
func (c *Client) SearchEmails(ctx context.Context, query string) ([]Email, error) {
	// Trim before matching — a padded term like " kubecon " must still match
	// "KubeCon Invite" rather than silently returning no results.
	needle := strings.ToLower(strings.TrimSpace(query))
	if needle == "" {
		// An empty query is the UNFILTERED walk. A nil filter, not a predicate that
		// returns true for everything: the bounds differ between the two cases
		// (maxUnfilteredEmails vs maxFilteredScan), and the walk tells them apart by
		// whether a filter was supplied at all.
		return c.walkEmails(ctx, "SearchEmails", nil, nil)
	}
	return c.walkEmails(ctx, "SearchEmails", func(e Email) bool {
		// Match the query in name OR subject INDEPENDENTLY. Concatenating them and
		// searching the joined string would also match a query that spans the field
		// boundary (name "Sale", subject "Invite", query "e i") — a false positive.
		return strings.Contains(strings.ToLower(e.Name), needle) ||
			strings.Contains(strings.ToLower(e.Subject), needle)
	}, nil)
}

// EmailFilter decides which rows a walk collects. A nil filter collects every row and
// makes the walk UNFILTERED -- see maxUnfilteredEmails for why the two cases differ.
type EmailFilter func(Email) bool

// SearchEmailsMatching walks the portal's marketing emails, newest-updated first, and
// returns the rows accept returns true for. Read-only (idempotent).
//
// Identical bounds and an identical ErrSearchIncomplete contract to SearchEmails; only the
// match rule is the caller's. It exists because the query SearchEmails takes is never sent
// upstream -- the request carries limit/sort/includedProperties/after and nothing else, and
// matching is entirely client-side. A caller needing a richer rule than "substring of name
// or subject" therefore gains nothing from calling SearchEmails once per term: every term
// re-reads the SAME pages. One walk with the caller's own predicate costs one walk.
func (c *Client) SearchEmailsMatching(ctx context.Context, accept EmailFilter) ([]Email, error) {
	return c.walkEmails(ctx, "SearchEmailsMatching", accept, nil)
}

// SearchEmailsMatchingBounded is SearchEmailsMatching, plus whether the walk stopped at its
// scan bound rather than reading the portal to the end.
//
// It exists for a caller that FILTERS FURTHER after the walk. ErrSearchIncomplete fires only
// when the walk itself accepted nothing, and a caller whose own filter then empties a
// non-empty result has a zero the walk never saw -- indistinguishable, to an operator, from
// "the portal authoritatively holds no such email". That is the precise claim
// ErrSearchIncomplete exists to refuse, so such a caller has to re-raise it for itself; this
// reports the one fact it needs to.
//
// A complete walk whose rows the caller all rejects is a TRUE absence and must stay one.
func (c *Client) SearchEmailsMatchingBounded(ctx context.Context, accept EmailFilter) ([]Email, bool, error) {
	bounded := false
	out, err := c.walkEmails(ctx, "SearchEmailsMatching", accept, &bounded)
	return out, bounded, err
}

// walkEmails is the paginated marketing-email walk both search entrypoints share.
//
// A nil accept means UNFILTERED: every row is collected and the maxUnfilteredEmails bound
// applies. A non-nil one means FILTERED, bounded instead by maxFilteredScan/maxFilteredPages,
// with the ErrSearchIncomplete contract on a bound reached having accepted nothing.
// `caller` names the entrypoint in the walk's diagnostics. Both a scan-bound warning and a
// cursor refusal now have two possible origins with very different consequences -- the
// template picker and the last-sent listing -- and the stricter last-sent predicate makes
// the bound MORE likely to be reached, so a line that cannot say which endpoint produced it
// is the one piece of attribution an operator needs and cannot recover.
func (c *Client) walkEmails(ctx context.Context, caller string, accept EmailFilter, bounded *bool) ([]Email, error) {
	// Whether a filter was supplied, not whether it matches anything, is what selects
	// between the two bounds below.
	filtered := accept != nil
	out := make([]Email, 0)
	after := ""
	scanned := 0
	for page := 0; page < maxListPages; page++ {
		q := url.Values{}
		q.Set("limit", "100")
		// `sort` IS a valid GET /marketing/v3/emails param (verified against HubSpot's
		// v3 docs) — request most-recently-updated first as a server hint. We STILL
		// re-sort client-side (sortEmailsByUpdatedDesc, below) as the guarantee, because
		// the aggregated multi-page result must be ordered as a whole and mixed
		// offsets/fractional seconds need a parsed comparison.
		q.Set("sort", "-updatedAt")
		// Restrict the returned fields: the list endpoint returns FULL email content by
		// default, so at limit=100 rich templates can blow past the client's response
		// cap. The marketing-emails list endpoint uses REPEATED `includedProperties`
		// entries (not a CRM-style comma-separated `properties` string). We only need
		// name/subject/updatedAt for search + ordering (id always comes back), plus `state`
		// since LFXV2-3197: the email picker surfaces it so a caller can see that a template
		// is a draft before cloning it. It is REQUESTED rather than assumed — `Email.State`
		// decodes to "" for any field not named here, so a consumer promised a lifecycle
		// state would have received an empty string from every row.
		//
		// `publishDate` joins them for the same reason and on the same terms: the last-sent
		// caller ranks by when an email WENT OUT, and `updatedAt` is when it was last EDITED,
		// so an ancient email touched last week reads as the most recent send. Asking for it
		// here is what makes the send date available for SELECTION rather than only for the
		// rows already selected. It is a plain top-level scalar, unlike the nested `to` object
		// GetEmailSendLists must not project -- see Email.PublishDate.
		q["includedProperties"] = []string{"name", "subject", "updatedAt", "state", "publishDate"}
		if after != "" {
			q.Set("after", after)
		}
		raw, err := c.doRequest(ctx, http.MethodGet, emailsPath+"?"+q.Encode(), nil, true)
		if err != nil {
			return nil, err
		}
		var resp emailListResponse
		if err := json.Unmarshal(raw, &resp); err != nil {
			return nil, fmt.Errorf("hubspot: decode email search: %w", err)
		}
		// A malformed 2xx body such as `{}` or `null` decodes with Results==nil (a
		// genuinely empty portal returns `{"results":[]}`, which is non-nil). A missing
		// results array is malformed on ANY page — on a LATER page it would otherwise
		// silently end the walk and return a TRUNCATED result. Treat nil Results as a
		// decode error regardless of page.
		if resp.Results == nil {
			return nil, fmt.Errorf("hubspot: email search returned a 2xx with no results array (malformed response)")
		}
		scanned += len(resp.Results)
		for _, e := range resp.Results {
			// AppURL is built BEFORE the predicate runs, so a caller's filter sees a
			// complete row rather than one missing its link.
			e.AppURL = c.emailEditURL(e.ID)
			if !filtered || accept(e) {
				out = append(out, e)
			}
		}
		// Two ways the walk ends: the server ran out of pages, or an unfiltered walk has
		// collected its cap. The truncation below is still reachable on the second path --
		// a page can carry `out` PAST the cap when the cap is not a page multiple -- so it
		// trims the overshoot rather than being dead code. It runs after the sort so the
		// rows dropped are the oldest of what was fetched.
		lastPage := resp.Paging == nil || resp.Paging.Next == nil || resp.Paging.Next.After == ""
		// A FILTERED walk was bounded only by maxListPages, so a query matching nothing scanned
		// the whole portal: 200 pages x ~0.8s is well past any request deadline, and the caller
		// saw `context deadline exceeded` rather than "no matches". Observed on a live portal --
		// the template picker failed to load every time while a direct one-page fetch took 0.8s.
		//
		// `scanned`, not `len(out)`: the bound has to hold when the query matches FEW rows or
		// none, which is exactly the case that ran longest. Rows are sorted newest-first by the
		// server hint, so the pages read are the ones most likely to contain what a user wants.
		enoughScanned := filtered && (scanned >= maxFilteredScan || page+1 >= maxFilteredPages)
		if enoughScanned && !lastPage {
			slog.WarnContext(ctx, "hubspot email search stopped at its scan bound; results may be incomplete",
				"caller", caller, "scanned", scanned, "pages", page+1, "matched", len(out))

			// Reported to the caller, not just to the logs. `len(out)` counts rows the
			// PREDICATE accepted, which is no longer the same population as the rows the
			// caller keeps: a predicate that admits drafts so the walk can tell "nothing
			// matched" from "matches existed" leaves the caller filtering afterwards. A
			// caller whose post-filter empties a non-empty `out` needs to know the walk was
			// INCOMPLETE, or it reports a false absence the guard below cannot see.
			if bounded != nil {
				*bounded = true
			}

			// ZERO matches at the bound is a FALSE ABSENCE, and must not be returned as one.
			//
			// `(out, nil)` with an empty `out` says "the portal authoritatively has no such
			// email" — the published contract for this endpoint prefers a recoverable 503 over
			// exactly that claim, because the caller acts on the absence by concluding the
			// template does not exist. The warning above reaches an operator's logs; it does not
			// reach the caller, so on its own it moved the confusion rather than removing it.
			//
			// With matches IN HAND the bound is a partial answer rather than a false one: the
			// caller has real rows to show, sorted newest-first, and the endpoint documents the
			// listing as bounded. Only the empty case is a lie.
			if len(out) == 0 {
				return nil, fmt.Errorf("hubspot: email search scanned %d emails across %d pages without finding a match and could not read further: %w",
					scanned, page+1, ErrSearchIncomplete)
			}
		}
		if lastPage || enoughScanned || (!filtered && len(out) >= maxUnfilteredEmails) {
			// SORT then trim, deliberately, and not the other way round. The trim is only
			// reachable when a page carries `out` past the cap — i.e. when the provider ignored
			// `limit`. If it ignored `limit` it may well have ignored `sort=-updatedAt` too, and
			// in that case truncating first keeps the provider's FIRST 500, which for an
			// oldest-first response is the 500 OLDEST emails: the worst possible answer for a
			// screen whose whole purpose is showing recent ones. Sorting first keeps the newest
			// 500 of what was actually read.
			//
			// The published contract describes this as "the newest of what was read" rather than
			// a prefix of the provider's order, for the same reason.
			sortEmailsByUpdatedDesc(out)
			if !filtered && len(out) > maxUnfilteredEmails {
				out = out[:maxUnfilteredEmails]
			}
			return out, nil
		}
		// `paging.next.after` is an OPAQUE token from the JSON body — a JSON string field
		// is NOT percent-encoded, so it arrives as the server's raw value and must be
		// forwarded VERBATIM. url.Values.Encode below applies exactly one round of
		// percent-encoding on the wire, which the server decodes once back to this raw
		// token; pre-decoding it here would corrupt any token carrying a literal `%` (and
		// diverges from the verbatim handling in the linkedin/googleads cursor walks).
		next := resp.Paging.Next.After
		// A non-advancing cursor (HubSpot or a proxy echoing the same raw `after`) would
		// otherwise re-fetch the same page every iteration, duplicating results until the
		// page cap. Refuse to loop on it — the raw-to-raw compare is exact.
		if next == after {
			return nil, fmt.Errorf("hubspot: %s marketing-email walk cursor did not advance (repeated after token)", caller)
		}
		after = next
	}
	return nil, fmt.Errorf("hubspot: %s exceeded %d pages; refusing to page unbounded", caller, maxListPages)
}

// GetEmail fetches one marketing email by id. Read-only (idempotent).
func (c *Client) GetEmail(ctx context.Context, id string) (*Email, error) {
	if id = strings.TrimSpace(id); id == "" {
		return nil, fmt.Errorf("hubspot: GetEmail requires a non-empty id")
	}
	raw, err := c.doRequest(ctx, http.MethodGet, emailsPath+"/"+url.PathEscape(id), nil, true)
	if err != nil {
		return nil, err
	}
	// Value decode (not the *Email-pointer pattern patchEmail uses to detect a null
	// body): here the `e.ID == ""` check below already covers a JSON `null` body — it
	// unmarshals to a zero-valued Email whose ID is "" — so a separate nil check would
	// be redundant.
	var e Email
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, fmt.Errorf("hubspot: decode email: %w", err)
	}
	// The sender is decoded separately because Email.From is json:"-" (see its comment).
	var sender struct {
		From *EmailFrom `json:"from"`
	}
	if err := json.Unmarshal(raw, &sender); err == nil {
		e.From = sender.From
	}
	if e.ID == "" {
		// GetEmail is an idempotent GET, so a malformed 2xx (incl. a `null` body) cannot
		// leave any mutation in an unconfirmed state — this is a plain malformed-response
		// error (NOT an unconfirmedError), so IsUnconfirmed stays false and the read is
		// safely retryable. (IsUnconfirmed is a mutating-outcome signal; a read can't commit.)
		return nil, fmt.Errorf("hubspot: GetEmail(%s) returned a 2xx with no id (malformed response)", id)
	}
	e.AppURL = c.emailEditURL(e.ID)
	return &e, nil
}

// EmailTypeLocalTime is the `type` HubSpot reports for a marketing email set to send "based on
// recipients' time zones". HubSpot does not allow an A/B test on such an email, so
// /marketing/v3/emails/ab-test/create-variation answers HTTP 400 for it. The send mode is a
// property of the email, and CloneEmail copies it, so a campaign cloned from a time-zone
// template inherits it.
const EmailTypeLocalTime = "LOCALTIME_EMAIL"

// GetEmailType fetches one marketing email and returns only its `type` (e.g. "BATCH_EMAIL",
// "LOCALTIME_EMAIL"). Read-only (idempotent).
//
// This decodes the type alone rather than reusing GetEmail: Email is also the shape the
// dispatcher persists, and adding a field there would change what is stored. The type may come
// back empty — HubSpot derives it, and a response that omits it is reported as "" rather than
// as an error, so the caller (the A/B pre-check, which fails open) decides what absence means.
func (c *Client) GetEmailType(ctx context.Context, id string) (string, error) {
	if id = strings.TrimSpace(id); id == "" {
		return "", fmt.Errorf("hubspot: GetEmailType requires a non-empty id")
	}
	raw, err := c.doRequest(ctx, http.MethodGet, emailsPath+"/"+url.PathEscape(id), nil, true)
	if err != nil {
		return "", err
	}
	var e struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		return "", fmt.Errorf("hubspot: decode email type: %w", err)
	}
	if e.ID == "" {
		return "", fmt.Errorf("hubspot: GetEmailType(%s) returned a 2xx with no id (malformed response)", id)
	}
	return e.Type, nil
}

// cloneEmailRequest is the POST /marketing/v3/emails/clone body. NOTE: no `language`
// field — omitting it makes HubSpot preserve the SOURCE draft's locale, which is the
// faithful-clone behavior this method promises. (A field defaulting to "en" would
// silently re-language a non-English source; a never-populated `language,omitempty`
// field would just be dead code, so it's left off entirely.)
type cloneEmailRequest struct {
	ID        string `json:"id"`
	CloneName string `json:"cloneName"`
}

// CloneEmail clones sourceID into a new draft named cloneName and returns it.
// MUTATING (idempotent=false): a clone has no idempotency key, so an ambiguous
// failure must NOT blind-retry (that would create a second draft). An ambiguous
// error / a 2xx with no id is surfaced as UNCONFIRMED so the caller verifies.
func (c *Client) CloneEmail(ctx context.Context, sourceID, cloneName string) (*Email, error) {
	if sourceID = strings.TrimSpace(sourceID); sourceID == "" {
		return nil, fmt.Errorf("hubspot: CloneEmail requires a non-empty source id")
	}
	if cloneName = strings.TrimSpace(cloneName); cloneName == "" {
		return nil, fmt.Errorf("hubspot: CloneEmail requires a non-empty clone name")
	}
	// sourceID/cloneName are trimmed above — a whitespace-padded id posted raw could
	// be rejected by HubSpot (a silent staging failure), and a padded name would
	// produce a misnamed draft (CreateList normalizes names the same way). No language
	// is sent (see cloneEmailRequest) so HubSpot preserves the source draft's locale.
	body := cloneEmailRequest{ID: sourceID, CloneName: cloneName}
	raw, err := c.doRequest(ctx, http.MethodPost, emailsPath+"/clone", body, false)
	if err != nil {
		return nil, fmt.Errorf("hubspot: clone email from %s: %w", sourceID, err)
	}
	// Value decode (not the *Email-pointer pattern patchEmail uses): the `e.ID == ""`
	// check below already covers a JSON `null` body (it unmarshals to a zero-valued
	// Email), and a null body is treated as UNCONFIRMED there — same as a no-id body —
	// so a separate nil check would be redundant.
	var e Email
	if err := json.Unmarshal(raw, &e); err != nil {
		// A malformed/truncated 2xx body reaches here AFTER HubSpot may have already
		// created the draft. Mark it UNCONFIRMED (not a plain decode error) so the
		// caller verifies rather than blind-retrying into a duplicate clone.
		return nil, unconfirmed("hubspot: clone email UNCONFIRMED (2xx with an undecodable body — a draft may have been created; verify before retrying)", err)
	}
	if e.ID == "" {
		return nil, unconfirmed("hubspot: clone email UNCONFIRMED (2xx with no id or a null body — a draft may have been created; verify before retrying)", nil)
	}
	e.AppURL = c.emailEditURL(e.ID)
	return &e, nil
}

// abTestVariantStateDraft is the state HubSpot sets on the new variant returned by
// CreateABTestVariant ("DRAFT_AB_VARIANT" in the live API — verified against the
// prototype's actual response handling, not the platform's general email states).
const abTestVariantStateDraft = "DRAFT_AB_VARIANT"

// createABTestVariantRequest is the POST /marketing/v3/emails/ab-test/create-variation
// body. Field names verified against the prototype's shipped integration
// (backend/integrations/hubspot.py: create_ab_variation), not the platform's own
// AB_TEST_API_IMPLEMENTATION.md design doc, which describes a different, apparently
// unshipped endpoint shape (POST .../{email_id}/ab-test-variants, empty body). The doc
// is stale; this is what the live API actually accepts.
type createABTestVariantRequest struct {
	ContentID     string `json:"contentId"`
	VariationName string `json:"variationName"`
}

// CreateABTestVariant creates a native HubSpot A/B test variation of parentID and
// returns the NEW VARIANT's own email (its "id" field is the variant email's id --
// there is no separate ab-test-id in this API). MUTATING (idempotent=false): a
// create has no idempotency key, so an ambiguous failure must NOT blind-retry (that
// could create a second variant). An ambiguous error / a 2xx with no id is surfaced
// as UNCONFIRMED so the caller verifies.
//
// HubSpot documents this as idempotent-ish on its own terms: if parentID already has
// an active variation, it returns the EXISTING one instead of creating a new one. That
// behavior lives on HubSpot's side, not this client's -- callers should not assume a
// second call always mints a second variant.
func (c *Client) CreateABTestVariant(ctx context.Context, parentID, variationName string) (*Email, error) {
	if parentID = strings.TrimSpace(parentID); parentID == "" {
		return nil, fmt.Errorf("hubspot: CreateABTestVariant requires a non-empty parent email id")
	}
	if variationName = strings.TrimSpace(variationName); variationName == "" {
		return nil, fmt.Errorf("hubspot: CreateABTestVariant requires a non-empty variation name")
	}
	body := createABTestVariantRequest{ContentID: parentID, VariationName: variationName}
	raw, err := c.doRequest(ctx, http.MethodPost, emailsPath+"/ab-test/create-variation", body, false)
	if err != nil {
		return nil, fmt.Errorf("hubspot: create A/B test variant of %s: %w", parentID, err)
	}
	// Value decode, same as CloneEmail: the ID=="" check below covers a JSON `null` body
	// (unmarshals to a zero-valued Email) as well as a missing id, both UNCONFIRMED.
	var e Email
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, unconfirmed("hubspot: create A/B test variant UNCONFIRMED (2xx with an undecodable body — a variant may have been created; verify before retrying)", err)
	}
	if e.ID == "" {
		return nil, unconfirmed("hubspot: create A/B test variant UNCONFIRMED (2xx with no id or a null body — a variant may have been created; verify before retrying)", nil)
	}
	// The state HubSpot actually returns, checked rather than assumed. A 2xx carrying some
	// other state means the variant was created as something this code has not modelled — the
	// caller still gets it (the id is real and a variant exists), but the mismatch is recorded
	// so a change in the live API surfaces here rather than as confusing behaviour downstream.
	if e.State != "" && e.State != abTestVariantStateDraft {
		slog.WarnContext(ctx, "hubspot returned an unexpected A/B variant state",
			"parent_email_id", parentID, "variant_id", e.ID, "state", e.State,
			"expected", abTestVariantStateDraft)
	}
	e.AppURL = c.emailEditURL(e.ID)
	return &e, nil
}

// EmailSettings carries the subject/from fields to patch on a draft. Nil pointers
// are omitted (a HubSpot PATCH preserves omitted fields).
//
// Preview/preheader text is deliberately NOT here: the Marketing Emails v3 object
// exposes no first-class preheader field (verified against HubSpot's OpenAPI spec —
// there is no `previewText` or `preview_text` property; preview text is only settable
// through an undocumented content-module path). Sending a fake field would be
// silently ignored while reporting success, so we don't offer it. Tracked for the
// content path in LFXV2-2775.
type EmailSettings struct {
	Subject   *string
	FromName  *string
	FromEmail *string
}

// PatchEmailSettings updates subject and sender (from-name / reply-to) on a draft.
// MUTATING.
func (c *Client) PatchEmailSettings(ctx context.Context, id string, s EmailSettings) (*Email, error) {
	if id = strings.TrimSpace(id); id == "" {
		return nil, fmt.Errorf("hubspot: PatchEmailSettings requires a non-empty id")
	}
	payload := map[string]any{}
	if s.Subject != nil {
		payload["subject"] = *s.Subject
	}
	// The v3 `from` object uses fromName + replyTo (verified against HubSpot's
	// PublicEmailFromDetails schema) — NOT name/email, which HubSpot ignores.
	// replyTo doubles as the from-address recipients see.
	from := map[string]any{}
	if s.FromName != nil {
		from["fromName"] = *s.FromName
	}
	if s.FromEmail != nil {
		from["replyTo"] = *s.FromEmail
	}
	if len(from) > 0 {
		payload["from"] = from
	}
	if len(payload) == 0 {
		return nil, fmt.Errorf("hubspot: PatchEmailSettings called with nothing to set")
	}
	return c.patchEmail(ctx, id, payload)
}

// SetSendList sets the recipient (ILS) send lists and suppression lists on a draft.
// ilsListIDs are the lists the email goes to -- the built master audience, or several
// existing lists attached directly (HubSpot's contactIlsLists.include is an array and
// sends to their union); suppressionListIDs are excluded. The include ids are trimmed,
// blanks and duplicates dropped, and at least one must remain.
//
// Recipients are set ONLY via contactIlsLists. HubSpot's ILS migration removed
// functional support for the legacy `contactLists` recipient field after
// 2024-10-31 (it's silently non-functional now), so this client never emits it —
// callers resolve an ILS list id from the Lists v3 API. A COMPLETE `to` object is
// sent (contactIds cleared) so no stale clone-source recipients remain. MUTATING.
//
// The two recipient SETTINGS beside the lists are not stated, so HubSpot applies its own
// defaults to them. SetSendListWithSettings is for a draft that must keep particular ones.
func (c *Client) SetSendList(ctx context.Context, id string, ilsListIDs []string, suppressionListIDs []string) (*Email, error) {
	email, _, err := c.SetSendListWithSettings(ctx, id, ilsListIDs, suppressionListIDs, SendSettings{})
	return email, err
}

// SetSendListWithSettings is SetSendList that also STATES the recipient settings given, in the
// same write. A nil setting is left out, exactly as SetSendList leaves both out.
//
// One write rather than two, because the `to` object is written whole: a second PATCH carrying
// only a setting would be a second complete `to`, with no lists in it.
//
// The SendSettings returned are what HubSpot reports on the draft after the write, so a caller
// can tell a setting that was sent from one that was kept. Nil where the response did not say.
func (c *Client) SetSendListWithSettings(ctx context.Context, id string, ilsListIDs []string, suppressionListIDs []string, settings SendSettings) (*Email, SendSettings, error) {
	id = strings.TrimSpace(id)
	include := uniqueIDs(ilsListIDs)
	if id == "" || len(include) == 0 {
		return nil, SendSettings{}, fmt.Errorf("hubspot: SetSendList requires a non-empty email id and at least one ILS send-list id")
	}
	suppressionIDs := cleanIDs(suppressionListIDs)
	// HubSpot applies contactIlsLists exclusions AFTER inclusions, so a send-list id
	// that also appears in the suppression set would silently exclude the ENTIRE
	// selected list — the PATCH returns 2xx while the email ends up without those
	// recipients (all of them, for a single send list). Reject that contradictory input
	// up front (before the mutating PATCH) rather than let it look like a successful
	// send-list assignment. Every include id is checked, not just the first.
	for _, s := range suppressionIDs {
		if slices.Contains(include, s) {
			return nil, SendSettings{}, fmt.Errorf("hubspot: SetSendList send-list id %q is also in the suppression list — that list would be fully excluded", s)
		}
	}
	to := map[string]any{
		// Clear individual contacts the clone source may have carried over.
		"contactIds": map[string]any{"include": []string{}, "exclude": []string{}},
		// The include ids are trimmed above — a whitespace-padded id sent raw could be
		// rejected by HubSpot, leaving the email with no recipients.
		"contactIlsLists": map[string]any{"include": include, "exclude": suppressionIDs},
	}
	if settings.SuppressGraymail != nil {
		to["suppressGraymail"] = *settings.SuppressGraymail
	}
	if settings.LimitSendFrequency != nil {
		to["limitSendFrequency"] = *settings.LimitSendFrequency
	}
	email, raw, err := c.patchEmailRaw(ctx, id, map[string]any{"to": to})
	if err != nil {
		return nil, SendSettings{}, err
	}
	// Best-effort: the write succeeded, so a response whose settings cannot be read reports
	// none rather than failing a send list that is already set.
	reported, _ := decodeSendSettings(raw)
	return email, reported, nil
}

// patchEmail PATCHes the email's DRAFT (/marketing/v3/emails/{id}/draft) and decodes
// the returned email. The /draft sub-route stages subject/from/send-list changes on
// the unpublished draft buffer; the base /{id} route mutates the LIVE email instead,
// so draft edits must go through /draft (verified against HubSpot's v3 spec).
func (c *Client) patchEmail(ctx context.Context, id string, payload map[string]any) (*Email, error) {
	email, _, err := c.patchEmailRaw(ctx, id, payload)
	return email, err
}

// patchEmailRaw is patchEmail that also hands back the response body, for a caller that reads
// more of the returned email than the Email subset carries.
func (c *Client) patchEmailRaw(ctx context.Context, id string, payload map[string]any) (*Email, []byte, error) {
	raw, err := c.doRequest(ctx, http.MethodPatch, emailsPath+"/"+url.PathEscape(id)+"/draft", payload, false)
	if err != nil {
		return nil, nil, fmt.Errorf("hubspot: patch email %s draft: %w", id, err)
	}
	// Decode into a POINTER: a JSON `null` body unmarshals into a *Email as nil
	// WITHOUT error (Go's null-into-pointer semantics), which is exactly how we detect
	// it — cleaner than string-matching the raw bytes. A PATCH is mutating, so a null
	// body means the update MAY have applied; surface it as UNCONFIRMED (verify, don't
	// blind-retry) rather than as a phantom success via the id-fallback below.
	var e *Email
	if err := json.Unmarshal(raw, &e); err != nil {
		// An undecodable 2xx body: same UNCONFIRMED treatment (the change may have landed).
		return nil, nil, unconfirmed(fmt.Sprintf("hubspot: patch email %s UNCONFIRMED (2xx with an undecodable body — the update may have applied; verify before retrying)", id), err)
	}
	if e == nil {
		return nil, nil, unconfirmed(fmt.Sprintf("hubspot: patch email %s UNCONFIRMED (2xx with a null body — the update may have applied; verify before retrying)", id), nil)
	}
	if e.ID == "" {
		e.ID = id // some PATCH responses omit the id; keep the caller's
	}
	e.AppURL = c.emailEditURL(e.ID)
	return e, raw, nil
}

// EmailDetailsURL links to a SENT email's performance page. The edit link is wrong for a
// published email: HubSpot opens it read-only or bounces it, which reads as a broken link from
// the audience builder's "recent sends" panel. Empty when the portal id is unset.
func (c *Client) EmailDetailsURL(emailID string) string {
	if c.account.PortalID == "" || emailID == "" {
		return ""
	}
	return c.appBaseURL + "/email/" + c.account.PortalID + "/details/" + emailID + "/performance"
}

// emailEditURL builds a human-facing edit link. Empty when the portal id is unset.
func (c *Client) emailEditURL(emailID string) string {
	if c.account.PortalID == "" || emailID == "" {
		return ""
	}
	return c.appBaseURL + "/email/" + c.account.PortalID + "/edit/" + emailID + "/settings"
}

// uniqueIDs is cleanIDs with duplicates dropped, first occurrence kept. Used for send lists,
// where a repeated id is harmless to HubSpot but would make the recorded include set read
// as more lists than the email actually targets.
func uniqueIDs(ids []string) []string {
	clean := cleanIDs(ids)
	out := make([]string, 0, len(clean))
	for _, s := range clean {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// cleanIDs trims, drops empties, and returns a non-nil slice (so an omitted list
// serializes as [] not null).
func cleanIDs(ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, s := range ids {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// emailContent is the subset of an email's draft content this client READS. The HubSpot draft
// body lives under content.widgets.<key>.body.html, keyed by module id, so the widget map is
// decoded generically — the keys vary per template and are not ours to name.
//
// flexAreas is the DRAG_AND_DROP layout tree, and it is the only place a draft records the
// READING ORDER of its blocks. Nothing else can stand in for it: the widget map is a JSON
// object, so Go randomizes its iteration order, and the per-widget `order` field is absent on
// every drag-and-drop template observed. Without flexAreas the phrase "the first text block"
// has no meaning, and a caller asking for it would be picking a block at random.
type emailContent struct {
	Content struct {
		Widgets   map[string]json.RawMessage `json:"widgets"`
		FlexAreas map[string]flexArea        `json:"flexAreas"`
	} `json:"content"`
}

// flexArea is one drop zone of a drag-and-drop email, decoded down to the only thing this
// client asks of it: which module ids sit in which order. Every other field (styles, widths,
// box indices) is layout configuration that is read and written back verbatim as raw JSON —
// see SetEmailHTMLWidgets — never through this struct.
type flexArea struct {
	Sections []struct {
		Columns []struct {
			Widgets []string `json:"widgets"`
		} `json:"columns"`
	} `json:"sections"`
}

// widgetBody is one draft widget's body, decoded far enough to answer "is this a rich-text
// block, and what does it say".
//
// `Body` is a raw map rather than a struct with an `html` field, because the PRESENCE of the key
// is what identifies a rich-text widget. A struct cannot express that: an image module decodes
// into `struct{ HTML string }` perfectly happily, leaving HTML empty, so it is indistinguishable
// from a rich-text block whose body is blank. The two must not be conflated.
type widgetBody struct {
	Body map[string]json.RawMessage `json:"body"`
}

// html returns the widget's rich-text body and whether it is a rich-text widget at all.
//
// `ok` is key PRESENCE, not a non-empty value: an EMPTY rich-text block is still a block an
// operator can see and fill, while an image or divider carries no `html` key whatsoever.
func (w widgetBody) html() (string, bool) {
	raw, ok := w.Body["html"]
	if !ok {
		return "", false
	}
	var out string
	if err := json.Unmarshal(raw, &out); err != nil {
		// An `html` key holding something other than a string is not a rich-text body this can
		// write, so it is not counted as one either.
		return "", false
	}
	return out, true
}

// layoutOrder returns the module ids the drag-and-drop layout places, in reading order: area,
// then section top-to-bottom, then column left-to-right, then widget within the column.
//
// Areas are walked with `main` first and the rest in name order. HubSpot has only ever returned
// a single `main` area here, but a map has no order of its own, so the tie has to be broken by
// something stable — otherwise two runs against the same draft could disagree about which block
// is first.
func (ec emailContent) layoutOrder() []string {
	areas := make([]string, 0, len(ec.Content.FlexAreas))
	for name := range ec.Content.FlexAreas {
		if name != "main" {
			areas = append(areas, name)
		}
	}
	sort.Strings(areas)
	if _, ok := ec.Content.FlexAreas["main"]; ok {
		areas = append([]string{"main"}, areas...)
	}

	out := make([]string, 0, len(ec.Content.Widgets))
	for _, name := range areas {
		for _, section := range ec.Content.FlexAreas[name].Sections {
			for _, column := range section.Columns {
				out = append(out, column.Widgets...)
			}
		}
	}
	return out
}

// EmailHTMLBlock is one rich-text block of an email draft.
type EmailHTMLBlock struct {
	// Key is the widget (module) id. It is what SetEmailHTMLWidgets addresses.
	Key string
	// HTML is the block's body as the draft currently holds it. Empty is a real value, not a
	// missing one: an empty block is one an operator can see and fill.
	HTML string
	// Placed reports whether the LAYOUT put this block at this position, or whether the position
	// is only the fallback key sort.
	//
	// It exists because the two carry different authority and a caller cannot tell them apart from
	// the slice alone. A placed block's index is the reading order an operator arranged in the
	// drag-and-drop editor, so blocks[0] is genuinely the top of the email. An UNPLACED block's
	// index is `sort.Strings` over opaque module ids -- deterministic, but with no relationship to
	// where the block appears: on a classic template NOTHING is placed, so blocks[0] is simply
	// whichever id sorts first and is as likely to be the footer as the opening paragraph.
	//
	// So a caller that means "the top of the email" must require Placed, and one that writes into
	// an unplaced block is choosing arbitrarily and should say so to the operator rather than
	// silently treating position 0 as the lede.
	Placed bool
}

// GetEmailHTMLWidgets returns the draft's rich-text blocks in READING ORDER.
//
// IDEMPOTENT (a GET). Every rich-text widget is returned, empty ones included, so len() is the
// number of blocks the draft has. blocks[0] is the one at the top of the email ONLY when
// blocks[0].Placed — see that field. Without a layout there is no top block to name, and the
// index is a sort of opaque module ids that can put the unsubscribe footer first.
//
// Order comes from the drag-and-drop layout tree (content.flexAreas), never from the widget
// map, whose Go iteration order is randomized. Blocks the layout does not place — a classic
// non-drag-and-drop template places none at all — follow the placed ones in key order, so the
// result is deterministic for every template shape.
//
// A rich-text widget is identified by the PRESENCE of the `html` key, never by its value. Both
// alternatives have been wrong here:
//
//   - Omitting empty bodies UNDERCOUNTED: a template with one populated block and one empty
//     block looked like a single-block template, and it made the ONE unambiguous case
//     unaddressable — a template whose only rich-text block is empty had nothing to write into.
//   - Counting every object-bodied module OVERCOUNTED: an image decodes into the same shape with
//     an empty html field, so the ordinary template (rich text + header image) looked like two
//     blocks.
func (c *Client) GetEmailHTMLWidgets(ctx context.Context, id string) ([]EmailHTMLBlock, error) {
	if id = strings.TrimSpace(id); id == "" {
		return nil, fmt.Errorf("hubspot: GetEmailHTMLWidgets requires a non-empty id")
	}
	raw, err := c.doRequest(ctx, http.MethodGet, emailsPath+"/"+url.PathEscape(id)+"/draft", nil, true)
	if err != nil {
		return nil, err
	}
	var ec emailContent
	if uerr := json.Unmarshal(raw, &ec); uerr != nil {
		return nil, fmt.Errorf("hubspot: decode email %s draft content: %w", id, uerr)
	}
	return ec.htmlBlocks(), nil
}

// htmlBlocks selects the rich-text widgets and puts them in the layout's reading order.
func (ec emailContent) htmlBlocks() []EmailHTMLBlock {
	rich := make(map[string]string, len(ec.Content.Widgets))
	for key, rawWidget := range ec.Content.Widgets {
		var w widgetBody
		if json.Unmarshal(rawWidget, &w) != nil {
			continue // not a body-shaped widget at all
		}
		if body, isRichText := w.html(); isRichText {
			rich[key] = body
		}
	}

	out := make([]EmailHTMLBlock, 0, len(rich))
	placed := make(map[string]bool, len(rich))
	for _, key := range ec.layoutOrder() {
		body, isRichText := rich[key]
		// A layout can reference a module id the widget map does not carry — that is exactly the
		// damage a partial content write does — and a malformed tree could name one twice.
		// Neither may put a phantom or a duplicate block in the result.
		if !isRichText || placed[key] {
			continue
		}
		placed[key] = true
		out = append(out, EmailHTMLBlock{Key: key, HTML: body, Placed: true})
	}

	// Widgets the layout does not place: every block of a classic template, and template-level
	// modules on a drag-and-drop one. Key order is arbitrary but STABLE, which is all that is
	// available once the layout has nothing to say.
	rest := make([]string, 0, len(rich)-len(out))
	for key := range rich {
		if !placed[key] {
			rest = append(rest, key)
		}
	}
	sort.Strings(rest)
	for _, key := range rest {
		out = append(out, EmailHTMLBlock{Key: key, HTML: rich[key], Placed: false})
	}
	return out
}

// SetEmailHTMLWidgets replaces the html body of the given widgets on an email's DRAFT.
// MUTATING.
//
// It READS the draft first and PATCHes the whole `content` object back with only body.html
// changed, every other byte of it re-sent verbatim as raw JSON.
//
// That round-trip is not defensive over-engineering; a partial write DESTROYS the draft. HubSpot
// does NOT merge `content` on a DRAG_AND_DROP email — the modern default, and every template
// observed in the LF portal. It treats the submitted content as authoritative: PATCHing two
// widgets of a 33-widget email left a draft holding those two widgets and nothing else, and even
// they were discarded, because they arrived without the drag-and-drop scaffolding (`path`,
// `module_id`, `schema_version`, `hs_wrapper_css`) a placed module needs. The layout tree still
// referenced all 32 placed modules, so the operator got 14 empty sections: an email with no
// content in it at all. Sending `content` back complete — flexAreas, styleSettings and
// templatePath included — is what makes "authoritative" harmless.
//
// The widgets must already exist on the draft: this writes into a block, it does not create one.
// A name the draft does not carry is an error rather than a silent no-op, since both callers name
// keys they just read from the same draft, so a miss means a real bug.
//
// LOST-UPDATE WINDOW, stated rather than hidden. The read and the write are two requests, so an
// operator editing this draft in HubSpot between them has their edit overwritten by the snapshot
// this call took: the whole `content` object is re-sent, so the overwrite covers the entire draft,
// not just the block being written.
//
// It is not closed here, and neither half of that is an oversight:
//   - The read cannot be dropped. A partial `content` PATCH destroys the draft outright (above),
//     so the alternative to a narrow race is a guaranteed loss.
//   - A conditional write has nothing to condition ON. Marketing Emails v3 documents no ETag, no
//     If-Match and no revision field on the draft endpoints, and the API returns no precondition
//     this client could carry. `Email.UpdatedAt` exists on the email resource, but whether the
//     DRAFT GET returns it is unverified — building a concurrency guard on an assumed field would
//     look like protection without being any.
//
// The window is small (one PATCH after one GET) and the callers are dispatch-time, not interactive.
// The consequence an operator sees is that an edit made between staging and dispatch may be
// reverted; that is documented in the api-catalog `bodyHtml` entry so it is discoverable from the
// API contract rather than only from this comment. Closing it properly needs a live-API answer
// about draft versioning, which belongs in its own change.
func (c *Client) SetEmailHTMLWidgets(ctx context.Context, id string, widgets map[string]string) (*Email, error) {
	if id = strings.TrimSpace(id); id == "" {
		return nil, fmt.Errorf("hubspot: SetEmailHTMLWidgets requires a non-empty id")
	}
	if len(widgets) == 0 {
		return nil, fmt.Errorf("hubspot: SetEmailHTMLWidgets requires at least one widget")
	}

	raw, err := c.doRequest(ctx, http.MethodGet, emailsPath+"/"+url.PathEscape(id)+"/draft", nil, true)
	if err != nil {
		return nil, fmt.Errorf("hubspot: read email %s draft before writing its body: %w", id, err)
	}
	// Every level is decoded one map deep into json.RawMessage, so each field this does not touch
	// is re-marshalled byte-for-byte rather than through a struct that would drop whatever it
	// never modelled.
	var doc struct {
		Content map[string]json.RawMessage `json:"content"`
	}
	if uerr := json.Unmarshal(raw, &doc); uerr != nil {
		return nil, fmt.Errorf("hubspot: decode email %s draft content: %w", id, uerr)
	}
	if len(doc.Content["widgets"]) == 0 {
		return nil, fmt.Errorf("hubspot: email %s draft carries no widgets to write into", id)
	}
	var wmap map[string]json.RawMessage
	if uerr := json.Unmarshal(doc.Content["widgets"], &wmap); uerr != nil {
		return nil, fmt.Errorf("hubspot: decode email %s draft widgets: %w", id, uerr)
	}

	for key, htmlBody := range widgets {
		merged, merr := widgetWithHTML(wmap[key], htmlBody)
		if merr != nil {
			return nil, fmt.Errorf("hubspot: email %s widget %s: %w", id, key, merr)
		}
		wmap[key] = merged
	}
	encoded, merr := json.Marshal(wmap)
	if merr != nil {
		return nil, fmt.Errorf("hubspot: encode email %s draft widgets: %w", id, merr)
	}
	doc.Content["widgets"] = encoded

	return c.patchEmail(ctx, id, map[string]any{"content": doc.Content})
}

// widgetWithHTML returns one widget's raw JSON with body.html replaced and everything else — the
// module metadata, styles and drag-and-drop scaffolding this client never models — left
// byte-identical.
func widgetWithHTML(rawWidget json.RawMessage, htmlBody string) (json.RawMessage, error) {
	if len(rawWidget) == 0 {
		return nil, errors.New("the draft has no widget by that name")
	}
	var w map[string]json.RawMessage
	if err := json.Unmarshal(rawWidget, &w); err != nil {
		return nil, fmt.Errorf("decode widget: %w", err)
	}
	// A JSON `null` decodes into a map WITHOUT error and leaves it nil, so neither the
	// len() guard above nor the error check catches it -- `"body": null` has len 4. Writing to
	// the nil map then panics, and a panic is not an error: applyEmailContent's best-effort
	// contract swallows failures, but the panic unwinds past it to the orchestrator's recover
	// and fails the WHOLE dispatch, orphaning the draft this path exists to protect.
	//
	// Reachable despite htmlBlocks filtering null-bodied widgets out, because the read and the
	// write are two separate requests: an operator editing the draft in HubSpot between them --
	// exactly what a human-reviewed draft invites -- lands the null on the write path.
	if w == nil {
		return nil, errors.New("the draft's widget is null")
	}
	body := map[string]json.RawMessage{}
	if len(w["body"]) > 0 {
		if err := json.Unmarshal(w["body"], &body); err != nil {
			return nil, fmt.Errorf("decode widget body: %w", err)
		}
		if body == nil {
			body = map[string]json.RawMessage{}
		}
	}
	encodedHTML, err := json.Marshal(htmlBody)
	if err != nil {
		return nil, fmt.Errorf("encode widget html: %w", err)
	}
	body["html"] = encodedHTML
	encodedBody, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode widget body: %w", err)
	}
	w["body"] = encodedBody
	return json.Marshal(w)
}

// EmailContentWriter is the narrow slice of *Client that ApplyEmailContent needs.
//
// The parameter is an interface rather than *Client for one reason: this function has two
// callers in different layers — the HubSpot dispatch adapter and the email wizard service —
// and the wizard's tests must be able to drive it without a live portal. A concrete *Client
// would force every one of those tests through the HTTP transport, which is exactly the
// coupling that made the dispatch path's own copy untestable.
type EmailContentWriter interface {
	PatchEmailSettings(ctx context.Context, id string, settings EmailSettings) (*Email, error)
	GetEmailHTMLWidgets(ctx context.Context, id string) ([]EmailHTMLBlock, error)
	SetEmailHTMLWidgets(ctx context.Context, id string, widgets map[string]string) (*Email, error)
}

// ApplyEmailContent writes generated copy onto a cloned draft: the subject via
// PatchEmailSettings, the body into the draft's FIRST rich-text block.
//
// It lives HERE, next to the three calls it makes, rather than in the dispatch adapter where it
// began: the email wizard writes copy onto a draft by the same contract, and internal/dispatch
// cannot be imported from internal/service (dispatch's own tests import service, so the edge
// would close a cycle). One implementation in the package that owns the API calls is what keeps
// the two paths from drifting into two different answers to "which block is the body".
//
// BEST-EFFORT, like tagEmailLinks and for the same reason: by the time this runs the email is
// cloned and pointed at the right audience, so it is already a working campaign. A failure here
// leaves a draft carrying the TEMPLATE's copy — which is what every campaign had before
// LFXV2-2775 — so turning it into a dispatch failure would trade a recoverable cosmetic gap for
// a failed send and an orphaned draft. Every failure is logged and swallowed.
//
// FIRST LAYOUT-PLACED BLOCK, in the layout's reading order — the block at the top of the email.
// (A draft with no layout has no such block; see the classic-template paragraph below.) It used to be
// "the only block, or nothing": templates carry several rich-text widgets (an intro, keynote
// copy, a footer note) and the API exposes no marker saying which is "the" body, so writing
// nothing looked like the safe answer to that ambiguity. It was not. Every real template in the
// portal has nine or so blocks, so the guard fired on all of them and the generated copy — the
// copy an operator reviewed in the UI and pressed Stage on — reached the draft for no template
// at all, with only an info log to say why.
//
// The first block is not a heuristic guess at which block "means" body; it is a stated contract
// the operator can see. The generated copy is a lede written against the brief, the top of the
// email is where a lede goes, and the other blocks — programme details, sponsor tiers, the
// unsubscribe footer — are template furniture that the copy was never meant to replace. Picking
// "the longest" or "the one that looks like prose" WOULD be a guess, and would move between
// templates; the top block is the same block every time.
//
// That contract rests entirely on the position being the LAYOUT's. GetEmailHTMLWidgets orders
// layout-placed blocks by the drag-and-drop tree and appends everything else in sorted key
// order, so on a CLASSIC template — no flexAreas at all — blocks[0] is merely whichever opaque
// module id sorts first, and is as likely the unsubscribe footer as the lede. Writing there
// would overwrite template furniture with the operator's copy and log it as "the first block",
// which is why this requires blocks[0].Placed rather than trusting the index. Without a layout
// there is no top of the email to speak of, so the draft keeps its template body and the log
// says so — the same conservative answer as the no-rich-text-block case below it.
//
// Preview text is deliberately absent: Marketing Emails v3 exposes no preheader property (see
// EmailSettings), so an operator sets it in HubSpot. Accepting one here would report success
// while HubSpot silently ignored it.
func ApplyEmailContent(ctx context.Context, client EmailContentWriter, emailID, subject, bodyHTML string) {
	if subject = strings.TrimSpace(subject); subject != "" {
		if _, err := client.PatchEmailSettings(ctx, emailID, EmailSettings{Subject: &subject}); err != nil {
			slog.WarnContext(ctx, "could not set the generated subject on the email draft; it keeps the template's subject",
				"email_id", emailID, "error", err)
		}
	}

	if bodyHTML = strings.TrimSpace(bodyHTML); bodyHTML == "" {
		return
	}

	blocks, err := client.GetEmailHTMLWidgets(ctx, emailID)
	if err != nil {
		slog.WarnContext(ctx, "could not read the email draft to set its body; it keeps the template's body",
			"email_id", emailID, "error", err)
		return
	}
	if len(blocks) == 0 {
		// An image-only or module-only template. Not an error: there is no rich-text block to
		// write into, and inventing one would put copy somewhere the layout never placed.
		slog.InfoContext(ctx, "email draft has no rich-text block to write the generated body into; it keeps the template's content",
			"email_id", emailID)
		return
	}

	target := blocks[0]
	if !target.Placed {
		// Sorted key order, not reading order: see the contract note above. Info, not Warn —
		// a classic template is a legitimate choice by whoever built it, not a failure.
		slog.InfoContext(ctx, "email draft has no layout-placed rich-text block, so there is no first block to write the generated body into; it keeps the template's content",
			"email_id", emailID, "block_count", len(blocks))
		return
	}
	if _, perr := client.SetEmailHTMLWidgets(ctx, emailID, map[string]string{target.Key: bodyHTML}); perr != nil {
		slog.WarnContext(ctx, "could not set the generated body on the email draft; it keeps the template's body",
			"email_id", emailID, "widget", target.Key, "error", perr)
		return
	}
	slog.InfoContext(ctx, "wrote the generated body into the email draft's first rich-text block",
		"email_id", emailID, "widget", target.Key, "block_count", len(blocks))
}
