// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// gAssetLink is one campaign-level link of campaign 777 on the fake.
type gAssetLink struct {
	field  string // SITELINK, CALLOUT, STRUCTURED_SNIPPET
	text   string // link text, callout text, or snippet header
	url    string // sitelink final URL
	values []string
	status string // "" is ENABLED
	source string // "" is ADVERTISER
}

// gAssetsFake is a fake Google Ads API: campaign 777 with channel, and campaign-level asset
// links that a googleAds:mutate applies (asset creates, link creates, link removes) unless
// applyWrites is false.
type gAssetsFake struct {
	mu          sync.Mutex
	channel     string
	status      string
	links       map[string]gAssetLink // asset id -> link
	nextAsset   int
	mutates     []string
	mutateCode  int
	applyWrites bool
}

func newGAssetsFake(channel string, links ...gAssetLink) *gAssetsFake {
	f := &gAssetsFake{channel: channel, status: "PAUSED", links: map[string]gAssetLink{}, nextAsset: 900, applyWrites: true}
	for i, l := range links {
		f.links[fmt.Sprint(500+i)] = l
	}
	return f
}

func (f *gAssetsFake) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.mutates...)
}

func (f *gAssetsFake) rows() string {
	ids := make([]string, 0, len(f.links))
	for id := range f.links {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	rows := []string{}
	for _, id := range ids {
		l := f.links[id]
		status, source := l.status, l.source
		if status == "" {
			status = "ENABLED"
		}
		if source == "" {
			source = "ADVERTISER"
		}
		asset := map[string]any{"id": id}
		switch l.field {
		case "SITELINK":
			asset["finalUrls"] = []string{l.url}
			asset["sitelinkAsset"] = map[string]any{"linkText": l.text}
		case "CALLOUT":
			asset["calloutAsset"] = map[string]any{"calloutText": l.text}
		default:
			asset["structuredSnippetAsset"] = map[string]any{"header": l.text, "values": l.values}
		}
		out, _ := json.Marshal(map[string]any{"campaign": map[string]any{"id": "777"},
			"campaignAsset": map[string]any{"resourceName": "customers/1234567890/campaignAssets/777~" + id + "~" + l.field, "fieldType": l.field, "status": status, "source": source},
			"asset":         asset})
		rows = append(rows, string(out))
	}
	return `{"results":[` + strings.Join(rows, ",") + `]}`
}

// apply handles one googleAds:mutate body and returns its response.
func (f *gAssetsFake) apply(body []byte) string {
	var req struct {
		MutateOperations []struct {
			AssetOperation *struct {
				Create struct {
					ResourceName  string   `json:"resourceName"`
					FinalURLs     []string `json:"finalUrls"`
					SitelinkAsset *struct {
						LinkText string `json:"linkText"`
					} `json:"sitelinkAsset"`
					CalloutAsset *struct {
						CalloutText string `json:"calloutText"`
					} `json:"calloutAsset"`
					StructuredSnippetAsset *struct {
						Header string   `json:"header"`
						Values []string `json:"values"`
					} `json:"structuredSnippetAsset"`
				} `json:"create"`
			} `json:"assetOperation"`
			CampaignAssetOperation *struct {
				Create *struct {
					Asset     string `json:"asset"`
					FieldType string `json:"fieldType"`
				} `json:"create"`
				Remove string `json:"remove"`
			} `json:"campaignAssetOperation"`
		} `json:"mutateOperations"`
	}
	_ = json.Unmarshal(body, &req)
	temp := map[string]string{} // temp name -> asset id
	created := map[string]gAssetLink{}
	results := []string{}
	for _, op := range req.MutateOperations {
		switch {
		case op.AssetOperation != nil:
			c := op.AssetOperation.Create
			f.nextAsset++
			id := fmt.Sprint(f.nextAsset)
			temp[c.ResourceName] = id
			l := gAssetLink{}
			switch {
			case c.SitelinkAsset != nil:
				l = gAssetLink{field: "SITELINK", text: c.SitelinkAsset.LinkText, url: c.FinalURLs[0]}
			case c.CalloutAsset != nil:
				l = gAssetLink{field: "CALLOUT", text: c.CalloutAsset.CalloutText}
			case c.StructuredSnippetAsset != nil:
				l = gAssetLink{field: "STRUCTURED_SNIPPET", text: c.StructuredSnippetAsset.Header, values: c.StructuredSnippetAsset.Values}
			}
			created[id] = l
			results = append(results, `{"assetResult":{"resourceName":"customers/1234567890/assets/`+id+`"}}`)
		case op.CampaignAssetOperation.Create != nil:
			id := temp[op.CampaignAssetOperation.Create.Asset]
			if f.applyWrites {
				f.links[id] = created[id]
			}
			results = append(results, `{"campaignAssetResult":{"resourceName":"customers/1234567890/campaignAssets/777~`+id+`~`+op.CampaignAssetOperation.Create.FieldType+`"}}`)
		default:
			name := op.CampaignAssetOperation.Remove
			if f.applyWrites {
				parts := strings.Split(name[strings.LastIndex(name, "/")+1:], "~")
				delete(f.links, parts[1])
			}
			results = append(results, `{"campaignAssetResult":{"resourceName":"`+name+`"}}`)
		}
	}
	return `{"mutateOperationResponses":[` + strings.Join(results, ",") + `]}`
}

func (f *gAssetsFake) serve(t *testing.T) *GoogleAdsDispatcher {
	t.Helper()
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		f.mu.Lock()
		defer f.mu.Unlock()
		if strings.Contains(r.URL.Path, "googleAds:mutate") {
			f.mutates = append(f.mutates, string(body))
			if f.mutateCode != 0 {
				w.WriteHeader(f.mutateCode)
				_, _ = io.WriteString(w, `{"error":{"code":400,"status":"INVALID_ARGUMENT"}}`)
				return
			}
			_, _ = io.WriteString(w, f.apply(body))
			return
		}
		if strings.Contains(string(body), "FROM campaign_asset") {
			_, _ = io.WriteString(w, f.rows())
			return
		}
		out, _ := json.Marshal(map[string]any{"campaign": map[string]any{"resourceName": "customers/1234567890/campaigns/777", "id": "777",
			"status": f.status, "advertisingChannelType": f.channel, "biddingStrategyType": "MANUAL_CPC"}})
		_, _ = io.WriteString(w, `{"results":[`+string(out)+`]}`)
	}))
	t.Cleanup(apiSrv.Close)
	return NewGoogleAdsDispatcher(
		fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{},
		googleads.WithTokenURL(tokenSrv.URL), googleads.WithBaseURL(apiSrv.URL),
	)
}

