// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package hubspot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// decodeBody reads a request JSON body into a map.
func decodeBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	return m
}

func strptr(s string) *string { return &s }

func TestSearchEmails_FiltersAndBuildsAppURL(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/marketing/v3/emails") {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"results":[
			{"id":"1","name":"KubeCon Invite","subject":"Join us"},
			{"id":"2","name":"Newsletter","subject":"Monthly"}
		]}`)
	})
	got, err := c.SearchEmails(context.Background(), "kubecon")
	if err != nil {
		t.Fatalf("SearchEmails: %v", err)
	}
	if len(got) != 1 || got[0].ID != "1" {
		t.Fatalf("filter failed, got %+v", got)
	}
	if got[0].AppURL == "" || !strings.Contains(got[0].AppURL, "/edit/1/") {
		t.Errorf("AppURL not built: %q", got[0].AppURL)
	}
}

func TestSearchEmails_MatchesFieldsIndependently(t *testing.T) {
	// A query must match within name OR subject, not across their concatenation:
	// name "Sale" + subject "Invite" must NOT match "e i" (which spans the boundary).
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"results":[{"id":"1","name":"Sale","subject":"Invite"}]}`)
	})
	got, err := c.SearchEmails(context.Background(), "e i")
	if err != nil {
		t.Fatalf("SearchEmails: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("a boundary-spanning query must not match, got %+v", got)
	}
	// A query fully inside the subject still matches.
	got, err = c.SearchEmails(context.Background(), "invit")
	if err != nil {
		t.Fatalf("SearchEmails: %v", err)
	}
	if len(got) != 1 {
		t.Errorf("a query within subject must match, got %+v", got)
	}
}

func TestClone_Post2xxUnconfirmedIsRecognizedByHelper(t *testing.T) {
	// A mutating 2xx with no id / undecodable body is labeled UNCONFIRMED in the text
	// AND must make IsUnconfirmed(err) true, so a caller using the helper alone won't
	// blind-retry into a duplicate clone.
	cNoID, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"name":"clone but no id"}`)
	})
	_, err := cNoID.CloneEmail(context.Background(), "src", "copy")
	if !IsUnconfirmed(err) {
		t.Errorf("a 2xx-no-id clone must be IsUnconfirmed, got %T: %v", err, err)
	}
	cBad, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{not json`)
	})
	_, err = cBad.CloneEmail(context.Background(), "src", "copy")
	if !IsUnconfirmed(err) {
		t.Errorf("an undecodable 2xx clone must be IsUnconfirmed, got %T: %v", err, err)
	}
}

func TestSearchEmails_FollowsCursorPagination(t *testing.T) {
	// Page 1 returns paging.next.after; page 2 omits it. The walker must forward the
	// cursor, aggregate both pages, and terminate — a match on page 2 must not be lost.
	var afters []string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		after := r.URL.Query().Get("after")
		afters = append(afters, after)
		if after == "" {
			// "A" is the more recently updated, so it must sort first after aggregation.
			_, _ = io.WriteString(w, `{"results":[{"id":"1","name":"KubeCon A","subject":"x","updatedAt":"2026-01-02T00:00:00Z"}],"paging":{"next":{"after":"CURSOR2"}}}`)
			return
		}
		_, _ = io.WriteString(w, `{"results":[{"id":"2","name":"KubeCon B","subject":"y","updatedAt":"2026-01-01T00:00:00Z"}]}`)
	})
	got, err := c.SearchEmails(context.Background(), "kubecon")
	if err != nil {
		t.Fatalf("SearchEmails: %v", err)
	}
	if len(got) != 2 || got[0].ID != "1" || got[1].ID != "2" {
		t.Fatalf("both pages must aggregate (most-recent A first), got %+v", got)
	}
	if len(afters) != 2 || afters[0] != "" || afters[1] != "CURSOR2" {
		t.Errorf("cursor not forwarded across pages: %v", afters)
	}
}

// A filtered search was bounded only by maxListPages, so a query matching nothing walked every
// page in the portal -- 200 pages of round trips, well past any request deadline. The caller then
// saw `context deadline exceeded`, and the template picker reported a connection problem for what
// was really "no matches". Observed live against a portal with 100+ emails per page.
// The ROW bound, which the page bound hides on an honest provider: at limit=100 both fire on the
// same iteration, so only a provider returning MORE than 100 rows per page reaches the row bound
// first. Without this case, deleting maxFilteredScan entirely leaves the package green.
func TestSearchEmails_StopsOnTheRowBoundWhenPagesAreOversized(t *testing.T) {
	rowsPerPage := 300
	pages := 0
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		pages++
		rows := make([]string, 0, rowsPerPage)
		for i := 0; i < rowsPerPage; i++ {
			rows = append(rows, fmt.Sprintf(`{"id":"%d-%d","name":"unrelated","subject":"z","updatedAt":"2026-01-01T00:00:00Z"}`, pages, i))
		}
		_, _ = fmt.Fprintf(w, `{"results":[%s],"paging":{"next":{"after":"CUR%d"}}}`, strings.Join(rows, ","), pages)
	})

	// The bound is reached having matched NOTHING, which must be an error rather than an empty
	// result: `(empty, nil)` claims the portal authoritatively holds no such email, about one
	// that may sit on the next unread page. Asserting the error is what stops this test pinning
	// the false absence it used to.
	got, err := c.SearchEmails(context.Background(), "no-such-template")
	if !errors.Is(err, ErrSearchIncomplete) {
		t.Fatalf("SearchEmails err = %v, want ErrSearchIncomplete for a truncated walk with no matches", err)
	}
	if got != nil {
		t.Fatalf("a truncated walk must return no rows alongside its error, got %d", len(got))
	}
	// 2000 rows / 300 per page = 7 pages, well short of maxFilteredPages (20). If the page bound
	// were the only one, this would run to 20 pages and 6000 rows.
	wantPages := (maxFilteredScan + rowsPerPage - 1) / rowsPerPage
	if pages != wantPages {
		t.Errorf("walked %d pages; the row bound should stop it at %d", pages, wantPages)
	}
	if pages >= maxFilteredPages {
		t.Errorf("stopped on the page bound (%d), not the row bound", maxFilteredPages)
	}
}

func TestSearchEmails_StopsScanningAQueryThatMatchesNothing(t *testing.T) {
	pages := 0
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		pages++
		// Always another page, and never a match: the shape that used to run to maxListPages.
		// The cursor must ADVANCE each page -- the client refuses a repeated token, so a fixed
		// one would end the walk for the wrong reason and the test would pass vacuously.
		_, _ = fmt.Fprintf(w, `{"results":[{"id":"%d","name":"unrelated","subject":"z","updatedAt":"2026-01-01T00:00:00Z"}],"paging":{"next":{"after":"CUR%d"}}}`, pages, pages)
	})

	got, err := c.SearchEmails(context.Background(), "no-such-template")
	if !errors.Is(err, ErrSearchIncomplete) {
		t.Fatalf("SearchEmails err = %v, want ErrSearchIncomplete for a truncated walk with no matches", err)
	}
	if got != nil {
		t.Fatalf("a truncated walk must return no rows alongside its error, got %d", len(got))
	}
	// The bound is on rows SCANNED, not rows matched -- matched is zero here, which is exactly
	// the case that ran longest. This stub returns ONE row per page, the small-page shape the
	// page bound exists for, so the page bound is what must stop it.
	if pages > maxFilteredPages {
		t.Errorf("walked %d pages; must stop at maxFilteredPages (%d)", pages, maxFilteredPages)
	}
	if pages >= maxListPages {
		t.Errorf("walked to the page cap (%d) instead of the scan bound", maxListPages)
	}
}

