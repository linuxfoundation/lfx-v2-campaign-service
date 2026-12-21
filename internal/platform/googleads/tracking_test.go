// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// ---------------------------------------------------------------------------
// #476 / #828: the per-channel utm_medium, and no utmcampaign custom parameter
// ---------------------------------------------------------------------------

func TestUTMMediumFor_EachChannel(t *testing.T) {
	for kind, want := range map[string]string{
		CampaignKindSearch:         "paid-search",
		CampaignKindDemandGen:      "display",
		CampaignKindDisplay:        "display",
		CampaignKindVideo:          "display",
		CampaignKindPerformanceMax: "cpc",
	} {
		if got := utmMediumFor(kind); got != want {
			t.Errorf("utmMediumFor(%q) = %q, want %q", kind, got, want)
		}
	}
}

// trackingRequest is one request the tracking cascade saw.
type trackingRequest struct {
	path string
	body map[string]any
}

// trackingCascade answers every mutate any of the five channels sends and records each
// request in order. campaignAssets:mutate echoes the asset and field type each operation
// asked to link, because the client checks the link it gets back against the one it sent.
// An unknown path is a failure rather than a default.
func trackingCascade(t *testing.T, images map[string][]byte) (http.HandlerFunc, func() []trackingRequest) {
	t.Helper()
	var (
		mu   sync.Mutex
		reqs []trackingRequest
	)
	read := func() []trackingRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]trackingRequest(nil), reqs...)
	}
	h := func(w http.ResponseWriter, r *http.Request) {
		if body, ok := images[r.URL.Path]; ok {
			_, _ = w.Write(body)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(raw, &decoded)
		mu.Lock()
		reqs = append(reqs, trackingRequest{path: r.URL.Path, body: decoded})
		mu.Unlock()
		// The handlers below re-read the body, so hand them a fresh reader.
		r.Body = io.NopCloser(strings.NewReader(string(raw)))
		switch {
		case strings.HasSuffix(r.URL.Path, "campaignBudgets:mutate"):
			okBudget(w, r)
		case strings.HasSuffix(r.URL.Path, "campaigns:mutate"):
			okCampaign(w, r)
		case strings.HasSuffix(r.URL.Path, "adGroups:mutate"):
			okAdGroup(w, r)
		case strings.HasSuffix(r.URL.Path, "adGroupAds:mutate"):
			okAdGroupAd(w, r)
		case strings.HasSuffix(r.URL.Path, "googleAds:mutate"):
			groupMutateOK(w, r)
		case strings.HasSuffix(r.URL.Path, "campaignAssets:mutate"):
			var req struct {
				Operations []struct {
					Create struct {
						Asset     string `json:"asset"`
						FieldType string `json:"fieldType"`
					} `json:"create"`
				} `json:"operations"`
			}
			_ = json.Unmarshal(raw, &req)
			parts := make([]string, 0, len(req.Operations))
			for _, op := range req.Operations {
				parts = append(parts, `{"resourceName":"customers/1234567890/campaignAssets/222~`+resourceID(op.Create.Asset)+`~`+op.Create.FieldType+`"}`)
			}
			_, _ = io.WriteString(w, `{"results":[`+strings.Join(parts, ",")+`]}`)
		case strings.HasSuffix(r.URL.Path, "assets:mutate"):
			perOperationResults(func(i int) string {
				return "customers/1234567890/assets/" + strconv.Itoa(900+i)
			})(w, r)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}
	return h, read
}

// campaignCreateBody is the create of the one campaigns:mutate a cascade sent.
func campaignCreateBody(t *testing.T, reqs []trackingRequest) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, r := range reqs {
		if !strings.HasSuffix(r.path, "/campaigns:mutate") {
			continue
		}
		ops, _ := r.body["operations"].([]any)
		if len(ops) != 1 {
			t.Fatalf("campaigns:mutate carried %d operations, want 1", len(ops))
		}
		op, _ := ops[0].(map[string]any)
		create, _ := op["create"].(map[string]any)
		found = append(found, create)
	}
	if len(found) != 1 {
		t.Fatalf("saw %d campaigns:mutate requests, want 1", len(found))
	}
	return found[0]
}

