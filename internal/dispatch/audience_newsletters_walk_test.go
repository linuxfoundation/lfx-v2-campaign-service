// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
)

// newsletterPortalCounts is what a fake portal observed: how many times the marketing-email
// list was walked, how many per-email reads it answered, how many of those overlapped at
// their widest, and how many draft reads it got.
type newsletterPortalCounts struct {
	listRequests atomic.Int64
	detailReads  atomic.Int64
	draftReads   atomic.Int64
	inFlight     atomic.Int64
	widest       atomic.Int64
}

// newsletterPortal is a fake portal holding one page of marketing emails. `detail` maps an
// email id to the publishDate its per-email read answers (an id absent from it answers 500);
// `draft` is the body every issue's draft read answers, or "" for an empty draft; each
// per-email read holds for `hold`, so overlapping reads can be observed.
func newsletterPortal(t *testing.T, listBody string, detail map[string]string, draft string, hold time.Duration) (*AudienceExplorer, *newsletterPortalCounts) {
	t.Helper()
	counts := &newsletterPortalCounts{}
	var widestMu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == hubSpotTokenInfoPath:
			_, _ = io.WriteString(w, `{"hubId":8112310}`)
		case r.URL.Path == "/marketing/v3/emails":
			counts.listRequests.Add(1)
			_, _ = io.WriteString(w, listBody)
		case strings.HasSuffix(r.URL.Path, "/draft"):
			counts.draftReads.Add(1)
			if draft == "" {
				_, _ = io.WriteString(w, `{"id":"x","content":{}}`)
				return
			}
			_, _ = io.WriteString(w, draft)
		case strings.HasPrefix(r.URL.Path, "/marketing/v3/emails/"):
			n := counts.inFlight.Add(1)
			widestMu.Lock()
			if n > counts.widest.Load() {
				counts.widest.Store(n)
			}
			widestMu.Unlock()
			time.Sleep(hold)
			counts.inFlight.Add(-1)
			counts.detailReads.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/marketing/v3/emails/")
			date, ok := detail[id]
			if !ok {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"message":"upstream unavailable"}`)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":%q,"publishDate":%q,"to":{}}`, id, date)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	return newsletterExplorer(srv.URL), counts
}

// newsletterExplorer is an explorer whose project's portal is the fake at baseURL.
func newsletterExplorer(baseURL string) *AudienceExplorer {
	repo := &scopedConnReader{rows: map[string]*model.Connection{
		"proj-1": activeHubSpotConn(goodHubSpotCreds),
	}}
	builder := NewAudienceBuilder(repo, identityEncryptor{}, nil, hubspot.WithBaseURL(baseURL))
	x := NewAudienceExplorer(builder, nil, nil, nil)
	x.now = func() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) }
	return x
}

// sentIssues renders n sent Acme issues, newest first by both edit and send date, as one list
// page. Dated when `dated`; otherwise the list rows carry no publishDate, as some portals
// report them, and only the per-email read dates a row.
func sentIssues(n int, dated bool) (string, map[string]string) {
	rows := make([]string, 0, n)
	detail := map[string]string{}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("issue-%02d", i)
		sent := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC).AddDate(0, 0, -i).Format(time.RFC3339)
		detail[id] = sent
		publish := ""
		if dated {
			publish = fmt.Sprintf(`,"publishDate":%q`, sent)
		}
		rows = append(rows, fmt.Sprintf(
			`{"id":%q,"name":"26Q4 - Acme - Newsletter - Issue %d","state":"PUBLISHED","updatedAt":%q%s}`,
			id, i, sent, publish))
	}
	return `{"results":[` + strings.Join(rows, ",") + `]}`, detail
}

// TestBrandNewsletters_ReusesTheBrandWalk pins the shared walk: the brand picker has just read
// the portal, and the issues behind the brand it offered are a subset of the rows it matched.
// Walking again cost the operator the whole wait a second time.
func TestBrandNewsletters_ReusesTheBrandWalk(t *testing.T) {
	list, detail := sentIssues(2, true)
	x, counts := newsletterPortal(t, list, detail, "", 0)

	brands, err := x.NewsletterBrands(context.Background(), "proj-1")
	require.NoError(t, err)
	require.Len(t, brands, 1)
	assert.Equal(t, "Acme", brands[0].Brand)

	rows, err := x.BrandNewsletters(context.Background(), "proj-1", "Acme", 3)
	require.NoError(t, err)
	assert.Equal(t, []string{"issue-00", "issue-01"}, sentIDs(rows))

	assert.Equal(t, int64(1), counts.listRequests.Load(),
		"the marketing-email list was walked again for a brand the first walk had already matched")
}