func TestSearchEmails_SortsMostRecentlyUpdatedFirst(t *testing.T) {
	// Order is guaranteed CLIENT-SIDE regardless of server order. The request sends
	// `sort=-updatedAt` (a valid hint) and repeated `includedProperties` to restrict the
	// returned fields so full email content doesn't blow the response cap at limit=100.
	// mu guards the handoff: the handler runs on the server's goroutine and every
	// assertion below reads what it captured, so the two need a real synchronization
	// edge rather than the request/response round trip that merely looks like one.
	var mu sync.Mutex
	var gotSort string
	var gotProps []string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotSort = r.URL.Query().Get("sort")
		gotProps = r.URL.Query()["includedProperties"]
		mu.Unlock()
		// Intentionally returned oldest-first to prove the client re-orders.
		// `state` is on each row so the decode is pinned end to end: requesting the property
		// and mapping it are separate failures, and only asserting the decoded value catches
		// the second.
		_, _ = io.WriteString(w, `{"results":[`+
			`{"id":"1","name":"Old","subject":"x","state":"PUBLISHED","updatedAt":"2024-01-01T00:00:00Z"},`+
			`{"id":"2","name":"New","subject":"x","state":"DRAFT","updatedAt":"2026-06-01T00:00:00Z"},`+
			`{"id":"3","name":"Mid","subject":"x","state":"PUBLISHED","updatedAt":"2025-03-01T00:00:00Z"}`+
			`]}`)
	})
	got, err := c.SearchEmails(context.Background(), "")
	if err != nil {
		t.Fatalf("SearchEmails: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotSort != "-updatedAt" {
		t.Errorf("SearchEmails should send sort=-updatedAt, got %q", gotSort)
	}
	if len(gotProps) == 0 {
		t.Errorf("SearchEmails should restrict fields via includedProperties, got none")
	}
	// `state` is asserted BY NAME, not just "some properties were requested". The list
	// endpoint returns only the properties named here, so dropping `state` makes Email.State
	// decode to "" on every row — which is exactly the bug LFXV2-3197 shipped and had to fix.
	// A length check cannot catch that, and the service-level test cannot either: it injects
	// State through a mock dispatcher and never sees the wire request.
	if !slices.Contains(gotProps, "state") {
		t.Errorf("includedProperties = %v, want it to contain \"state\" — the picker surfaces the "+
			"lifecycle state, and a property not named here comes back empty", gotProps)
	}
	// `publishDate` on the same terms, and for the reason the last-sent listing exists:
	// `updatedAt` is when an email was last EDITED, so ranking on it made an ancient email
	// touched last week read as the most recent send. Naming it here is what puts the send
	// date on the LIST rows, where it can influence which rows are selected at all rather
	// than only the handful already chosen.
	if !slices.Contains(gotProps, "publishDate") {
		t.Errorf("includedProperties = %v, want it to contain \"publishDate\" -- the last-sent "+
			"listing ranks by when an email went out, which is not when it was edited", gotProps)
	}
	if len(got) != 3 || got[0].ID != "2" || got[1].ID != "3" || got[2].ID != "1" {
		t.Errorf("results must be most-recently-updated first (2,3,1), got %v", []string{got[0].ID, got[1].ID, got[2].ID})
	}
	// The DECODE, not just the request. got[0] is id 2 after re-ordering, whose state is DRAFT
	// — the value a picker uses to warn before cloning an unfinished template.
	if got[0].State != "DRAFT" {
		t.Errorf("State = %q, want DRAFT — a requested property that does not map onto the struct "+
			"is the same empty string as one that was never requested", got[0].State)
	}
}

func TestSearchEmails_MalformedBodyErrors(t *testing.T) {
	// A 2xx `{}`/`null` (Results==nil, no paging) must be a decode error, not a clean
	// empty success that hides a broken response. (An empty portal returns
	// `{"results":[]}`, which is non-nil and returns 0 results without error.)
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{}`)
	})
	if _, err := c.SearchEmails(context.Background(), ""); err == nil {
		t.Error("a 2xx body with no results array must error, not return empty success")
	}
	cEmpty, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"results":[]}`)
	})
	if got, err := cEmpty.SearchEmails(context.Background(), ""); err != nil || len(got) != 0 {
		t.Errorf("a genuinely empty portal must return (0, nil), got (%d, %v)", len(got), err)
	}
}

func TestSortEmailsByUpdatedDesc_IDTiebreak(t *testing.T) {
	// Equal (or missing) timestamps fall back to a deterministic id ordering.
	emails := []Email{
		{ID: "a", UpdatedAt: "2026-01-01T00:00:00Z"},
		{ID: "c", UpdatedAt: "2026-01-01T00:00:00Z"},
		{ID: "b", UpdatedAt: "2026-01-01T00:00:00Z"},
	}
	sortEmailsByUpdatedDesc(emails)
	if emails[0].ID != "c" || emails[1].ID != "b" || emails[2].ID != "a" {
		t.Errorf("equal timestamps must tiebreak by id desc (c,b,a), got %s,%s,%s", emails[0].ID, emails[1].ID, emails[2].ID)
	}
}

func TestSearchEmails_SortsByParsedInstantNotLexical(t *testing.T) {
	// A lexical sort of RFC3339 strings is WRONG: `2026-01-01T00:30:00+01:00`
	// (= 2025-12-31T23:30:00Z, OLDER) sorts lexically AFTER `2026-01-01T00:00:00Z`.
	// Parsing to instants puts the truly-newer Z email first.
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		// "newest" carries SUBSECOND precision (HubSpot's millisecond format) — it must
		// still parse (RFC3339Nano) and sort first, not fall to the zero-time bucket.
		_, _ = io.WriteString(w, `{"results":[`+
			`{"id":"older","name":"A","subject":"x","updatedAt":"2026-01-01T00:30:00+01:00"},`+
			`{"id":"newest","name":"A","subject":"x","updatedAt":"2026-06-01T12:00:00.123Z"},`+
			`{"id":"newer","name":"A","subject":"x","updatedAt":"2026-01-01T00:00:00Z"}`+
			`]}`)
	})
	got, err := c.SearchEmails(context.Background(), "")
	if err != nil {
		t.Fatalf("SearchEmails: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 results, got %d: %+v", len(got), got)
	}
	ids := []string{got[0].ID, got[1].ID, got[2].ID}
	if ids[0] != "newest" || ids[1] != "newer" || ids[2] != "older" {
		t.Errorf("must sort by parsed instant incl. subsecond (newest,newer,older), got %v", ids)
	}
}

func TestSearchEmails_ForwardsCursorVerbatim(t *testing.T) {
	// `paging.next.after` is an OPAQUE token in the JSON body — NOT percent-encoded.
	// The client must forward it VERBATIM: url.Values.Encode applies exactly one round
	// of wire-encoding, and net/http on the receiving side decodes it once, so the
	// `after` the server observes on page 2 equals the RAW token it sent on page 1 —
	// for every character class, including those that require encoding on the wire
	// (`=`, `+`, `/`, and a literal `%`). Pre-decoding would corrupt these.
	for _, tc := range []struct {
		name  string
		token string
	}{
		{"plain-base64", "MjA="},
		{"has-plus-and-slash", "A+B/C="},
		{"has-literal-percent", "MjA%3D"}, // a raw token that literally contains "%3D"
		{"has-space-and-amp", "a b&c=d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var afters []string
			c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				after := r.URL.Query().Get("after") // net/http has already wire-decoded this
				afters = append(afters, after)
				if after == "" {
					// The token is embedded in a JSON string; escape only what JSON needs.
					jsonTok, _ := json.Marshal(tc.token)
					_, _ = io.WriteString(w, `{"results":[{"id":"1","name":"A","subject":"x"}],"paging":{"next":{"after":`+string(jsonTok)+`}}}`)
					return
				}
				_, _ = io.WriteString(w, `{"results":[{"id":"2","name":"B","subject":"y"}]}`)
			})
			if _, err := c.SearchEmails(context.Background(), ""); err != nil {
				t.Fatalf("SearchEmails: %v", err)
			}
			if len(afters) != 2 || afters[1] != tc.token {
				t.Errorf("page-2 after must equal the raw server token %q, got %q (afters=%v)", tc.token, afters[len(afters)-1], afters)
			}
		})
	}
}

func TestSearchEmails_StuckCursorErrors(t *testing.T) {
	// A server that echoes the same `after` token must not loop forever duplicating
	// the page — the walker errors on a non-advancing cursor.
	var calls int
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = io.WriteString(w, `{"results":[{"id":"1","name":"A","subject":"x"}],"paging":{"next":{"after":"SAME"}}}`)
	})
	if _, err := c.SearchEmails(context.Background(), ""); err == nil {
		t.Fatal("a non-advancing cursor must error, not loop to the page cap")
	}
	if calls > 3 {
		t.Errorf("expected the stuck-cursor guard to stop after 2 calls, got %d", calls)
	}
}

