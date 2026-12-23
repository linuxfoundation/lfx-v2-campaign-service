// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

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
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
)

// cs#945: change one recorded ad's creative.

// redditCreativeStub answers GET /ads/{id} from ad (merged over a default owned by the connection,
// under t3_c and ag1, ACTIVE, with a click URL), the post create with postStatus/postBody and the
// ad PATCH with patchStatus, recording each request with its body.
type redditCreativeStub struct {
	mu          sync.Mutex
	ad          map[string]any
	postStatus  int
	postBody    string
	patchStatus int
	seen        []string
}

func (s *redditCreativeStub) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.seen...)
}

func (s *redditCreativeStub) dispatcher(t *testing.T) *RedditDispatcher {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.seen = append(s.seen, r.Method+" "+strings.TrimPrefix(r.URL.Path, "/api/v3")+" "+string(b))
		switch r.Method {
		case http.MethodGet:
			id := strings.TrimPrefix(r.URL.Path, "/api/v3/ads/")
			body := map[string]any{"id": id, "ad_account_id": "t2_acct", "campaign_id": "t3_c", "ad_group_id": "ag1",
				"configured_status": "ACTIVE", "post_id": "t3_old", "click_url": "https://events.example.org/reg?utm_source=reddit"}
			for k, v := range s.ad {
				body[k] = v
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": body})
		case http.MethodPost:
			w.WriteHeader(s.postStatus)
			if s.postBody == "echo" {
				// Reddit echoing the request (media_url included) in its error.
				_, _ = w.Write(b)
				return
			}
			_, _ = io.WriteString(w, s.postBody)
		default:
			if s.patchStatus != 0 {
				w.WriteHeader(s.patchStatus)
				return
			}
			_, _ = io.WriteString(w, `{"data":{"id":"ad1"}}`)
		}
	}))
	t.Cleanup(api.Close)
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
	}))
	t.Cleanup(tok.Close)
	return NewRedditDispatcher(
		fakeConnReader{conn: activeRedditConn(goodRedditCreds)}, identityEncryptor{},
		reddit.WithBaseURL(api.URL+"/api/v3"), reddit.WithTokenURL(tok.URL),
		reddit.WithNowFunc(func() time.Time { return time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC) }),
	)
}

func creativeRow() *model.Campaign {
	row := splitRedditRow("")
	row.ProjectID, row.BriefID = "proj", raBrief
	return row
}

func TestChangeRedditAdCreative(t *testing.T) {
	okPost := `{"data":{"id":"t3_new"}}`
	image := model.RedditAdCreativeChange{Headline: "New headline", ImageURL: "https://cdn.example.org/a.png"}
	cases := []struct {
		name        string
		adID        string
		change      model.RedditAdCreativeChange
		ad          map[string]any
		postStatus  int
		postBody    string
		patchStatus int
		wantErr     error
		wantWrite   *model.RedditAdCreativeWriteError
		wantReqs    []string // method + path of each request, in order
	}{
		{name: "author then patch", adID: "ad1", change: image, postStatus: 200, postBody: okPost,
			wantReqs: []string{"GET /ads/ad1", "POST /profiles/t2_acct/posts", "PATCH /ads/ad1"}},
		{name: "an invalid ad id", adID: "ad/1", change: image, wantErr: domain.ErrRedditEntityInvalid},
		{name: "a headline over the cap is refused before any request", adID: "ad1",
			change:  model.RedditAdCreativeChange{Headline: strings.Repeat("h", 301), ImageURL: "https://cdn.example.org/a.png"},
			wantErr: domain.ErrRedditAdCreativeInvalid},
		{name: "two image sources", adID: "ad1",
			change:  model.RedditAdCreativeChange{Headline: "h", ImageURL: "https://cdn.example.org/a.png", ImageAssetID: raAsset},
			wantErr: domain.ErrRedditAdCreativeInvalid},
		{name: "an http click URL with credentials", adID: "ad1",
			change:  model.RedditAdCreativeChange{Headline: "h", ImageURL: "https://cdn.example.org/a.png", ClickURL: "https://u:p@x.org"},
			wantErr: domain.ErrRedditAdCreativeInvalid},
		{name: "an ad not recorded", adID: "ad9", change: image, wantErr: domain.ErrRedditEntityNotRecorded},
		{name: "an asset with the stored-asset path off", adID: "ad1",
			change: model.RedditAdCreativeChange{Headline: "h", ImageAssetID: raAsset}, wantErr: domain.ErrRedditAdCreativeInvalid},
		{name: "another account", adID: "ad1", change: image, ad: map[string]any{"ad_account_id": "t2_other"},
			wantErr: domain.ErrCampaignAccountMismatch, wantReqs: []string{"GET /ads/ad1"}},
		{name: "another ad group", adID: "ad1", change: image, ad: map[string]any{"ad_group_id": "ag2"},
			wantErr: domain.ErrRedditEntityNotInCampaign, wantReqs: []string{"GET /ads/ad1"}},
		{name: "deleted", adID: "ad1", change: image, ad: map[string]any{"configured_status": "DELETED"},
			wantErr: domain.ErrRedditEntityUnwritable, wantReqs: []string{"GET /ads/ad1"}},
		{name: "no click URL anywhere", adID: "ad1", change: image, ad: map[string]any{"click_url": nil},
			wantErr: domain.ErrRedditAdCreativeInvalid, wantReqs: []string{"GET /ads/ad1"}},
		{name: "the post refused", adID: "ad1", change: image, postStatus: 400, postBody: `{"error":"bad"}`,
			wantReqs: []string{"GET /ads/ad1", "POST /profiles/t2_acct/posts"}},
		{name: "the post unconfirmed", adID: "ad1", change: image, postStatus: 502, postBody: `{}`,
			wantWrite: &model.RedditAdCreativeWriteError{}, wantReqs: []string{"GET /ads/ad1", "POST /profiles/t2_acct/posts"}},
		{name: "the patch refused", adID: "ad1", change: image, postStatus: 200, postBody: okPost, patchStatus: 400,
			wantWrite: &model.RedditAdCreativeWriteError{PostID: "t3_new"}, wantReqs: []string{"GET /ads/ad1", "POST /profiles/t2_acct/posts", "PATCH /ads/ad1"}},
		{name: "the patch unconfirmed", adID: "ad1", change: image, postStatus: 200, postBody: okPost, patchStatus: 502,
			wantWrite: &model.RedditAdCreativeWriteError{PostID: "t3_new", AdUnconfirmed: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &redditCreativeStub{ad: tc.ad, postStatus: tc.postStatus, postBody: tc.postBody, patchStatus: tc.patchStatus}
			d := stub.dispatcher(t)
			res, err := d.ChangeRedditAdCreative(context.Background(), "proj", model.ProviderRedditAds, creativeRow(), tc.adID, tc.change)
			var we *model.RedditAdCreativeWriteError
			switch {
			case tc.wantWrite != nil:
				if !errors.As(err, &we) || we.PostID != tc.wantWrite.PostID || we.AdUnconfirmed != tc.wantWrite.AdUnconfirmed {
					t.Fatalf("want %+v, got %v", tc.wantWrite, err)
				}
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) || errors.As(err, &we) {
					t.Fatalf("want %v, got %v", tc.wantErr, err)
				}
			case tc.postStatus == 400:
				if err == nil || errors.As(err, &we) {
					t.Fatalf("want a plain error, got %v", err)
				}
			default:
				if err != nil || res.PostID != "t3_new" || res.PreviousPostID != "t3_old" || res.AdID != "ad1" || res.ClickURLChanged {
					t.Fatalf("got %+v, %v", res, err)
				}
			}
			reqs := stub.requests()
			if tc.wantReqs != nil || tc.wantErr != nil {
				var got []string
				for _, r := range reqs {
					f := strings.Fields(r)
					got = append(got, f[0]+" "+f[1])
				}
				if strings.Join(got, ",") != strings.Join(tc.wantReqs, ",") {
					t.Fatalf("requests = %v, want %v", got, tc.wantReqs)
				}
			}
		})
	}
}