// collectFinalURLs walks a decoded body and returns every string in every "finalUrls"
// array, wherever it is nested: an ad, an asset group, a sitelink, a promotion or a
// price offering.
func collectFinalURLs(v any, out *[]string) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			if k == "finalUrls" {
				if list, ok := child.([]any); ok {
					for _, u := range list {
						if s, ok := u.(string); ok {
							*out = append(*out, s)
						}
					}
				}
				continue
			}
			collectFinalURLs(child, out)
		}
	case []any:
		for _, child := range x {
			collectFinalURLs(child, out)
		}
	}
}

type trackingChannel struct {
	name   string
	kind   string
	images func(t *testing.T) map[string][]byte
	input  func(base string) CampaignInput
	create func(c *Client, ctx context.Context, in CampaignInput) (*CampaignResult, error)
	// finalURLs is how many tagged final URLs the cascade sends, so a test that found
	// none cannot pass by finding nothing to check.
	finalURLs int
}

// trackingChannels is every channel this client has a create cascade for. Search carries
// a sitelink, a promotion and a three-row price extension, and Performance Max a sitelink
// (#461: the one tagged extension it takes), so every extension destination is checked on
// each channel that takes it; Video is the retained cascade, called directly because
// CreateVideoCampaign refuses before step 1.
func trackingChannels() []trackingChannel {
	return []trackingChannel{
		{
			name:   "search",
			kind:   CampaignKindSearch,
			images: func(*testing.T) map[string][]byte { return nil },
			input: func(string) CampaignInput {
				in := demandGenInput()
				in.Sitelinks = []Sitelink{sampleSitelink()}
				in.Promotions = []PromotionExtension{samplePromotion()}
				in.Prices = []PriceExtension{samplePrice()}
				return in
			},
			create: func(c *Client, ctx context.Context, in CampaignInput) (*CampaignResult, error) {
				return c.CreateCampaign(ctx, in)
			},
			// The ad, one sitelink, one promotion and three price offerings.
			finalURLs: 6,
		},
		{
			name:   "demand gen",
			kind:   CampaignKindDemandGen,
			images: twoImages,
			input:  func(base string) CampaignInput { return creativeInput(creativeAt(base)) },
			create: func(c *Client, ctx context.Context, in CampaignInput) (*CampaignResult, error) {
				return c.CreateDemandGenCampaign(ctx, in)
			},
			finalURLs: 1,
		},
		{
			name:   "display",
			kind:   CampaignKindDisplay,
			images: displayImages,
			input:  displayInput,
			create: func(c *Client, ctx context.Context, in CampaignInput) (*CampaignResult, error) {
				return c.CreateDisplayCampaign(ctx, in)
			},
			finalURLs: 1,
		},
		{
			name:   "performance max",
			kind:   CampaignKindPerformanceMax,
			images: pmaxImages,
			input: func(base string) CampaignInput {
				in := demandGenInput()
				in.PerformanceMaxCreative = pmaxCreativeAt(base)
				in.Sitelinks = []Sitelink{sampleSitelink()}
				return in
			},
			create: func(c *Client, ctx context.Context, in CampaignInput) (*CampaignResult, error) {
				return c.CreatePerformanceMaxCampaign(ctx, in)
			},
			// The asset group's final URL and one sitelink, which takes Performance Max's
			// cpc medium because validateAssetPlan tags it with utmMediumFor(kind).
			finalURLs: 2,
		},
		{
			name:   "video",
			kind:   CampaignKindVideo,
			images: func(*testing.T) map[string][]byte { return nil },
			input:  func(string) CampaignInput { return videoInput() },
			create: func(c *Client, ctx context.Context, in CampaignInput) (*CampaignResult, error) {
				return c.createVideoCampaignCascade(ctx, in)
			},
			finalURLs: 1,
		},
	}
}