func TestGetEmail_2xxNoIDIsPlainErrorNotUnconfirmed(t *testing.T) {
	// GetEmail is an idempotent GET, so a malformed 2xx is a plain error, NOT
	// UNCONFIRMED (a read can't leave a mutation in doubt) — so it's safely retryable.
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"name":"no id here"}`)
	})
	_, err := c.GetEmail(context.Background(), "42")
	if err == nil || !strings.Contains(err.Error(), "malformed response") {
		t.Errorf("a 2xx with no id must be a malformed-response error, got: %v", err)
	}
	if IsUnconfirmed(err) {
		t.Error("a read (GetEmail) must NOT be UNCONFIRMED — it can't leave a mutation in doubt")
	}
}

// GetEmailType reads ONLY the derived `type` of one email. The pre-check that uses it decides
// whether an A/B test can be built, so what matters is that a type comes back verbatim, that an
// absent one is "" rather than an error (the caller fails open), and that it is a plain read.
func TestGetEmailType_ReturnsTheDerivedType(t *testing.T) {
	var gotMethod, gotPath string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_, _ = io.WriteString(w, `{"id":"555","name":"Template","type":"LOCALTIME_EMAIL"}`)
	})
	got, err := c.GetEmailType(context.Background(), " 555 ")
	if err != nil {
		t.Fatalf("GetEmailType: %v", err)
	}
	if got != EmailTypeLocalTime {
		t.Errorf("type = %q, want %q", got, EmailTypeLocalTime)
	}
	if gotMethod != http.MethodGet || gotPath != "/marketing/v3/emails/555" {
		t.Errorf("request = %s %s, want GET /marketing/v3/emails/555 (id trimmed, no /draft suffix)", gotMethod, gotPath)
	}
}

func TestGetEmailType_AbsentTypeIsEmptyNotAnError(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":"555","name":"Template"}`)
	})
	got, err := c.GetEmailType(context.Background(), "555")
	if err != nil {
		t.Fatalf("a response with no type must not be an error, got: %v", err)
	}
	if got != "" {
		t.Errorf("type = %q, want empty when HubSpot reports none", got)
	}
}

func TestGetEmailType_2xxNoIDIsPlainErrorNotUnconfirmed(t *testing.T) {
	// A 200 that is not an email (no id) must not be read as "a regular email": that would let the
	// pre-check pass on a response it never understood.
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"type":"BATCH_EMAIL"}`)
	})
	_, err := c.GetEmailType(context.Background(), "555")
	if err == nil || !strings.Contains(err.Error(), "malformed response") {
		t.Errorf("a 2xx with no id must be a malformed-response error, got: %v", err)
	}
	if IsUnconfirmed(err) {
		t.Error("a read (GetEmailType) must NOT be UNCONFIRMED -- it cannot leave a mutation in doubt")
	}
}

func TestGetEmailType_UndecodableBodyErrors(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `not json`)
	})
	if _, err := c.GetEmailType(context.Background(), "555"); err == nil {
		t.Error("an undecodable body must be an error")
	}
}

func TestGetEmailType_RejectsEmptyID(t *testing.T) {
	c, _ := newTestClient(t, func(http.ResponseWriter, *http.Request) {
		t.Fatal("must not make a request with an empty id")
	})
	if _, err := c.GetEmailType(context.Background(), "   "); err == nil {
		t.Error("expected an error for an empty id")
	}
}

func TestCloneEmail_SendsIDAndCloneName(t *testing.T) {
	var body map[string]any
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/marketing/v3/emails/clone" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		body = decodeBody(t, r)
		_, _ = io.WriteString(w, `{"id":"999","name":"KubeCon Invite (clone)","state":"DRAFT"}`)
	})
	e, err := c.CloneEmail(context.Background(), "123", "KubeCon Invite")
	if err != nil {
		t.Fatalf("CloneEmail: %v", err)
	}
	if e.ID != "999" {
		t.Errorf("clone id = %q, want 999", e.ID)
	}
	if body["id"] != "123" || body["cloneName"] != "KubeCon Invite" {
		t.Errorf("clone body = %v", body)
	}
	// language is omitted so HubSpot preserves the source draft's locale.
	if _, ok := body["language"]; ok {
		t.Errorf("clone body must omit language (preserve source locale), got %v", body["language"])
	}
}

func TestCloneEmail_2xxNoIDIsUnconfirmed(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"name":"draft with no id"}`)
	})
	_, err := c.CloneEmail(context.Background(), "123", "X")
	if err == nil || !strings.Contains(err.Error(), "UNCONFIRMED") {
		t.Errorf("a clone 2xx with no id must be UNCONFIRMED (a draft may exist), got: %v", err)
	}
}

func TestCloneEmail_Mutating429IsNotRetried(t *testing.T) {
	var calls int
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusTooManyRequests)
	})
	_, err := c.CloneEmail(context.Background(), "123", "X")
	if err == nil {
		t.Fatal("expected an error on clone 429")
	}
	if calls != 1 {
		t.Errorf("a mutating clone 429 must NOT be retried, got %d calls", calls)
	}
}

func TestCreateABTestVariant_SendsContentIDAndVariationName(t *testing.T) {
	var body map[string]any
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/marketing/v3/emails/ab-test/create-variation" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		body = decodeBody(t, r)
		_, _ = io.WriteString(w, `{"id":"888","name":"KubeCon Invite - Variant B","state":"DRAFT_AB_VARIANT"}`)
	})
	e, err := c.CreateABTestVariant(context.Background(), "999", "KubeCon Invite - Variant B")
	if err != nil {
		t.Fatalf("CreateABTestVariant: %v", err)
	}
	if e.ID != "888" {
		t.Errorf("variant id = %q, want 888", e.ID)
	}
	if body["contentId"] != "999" || body["variationName"] != "KubeCon Invite - Variant B" {
		t.Errorf("create-variation body = %v", body)
	}
}