func gAssetsBrief() *model.CampaignBrief {
	return &model.CampaignBrief{ID: "b-42", ProjectID: "p1", EventSlug: "kubecon-na-2027", EventDetails: []byte(`{"eventName":"KubeCon NA"}`)}
}

func setCallouts(callouts ...string) model.GoogleCampaignAssetsChange {
	return model.GoogleCampaignAssetsChange{Set: map[string]bool{"callouts": true}, Callouts: callouts}
}

func TestReadGoogleCampaignAssets_ReportsLinksAndEditableTypes(t *testing.T) {
	f := newGAssetsFake("SEARCH",
		gAssetLink{field: "SITELINK", text: "Agenda", url: "https://e.example.org/a"},
		gAssetLink{field: "CALLOUT", text: "Free Wi-Fi", status: "PAUSED"},
		gAssetLink{field: "CALLOUT", text: "Auto", source: "AUTOMATICALLY_CREATED"},
		gAssetLink{field: "STRUCTURED_SNIPPET", text: "Topics", values: []string{"A", "B", "C"}})
	got, err := f.serve(t).ReadGoogleCampaignAssets(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign())
	if err != nil {
		t.Fatalf("ReadGoogleCampaignAssets: %v", err)
	}
	if len(got.Sitelinks) != 1 || got.Sitelinks[0].Text != "Agenda" || len(got.Callouts) != 1 || len(got.StructuredSnippets) != 1 || got.AutomaticLinks != 1 {
		t.Fatalf("got %+v", got)
	}
	// The paused callout keeps callouts out of the editable types.
	if !got.Editable || strings.Join(got.EditableTypes, ",") != "sitelinks,structured_snippets" {
		t.Fatalf("editable %v types %v", got.Editable, got.EditableTypes)
	}
	got, err = newGAssetsFake("DISPLAY").serve(t).ReadGoogleCampaignAssets(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign())
	if err != nil || got.Editable || len(got.EditableTypes) != 0 {
		t.Fatalf("display: got %+v err %v, want not editable", got, err)
	}
}