// TestBrandNewsletters_ReadsOnlyTheShortlist pins the narrower shortlist: with every row dated
// by the walk, the authoritative read confirms `limit` rows plus a little headroom, not twelve
// candidates past the limit that are then thrown away.
func TestBrandNewsletters_ReadsOnlyTheShortlist(t *testing.T) {
	list, detail := sentIssues(12, true)
	x, counts := newsletterPortal(t, list, detail, "", 0)

	rows, err := x.BrandNewsletters(context.Background(), "proj-1", "Acme", 3)
	require.NoError(t, err)
	assert.Equal(t, []string{"issue-00", "issue-01", "issue-02"}, sentIDs(rows))

	assert.Equal(t, int64(3+newsletterShortlistHeadroom), counts.detailReads.Load(),
		"more send dates were read than the limit and its headroom need")
}

// TestBrandNewsletters_ReadsEveryUndatedCandidate pins the other side of that shortlist: on a
// portal whose list rows carry no publishDate, the projected order is the edit order, and only
// the authoritative read can rank the candidates -- so every one of them is read, up to the
// ceiling, as before.
func TestBrandNewsletters_ReadsEveryUndatedCandidate(t *testing.T) {
	list, detail := sentIssues(10, false)
	x, counts := newsletterPortal(t, list, detail, "", 0)

	rows, err := x.BrandNewsletters(context.Background(), "proj-1", "Acme", 3)
	require.NoError(t, err)
	assert.Equal(t, []string{"issue-00", "issue-01", "issue-02"}, sentIDs(rows))

	assert.Equal(t, int64(10), counts.detailReads.Load(),
		"an undated candidate was left unread, so its send date could not rank it")
}

// TestBrandNewsletters_ReadsSideBySide pins the fan-out: the per-email reads overlap rather
// than queue, which is what turns a listing of N reads from N round trips into a few.
func TestBrandNewsletters_ReadsSideBySide(t *testing.T) {
	list, detail := sentIssues(6, false)
	x, counts := newsletterPortal(t, list, detail, "", 60*time.Millisecond)

	_, err := x.BrandNewsletters(context.Background(), "proj-1", "Acme", 3)
	require.NoError(t, err)

	assert.GreaterOrEqual(t, counts.widest.Load(), int64(2),
		"the per-email reads never overlapped; they ran one after another")
	assert.LessOrEqual(t, counts.widest.Load(), int64(hubspotFanout),
		"more reads overlapped than the fan-out allows")
}

// TestBrandNewsletters_ReportsEveryIssuesImages pins one draft read per listed issue: each draft
// gives the header and image slots an issue cloned from it keeps, and the newest one also the
// brand's source site (its links).
func TestBrandNewsletters_ReportsEveryIssuesImages(t *testing.T) {
	list, detail := sentIssues(2, true)
	draft := `{"id":"issue-00","content":{"widgets":{
		"logo":{"body":{"img":{"src":"https://f.hubspot.example/acme-header.png","alt":"Acme"},"link":"https://www.acme.example"}},
		"body":{"body":{"html":"<p>Read the <a href=\"https://www.acme.example/blog/october\">October post</a></p>"}},
		"photo":{"body":{"img":{"src":"https://f.hubspot.example/october-meetup.png","alt":"October meetup"}}},
		"social":{"body":{"path":"@hubspot/follow_me_email","social":[]}}},
		"flexAreas":{"main":{"sections":[{"columns":[{"widgets":["logo"]}]},{"columns":[{"widgets":["body"]}]},{"columns":[{"widgets":["photo"]}]},{"columns":[{"widgets":["social"]}]}]}}}}`
	x, counts := newsletterPortal(t, list, detail, draft, 0)

	rows, err := x.BrandNewsletters(context.Background(), "proj-1", "Acme", 3)
	require.NoError(t, err)
	require.Len(t, rows, 2)

	assert.Equal(t, int64(2), counts.draftReads.Load(), "each listed issue's draft is read exactly once")
	assert.Equal(t, "https://www.acme.example/blog", rows[0].SourceURL)
	assert.Empty(t, rows[1].SourceURL, "only the newest issue says where the brand publishes now")
	for _, row := range rows {
		require.NotNil(t, row.HeaderImage, "the header above the first text block was not reported")
		assert.Equal(t, "https://f.hubspot.example/acme-header.png", row.HeaderImage.Src)
		assert.Equal(t, "Acme", row.HeaderImage.Alt)
		assert.Equal(t, "https://www.acme.example", row.HeaderImage.Link)
		require.Len(t, row.BodyImages, 1, "the image below the text block is slot 1 of an issue cloned from this one")
		assert.Equal(t, "https://f.hubspot.example/october-meetup.png", row.BodyImages[0].Src)
		assert.Equal(t, "October meetup", row.BodyImages[0].Alt)
		assert.Equal(t, 1.0, row.BodyImages[0].Position)
	}
}