func TestCreateABTestVariant_2xxNoIDIsUnconfirmed(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"name":"variant with no id"}`)
	})
	_, err := c.CreateABTestVariant(context.Background(), "999", "X")
	if err == nil || !strings.Contains(err.Error(), "UNCONFIRMED") {
		t.Errorf("a create-variation 2xx with no id must be UNCONFIRMED (a variant may have been created), got: %v", err)
	}
}

func TestCreateABTestVariant_Mutating429IsNotRetried(t *testing.T) {
	var calls int
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusTooManyRequests)
	})
	_, err := c.CreateABTestVariant(context.Background(), "999", "X")
	if err == nil {
		t.Fatal("expected an error on create-variation 429")
	}
	if calls != 1 {
		t.Errorf("a mutating create-variation 429 must NOT be retried, got %d calls", calls)
	}
}

func TestCreateABTestVariant_RejectsEmptyIDs(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Fatal("must not make a request with an empty parent id or variation name")
	})
	if _, err := c.CreateABTestVariant(context.Background(), "  ", "X"); err == nil {
		t.Error("expected an error for empty parent id")
	}
	if _, err := c.CreateABTestVariant(context.Background(), "999", "  "); err == nil {
		t.Error("expected an error for empty variation name")
	}
}

func TestPatchEmailSettings_OnlySetsProvidedFields(t *testing.T) {
	var body map[string]any
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch {
			t.Errorf("want PATCH, got %s", r.Method)
		}
		body = decodeBody(t, r)
		_, _ = io.WriteString(w, `{"id":"999"}`)
	})
	_, err := c.PatchEmailSettings(context.Background(), "999", EmailSettings{
		Subject: strptr("New subject"),
	})
	if err != nil {
		t.Fatalf("PatchEmailSettings: %v", err)
	}
	if body["subject"] != "New subject" {
		t.Errorf("patch body = %v", body)
	}
	if _, ok := body["from"]; ok {
		t.Errorf("from must be omitted when no from-name/email set: %v", body)
	}
}

func TestPatchEmailSettings_FromUsesV3FieldNames(t *testing.T) {
	// The v3 `from` object uses fromName + replyTo, NOT name/email (which HubSpot
	// silently ignores). Verified against HubSpot's PublicEmailFromDetails schema.
	var body map[string]any
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		body = decodeBody(t, r)
		_, _ = io.WriteString(w, `{"id":"999"}`)
	})
	if _, err := c.PatchEmailSettings(context.Background(), "999", EmailSettings{
		FromName:  strptr("CNCF Events"),
		FromEmail: strptr("events@cncf.io"),
	}); err != nil {
		t.Fatalf("PatchEmailSettings: %v", err)
	}
	from, ok := body["from"].(map[string]any)
	if !ok {
		t.Fatalf("from object missing: %v", body)
	}
	if from["fromName"] != "CNCF Events" || from["replyTo"] != "events@cncf.io" {
		t.Errorf("from must use fromName/replyTo, got %v", from)
	}
	if _, bad := from["name"]; bad {
		t.Errorf("from must NOT use the ignored `name` field: %v", from)
	}
	if _, bad := from["email"]; bad {
		t.Errorf("from must NOT use the ignored `email` field: %v", from)
	}
}

func TestPatchEmailSettings_EmptyIsRejected(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("no request expected when nothing to set")
		_, _ = io.WriteString(w, `{}`)
	})
	if _, err := c.PatchEmailSettings(context.Background(), "1", EmailSettings{}); err == nil {
		t.Error("PatchEmailSettings with nothing to set should error before any request")
	}
}

func TestPatchEmail_NullBodyIsUnconfirmed(t *testing.T) {
	// A 2xx JSON `null` body decodes into the Email struct WITHOUT error (zero-valued),
	// so the id-fallback would otherwise report a phantom success. A PATCH is mutating,
	// so a null/empty body must be UNCONFIRMED (the update may have applied).
	sub := strptr("New subject")
	for _, body := range []string{`null`, ` null `, ``} {
		c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, body)
		})
		_, err := c.PatchEmailSettings(context.Background(), "999", EmailSettings{Subject: sub})
		if err == nil || !IsUnconfirmed(err) {
			t.Errorf("a %q PATCH body must be UNCONFIRMED, got %v", body, err)
		}
	}
}

// Recipients are set ONLY via contactIlsLists (legacy contactLists was removed by
// HubSpot's ILS migration after 2024-10-31), and the PATCH targets the /draft route.
func TestSetSendList_ILSOnlyOnDraftRoute(t *testing.T) {
	var body map[string]any
	var gotPath string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		body = decodeBody(t, r)
		_, _ = io.WriteString(w, `{"id":"999"}`)
	})
	_, err := c.SetSendList(context.Background(), "999", []string{"26991"}, []string{"111", " 222 ", ""})
	if err != nil {
		t.Fatalf("SetSendList: %v", err)
	}
	if gotPath != "/marketing/v3/emails/999/draft" {
		t.Errorf("SetSendList must PATCH the draft route, got %q", gotPath)
	}
	to, _ := body["to"].(map[string]any)
	if to == nil {
		t.Fatalf("no `to` in body: %v", body)
	}
	// The removed legacy field must never be emitted.
	if _, hasLegacy := to["contactLists"]; hasLegacy {
		t.Error("SetSendList must NOT emit the removed legacy contactLists field")
	}
	ils, _ := to["contactIlsLists"].(map[string]any)
	if ils == nil {
		t.Fatalf("contactIlsLists missing: %v", to)
	}
	inc, _ := ils["include"].([]any)
	if len(inc) != 1 || inc[0] != "26991" {
		t.Errorf("ils include = %v, want [26991]", inc)
	}
	exc, _ := ils["exclude"].([]any)
	if len(exc) != 2 { // "111","222" — empty dropped
		t.Errorf("suppressions = %v, want 2 (empty trimmed)", exc)
	}
	// contactIds must be cleared so no stale clone-source recipients remain.
	if _, ok := to["contactIds"]; !ok {
		t.Error("contactIds must be cleared in the complete `to` object")
	}
}

func TestSetSendList_TrimsILSSendListID(t *testing.T) {
	// A whitespace-padded ILS send-list id must be trimmed — a padded id sent raw
	// could be rejected by HubSpot, leaving the email with no recipients.
	var body map[string]any
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		body = decodeBody(t, r)
		_, _ = io.WriteString(w, `{"id":"999"}`)
	})
	if _, err := c.SetSendList(context.Background(), "999", []string{"  ils-123  "}, nil); err != nil {
		t.Fatalf("SetSendList: %v", err)
	}
	ils := body["to"].(map[string]any)["contactIlsLists"].(map[string]any)
	inc, _ := ils["include"].([]any)
	if len(inc) != 1 || inc[0] != "ils-123" {
		t.Errorf("ILS include must be the trimmed id, got %v", inc)
	}
}

func TestSetSendList_RejectsEmptyIDs(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("no request expected on invalid input")
	})
	if _, err := c.SetSendList(context.Background(), "", []string{"1"}, nil); err == nil {
		t.Error("empty email id should be rejected")
	}
	if _, err := c.SetSendList(context.Background(), "1", []string{"  "}, nil); err == nil {
		t.Error("empty/whitespace ILS send-list id should be rejected")
	}
	if _, err := c.SetSendList(context.Background(), "1", nil, nil); err == nil {
		t.Error("no ILS send-list id at all should be rejected")
	}
}

func TestSetSendList_RejectsSendListInSuppression(t *testing.T) {
	// HubSpot applies contactIlsLists exclusions AFTER inclusions, so a send-list id
	// that also appears in the suppression set would fully exclude the audience while
	// the PATCH still returns 2xx. SetSendList must reject this BEFORE the mutating
	// request — and the compare runs against the trimmed/cleaned ids, so a
	// whitespace-padded duplicate is caught too.
	for _, tc := range []struct {
		name        string
		ils         []string
		suppression []string
	}{
		{"exact-duplicate", []string{"26991"}, []string{"111", "26991"}},
		{"padded-duplicate", []string{"26991"}, []string{" 26991 "}},
		// With several send lists EVERY one is checked, not just the first: a later include
		// in the suppression set would silently drop that whole list from the send.
		{"multi-include-later-duplicate", []string{"26991", "26992", "26993"}, []string{"111", " 26993 "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hit int32
			c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				atomic.AddInt32(&hit, 1) // must NOT be reached — this is a pre-send guard
				_, _ = io.WriteString(w, `{"id":"999"}`)
			})
			_, err := c.SetSendList(context.Background(), "999", tc.ils, tc.suppression)
			if err == nil {
				t.Fatal("a send-list id present in the suppression set must be rejected")
			}
			if !strings.Contains(err.Error(), "suppression") {
				t.Errorf("error should explain the suppression conflict, got: %v", err)
			}
			if atomic.LoadInt32(&hit) != 0 {
				t.Error("SetSendList must reject before sending the PATCH (no request expected)")
			}
		})
	}
}

// Several existing lists can be sent to directly: HubSpot's contactIlsLists.include is an array
// and the send goes to their union. Every id is trimmed, blanks and duplicates are dropped, and
// order is kept, so the PATCH names exactly the lists the audience records.
func TestSetSendList_MultiInclude(t *testing.T) {
	// The handler runs on the server's goroutine: hand the body to the test goroutine over a
	// channel, and report a decode failure with t.Errorf (FailNow must run on the test goroutine).
	bodies := make(chan map[string]any, 1)
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		var got map[string]any
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		bodies <- got
		_, _ = io.WriteString(w, `{"id":"999"}`)
	})
	if _, err := c.SetSendList(context.Background(), "999",
		[]string{" 101 ", "102", "", "101", "103"}, []string{"900"}); err != nil {
		t.Fatalf("SetSendList: %v", err)
	}
	body := <-bodies
	ils := body["to"].(map[string]any)["contactIlsLists"].(map[string]any)
	inc, _ := ils["include"].([]any)
	want := []any{"101", "102", "103"}
	if len(inc) != len(want) {
		t.Fatalf("ils include = %v, want %v", inc, want)
	}
	for i := range want {
		if inc[i] != want[i] {
			t.Errorf("ils include[%d] = %v, want %v (full: %v)", i, inc[i], want[i], inc)
		}
	}
	exc, _ := ils["exclude"].([]any)
	if len(exc) != 1 || exc[0] != "900" {
		t.Errorf("ils exclude = %v, want [900]", exc)
	}
}

func TestSetSendList_TrimsEmailID(t *testing.T) {
	// A whitespace-padded email id must be trimmed before it reaches the draft URL —
	// a padded id sent raw yields "/emails/%20999%20/draft", a 404 that silently
	// fails the send-list staging.
	var gotPath string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = io.WriteString(w, `{"id":"999"}`)
	})
	if _, err := c.SetSendList(context.Background(), "  999  ", []string{"ils-123"}, nil); err != nil {
		t.Fatalf("SetSendList: %v", err)
	}
	if gotPath != "/marketing/v3/emails/999/draft" {
		t.Errorf("padded email id must be trimmed in the draft path, got %q", gotPath)
	}
}

func TestSearchEmails_TrimsQuery(t *testing.T) {
	// A padded query must still match — " kubecon " should find "KubeCon Invite".
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"results":[{"id":"1","name":"KubeCon Invite","subject":"x"}]}`)
	})
	got, err := c.SearchEmails(context.Background(), "  kubecon  ")
	if err != nil {
		t.Fatalf("SearchEmails: %v", err)
	}
	if len(got) != 1 || got[0].ID != "1" {
		t.Errorf("padded query must match, got %+v", got)
	}
}

