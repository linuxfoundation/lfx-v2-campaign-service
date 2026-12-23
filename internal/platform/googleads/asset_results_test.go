// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// assetResultsServer answers the campaign check with campRows and either asset query with rows,
// routing on the view, and records every query and request it sees.
func assetResultsServer(t *testing.T, campRows, rows []json.RawMessage) (*httptest.Server, func() []string, func() []string) {
	t.Helper()
	var (
		mu      sync.Mutex
		queries []string
		seen    []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if writeAccountsToken(w, r) {
			return
		}
		var req searchRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decoding search request: %v", err)
		}
		mu.Lock()
		queries = append(queries, req.Query)
		mu.Unlock()
		out := []json.RawMessage{}
		switch {
		case (strings.Contains(req.Query, "FROM ad_group_ad_asset_view") || strings.Contains(req.Query, "FROM asset_group_asset")) && rows != nil:
			out = rows
		case strings.Contains(req.Query, "FROM campaign ") && campRows != nil:
			out = campRows
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(searchResponse{Results: out})
	}))
	t.Cleanup(srv.Close)
	return srv,
		func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), queries...) },
		func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), seen...) }
}

// adAssetRow builds one ad_group_ad_asset_view row; extra is spliced into the view block.
func adAssetRow(campaignID, adID, assetID, fieldType string, impressions int, extra string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"campaign":{"id":%q},"adGroup":{"id":"11"},"adGroupAd":{"ad":{"id":%q}},`+
		`"customer":{"currencyCode":"USD"},"asset":{"id":%q,"type":"TEXT","textAsset":{"text":"Headline %s"}},`+
		`"adGroupAdAssetView":{"fieldType":%q%s},`+
		`"metrics":{"impressions":"%d","clicks":"7","costMicros":"2500000","conversions":0.5}}`,
		campaignID, adID, assetID, assetID, fieldType, extra, impressions))
}

// groupAssetRow builds one asset_group_asset row.
func groupAssetRow(campaignID, groupID, assetID, fieldType string, impressions int) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"campaign":{"id":%q},"assetGroup":{"id":%q},"customer":{"currencyCode":"USD"},`+
		`"asset":{"id":%q,"type":"IMAGE","name":"Hero","imageAsset":{"fullSize":{"url":"https://img.example/%s"}}},`+
		`"assetGroupAsset":{"fieldType":%q,"status":"ENABLED"},`+
		`"metrics":{"impressions":"%d","clicks":"3","costMicros":"900000","conversions":1}}`,
		campaignID, groupID, assetID, assetID, fieldType, impressions))
}

func TestGetAssetResults_SearchAndDemandGenReadTheAdAssetView(t *testing.T) {
	for _, channel := range []string{"SEARCH", "DEMAND_GEN"} {
		srv, queries, seen := assetResultsServer(t, liveCampaignOfType(channel), []json.RawMessage{
			adAssetRow("555", "21", "301", "HEADLINE", 90, `,"performanceLabel":"BEST","pinnedField":"HEADLINE_1","enabled":true`),
			// Omitted enums and bool: UNSPECIFIED label, not pinned, enabled false (proto3 zero values).
			adAssetRow("555", "21", "302", "DESCRIPTION", 40, ``),
			adAssetRow("555", "21", "303", "HEADLINE", 30, `,"pinnedField":"UNSPECIFIED","enabled":true`),
		})
		got, err := newAccountsTestClient(t, srv).GetAssetResults(context.Background(), "555", searchTermsWindow)
		if err != nil {
			t.Fatalf("%s: GetAssetResults: %v", channel, err)
		}
		if got.CampaignType != channel || got.Source != AssetResultSourceAdView || strings.Join(got.MissingFields, ",") != "asset_group_id,status" ||
			got.Currency != "USD" || len(got.Rows) != 3 || got.Truncated {
			t.Fatalf("%s: got %+v", channel, got)
		}
		r := got.Rows[0]
		if r.AssetID != "301" || r.AssetType != "TEXT" || r.FieldType != "HEADLINE" || r.Text != "Headline 301" || r.AdGroupID != "11" ||
			r.AdID != "21" || r.AssetGroupID != "" || r.Status != "" || r.PerformanceLabel != "BEST" || r.PinnedField != "HEADLINE_1" ||
			r.Enabled == nil || !*r.Enabled || r.Impressions != 90 || r.Clicks != 7 || r.CostMicros != 2500000 || r.Conversions != 0.5 {
			t.Errorf("%s: first row = %+v", channel, r)
		}
		if r := got.Rows[1]; r.PerformanceLabel != "UNSPECIFIED" || r.PinnedField != "" || r.Enabled == nil || *r.Enabled {
			t.Errorf("%s: omitted enums = %+v", channel, r)
		}
		if r := got.Rows[2]; r.PinnedField != "" {
			t.Errorf("%s: UNSPECIFIED pin = %q, want absent", channel, r.PinnedField)
		}
		want := "SELECT campaign.id, ad_group.id, ad_group_ad.ad.id, customer.currency_code, asset.id, asset.type, asset.name, " +
			"asset.text_asset.text, asset.image_asset.full_size.url, asset.youtube_video_asset.youtube_video_id, " +
			"ad_group_ad_asset_view.field_type, ad_group_ad_asset_view.performance_label, ad_group_ad_asset_view.pinned_field, " +
			"ad_group_ad_asset_view.enabled, metrics.impressions, metrics.clicks, metrics.cost_micros, metrics.conversions " +
			"FROM ad_group_ad_asset_view WHERE segments.date BETWEEN '2026-11-20' AND '2026-12-19' AND campaign.id IN (555) " +
			"ORDER BY metrics.impressions DESC, ad_group.id, ad_group_ad.ad.id, asset.id, ad_group_ad_asset_view.field_type LIMIT 201"
		if q := queries(); len(q) != 2 || q[1] != want {
			t.Errorf("%s: queries = %q\nwant %s", channel, q, want)
		}
		for _, s := range seen() {
			if strings.Contains(s, ":mutate") {
				t.Errorf("a read issued a mutate: %s", s)
			}
		}
	}
}