// A stored asset is proven for THIS brief before any request and its signed URL is minted only for
// the post; the signature never comes back in an error.
func TestChangeRedditAdCreative_StoredAsset(t *testing.T) {
	stub := &redditCreativeStub{postStatus: 400, postBody: "echo"}
	d := stub.dispatcher(t)
	const videoAsset = "77777777-8888-4999-aaaa-000000000000"
	sizer := &fakeAssetSizer{
		sizes: map[[3]string]int64{{"proj", raBrief, raAsset}: 1024, {"proj", raBrief, videoAsset}: 2048},
		mimes: map[[3]string]string{{"proj", raBrief, videoAsset}: model.MimeTypeMP4},
	}
	d.SetCreativeAssetURLs(sizer, testAssetSigner(t))

	// The refusals name the lever's own field, never the create's redditConfig.
	for _, tc := range []struct{ asset, want string }{
		{"66666666-7777-4888-9999-000000000000", "image_asset_id 66666666-7777-4888-9999-000000000000 does not exist for this brief"},
		{videoAsset, "image_asset_id " + videoAsset + " is a video, not an image; image_asset_id accepts PNG or JPEG"},
	} {
		_, err := d.ChangeRedditAdCreative(context.Background(), "proj", model.ProviderRedditAds, creativeRow(), "ad1",
			model.RedditAdCreativeChange{Headline: "h", ImageAssetID: tc.asset})
		if !errors.Is(err, domain.ErrRedditAdCreativeInvalid) || len(stub.requests()) != 0 {
			t.Fatalf("asset %s must be refused before any request: %v, %v", tc.asset, err, stub.requests())
		}
		var refusal *domain.PreflightRefusal
		if !errors.As(err, &refusal) || refusal.OperatorMessage() != tc.want || strings.Contains(err.Error(), "redditConfig") {
			t.Fatalf("asset %s: want refusal %q, got %v", tc.asset, tc.want, err)
		}
	}

	_, err := d.ChangeRedditAdCreative(context.Background(), "proj", model.ProviderRedditAds, creativeRow(), "ad1",
		model.RedditAdCreativeChange{Headline: "h", ImageAssetID: raAsset})
	var we *model.RedditAdCreativeWriteError
	if err == nil || errors.As(err, &we) {
		t.Fatalf("want a definite post refusal, got %v", err)
	}
	reqs := stub.requests()
	if len(reqs) != 2 || !strings.HasPrefix(reqs[1], "POST /profiles/t2_acct/posts ") {
		t.Fatalf("requests = %v", reqs)
	}
	var post struct {
		Data struct {
			Content []struct {
				MediaURL string `json:"media_url"`
			} `json:"content"`
		} `json:"data"`
	}
	if jerr := json.Unmarshal([]byte(strings.SplitN(reqs[1], " ", 3)[2]), &post); jerr != nil || len(post.Data.Content) != 1 {
		t.Fatalf("post body: %v", jerr)
	}
	signed := post.Data.Content[0].MediaURL
	i := strings.Index(signed, "?")
	if !strings.HasPrefix(signed, "https://lfx-api.example.org/") || i < 0 {
		t.Fatalf("the post must carry the signed URL, got %q", signed)
	}
	if strings.Contains(err.Error(), signed[i:]) {
		t.Fatalf("the signature leaked into the error: %v", err)
	}
}