func TestCloneEmail_RejectsEmptyName(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("no request expected on invalid input")
	})
	if _, err := c.CloneEmail(context.Background(), "123", "   "); err == nil {
		t.Error("a whitespace-only clone name must be rejected")
	}
}

func TestCloneEmail_TrimsSourceID(t *testing.T) {
	// A whitespace-padded source id must be trimmed before it is posted in the clone
	// body — a padded id could be rejected by HubSpot, causing a silent clone failure.
	var body map[string]any
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		body = decodeBody(t, r)
		_, _ = io.WriteString(w, `{"id":"clone-1"}`)
	})
	if _, err := c.CloneEmail(context.Background(), "  src-42  ", "My Clone"); err != nil {
		t.Fatalf("CloneEmail: %v", err)
	}
	if body["id"] != "src-42" {
		t.Errorf("clone body id must be the trimmed source id, got %v", body["id"])
	}
}

// emailPageServer serves `pages` pages of `perPage` rows each, cursor-paginated. Row i gets
// updatedAt strictly increasing with i, so the server emits OLDEST first — the opposite of the
// requested sort, i.e. a server that IGNORES `sort=-updatedAt`.
//
// What that proves has changed, and the earlier comment here still described the abandoned
// design. It said the client does not trust server order and that any bound assuming page order
// is newest-first must FAIL against this server. The bound now deliberately depends on that
// order for SELECTION — under a cap the alternative is reading every page, and the two cannot
// both hold — so this server is expected to pass. What it still proves is the part the client
// does own: the rows it fetched come back correctly ordered among themselves, whatever order
// they arrived in.
//
// The timestamp must be strictly monotonic in i for that to hold, hence the minute/second
// split rather than a bare `i%60`: a second field that WRAPS makes id 959 (":59") newer
// than id 1499 (":59" of a later minute only if the minute advances), and the ordering the
// test asserts would then be an artefact of the generator rather than of the cap.
func emailPageServer(t *testing.T, pages, perPage int, name string) (*Client, *atomic.Int64) {
	t.Helper()
	// Atomic, not a plain int: httptest serves each request on its own goroutine, so a handler
	// counter is unsynchronized by construction even where -- as here -- the client's walk is
	// sequential and no two invocations actually overlap.
	var requested atomic.Int64
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		page := 0
		if a := r.URL.Query().Get("after"); a != "" {
			if _, err := fmt.Sscanf(a, "P%d", &page); err != nil {
				t.Errorf("unexpected cursor %q", a)
			}
		}
		requested.Add(1)
		var b strings.Builder
		b.WriteString(`{"results":[`)
		for i := range perPage {
			if i > 0 {
				b.WriteString(",")
			}
			n := page*perPage + i
			fmt.Fprintf(&b, `{"id":"%d","name":"%s %d","subject":"s","updatedAt":"2026-01-01T%02d:%02d:%02dZ"}`,
				n, name, n, n/3600, (n/60)%60, n%60)
		}
		b.WriteString(`]`)
		if page+1 < pages {
			fmt.Fprintf(&b, `,"paging":{"next":{"after":"P%d"}}`, page+1)
		}
		b.WriteString(`}`)
		_, _ = io.WriteString(w, b.String())
	})
	return c, &requested
}

func TestSearchEmails_UnfilteredIsCapped(t *testing.T) {
	// A portal far larger than the cap. An empty query matches every row, so without a
	// bound this walks the whole portal and returns all of it.
	perPage := 100
	pages := maxUnfilteredEmails / perPage * 4
	c, requested := emailPageServer(t, pages, perPage, "Email")

	got, err := c.SearchEmails(context.Background(), "")
	if err != nil {
		t.Fatalf("SearchEmails: %v", err)
	}
	if len(got) != maxUnfilteredEmails {
		t.Fatalf("unfiltered result must be capped at %d, got %d", maxUnfilteredEmails, len(got))
	}
	// The walk must also STOP -- a cap applied only to the returned slice would still
	// spend the whole deadline reading every page, which is the half of the finding that
	// actually causes the 503.
	if maxWalked := int64(maxUnfilteredEmails / perPage); requested.Load() > maxWalked+1 {
		t.Errorf("walk must stop once enough rows are collected: read %d pages, want <= %d", requested.Load(), maxWalked+1)
	}
}

func TestSearchEmails_UnfilteredCapSortsWhatItFetched(t *testing.T) {
	// What the bound promises, stated exactly: the walk takes the server's FIRST
	// maxUnfilteredEmails rows and returns them newest-first.
	//
	// It does NOT promise the newest rows in the portal. That would require reading every
	// page, which is the bound being removed. An earlier revision over-collected 3x the cap
	// and claimed the extra slack made the order the client's own; it did not -- slack only
	// re-sorts what was fetched, so with the server ignoring `sort=-updatedAt` the newest
	// rows sit past wherever the walk stops, at any multiple. That version's test hid this
	// by making the portal exactly the slack size, so the walk happened to see all of it.
	//
	// This server emits OLDEST first -- the sort hint ignored -- and the portal is larger
	// than the cap, so the rows fetched are genuinely not the newest ones. The assertion is
	// therefore about ORDERING WITHIN the fetched set, which is the part the client owns.
	perPage := 100
	c, _ := emailPageServer(t, maxUnfilteredEmails/perPage*4, perPage, "Email")

	got, err := c.SearchEmails(context.Background(), "")
	if err != nil {
		t.Fatalf("SearchEmails: %v", err)
	}
	if len(got) != maxUnfilteredEmails {
		t.Fatalf("want %d, got %d", maxUnfilteredEmails, len(got))
	}
	// updatedAt is strictly increasing in id, so newest-first means descending id over
	// exactly the prefix the walk read.
	for i := 1; i < len(got); i++ {
		prev, _ := strconv.Atoi(got[i-1].ID)
		cur, _ := strconv.Atoi(got[i].ID)
		if prev < cur {
			t.Fatalf("result must be newest-first: id %d precedes id %d", prev, cur)
		}
	}
	if got[0].ID != strconv.Itoa(maxUnfilteredEmails-1) {
		t.Errorf("the fetched prefix must be sorted as a whole: first is id %s, want %d", got[0].ID, maxUnfilteredEmails-1)
	}
}

func TestSearchEmails_UnfilteredCapTrimsAnOvershootingPage(t *testing.T) {
	// The trim below the exit guard is only reachable when a page carries `out` PAST the cap.
	// Every other test here uses perPage=100 against a cap of 500, an exact multiple, so `out`
	// lands on exactly 500, the guard fires on equality, and `len(out) > 500` is never true —
	// the trim is asserted by a comment no test backs.
	//
	// 150 per page overshoots: pages of 150 reach 600 on the fourth, so the trim runs. It
	// defends against a server that ignores `limit`, and it must trim AFTER sorting — trimming
	// first would drop the newest of what was fetched, which is the failure this pins.
	perPage := 150
	c, _ := emailPageServer(t, 10, perPage, "Email")

	got, err := c.SearchEmails(context.Background(), "")
	if err != nil {
		t.Fatalf("SearchEmails: %v", err)
	}
	if len(got) != maxUnfilteredEmails {
		t.Fatalf("an overshooting page must be trimmed to the cap: got %d, want %d", len(got), maxUnfilteredEmails)
	}
	// The server emits oldest-first, so the newest of the 600 fetched are ids 599..100.
	// Trimming before the sort would keep 0..499 instead.
	if got[0].ID != strconv.Itoa(perPage*4-1) {
		t.Errorf("the trim must keep the NEWEST of what was fetched: first is id %s, want %d", got[0].ID, perPage*4-1)
	}
}