func TestWriteGoogleCampaignAssets_GateOffRefusesBeforeGoogle(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAssetUpdateEnabled, "")
	f := newGAssetsFake("SEARCH")
	_, err := f.serve(t).WriteGoogleCampaignAssets(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), gAssetsBrief(), setCallouts("Free"))
	if !errors.Is(err, domain.ErrGoogleAssetsRejected) || len(f.sent()) != 0 {
		t.Fatalf("err = %v, mutates = %d; want ErrGoogleAssetsRejected and none sent", err, len(f.sent()))
	}
}

// An edited sitelink is one mutate: the new asset, its link, then the old link's removal. The
// unchanged sitelink and the callouts (not sent) are left alone.
func TestWriteGoogleCampaignAssets_ReplacesAnEditedSitelinkInOneMutate(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAssetUpdateEnabled, "true")
	f := newGAssetsFake("SEARCH",
		gAssetLink{field: "SITELINK", text: "Agenda", url: "https://e.example.org/agenda?utm_campaign=x&utm_content=c&utm_medium=paid-search&utm_source=google&utm_term=t"},
		gAssetLink{field: "SITELINK", text: "Venue", url: "https://e.example.org/venue"},
		gAssetLink{field: "CALLOUT", text: "Free Wi-Fi"})
	got, err := f.serve(t).WriteGoogleCampaignAssets(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), gAssetsBrief(),
		model.GoogleCampaignAssetsChange{Set: map[string]bool{"sitelinks": true}, Sitelinks: []model.GoogleSitelink{
			{Text: "Agenda", FinalURL: "https://e.example.org/agenda?utm_campaign=x&utm_content=c&utm_medium=paid-search&utm_source=google&utm_term=t"},
			{Text: "Hotels", FinalURL: "https://e.example.org/hotels"},
		}})
	if err != nil {
		t.Fatalf("WriteGoogleCampaignAssets: %v", err)
	}
	m := f.sent()
	if len(m) != 1 {
		t.Fatalf("mutates = %d, want 1", len(m))
	}
	create := strings.Index(m[0], `"linkText":"Hotels"`)
	link := strings.Index(m[0], `"fieldType":"SITELINK"`)
	remove := strings.Index(m[0], `"remove":"customers/1234567890/campaignAssets/777~501~SITELINK"`)
	if create < 0 || link < create || remove < link || strings.Contains(m[0], "Agenda") || strings.Contains(m[0], "CALLOUT") {
		t.Fatalf("mutate = %s, want the Hotels create and link before the Venue remove, and nothing else", m[0])
	}
	if !strings.Contains(m[0], "utm_content=sitelink-kubecon-na-2027") {
		t.Fatalf("mutate = %s, want the new sitelink tagged as at create", m[0])
	}
	if got.Added != 1 || got.Removed != 1 || len(got.Sitelinks) != 2 || len(got.Callouts) != 1 {
		t.Fatalf("got %+v", got)
	}
}

func TestWriteGoogleCampaignAssets_UnchangedSendsNothing(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAssetUpdateEnabled, "true")
	f := newGAssetsFake("PERFORMANCE_MAX", gAssetLink{field: "CALLOUT", text: "Free Wi-Fi"})
	got, err := f.serve(t).WriteGoogleCampaignAssets(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), gAssetsBrief(), setCallouts("Free Wi-Fi"))
	if err != nil || len(f.sent()) != 0 || got.Added+got.Removed != 0 {
		t.Fatalf("got %+v err %v mutates %d", got, err, len(f.sent()))
	}
}

