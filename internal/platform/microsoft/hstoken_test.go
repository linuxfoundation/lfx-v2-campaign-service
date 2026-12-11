// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package microsoft

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// slugFinalURL is validInput's final URL as every ad carried it before the HubSpot token was
// sent (#730). It is written out, not built, so a change to the slug URL fails here: retries of
// creates that started before the token depend on that URL staying the same.
const slugFinalURL = "https://events.example.org/register?utm_campaign=kubecon&utm_content=CNCF&utm_medium=cpc&utm_source=microsoft"

// TestBuildAdFinalURL_HSToken: the HubSpot token is utm_campaign when set, kept as it is when it
// is already encoded, escaped where a raw byte would break the query, and the slug otherwise.
func TestBuildAdFinalURL_HSToken(t *testing.T) {
	for _, tc := range []struct {
		name, reg, token, want string
	}{
		{"no token: the slug URL, byte for byte", "", "", slugFinalURL},
		{"blank token: the slug URL", "", "   ", slugFinalURL},
		{"plain token", "", "hs-123",
			"https://events.example.org/register?utm_content=CNCF&utm_medium=cpc&utm_source=microsoft&utm_campaign=hs-123"},
		{"encoded token is not encoded again", "", " KubeCon%20EU%202027 ",
			"https://events.example.org/register?utm_content=CNCF&utm_medium=cpc&utm_source=microsoft&utm_campaign=KubeCon%20EU%202027"},
		{"raw bytes that would split the query are escaped", "", "EU 2027&x=#1 100%",
			"https://events.example.org/register?utm_content=CNCF&utm_medium=cpc&utm_source=microsoft&utm_campaign=EU%202027%26x%3D%231%20100%25"},
		{"the registration URL's own utm_campaign is replaced", "https://events.example.org/register?ref=p&utm_campaign=old", "hs-1",
			"https://events.example.org/register?ref=p&utm_content=CNCF&utm_medium=cpc&utm_source=microsoft&utm_campaign=hs-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := validInput()
			if tc.reg != "" {
				in.RegistrationURL = tc.reg
			}
			in.HSToken = tc.token
			if got := buildAdFinalURL(in); got != tc.want {
				t.Errorf("buildAdFinalURL = %q\nwant              %q", got, tc.want)
			}
		})
	}
}

// TestCreateCampaign_HSTokenAdReuse runs the real create path against the ads already in the ad
// group: a token create posts the token URL, and a retry of a create that started before the
// token reuses the ad it left under the slug URL instead of posting a second one. Every row reads
// the group's ads once.
func TestCreateCampaign_HSTokenAdReuse(t *testing.T) {
	in := validInput()
	in.HSToken = "KubeCon%20EU%202027"
	tokenURL := buildAdFinalURL(in)
	ads := func(entries ...string) string { return `{"Ads":[` + strings.Join(entries, ",") + `]}` }
	ad := func(id, u string) string { return `{"Id":` + id + `,"FinalUrls":[` + jsonString(u) + `]}` }
	for _, tc := range []struct {
		name     string
		token    string
		existing string
		wantID   string
		wantPost string // the posted FinalUrl, "" when no ad is posted
	}{
		{"token, no ad yet: posts the token URL", in.HSToken, ads(), "987", tokenURL},
		{"token, ad under the token URL: reused", in.HSToken, ads(ad("222", tokenURL)), "222", ""},
		{"token, ad from before the token under the slug URL: reused", in.HSToken, ads(ad("333", slugFinalURL)), "333", ""},
		{"token, both ads: the token one wins", in.HSToken, ads(ad("333", slugFinalURL), ad("222", tokenURL)), "222", ""},
		{"token equal to the slug: no second URL, the ad is reused", "kubecon", ads(ad("444", slugFinalURL)), "444", ""},
		{"no token: the slug ad is reused as before", "", ads(ad("555", slugFinalURL)), "555", ""},
		{"no token, ad under some other URL: posts the slug URL", "", ads(ad("666", tokenURL)), "987", slugFinalURL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rin := validInput()
			rin.HSToken = tc.token
			api := &campaignsAPI{
				adGroupGetBody: `{"AdGroups":[{"Id":111,"Name":` + jsonString(composeAdGroupName(rin)) + `}]}`,
				adGetBody:      tc.existing,
			}
			// The handler runs on the server goroutine, so what it records is read under mu.
			var mu sync.Mutex
			lookups, posted := 0, ""
			base := api.handler(t)
			c := newAPIClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/Ads/QueryByAdGroupId"):
					mu.Lock()
					lookups++
					mu.Unlock()
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/Ads"):
					b, _ := io.ReadAll(r.Body)
					var req createAdsRequest
					if err := json.Unmarshal(b, &req); err == nil && len(req.Ads) > 0 && len(req.Ads[0].FinalUrls) > 0 {
						mu.Lock()
						posted = req.Ads[0].FinalUrls[0]
						mu.Unlock()
					}
					r.Body = io.NopCloser(strings.NewReader(string(b)))
				}
				base(w, r)
			})
			res, err := c.CreateCampaign(context.Background(), rin)
			if err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			if res.AdID != tc.wantID {
				t.Errorf("AdID = %q, want %q", res.AdID, tc.wantID)
			}
			mu.Lock()
			gotPost, gotLookups := posted, lookups
			mu.Unlock()
			if gotPost != tc.wantPost {
				t.Errorf("posted FinalUrl = %q, want %q", gotPost, tc.wantPost)
			}
			if gotLookups != 1 {
				t.Errorf("ad lookups = %d, want 1", gotLookups)
			}
		})
	}
}