func TestSearchEmails_FilteredWalkIsNotCappedWithinTheScanBound(t *testing.T) {
	// maxUnfilteredEmails must NOT apply to a filtered search. A caller that searches for a name
	// is looking one UP, and truncating at the UNFILTERED cap would answer "no such email" about
	// an email sitting on a later page.
	//
	// The filtered walk is not unbounded, though: it stops at maxFilteredScan rows or
	// maxFilteredPages pages, because an unbounded walk died on the request deadline and the
	// caller then saw a connection error rather than "no matches". This case stays comfortably
	// inside both, so what it pins is that the UNFILTERED cap does not cut it short.
	perPage := 100
	pages := maxUnfilteredEmails / perPage * 2
	target := pages*perPage - 1
	var requested atomic.Int64
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		page := 0
		if a := r.URL.Query().Get("after"); a != "" {
			if _, err := fmt.Sscanf(a, "P%d", &page); err != nil {
				t.Errorf("unexpected cursor %q", a)
			}
		}
		requested.Add(1)
		var b strings.Builder
		b.WriteString(`{"results":[`)
		for i := range perPage {
			if i > 0 {
				b.WriteString(",")
			}
			n := page*perPage + i
			// EVERY row matches the needle, so the filtered accumulator grows exactly as
			// fast as an unfiltered one would. A cap that keys on len(out) without
			// checking the needle therefore DOES fire here -- which is the point. With
			// only one matching row, `out` would stay far below the cap all walk and the
			// test would pass against a cap applied to filtered searches too.
			//
			// The row under test is the last one, so a cap that stops the walk early
			// drops it and the search reports an email that exists as absent.
			name := fmt.Sprintf("KubeCon Filler %d", n)
			if n == target {
				name = "KubeCon Invite"
			}
			fmt.Fprintf(&b, `{"id":"%d","name":"%s","subject":"s","updatedAt":"2026-01-01T00:00:00Z"}`, n, name)
		}
		b.WriteString(`]`)
		if page+1 < pages {
			fmt.Fprintf(&b, `,"paging":{"next":{"after":"P%d"}}`, page+1)
		}
		b.WriteString(`}`)
		_, _ = io.WriteString(w, b.String())
	})

	got, err := c.SearchEmails(context.Background(), "kubecon")
	if err != nil {
		t.Fatalf("SearchEmails: %v", err)
	}
	if len(got) != pages*perPage {
		t.Fatalf("a filtered walk must not be capped: got %d rows, want %d", len(got), pages*perPage)
	}
	if !slices.ContainsFunc(got, func(e Email) bool { return e.ID == strconv.Itoa(target) }) {
		t.Fatalf("the match on the last page must not be truncated away")
	}
	if requested.Load() != int64(pages) {
		t.Errorf("filtered walk must not stop at the UNFILTERED cap: read %d pages, want %d", requested.Load(), pages)
	}
}

// TestWidgetWithHTML_MalformedShapes drives widgetWithHTML off literal JSON documents, which is
// the only way to reach its decode branches: the dispatch fake builds well-formed drafts, so a
// null body or a non-object widget never arrives through that path.
//
// The null cases are not hypothetical shapes invented for coverage. `"body": null` decodes into a
// map WITHOUT error and leaves the map nil, so the len() guard passes (JSON `null` is four bytes)
// and the error check sees nothing -- and the write that follows panics. A panic is not an error:
// applyEmailContent's best-effort contract swallows failures, but a panic unwinds past it to the
// orchestrator's recover and fails the whole dispatch, orphaning the very draft that contract
// exists to protect. htmlBlocks filters null-bodied widgets out of SELECTION, but the read and the
// write are separate requests, so an operator editing the draft in between lands one on the write.
func TestWidgetWithHTML_MalformedShapes(t *testing.T) {
	for name, tc := range map[string]struct {
		raw     json.RawMessage
		wantErr bool
	}{
		"a null body must not panic":                {raw: json.RawMessage(`{"body":null}`)},
		"a null widget is refused, not panicked on": {raw: json.RawMessage(`null`), wantErr: true},
		"a non-object body is an error":             {raw: json.RawMessage(`{"body":"a string"}`), wantErr: true},
		"an absent widget is an error":              {raw: nil, wantErr: true},
		"an ordinary body is rewritten":             {raw: json.RawMessage(`{"body":{"html":"<p>old</p>"},"type":"rich_text"}`)},
	} {
		t.Run(name, func(t *testing.T) {
			// No recover(): a panic must FAIL this test loudly rather than be absorbed, since a
			// panic reaching production is the outcome under test.
			got, err := widgetWithHTML(tc.raw, "<p>new</p>")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want an error, got a value: %s", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			// Decode rather than substring-match: encoding/json HTML-escapes `<` to `\u003c` in
			// string values, so a raw-bytes search for the literal tag fails on output that is
			// entirely correct.
			var decoded struct {
				Body struct {
					HTML string `json:"html"`
				} `json:"body"`
			}
			if derr := json.Unmarshal(got, &decoded); derr != nil {
				t.Fatalf("result is not decodable: %v (%s)", derr, got)
			}
			if decoded.Body.HTML != "<p>new</p>" {
				t.Errorf("body.html = %q, want the new html", decoded.Body.HTML)
			}
			// Unmodelled scaffolding must survive byte-for-byte -- that is the whole reason this
			// re-serialises the decoded map rather than building a fresh object.
			if strings.Contains(string(tc.raw), "rich_text") && !strings.Contains(string(got), "rich_text") {
				t.Errorf("scaffolding outside body.html was dropped: %s", got)
			}
		})
	}
}

// TestHTMLBlocks_OrderingShapes covers the three layout shapes htmlBlocks has to be deterministic
// for, only one of which the dispatch fake produces.
//
// The classic-template case is the gap worth closing: a template with no flexAreas has no recorded
// reading order at all, so "the first block" falls back to sorted key order. The docstring promises
// determinism "for every template shape", and Go randomises map iteration -- so without a test, a
// refactor that dropped the sort would pass every existing test and pick a different block on each
// run, which is the hardest kind of bug to see in a draft.
//
// The phantom and duplicate cases are the damage a partial content write leaves behind: a layout
// naming a module id the widget map no longer carries, or naming one twice. Neither may put a
// phantom or a repeated block in the result.
func TestHTMLBlocks_OrderingShapes(t *testing.T) {
	rich := func(html string) json.RawMessage {
		return json.RawMessage(`{"body":{"html":` + mustJSON(html) + `}}`)
	}
	widgets := map[string]json.RawMessage{
		"m_c": rich("<p>c</p>"),
		"m_a": rich("<p>a</p>"),
		"m_b": rich("<p>b</p>"),
		"img": json.RawMessage(`{"body":{"src":"x.png"}}`), // not rich text
	}

	for name, tc := range map[string]struct {
		flex string
		want []string
	}{
		// No flexAreas at all -- a classic (non-drag-and-drop) template. Sorted key order.
		//
		// Revert check: deleting sort.Strings(rest) fails this case on most runs but not all --
		// Go's map iteration order is random, so it lands sorted by luck roughly one run in five.
		// That flakiness IS the defect (a different block would be written each dispatch), so the
		// case is worth keeping even though a single revert run can pass. Three keys keep the odds
		// of an accidental pass low; more would make the fixture noise rather than evidence.
		"classic template falls back to sorted keys": {
			flex: `{}`,
			want: []string{"m_a", "m_b", "m_c"},
		},
		// The layout is authoritative and deliberately NOT sorted: c before a.
		"the layout wins over key order": {
			flex: `{"main":{"sections":[{"columns":[{"widgets":["m_c","m_a"]}]}]}}`,
			want: []string{"m_c", "m_a", "m_b"}, // m_b unplaced, appended in key order
		},
		// A layout naming a missing id and naming one twice -- the shape a partial write leaves.
		"a phantom id and a duplicate are both dropped": {
			flex: `{"main":{"sections":[{"columns":[{"widgets":["m_b","gone","m_b"]}]}]}}`,
			want: []string{"m_b", "m_a", "m_c"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var ec emailContent
			raw := `{"content":{"widgets":` + mustMarshal(widgets) + `,"flexAreas":` + tc.flex + `}}`
			if err := json.Unmarshal([]byte(raw), &ec); err != nil {
				t.Fatalf("fixture: %v", err)
			}
			got := make([]string, 0, len(tc.want))
			for _, b := range ec.htmlBlocks() {
				got = append(got, b.Key)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("block order = %v, want %v", got, tc.want)
			}
		})
	}
}