func TestWriteGoogleCampaignAssets_Refusals(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAssetUpdateEnabled, "true")
	adopted := gBidStrategyCampaign()
	adopted.Result = []byte(`{"customerId":"1234567890","campaignId":"777"}`)
	cases := []struct {
		name     string
		fake     *gAssetsFake
		campaign *model.Campaign
		change   model.GoogleCampaignAssetsChange
		want     error
	}{
		{"callouts on demand gen", newGAssetsFake("DEMAND_GEN"), gBidStrategyCampaign(), setCallouts("Free"), domain.ErrGoogleAssetsRejected},
		{"over-long callout", newGAssetsFake("SEARCH"), gBidStrategyCampaign(), setCallouts(strings.Repeat("x", 26)), domain.ErrGoogleAssetsRejected},
		{"display", newGAssetsFake("DISPLAY"), gBidStrategyCampaign(), setCallouts("Free"), domain.ErrGoogleAssetsUnwritable},
		{"removed", func() *gAssetsFake { f := newGAssetsFake("SEARCH"); f.status = "REMOVED"; return f }(), gBidStrategyCampaign(), setCallouts("Free"), domain.ErrGoogleAssetsUnwritable},
		{"adopted", newGAssetsFake("SEARCH"), adopted, setCallouts("Free"), domain.ErrGoogleAssetsUnwritable},
		{"paused callout", newGAssetsFake("SEARCH", gAssetLink{field: "CALLOUT", text: "Old", status: "PAUSED"}), gBidStrategyCampaign(), setCallouts("Free"), domain.ErrGoogleAssetsUnwritable},
		{"google refuses", func() *gAssetsFake { f := newGAssetsFake("SEARCH"); f.mutateCode = http.StatusBadRequest; return f }(), gBidStrategyCampaign(), setCallouts("Free"), domain.ErrGoogleAssetsRejected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.fake.serve(t).WriteGoogleCampaignAssets(context.Background(), "p1", model.ProviderGoogleAds, tc.campaign, gAssetsBrief(), tc.change)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			var refused interface{ AssetsRefusalReason() string }
			if !errors.As(err, &refused) || refused.AssetsRefusalReason() == "" {
				t.Fatalf("err = %v carries no client-safe reason", err)
			}
			if tc.name != "google refuses" && len(tc.fake.sent()) != 0 {
				t.Fatal("a mutate was sent for a refused change")
			}
		})
	}
}

func TestWriteGoogleCampaignAssets_UnclearOutcomesAreUnconfirmed(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAssetUpdateEnabled, "true")
	var u interface{ Unconfirmed() bool }
	// Acknowledged, but the re-read shows nothing changed.
	f := newGAssetsFake("SEARCH", gAssetLink{field: "CALLOUT", text: "Old"})
	f.applyWrites = false
	_, err := f.serve(t).WriteGoogleCampaignAssets(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), gAssetsBrief(), setCallouts("New"))
	if !errors.As(err, &u) || !u.Unconfirmed() {
		t.Fatalf("re-read mismatch: err = %v, want unconfirmed", err)
	}
	// A 5xx on the mutate may have been applied.
	f = newGAssetsFake("SEARCH", gAssetLink{field: "CALLOUT", text: "Old"})
	f.mutateCode = http.StatusInternalServerError
	_, err = f.serve(t).WriteGoogleCampaignAssets(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), gAssetsBrief(), setCallouts("New"))
	if !errors.As(err, &u) || !u.Unconfirmed() || errors.Is(err, domain.ErrGoogleAssetsRejected) {
		t.Fatalf("5xx: err = %v, want unconfirmed", err)
	}
}

// A callout change needs no sitelink tags, so a brief whose event details are gone does not block
// it; a sitelink change on that brief is refused before Google is written.
func TestWriteGoogleCampaignAssets_BriefDetailsOnlyForSitelinks(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsAssetUpdateEnabled, "true")
	bare := &model.CampaignBrief{ID: "b-42", ProjectID: "p1"}
	f := newGAssetsFake("SEARCH")
	if _, err := f.serve(t).WriteGoogleCampaignAssets(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), bare, setCallouts("Free")); err != nil {
		t.Fatalf("callouts on a brief with no event details: %v", err)
	}
	f = newGAssetsFake("SEARCH")
	_, err := f.serve(t).WriteGoogleCampaignAssets(context.Background(), "p1", model.ProviderGoogleAds, gBidStrategyCampaign(), bare,
		model.GoogleCampaignAssetsChange{Set: map[string]bool{"sitelinks": true}, Sitelinks: []model.GoogleSitelink{{Text: "Agenda", FinalURL: "https://e.example.org"}}})
	if !errors.Is(err, domain.ErrGoogleAssetsRejected) || len(f.sent()) != 0 {
		t.Fatalf("sitelinks: err = %v mutates %d, want a refusal before any write", err, len(f.sent()))
	}
}
