// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

func TestValidateAdCreative(t *testing.T) {
	ok := AdCreative{Headline: " New headline ", ImageURL: " https://cdn.example.org/a.png "}
	got, err := ValidateAdCreative(ok)
	if err != nil {
		t.Fatal(err)
	}
	if got.Headline != "New headline" || got.ImageURL != "https://cdn.example.org/a.png" || got.CallToAction != defaultRedditCTA {
		t.Fatalf("normalized = %+v", got)
	}
	if got, err := ValidateAdCreative(AdCreative{Headline: "h", ImageURL: "https://x.org/a.png", CallToAction: "sign up"}); err != nil || got.CallToAction != "Sign Up" {
		t.Fatalf("CTA canonicalisation: %+v, %v", got, err)
	}
	src := func(context.Context) (string, error) { return "", nil }
	for name, cr := range map[string]AdCreative{
		"no headline":          {Headline: "  ", ImageURL: "https://x.org/a.png"},
		"long headline":        {Headline: strings.Repeat("h", maxRedditHeadlineRunes+1), ImageURL: "https://x.org/a.png"},
		"unknown CTA":          {Headline: "h", ImageURL: "https://x.org/a.png", CallToAction: "Click Me"},
		"no image":             {Headline: "h"},
		"both images":          {Headline: "h", ImageURL: "https://x.org/a.png", ImageURLSource: src},
		"relative image":       {Headline: "h", ImageURL: "/a.png"},
		"image with userinfo":  {Headline: "h", ImageURL: "https://u:p@x.org/a.png"},
		"ftp click URL":        {Headline: "h", ImageURL: "https://x.org/a.png", ClickURL: "ftp://x.org"},
		"click URL bad query":  {Headline: "h", ImageURL: "https://x.org/a.png", ClickURL: "https://x.org/r?t=%zz"},
		"click URL credential": {Headline: "h", ImageURL: "https://x.org/a.png", ClickURL: "https://u:secret@x.org/r"},
	} {
		_, err := ValidateAdCreative(cr)
		var refusal *domain.PreflightRefusal
		if !errors.As(err, &refusal) {
			t.Errorf("%s: want a PreflightRefusal, got %v", name, err)
			continue
		}
		if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "%zz") {
			t.Errorf("%s: the refusal echoes the caller's URL: %v", name, err)
		}
	}
}

// creativeAPI answers GET /ads/{id} with adBody, the post create with postStatus/postBody and the
// ad PATCH with patchStatus, recording every request with its body.
type creativeAPI struct {
	mu                      sync.Mutex
	seen                    []string
	adBody                  string
	postStatus, patchStatus int
	postBody                string
}

func (a *creativeAPI) client(t *testing.T) *Client {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		a.mu.Lock()
		a.seen = append(a.seen, r.Method+" "+r.URL.Path+" "+string(b))
		a.mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			_, _ = io.WriteString(w, a.adBody)
		case http.MethodPost:
			w.WriteHeader(a.postStatus)
			_, _ = io.WriteString(w, a.postBody)
		default:
			w.WriteHeader(a.patchStatus)
			_, _ = io.WriteString(w, `{"data":{"id":"ad1"}}`)
		}
	}))
	t.Cleanup(api.Close)
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
	}))
	t.Cleanup(tok.Close)
	return NewClient(testCreds, testAccount, WithBaseURL(api.URL+"/api/v3"), WithTokenURL(tok.URL),
		WithNowFunc(fixedRedditClock()), withRetryBaseDelay(tinyBackoff))
}

func (a *creativeAPI) requests() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.seen...)
}

const creativeAdBody = `{"data":{"id":"ad1","ad_account_id":"t2_test","campaign_id":"t3_c","ad_group_id":"g1","configured_status":"ACTIVE","post_id":"t3_old","click_url":"https://events.example.org/reg?utm_source=reddit"}}`