func mustJSON(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func mustMarshal(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// TestHTMLBlocks_PlacedDistinguishesLayoutFromKeySort pins the one thing a caller cannot recover
// from the slice alone: whether a block's INDEX means anything.
//
// The classic-template case is the reason the field exists. Nothing is placed there, so the order
// is `sort.Strings` over module ids — and this fixture is built so the id that sorts FIRST is the
// footer. A caller reading blocks[0] as "the top of the email" would write the lede into the
// footer, and every assertion about ordering would still pass, because the ordering IS correct.
// It is the AUTHORITY of that ordering that differs, which is what Placed carries.
func TestHTMLBlocks_PlacedDistinguishesLayoutFromKeySort(t *testing.T) {
	// "a_footer" sorts BEFORE "z_hero": on the classic path blocks[0] is the footer.
	widgets := map[string]json.RawMessage{
		"a_footer": json.RawMessage(`{"body":{"html":"<p>unsubscribe</p>"}}`),
		"z_hero":   json.RawMessage(`{"body":{"html":"<p>lede</p>"}}`),
	}
	parse := func(t *testing.T, flex string) emailContent {
		t.Helper()
		var ec emailContent
		raw := `{"content":{"widgets":` + mustMarshal(widgets) + `,"flexAreas":` + flex + `}}`
		if err := json.Unmarshal([]byte(raw), &ec); err != nil {
			t.Fatalf("fixture: %v", err)
		}
		return ec
	}

	t.Run("classic template places nothing", func(t *testing.T) {
		got := parse(t, `{}`).htmlBlocks()
		if len(got) != 2 {
			t.Fatalf("got %d blocks, want 2", len(got))
		}
		if got[0].Key != "a_footer" {
			t.Fatalf("fixture no longer exercises the trap: blocks[0] is %q, want the footer", got[0].Key)
		}
		for _, b := range got {
			if b.Placed {
				t.Errorf("block %q reports Placed with no layout to place it", b.Key)
			}
		}
	})

	t.Run("layout-placed blocks report Placed", func(t *testing.T) {
		got := parse(t, `{"main":{"sections":[{"columns":[{"widgets":["z_hero"]}]}]}}`).htmlBlocks()
		if len(got) != 2 {
			t.Fatalf("got %d blocks, want 2", len(got))
		}
		// The layout names only the hero, so it leads and is authoritative; the footer trails
		// through the key-sort path and is not.
		if got[0].Key != "z_hero" || !got[0].Placed {
			t.Errorf("blocks[0] = {%q, Placed=%v}, want the layout-placed hero", got[0].Key, got[0].Placed)
		}
		if got[1].Key != "a_footer" || got[1].Placed {
			t.Errorf("blocks[1] = {%q, Placed=%v}, want the unplaced footer", got[1].Key, got[1].Placed)
		}
	})
}

// ---------------------------------------------------------------------------
// SearchEmailsMatching: the same walk under a caller-supplied match rule
// ---------------------------------------------------------------------------

// TestSearchEmailsMatching_AppliesTheCallersPredicate pins that the predicate is handed a
// COMPLETE row. The rule a caller needs is richer than "substring of name or subject" --
// it reads the state, the send date and the fields together -- and a row missing any of
// them silently narrows the rule rather than failing it. AppURL in particular is built by
// the client, so it must be assigned BEFORE the filter runs.
func TestSearchEmailsMatching_AppliesTheCallersPredicate(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"results":[
			{"id":"1","name":"KubeCon Invite","subject":"Join us","state":"PUBLISHED","publishDate":"2026-05-01T10:00:00Z"},
			{"id":"2","name":"Newsletter","subject":"Monthly","state":"DRAFT","publishDate":""}
		]}`)
	})

	var sawURL, sawSubject, sawDate string
	got, err := c.SearchEmailsMatching(context.Background(), func(e Email) bool {
		if e.ID == "1" {
			sawURL, sawSubject, sawDate = e.AppURL, e.Subject, string(e.PublishDate)
		}
		return e.State == "PUBLISHED"
	})
	if err != nil {
		t.Fatalf("SearchEmailsMatching: %v", err)
	}
	if len(got) != 1 || got[0].ID != "1" {
		t.Fatalf("the predicate selected the wrong rows, got %+v", got)
	}
	if sawSubject != "Join us" || sawDate != "2026-05-01T10:00:00Z" {
		t.Errorf("the predicate saw subject %q and publishDate %q; a rule reading a field the "+
			"row never carried is narrowed rather than failed", sawSubject, sawDate)
	}
	if !strings.Contains(sawURL, "/edit/1/") {
		t.Errorf("the predicate saw AppURL %q -- it must be built before the filter runs, or a "+
			"caller cannot filter on the link", sawURL)
	}
}

// TestSearchEmailsMatching_BoundWithNoAcceptedRowIsIncomplete pins that this entrypoint
// inherits SearchEmails' false-absence contract unchanged. A tokenized predicate is
// STRICTER than a substring, so it reaches the bound with nothing accepted more often -- and
// an empty slice with no error there claims the portal authoritatively holds no such email.
// The caller acts on that absence by telling an operator the event has never been emailed.
func TestSearchEmailsMatching_BoundWithNoAcceptedRowIsIncomplete(t *testing.T) {
	// atomic, not a plain int: httptest runs each handler on its own goroutine, and the
	// bound assertion below reads this from the test goroutine. `make test` runs -race, so
	// an unsynchronised handoff is a detected failure rather than a theoretical one.
	var pages atomic.Int64
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		n := pages.Add(1)
		// Always another page, never an accepted row. The cursor must ADVANCE or the walk
		// ends on the non-advancing-cursor check and the test passes vacuously.
		_, _ = fmt.Fprintf(w, `{"results":[{"id":"%d","name":"unrelated","subject":"z"}],`+
			`"paging":{"next":{"after":"CUR%d"}}}`, n, n)
	})

	got, err := c.SearchEmailsMatching(context.Background(), func(Email) bool { return false })
	if !errors.Is(err, ErrSearchIncomplete) {
		t.Fatalf("err = %v, want ErrSearchIncomplete: a bound reached with nothing accepted is "+
			"an absence nobody established", err)
	}
	if got != nil {
		t.Fatalf("a truncated walk must return no rows alongside its error, got %d", len(got))
	}
	if walked := pages.Load(); walked > maxFilteredPages {
		t.Errorf("walked %d pages; a caller's predicate must not lift the scan bound (%d)", walked, maxFilteredPages)
	}
}

// TestSearchEmailsMatching_OneAcceptedRowIsAPartialAnswerNotAFailure is the other side of
// that contract: with rows in hand the bound is a partial answer rather than a false one,
// so the caller gets what was found instead of a failure it cannot act on.
func TestSearchEmailsMatching_OneAcceptedRowIsAPartialAnswerNotAFailure(t *testing.T) {
	var pages atomic.Int64
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		n := pages.Add(1)
		name := "unrelated"
		if n == 1 {
			name = "KubeCon Invite"
		}
		_, _ = fmt.Fprintf(w, `{"results":[{"id":"%d","name":"%s","subject":"z"}],`+
			`"paging":{"next":{"after":"CUR%d"}}}`, n, name, n)
	})

	got, err := c.SearchEmailsMatching(context.Background(), func(e Email) bool {
		return strings.Contains(e.Name, "KubeCon")
	})
	if err != nil {
		t.Fatalf("a bound reached WITH matches is a partial answer, not a failure: %v", err)
	}
	if len(got) != 1 || got[0].ID != "1" {
		t.Fatalf("want the one accepted row, got %+v", got)
	}
}

// TestSearchEmailsMatching_ANilFilterIsTheUnfilteredScreen pins that the two walks are told
// apart by whether a filter was supplied at all, not by whether it matches anything. A
// predicate returning true for every row is still FILTERED and bounded by the scan bound; a
// nil one is the unfiltered screen and bounded by maxUnfilteredEmails. Conflating them would
// silently change the cap on the template picker's empty-query path.
func TestSearchEmailsMatching_ANilFilterIsTheUnfilteredScreen(t *testing.T) {
	const perPage = 100
	c, _ := emailPageServer(t, maxUnfilteredEmails/perPage*4, perPage, "Email")

	got, err := c.SearchEmailsMatching(context.Background(), nil)
	if err != nil {
		t.Fatalf("SearchEmailsMatching(nil): %v", err)
	}
	if len(got) != maxUnfilteredEmails {
		t.Fatalf("a nil filter must take the unfiltered cap of %d rows, got %d", maxUnfilteredEmails, len(got))
	}
	// Sorted as a WHOLE then trimmed, so the rows kept are the newest of what was read.
	// emailPageServer's updatedAt rises with the id, so the newest is the highest id fetched.
	if got[0].ID != strconv.Itoa(maxUnfilteredEmails-1) {
		t.Errorf("first row is id %s, want %d -- the fetched prefix must be sorted before it is trimmed",
			got[0].ID, maxUnfilteredEmails-1)
	}
}

// TestSearchEmails_ProjectsPublishDateAndDecodesIt pins the send date end to end on the
// LIST rows. Requesting the property and mapping it onto the struct are separate failures:
// a field not named in includedProperties comes back empty, and a field named but not
// declared on Email decodes to the same empty string. Either way the last-sent ranking
// silently falls back to "no date reported" for every row in the portal.
func TestSearchEmails_ProjectsPublishDateAndDecodesIt(t *testing.T) {
	// Guarded for the same reason as TestSearchEmails_SortsMostRecentlyUpdatedFirst: the
	// capture crosses goroutines and an assertion depends on it.
	var mu sync.Mutex
	var gotProps []string
	c, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotProps = r.URL.Query()["includedProperties"]
		mu.Unlock()
		_, _ = io.WriteString(w, `{"results":[
			{"id":"1","name":"KubeCon Invite","subject":"Join us","state":"PUBLISHED",
			 "updatedAt":"2026-06-01T00:00:00Z","publishDate":"2026-05-01T10:00:00Z"}
		]}`)
	})

	got, err := c.SearchEmails(context.Background(), "kubecon")
	if err != nil {
		t.Fatalf("SearchEmails: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(gotProps, "publishDate") {
		t.Fatalf("includedProperties = %v, want \"publishDate\"", gotProps)
	}
	if len(got) != 1 || got[0].PublishDate != "2026-05-01T10:00:00Z" {
		t.Fatalf("PublishDate = %q, want the projected value -- a requested property that does "+
			"not map onto the struct is as empty as one never requested", got[0].PublishDate)
	}
	// The date is distinct from updatedAt on this row, which is the whole point: an email
	// edited in June that went out in May is a MAY send.
	if got[0].UpdatedAt == string(got[0].PublishDate) {
		t.Error("the fixture must keep the edit and the send date apart, or it cannot tell them apart")
	}
}

// TestParseEmailTime_ReadsBothShapesAndRefusesTheRest pins the shared parser. HubSpot
// renders marketing-email dates as RFC 3339 on some fields and epoch millis on others, and
// an unparseable value must be UNKNOWN rather than the zero time: read as 1970 it would
// sort a real send behind nothing at all, and rendered it would be a date no client can
// read for a send that certainly did not happen then.
func TestParseEmailTime_ReadsBothShapesAndRefusesTheRest(t *testing.T) {
	rfc := ParseEmailTime("2026-05-01T10:00:00Z")
	if rfc.IsZero() || rfc.Year() != 2026 {
		t.Errorf("RFC 3339 must parse, got %v", rfc)
	}
	if ms := ParseEmailTime("1777629600000"); !ms.Equal(rfc) {
		t.Errorf("epoch millis must parse to the same instant as its RFC 3339 spelling: %v vs %v", ms, rfc)
	}
	if frac := ParseEmailTime(" 2026-05-01T10:00:00.250Z "); frac.IsZero() {
		t.Error("fractional seconds and surrounding whitespace must still parse")
	}
	// "0" and "-1" are epoch-shaped and would parse, which is exactly why they are here.
	// time.UnixMilli(0).IsZero() is FALSE, so admitting 0 -- the ordinary "unset" spelling
	// for an epoch-millis field -- would rank a dateless row above every honestly-undated
	// one and render sent_at as 1970-01-01T00:00:00Z, the outcome this parser exists to
	// prevent. A negative value is the same claim about a pre-1970 send nobody made.
	for _, bad := range []string{"", "   ", "not-a-date", "2026-05-01", "0", "-1"} {
		if got := ParseEmailTime(bad); !got.IsZero() {
			t.Errorf("ParseEmailTime(%q) = %v, want the zero time so the caller can treat it as UNKNOWN", bad, got)
		}
	}
}

// TestCreateABTestVariant_WarnsOnAnUnexpectedState covers the state check, which is otherwise
// deletable with a green suite.
//
// A 2xx carrying some other state means HubSpot created something that is not the A/B variant
// this call asked for. The variant is still returned (the caller's best-effort contract), so the
// WARN is the only signal that the draft is not what it claims to be.
func TestCreateABTestVariant_WarnsOnAnUnexpectedState(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":"888","name":"V-B","state":"DRAFT"}`)
	})

	e, err := c.CreateABTestVariant(context.Background(), "999", "V-B")
	if err != nil {
		t.Fatalf("an unexpected state must not fail the call: %v", err)
	}
	if e == nil || e.ID != "888" {
		t.Fatal("the variant should still be returned")
	}
	if !strings.Contains(buf.String(), "unexpected A/B variant state") {
		t.Errorf("no warning for a variant HubSpot did not create as an A/B variant:\n%s", buf.String())
	}
}

