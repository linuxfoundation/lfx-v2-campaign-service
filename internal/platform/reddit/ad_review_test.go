// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// adReviewClient serves body on the ad list and records the request path and query it got.
func adReviewClient(t *testing.T, body string) (*Client, func() string) {
	t.Helper()
	var mu sync.Mutex
	var got string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = r.URL.Path + "?" + r.URL.RawQuery
		mu.Unlock()
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(api.Close)
	tok := httptest.NewServer(tokenHandlerReturning("tok"))
	t.Cleanup(tok.Close)
	c := NewClient(testCreds, testAccount, WithBaseURL(api.URL+"/api/v3"), WithTokenURL(tok.URL), WithNowFunc(fixedRedditClock()))
	return c, func() string { mu.Lock(); defer mu.Unlock(); return got }
}

func TestReadAdReview_GroupsByCampaign(t *testing.T) {
	c, got := adReviewClient(t, `{"data":[`+
		`{"id":"a1","campaign_id":"c1","effective_status":"REJECTED","rejection_reason":"BROKEN_URL"},`+
		`{"id":"a2","campaign_id":"c1","effective_status":"REJECTED","rejection_reason":"not a token"},`+
		`{"id":"a3","campaign_id":"c1","effective_status":"REJECTED","rejection_reason":null},`+
		`{"id":"a4","campaign_id":"c1","effective_status":"REJECTED","rejection_reason":"BROKEN_URL"},`+
		`{"id":"a5","campaign_id":"c2","effective_status":"PENDING_APPROVAL"},`+
		`{"id":"a6","campaign_id":"c2","effective_status":"ACTIVE"}`+
		`],"pagination":{"next_url":null}}`)
	review, err := c.ReadAdReview(context.Background(), testAccount.AccountID)
	if err != nil {
		t.Fatalf("ReadAdReview: %v", err)
	}
	want := map[string]AdReview{
		"c1": {Rejected: 4, RejectionReasons: []string{"BROKEN_URL", AdRejectionReasonOther}},
		"c2": {PendingApproval: 1},
	}
	if !reflect.DeepEqual(review, want) {
		t.Fatalf("review = %+v, want %+v", review, want)
	}
	if p := got(); !strings.HasSuffix(p, "/ad_accounts/"+testAccount.AccountID+"/ads?effective_status=REJECTED,PENDING_APPROVAL") &&
		!strings.HasSuffix(p, "/ad_accounts/"+testAccount.AccountID+"/ads?effective_status=REJECTED%2CPENDING_APPROVAL") {
		t.Fatalf("request = %s, want the account's ad list filtered to REJECTED,PENDING_APPROVAL", p)
	}
}

func TestReadAdReview_EmptyAccountIsAMeasuredNone(t *testing.T) {
	c, _ := adReviewClient(t, `{"data":[],"pagination":{"next_url":null}}`)
	review, err := c.ReadAdReview(context.Background(), testAccount.AccountID)
	if err != nil || review == nil || len(review) != 0 {
		t.Fatalf("review = %v, %v; want an empty, non-nil map", review, err)
	}
}

func TestReadAdReview_RefusesAnUntrustedListing(t *testing.T) {
	for name, body := range map[string]string{
		"not an array":      `{"data":{"ads":[]}}`,
		"no data":           `{"pagination":{"next_url":null}}`,
		"null data":         `{"data":null}`,
		"a repeated data":   `{"data":[{"id":"a1","campaign_id":"c1","effective_status":"REJECTED"}],"data":[]}`,
		"a case-folded key": `{"data":[{"id":"a1","campaign_id":"c1","effective_status":"REJECTED","Effective_Status":"ACTIVE"}]}`,
		"no campaign id":    `{"data":[{"id":"a1","effective_status":"REJECTED"}]}`,
		"no ad id":          `{"data":[{"campaign_id":"c1","effective_status":"REJECTED"}]}`,
		"the same ad twice": `{"data":[{"id":"a1","campaign_id":"c1","effective_status":"REJECTED"},{"id":"a1","campaign_id":"c1","effective_status":"REJECTED"}]}`,
		"no status":         `{"data":[{"id":"a1","campaign_id":"c1"}]}`,
		"a null status":     `{"data":[{"id":"a1","campaign_id":"c1","effective_status":null}]}`,
		"an empty status":   `{"data":[{"id":"a1","campaign_id":"c1","effective_status":""}]}`,
		"a bad campaign id": `{"data":[{"id":"a1","campaign_id":"c/1","effective_status":"REJECTED"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := adReviewClient(t, body)
			if review, err := c.ReadAdReview(context.Background(), testAccount.AccountID); err == nil {
				t.Fatalf("review = %v, want an error", review)
			}
		})
	}
}

func TestReadAdReview_CapsTheReasons(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"data":[`)
	for i := 0; i < MaxAdRejectionReasons+3; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"id":"a` + string(rune('a'+i)) + `","campaign_id":"c1","effective_status":"REJECTED","rejection_reason":"R` + string(rune('A'+i)) + `"}`)
	}
	b.WriteString(`]}`)
	c, _ := adReviewClient(t, b.String())
	review, err := c.ReadAdReview(context.Background(), testAccount.AccountID)
	if err != nil {
		t.Fatalf("ReadAdReview: %v", err)
	}
	if r := review["c1"]; r.Rejected != MaxAdRejectionReasons+3 || len(r.RejectionReasons) != MaxAdRejectionReasons {
		t.Fatalf("review = %+v, want every ad counted and %d reasons", r, MaxAdRejectionReasons)
	}
}