// No channel's campaign create sends the utmcampaign custom parameter (#828): every final URL
// the cascade sends — the ad's, and each extension's on Search and Performance Max — already
// carries utm_campaign, plus utm_source and that channel's utm_medium, and those come before
// the account tracking template's on a click. Setting the parameter only gave each click a
// second, different utm_campaign.
func TestCampaignCreate_NoUTMCampaignParameterAndMediumOnEveryChannel(t *testing.T) {
	wantMedium := map[string]string{
		CampaignKindSearch:         "paid-search",
		CampaignKindDemandGen:      "display",
		CampaignKindDisplay:        "display",
		CampaignKindPerformanceMax: "cpc",
		CampaignKindVideo:          "display",
	}
	for _, ch := range trackingChannels() {
		t.Run(ch.name, func(t *testing.T) {
			h, read := trackingCascade(t, ch.images(t))
			srv := demandGenTLSServer(t, h)
			c := demandGenClient(t, srv)

			in := ch.input(srv.URL)
			if _, err := ch.create(c, context.Background(), in); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			reqs := read()

			create := campaignCreateBody(t, reqs)
			if got, present := create["urlCustomParameters"]; present {
				t.Errorf("urlCustomParameters = %#v, want the key absent: the final URL carries utm_campaign", got)
			}
			for _, r := range reqs {
				if raw, _ := json.Marshal(r.body); strings.Contains(string(raw), "utmcampaign") {
					t.Errorf("%s sent the utmcampaign custom parameter: %s", r.path, raw)
				}
			}

			var urls []string
			for _, r := range reqs {
				collectFinalURLs(r.body, &urls)
			}
			if len(urls) != ch.finalURLs {
				t.Fatalf("found %d final URLs, want %d: %v", len(urls), ch.finalURLs, urls)
			}
			for _, raw := range urls {
				u, perr := url.Parse(raw)
				if perr != nil {
					t.Fatalf("final URL %q does not parse: %v", raw, perr)
				}
				q := u.Query()
				if got := q.Get("utm_medium"); got != wantMedium[ch.kind] {
					t.Errorf("final URL %q: utm_medium = %q, want %q", raw, got, wantMedium[ch.kind])
				}
				if got := q.Get("utm_source"); got != "google" {
					t.Errorf("final URL %q: utm_source = %q, want google", raw, got)
				}
				if got := q.Get("utm_campaign"); got != "kubecon-eu-2026" {
					t.Errorf("final URL %q: utm_campaign = %q, want the event slug unchanged", raw, got)
				}
			}
		})
	}
}

// The reason no create needs the utmcampaign parameter (#828): whatever the brief carries, a
// final URL the preflight lets through has a non-empty utm_campaign of its own. The preflight
// refuses a blank event name, so the event name is the floor under the slug and the token.
func TestBuildTaggedFinalURL_AlwaysCarriesUTMCampaign(t *testing.T) {
	for name, tc := range map[string]struct {
		slug, event, token, dest, want string
	}{
		"url's own value kept":  {event: "KubeCon Europe 2026", dest: "https://events.example.org/e/?utm_campaign=own", want: "own"},
		"url's empty value":     {event: "KubeCon Europe 2026", dest: "https://events.example.org/e/?utm_campaign=", want: "KubeCon Europe 2026"},
		"token wins":            {slug: "kubecon-eu-2026", event: "KubeCon Europe 2026", token: "hs1", want: "hs1"},
		"slug without a token":  {slug: "kubecon-eu-2026", event: "KubeCon Europe 2026", want: "kubecon-eu-2026"},
		"event name, no slug":   {event: "KubeCon Europe 2026", want: "KubeCon Europe 2026"},
		"blank slug falls back": {slug: "  ", event: "KubeCon | Europe", want: "KubeCon Europe"},
	} {
		t.Run(name, func(t *testing.T) {
			in := CampaignInput{EventSlug: tc.slug, EventName: tc.event, HSToken: tc.token, Project: "cncf"}
			dest := tc.dest
			if dest == "" {
				dest = "https://events.example.org/e/"
			}
			raw, err := buildAdFinalURL(dest, in.finalURLTags(utmMediumSearch, utmContentAd))
			if err != nil {
				t.Fatalf("buildAdFinalURL: %v", err)
			}
			u, err := url.Parse(raw)
			if err != nil {
				t.Fatalf("final URL %q does not parse: %v", raw, err)
			}
			if got := u.Query()["utm_campaign"]; len(got) != 1 || got[0] != tc.want {
				t.Errorf("utm_campaign = %q, want exactly [%q] (final URL %q)", got, tc.want, raw)
			}
		})
	}
}