// TestEmailTime_DecodesEveryShapeHubSpotSendsForADate pins why publishDate is EmailTime and
// not a string. walkEmails decodes a whole PAGE in one json.Unmarshal and returns on any
// error, and SearchEmails shares that walk -- so a single row whose date arrived as a bare
// number would fail the entire page and take the template picker down with it, not merely
// leave one date blank. ParseEmailTime already reads epoch millis, which is the shape a
// plain string field could never receive.
func TestEmailTime_DecodesEveryShapeHubSpotSendsForADate(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"an ISO 8601 string", `{"publishDate":"2026-05-01T10:00:00Z"}`, "2026-05-01T10:00:00Z"},
		{"epoch milliseconds as a number", `{"publishDate":1777629600000}`, "1777629600000"},
		{"an explicit null", `{"publishDate":null}`, ""},
		{"the field absent entirely", `{"id":"x"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got Email
			if err := json.Unmarshal([]byte(tc.body), &got); err != nil {
				t.Fatalf("decode: %v; one undecodable date fails the whole PAGE, not one row", err)
			}
			if string(got.PublishDate) != tc.want {
				t.Errorf("PublishDate = %q, want %q", got.PublishDate, tc.want)
			}
		})
	}

	// The raw text is carried through rather than parsed on decode, so ParseEmailTime stays
	// the single place a date shape is interpreted.
	var numeric Email
	if err := json.Unmarshal([]byte(`{"publishDate":1777629600000}`), &numeric); err != nil {
		t.Fatalf("decode epoch millis: %v", err)
	}
	if got := ParseEmailTime(string(numeric.PublishDate)).UTC().Format(time.RFC3339); got != "2026-05-01T10:00:00Z" {
		t.Errorf("ParseEmailTime = %q; epoch millis decoded but never became a time, so the field "+
			"the listing orders by read as unknown", got)
	}

	// A shape that is neither is a REAL error and must say so. Silently blanking it would
	// hide a wire change behind an endpoint that merely looks empty.
	var bad Email
	if err := json.Unmarshal([]byte(`{"publishDate":{"iso":"2026-05-01"}}`), &bad); err == nil {
		t.Error("an object decoded as a date without complaint; a wire change must not read as a blank")
	}
}

// TestGetEmail_DecodesTheSender: the email configuration inherits a template's sender from
// GetEmail, so the v3 `from` object must decode, and its absence must stay nil (not a zero
// sender that reads as "inherited, but empty").
func TestGetEmail_DecodesTheSender(t *testing.T) {
	c, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":"42","name":"Template","from":{"fromName":"Events Team","replyTo":"team@example.org"}}`)
	})
	e, err := c.GetEmail(context.Background(), "42")
	if err != nil {
		t.Fatalf("GetEmail: %v", err)
	}
	if e.From == nil || e.From.FromName != "Events Team" || e.From.ReplyTo != "team@example.org" {
		t.Fatalf("sender not decoded: %+v", e.From)
	}

	c2, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":"43","name":"No sender"}`)
	})
	e2, err := c2.GetEmail(context.Background(), "43")
	if err != nil {
		t.Fatalf("GetEmail: %v", err)
	}
	if e2.From != nil {
		t.Errorf("an email with no from must decode a nil sender, got %+v", e2.From)
	}
}

// TestEmail_SenderNeverSerialises: an Email is embedded whole in the dispatch result blob that
// get-job returns, so its sender (a reply-to address) must not marshal.
func TestEmail_SenderNeverSerialises(t *testing.T) {
	raw, err := json.Marshal(Email{ID: "1", From: &EmailFrom{FromName: "N", ReplyTo: "team@example.org"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "example.org") || strings.Contains(string(raw), "from") {
		t.Errorf("the sender leaked into the serialised email: %s", raw)
	}
}