// TestBrandNewsletters_AnIssuesImagesStayOnItsOwnRow pins the pairing: each row carries its own
// draft's images, and a draft that cannot be read costs that row its hints and nothing else.
func TestBrandNewsletters_AnIssuesImagesStayOnItsOwnRow(t *testing.T) {
	list, detail := sentIssues(3, true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		id := strings.TrimPrefix(r.URL.Path, "/marketing/v3/emails/")
		switch {
		case r.URL.Path == hubSpotTokenInfoPath:
			_, _ = io.WriteString(w, `{"hubId":8112310}`)
		case r.URL.Path == "/marketing/v3/emails":
			_, _ = io.WriteString(w, list)
		case id == "issue-01/draft":
			w.WriteHeader(http.StatusNotFound)
		case strings.HasSuffix(id, "/draft"):
			_, _ = fmt.Fprintf(w, `{"content":{"widgets":{
				"logo":{"body":{"img":{"src":"https://f.hubspot.example/%s.png"}}},
				"body":{"body":{"html":"<p>News</p>"}}},
				"flexAreas":{"main":{"sections":[{"columns":[{"widgets":["logo"]}]},{"columns":[{"widgets":["body"]}]}]}}}}`,
				strings.TrimSuffix(id, "/draft"))
		default:
			_, _ = fmt.Fprintf(w, `{"id":%q,"publishDate":%q,"to":{}}`, id, detail[id])
		}
	}))
	t.Cleanup(srv.Close)
	x := newsletterExplorer(srv.URL)

	rows, err := x.BrandNewsletters(context.Background(), "proj-1", "Acme", 3)
	require.NoError(t, err)
	require.Equal(t, []string{"issue-00", "issue-01", "issue-02"}, sentIDs(rows))
	require.NotNil(t, rows[0].HeaderImage)
	assert.Equal(t, "https://f.hubspot.example/issue-00.png", rows[0].HeaderImage.Src)
	assert.Nil(t, rows[1].HeaderImage, "an unread draft has no hints")
	assert.False(t, rows[1].ListsUnavailable, "an unread draft says nothing about the lists")
	require.NotNil(t, rows[2].HeaderImage)
	assert.Equal(t, "https://f.hubspot.example/issue-02.png", rows[2].HeaderImage.Src)
}

// TestBrandNewsletters_AFailedReadStillMarksTheRow pins that the fan-out kept the sequential
// loop's contract: a row whose lists could not be read is returned and marked, not dropped.
func TestBrandNewsletters_AFailedReadStillMarksTheRow(t *testing.T) {
	list, detail := sentIssues(2, true)
	delete(detail, "issue-01")
	x, _ := newsletterPortal(t, list, detail, "", 0)

	rows, err := x.BrandNewsletters(context.Background(), "proj-1", "Acme", 3)
	require.NoError(t, err)
	require.Equal(t, []string{"issue-00", "issue-01"}, sentIDs(rows))
	assert.False(t, rows[0].ListsUnavailable)
	assert.True(t, rows[1].ListsUnavailable, "a failed list read must be reported, not hidden as a send that targeted nothing")
}