func TestChangeAdCreative_AuthorsThenPatches(t *testing.T) {
	for _, tc := range []struct {
		name, clickURL, wantDestination, wantPatch string
	}{
		{name: "keeps the ad's click URL", wantDestination: "https://events.example.org/reg?utm_source=reddit",
			wantPatch: `PATCH /api/v3/ads/ad1 {"data":{"post_id":"t3_new"}}`},
		{name: "moves the click URL", clickURL: "https://events.example.org/new", wantDestination: "https://events.example.org/new",
			wantPatch: `PATCH /api/v3/ads/ad1 {"data":{"click_url":"https://events.example.org/new","post_id":"t3_new"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &creativeAPI{adBody: creativeAdBody, postStatus: http.StatusOK, postBody: `{"data":{"id":"t3_new"}}`, patchStatus: http.StatusOK}
			c := api.client(t)
			st, err := c.GetAdStatus(context.Background(), "ad1")
			if err != nil {
				t.Fatal(err)
			}
			minted := 0
			res, err := c.ChangeAdCreative(context.Background(), st, AdCreative{Headline: "New", CallToAction: "sign up", ClickURL: tc.clickURL,
				ImageURLSource: func(context.Context) (string, error) { minted++; return "https://svc.example.org/a.png?sig=x", nil }})
			if err != nil {
				t.Fatal(err)
			}
			if res.PostID != "t3_new" || res.PreviousPostID != "t3_old" || res.ClickURLChanged != (tc.clickURL != "") {
				t.Fatalf("result = %+v", res)
			}
			if minted != 1 {
				t.Fatalf("the late URL was obtained %d times", minted)
			}
			reqs := api.requests()
			if len(reqs) != 3 || !strings.HasPrefix(reqs[0], "GET /api/v3/ads/ad1") || !strings.HasPrefix(reqs[1], "POST /api/v3/profiles/t2_test/posts ") || reqs[2] != tc.wantPatch {
				t.Fatalf("requests = %v", reqs)
			}
			var post struct {
				Data struct {
					Type     string `json:"type"`
					Headline string `json:"headline"`
					Content  []struct {
						MediaURL       string `json:"media_url"`
						CallToAction   string `json:"call_to_action"`
						DestinationURL string `json:"destination_url"`
					} `json:"content"`
				} `json:"data"`
			}
			if err := json.Unmarshal([]byte(strings.SplitN(reqs[1], " ", 3)[2]), &post); err != nil {
				t.Fatal(err)
			}
			d := post.Data
			if d.Type != postTypeImage || d.Headline != "New" || len(d.Content) != 1 || d.Content[0].CallToAction != "Sign Up" ||
				d.Content[0].MediaURL != "https://svc.example.org/a.png?sig=x" || d.Content[0].DestinationURL != tc.wantDestination {
				t.Fatalf("post body = %+v", d)
			}
		})
	}
}

func TestChangeAdCreative_RefusesBeforeAnyWrite(t *testing.T) {
	api := &creativeAPI{adBody: `{"data":{"id":"ad1","ad_account_id":"t2_test","campaign_id":"t3_c","post_id":"t3_old"}}`, postStatus: http.StatusOK, postBody: `{"data":{"id":"t3_new"}}`, patchStatus: http.StatusOK}
	c := api.client(t)
	if _, err := c.ChangeAdCreative(context.Background(), &EntityStatus{ID: "ad1"}, AdCreative{Headline: "h", ImageURL: "https://x.org/a.png"}); !errors.Is(err, errAdNotRead) {
		t.Fatalf("an ad not read must not be written: %v", err)
	}
	st, err := c.GetAdStatus(context.Background(), "ad1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ChangeAdCreative(context.Background(), st, AdCreative{Headline: "", ImageURL: "https://x.org/a.png"}); err == nil {
		t.Fatal("an invalid creative must be refused")
	}
	_, err = c.ChangeAdCreative(context.Background(), st, AdCreative{Headline: "h", ImageURL: "https://x.org/a.png"})
	var refusal *domain.PreflightRefusal
	if !errors.As(err, &refusal) || !strings.Contains(err.Error(), FieldCreativeClickURL) {
		t.Fatalf("an ad with no click URL and none supplied must be refused, got %v", err)
	}
	if reqs := api.requests(); len(reqs) != 1 {
		t.Fatalf("only the read may be sent, got %v", reqs)
	}
}

func TestChangeAdCreative_Failures(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		postStatus, patchStatus int
		postBody                string
		wantCreativeErr         bool
		wantPostID              string
		postUnconfirmed, adUnc  bool
		wantRequests            int
	}{
		{name: "post refused", postStatus: http.StatusBadRequest, postBody: `{"error":"bad"}`, wantRequests: 2},
		{name: "post 5xx", postStatus: http.StatusBadGateway, postBody: `{}`, wantCreativeErr: true, postUnconfirmed: true, wantRequests: 2},
		{name: "post malformed id", postStatus: http.StatusOK, postBody: `{"data":{"id":"t3/../x"}}`, wantCreativeErr: true, postUnconfirmed: true, wantRequests: 2},
		{name: "patch refused", postStatus: http.StatusOK, postBody: `{"data":{"id":"t3_new"}}`, patchStatus: http.StatusBadRequest,
			wantCreativeErr: true, wantPostID: "t3_new", wantRequests: 3},
		{name: "patch 5xx", postStatus: http.StatusOK, postBody: `{"data":{"id":"t3_new"}}`, patchStatus: http.StatusBadGateway,
			wantCreativeErr: true, wantPostID: "t3_new", adUnc: true, wantRequests: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &creativeAPI{adBody: creativeAdBody, postStatus: tc.postStatus, postBody: tc.postBody, patchStatus: tc.patchStatus}
			c := api.client(t)
			st, err := c.GetAdStatus(context.Background(), "ad1")
			if err != nil {
				t.Fatal(err)
			}
			res, err := c.ChangeAdCreative(context.Background(), st, AdCreative{Headline: "h", ImageURL: "https://x.org/a.png"})
			if res != nil || err == nil {
				t.Fatalf("want a failure, got %+v, %v", res, err)
			}
			var ce *AdCreativeError
			if errors.As(err, &ce) != tc.wantCreativeErr {
				t.Fatalf("AdCreativeError = %v, want %v (%v)", ce != nil, tc.wantCreativeErr, err)
			}
			if ce != nil && (ce.PostID != tc.wantPostID || ce.PostUnconfirmed != tc.postUnconfirmed || ce.AdUnconfirmed != tc.adUnc) {
				t.Fatalf("AdCreativeError = %+v", ce)
			}
			if n := len(api.requests()); n != tc.wantRequests {
				t.Fatalf("requests = %v", api.requests())
			}
		})
	}
}