// asset_group_asset has no performance label, ad or pin at v26: those stay empty and are named in
// MissingFields, never reported as UNSPECIFIED or false.
func TestGetAssetResults_PMaxReadsAssetGroupAsset(t *testing.T) {
	srv, queries, _ := assetResultsServer(t, liveCampaignOfType("PERFORMANCE_MAX"), []json.RawMessage{
		groupAssetRow("555", "61", "401", "MARKETING_IMAGE", 50),
		groupAssetRow("555", "62", "401", "MARKETING_IMAGE", 20),
	})
	got, err := newAccountsTestClient(t, srv).GetAssetResults(context.Background(), "555", searchTermsWindow)
	if err != nil {
		t.Fatalf("GetAssetResults: %v", err)
	}
	if got.Source != AssetResultSourceGroupView || strings.Join(got.MissingFields, ",") != "ad_group_id,ad_id,performance_label,pinned_field,enabled" ||
		len(got.Rows) != 2 {
		t.Fatalf("got %+v", got)
	}
	r := got.Rows[0]
	if r.AssetGroupID != "61" || r.Status != "ENABLED" || r.ImageURL != "https://img.example/401" || r.Name != "Hero" ||
		r.AdGroupID != "" || r.AdID != "" || r.PerformanceLabel != "" || r.PinnedField != "" || r.Enabled != nil || r.CostMicros != 900000 {
		t.Errorf("row = %+v", r)
	}
	want := "SELECT campaign.id, asset_group.id, customer.currency_code, asset.id, asset.type, asset.name, asset.text_asset.text, " +
		"asset.image_asset.full_size.url, asset.youtube_video_asset.youtube_video_id, asset_group_asset.field_type, " +
		"asset_group_asset.status, metrics.impressions, metrics.clicks, metrics.cost_micros, metrics.conversions " +
		"FROM asset_group_asset WHERE segments.date BETWEEN '2026-11-20' AND '2026-12-19' AND campaign.id IN (555) " +
		"ORDER BY metrics.impressions DESC, asset_group.id, asset.id, asset_group_asset.field_type LIMIT 201"
	if q := queries(); len(q) != 2 || q[1] != want {
		t.Errorf("queries = %q\nwant %s", q, want)
	}
}