// TestNewsletterShortlist pins the selection: the dated head (limit plus headroom) and every
// undated candidate, taken separately and capped together at maxSendDateReads.
func TestNewsletterShortlist(t *testing.T) {
	at := func(d int) ranked {
		return ranked{sentAt: time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -d)}
	}
	cands := func(dated, undated int) []ranked {
		out := make([]ranked, 0, dated+undated)
		for i := 0; i < dated; i++ {
			out = append(out, at(i))
		}
		for i := 0; i < undated; i++ {
			out = append(out, ranked{})
		}
		return out
	}
	count := func(rs []ranked) (dated, undated int) {
		for _, r := range rs {
			if r.sentAt.IsZero() {
				undated++
			} else {
				dated++
			}
		}
		return
	}

	d, u := count(newsletterShortlist(cands(10, 0), 3))
	assert.Equal(t, []int{5, 0}, []int{d, u})
	d, u = count(newsletterShortlist(cands(10, 1), 3))
	assert.Equal(t, []int{5, 1}, []int{d, u}, "the undated candidate was cut behind the dated head")
	d, u = count(newsletterShortlist(cands(10, 40), 3))
	assert.Equal(t, []int{5, maxSendDateReads - 5}, []int{d, u})
	d, u = count(newsletterShortlist(cands(0, 40), 3))
	assert.Equal(t, []int{0, maxSendDateReads}, []int{d, u})
}

// TestBrandNewsletters_ReadsAnUndatedNewestIssueAmongDatedOnes pins the mixed case: ten issues
// the walk dated and one it could not, which is in fact the newest send. Cutting one prefix of
// the projected order dropped the undated row before its send date was read, and the listing
// then offered an older issue as the one the next is cloned from.
func TestBrandNewsletters_ReadsAnUndatedNewestIssueAmongDatedOnes(t *testing.T) {
	rows := make([]string, 0, 11)
	detail := map[string]string{}
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("issue-%02d", i+1)
		sent := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC).AddDate(0, 0, -i).Format(time.RFC3339)
		detail[id] = sent
		rows = append(rows, fmt.Sprintf(
			`{"id":%q,"name":"26Q4 - Acme - Newsletter - Issue %d","state":"PUBLISHED","updatedAt":%q,"publishDate":%q}`,
			id, i+1, sent, sent))
	}
	newest := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC).Format(time.RFC3339)
	detail["issue-00"] = newest
	rows = append(rows, fmt.Sprintf(
		`{"id":"issue-00","name":"26Q4 - Acme - Newsletter - Issue 0","state":"PUBLISHED","updatedAt":%q}`, newest))
	x, counts := newsletterPortal(t, `{"results":[`+strings.Join(rows, ",")+`]}`, detail, "", 0)

	got, err := x.BrandNewsletters(context.Background(), "proj-1", "Acme", 3)
	require.NoError(t, err)
	assert.Equal(t, []string{"issue-00", "issue-01", "issue-02"}, sentIDs(got),
		"the undated issue is the newest send and must lead the listing")
	assert.Equal(t, int64(3+newsletterShortlistHeadroom+1), counts.detailReads.Load())
}

// TestBrandNewsletters_RereadsAWalkOlderThanItsMaxAge: the brand dropdown's walk may be served for
// newsletterBrandsTTL, but the issue listing picks the next issue's clone source, so a walk older
// than newsletterIssuesMaxAge is read again rather than offering an issue sent since as not sent.
func TestBrandNewsletters_RereadsAWalkOlderThanItsMaxAge(t *testing.T) {
	list, detail := sentIssues(2, true)
	x, counts := newsletterPortal(t, list, detail, "", 0)
	start := x.now()

	_, err := x.NewsletterBrands(context.Background(), "proj-1")
	require.NoError(t, err)

	x.now = func() time.Time { return start.Add(newsletterIssuesMaxAge + time.Second) }
	_, err = x.NewsletterBrands(context.Background(), "proj-1")
	require.NoError(t, err)
	assert.Equal(t, int64(1), counts.listRequests.Load(), "the brand dropdown must still be served from its cache")

	_, err = x.BrandNewsletters(context.Background(), "proj-1", "Acme", 3)
	require.NoError(t, err)
	assert.Equal(t, int64(2), counts.listRequests.Load(),
		"the issue listing reused a walk older than newsletterIssuesMaxAge to choose the clone source")
}