func TestGetAssetResults_TruncatesAtTheCap(t *testing.T) {
	rows := make([]json.RawMessage, 0, maxAssetResultRows+1)
	for i := range maxAssetResultRows + 1 {
		rows = append(rows, adAssetRow("555", "21", fmt.Sprint(1000+i), "HEADLINE", 1000-i, ""))
	}
	srv, _, _ := assetResultsServer(t, liveCampaignOfType("SEARCH"), rows)
	got, err := newAccountsTestClient(t, srv).GetAssetResults(context.Background(), "555", searchTermsWindow)
	if err != nil || !got.Truncated || len(got.Rows) != maxAssetResultRows {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestGetAssetResults_RefusesDisplayAndOtherTypesBeforeTheRead(t *testing.T) {
	for _, tc := range []struct {
		channel string
		display bool
	}{{"DISPLAY", true}, {"VIDEO", false}, {"SHOPPING", false}} {
		srv, queries, _ := assetResultsServer(t, liveCampaignOfType(tc.channel), nil)
		_, err := newAccountsTestClient(t, srv).GetAssetResults(context.Background(), "555", searchTermsWindow)
		if !errors.Is(err, ErrAssetResultsCampaignType) || errors.Is(err, ErrAssetResultsDisplay) != tc.display {
			t.Errorf("%s: err = %v", tc.channel, err)
		}
		if n := len(queries()); n != 1 {
			t.Errorf("%s: queries = %d, want only the campaign check", tc.channel, n)
		}
	}
}

func TestGetAssetResults_AbsentCampaignIsNil(t *testing.T) {
	srv, queries, _ := assetResultsServer(t, []json.RawMessage{}, nil)
	got, err := newAccountsTestClient(t, srv).GetAssetResults(context.Background(), "555", searchTermsWindow)
	if err != nil || got != nil || len(queries()) != 1 {
		t.Fatalf("got %+v, %v; want nil, nil after only the campaign check", got, err)
	}
}

func TestGetAssetResults_RefusesUntrustedRows(t *testing.T) {
	pmax := liveCampaignOfType("PERFORMANCE_MAX")
	for _, tc := range []struct {
		name string
		camp []json.RawMessage
		rows []json.RawMessage
		want string
	}{
		{"no channel type", []json.RawMessage{json.RawMessage(`{"campaign":{"id":"555"}}`)}, nil, "no advertising channel type"},
		{"another campaign", nil, []json.RawMessage{adAssetRow("555", "21", "301", "HEADLINE", 5, ""), adAssetRow("999", "21", "302", "HEADLINE", 4, "")}, "outside the requested campaign scope"},
		{"same asset twice in one slot", nil, []json.RawMessage{adAssetRow("555", "21", "301", "HEADLINE", 5, ""), adAssetRow("555", "21", "301", "HEADLINE", 4, "")}, "repeats an asset"},
		{"same PMax asset twice in one slot", pmax, []json.RawMessage{groupAssetRow("555", "61", "401", "LOGO", 5), groupAssetRow("555", "61", "401", "LOGO", 4)}, "repeats an asset"},
		{"no asset id", nil, []json.RawMessage{adAssetRow("555", "21", "", "HEADLINE", 5, "")}, "no canonical asset id"},
		{"no ad id", nil, []json.RawMessage{adAssetRow("555", "", "301", "HEADLINE", 5, "")}, "no canonical ad group or ad id"},
		{"no asset group id", pmax, []json.RawMessage{groupAssetRow("555", "", "401", "LOGO", 5)}, "no canonical asset group id"},
		{"negative metric", nil, []json.RawMessage{adAssetRow("555", "21", "301", "HEADLINE", -1, "")}, "negative metric"},
		{"duplicate key", nil, []json.RawMessage{json.RawMessage(`{"campaign":{"id":"555"},"campaign":{"id":"555"}}`)}, "same JSON key twice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			camp := tc.camp
			if camp == nil {
				camp = liveCampaignOfType("SEARCH")
			}
			srv, _, _ := assetResultsServer(t, camp, tc.rows)
			_, err := newAccountsTestClient(t, srv).GetAssetResults(context.Background(), "555", searchTermsWindow)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestGetAssetResults_RefusesBeforeContactingGoogle(t *testing.T) {
	for _, id := range []string{"", "007", "12a", "0"} {
		srv, queries, _ := assetResultsServer(t, liveCampaignOfType("SEARCH"), nil)
		if _, err := newAccountsTestClient(t, srv).GetAssetResults(context.Background(), id, searchTermsWindow); err == nil {
			t.Errorf("id %q accepted", id)
		}
		if n := len(queries()); n != 0 {
			t.Errorf("id %q: %d queries sent, want 0", id, n)
		}
	}
}

func TestGetAssetResults_MixedOrNoCurrencyIsAbsent(t *testing.T) {
	eur := json.RawMessage(strings.Replace(string(adAssetRow("555", "21", "302", "HEADLINE", 4, "")), "USD", "EUR", 1))
	for name, rows := range map[string][]json.RawMessage{
		"mixed":   {adAssetRow("555", "21", "301", "HEADLINE", 5, ""), eur},
		"no rows": {},
	} {
		srv, _, _ := assetResultsServer(t, liveCampaignOfType("SEARCH"), rows)
		got, err := newAccountsTestClient(t, srv).GetAssetResults(context.Background(), "555", searchTermsWindow)
		if err != nil || got.Currency != "" {
			t.Errorf("%s: currency = %+v, err = %v; want absent", name, got, err)
		}
	}
}

// Rows with equal impressions are published by ad group, ad, asset and slot, whatever order
// Google used.
func TestGetAssetResults_BreaksImpressionTies(t *testing.T) {
	srv, _, _ := assetResultsServer(t, liveCampaignOfType("SEARCH"), []json.RawMessage{
		adAssetRow("555", "21", "303", "HEADLINE", 5, ""),
		adAssetRow("555", "21", "301", "HEADLINE", 5, ""),
		adAssetRow("555", "21", "302", "DESCRIPTION", 9, ""),
	})
	got, err := newAccountsTestClient(t, srv).GetAssetResults(context.Background(), "555", searchTermsWindow)
	if err != nil {
		t.Fatalf("GetAssetResults: %v", err)
	}
	var order []string
	for _, r := range got.Rows {
		order = append(order, r.AssetID)
	}
	if strings.Join(order, ",") != "302,301,303" {
		t.Errorf("order = %v, want 302 then the ties by asset id", order)
	}
}
