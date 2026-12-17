// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// adStrengthServer answers the campaign existence check with one live campaign 555 (or campRows,
// when set via adStrengthServerWith), the ad query with adRows and the asset group query with
// agRows, routing on the FROM clause, and records every query and request it sees.
func adStrengthServer(t *testing.T, adRows, agRows []json.RawMessage) (*httptest.Server, func() []string, func() []string) {
	t.Helper()
	return adStrengthServerWith(t, []json.RawMessage{json.RawMessage(`{"campaign":{"id":"555"}}`)}, adRows, agRows)
}

func adStrengthServerWith(t *testing.T, campRows, adRows, agRows []json.RawMessage) (*httptest.Server, func() []string, func() []string) {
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
		rows := []json.RawMessage{}
		switch {
		case strings.Contains(req.Query, "FROM campaign ") && campRows != nil:
			rows = campRows
		case strings.Contains(req.Query, "FROM ad_group_ad") && adRows != nil:
			rows = adRows
		case strings.Contains(req.Query, "FROM asset_group") && agRows != nil:
			rows = agRows
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(searchResponse{Results: rows})
	}))
	t.Cleanup(srv.Close)
	return srv,
		func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), queries...) },
		func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), seen...) }
}

// adRow builds one ad query row. strength "" omits the field (an unrated ad).
func adRow(campaignID, adGroupID, adID, strength string, items ...string) json.RawMessage {
	s := ""
	if strength != "" {
		s = `,"adStrength":"` + strength + `"`
	}
	it := ""
	if len(items) > 0 {
		b, _ := json.Marshal(items)
		it = `,"actionItems":` + string(b)
	}
	return json.RawMessage(`{"campaign":{"id":"` + campaignID + `"},"adGroup":{"id":"` + adGroupID +
		`","name":"Kubernetes"},"adGroupAd":{"status":"ENABLED"` + s + it +
		`,"ad":{"id":"` + adID + `","type":"RESPONSIVE_SEARCH_AD"}}}`)
}

func assetGroupRow(campaignID, id, strength string) json.RawMessage {
	return json.RawMessage(`{"campaign":{"id":"` + campaignID + `"},"assetGroup":{"id":"` + id +
		`","name":"AG","status":"ENABLED","adStrength":"` + strength + `"}}`)
}

func TestGetAdStrength_ReadsRatingsAndSuggestions(t *testing.T) {
	srv, queries, seen := adStrengthServer(t,
		[]json.RawMessage{
			adRow("555", "11", "101", "AVERAGE", "Add more headlines", "  ", "Include popular keywords"),
			adRow("555", "12", "102", ""),
		},
		[]json.RawMessage{assetGroupRow("555", "21", "EXCELLENT")},
	)
	got, err := newAccountsTestClient(t, srv).GetAdStrength(context.Background(), "555")
	if err != nil {
		t.Fatalf("GetAdStrength: %v", err)
	}
	if len(got.Ads) != 2 || got.Truncated {
		t.Fatalf("ads = %d truncated = %v, want 2 false", len(got.Ads), got.Truncated)
	}
	a := got.Ads[0]
	if a.AdStrength == nil || *a.AdStrength != "AVERAGE" || a.AdGroupID != "11" || a.AdID != "101" || a.AdType != "RESPONSIVE_SEARCH_AD" {
		t.Errorf("first ad = %+v", a)
	}
	if want := []string{"Add more headlines", "Include popular keywords"}; strings.Join(a.ActionItems, "|") != strings.Join(want, "|") {
		t.Errorf("action items = %q, want %q (blank dropped, order kept)", a.ActionItems, want)
	}
	if got.Ads[1].AdStrength != nil {
		t.Errorf("unrated ad strength = %v, want nil: absent is not rated, never POOR", *got.Ads[1].AdStrength)
	}
	if got.Ads[1].ActionItems == nil {
		t.Error("action items nil, want an empty slice")
	}
	if len(got.AssetGroups) != 1 || *got.AssetGroups[0].AdStrength != "EXCELLENT" {
		t.Errorf("asset groups = %+v", got.AssetGroups)
	}

	q := queries()
	if len(q) != 3 {
		t.Fatalf("queries = %d, want 3", len(q))
	}
	if !strings.Contains(q[0], "FROM campaign WHERE campaign.id IN (555) AND campaign.status IN ('ENABLED', 'PAUSED')") {
		t.Errorf("campaign check = %s", q[0])
	}
	q = q[1:]
	for _, want := range []string{"ad_group_ad.ad_strength", "ad_group_ad.action_items", "campaign.id IN (555)", "ad_group_ad.status IN ('ENABLED', 'PAUSED')", "LIMIT 51"} {
		if !strings.Contains(q[0], want) {
			t.Errorf("ad query missing %q: %s", want, q[0])
		}
	}
	for _, want := range []string{"FROM asset_group", "asset_group.ad_strength", "campaign.id IN (555)"} {
		if !strings.Contains(q[1], want) {
			t.Errorf("asset group query missing %q: %s", want, q[1])
		}
	}
	for _, s := range seen() {
		if strings.Contains(s, ":mutate") {
			t.Errorf("a read issued a mutate: %s", s)
		}
	}
}

func TestGetAdStrength_RefusesARowForAnotherCampaign(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ad, ag []json.RawMessage
	}{
		{"ad row", []json.RawMessage{adRow("555", "11", "101", "GOOD"), adRow("999", "13", "103", "GOOD")}, nil},
		{"asset group row", nil, []json.RawMessage{assetGroupRow("999", "21", "GOOD")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, _ := adStrengthServer(t, tc.ad, tc.ag)
			_, err := newAccountsTestClient(t, srv).GetAdStrength(context.Background(), "555")
			if err == nil || !strings.Contains(err.Error(), "outside the requested campaign scope") {
				t.Fatalf("err = %v, want a scope refusal", err)
			}
		})
	}
}

func TestGetAdStrength_TruncatesButScopeChecksTheProbeRow(t *testing.T) {
	rows := make([]json.RawMessage, 0, maxAdStrengthRows+1)
	for i := range maxAdStrengthRows + 1 {
		rows = append(rows, adRow("555", "11", fmt.Sprint(100+i), "GOOD"))
	}
	srv, _, _ := adStrengthServer(t, rows, nil)
	got, err := newAccountsTestClient(t, srv).GetAdStrength(context.Background(), "555")
	if err != nil {
		t.Fatalf("GetAdStrength: %v", err)
	}
	if len(got.Ads) != maxAdStrengthRows || !got.Truncated {
		t.Errorf("ads = %d truncated = %v, want %d true", len(got.Ads), got.Truncated, maxAdStrengthRows)
	}

	rows[maxAdStrengthRows] = adRow("999", "11", "999", "GOOD")
	srv2, _, _ := adStrengthServer(t, rows, nil)
	if _, err := newAccountsTestClient(t, srv2).GetAdStrength(context.Background(), "555"); err == nil {
		t.Fatal("a foreign probe row was accepted; the probe must be scope-checked too")
	}
}

func TestGetAdStrength_UnknownStrengthBecomesUnknown(t *testing.T) {
	srv, _, _ := adStrengthServer(t, []json.RawMessage{adRow("555", "11", "101", "SUPERB")}, nil)
	got, err := newAccountsTestClient(t, srv).GetAdStrength(context.Background(), "555")
	if err != nil {
		t.Fatalf("GetAdStrength: %v", err)
	}
	if s := got.Ads[0].AdStrength; s == nil || *s != "UNKNOWN" {
		t.Errorf("strength = %v, want UNKNOWN for a value outside the enum", s)
	}
}

func TestGetAdStrength_RefusesBeforeContactingGoogle(t *testing.T) {
	for _, id := range []string{"", "007", "12a", "0"} {
		srv, queries, _ := adStrengthServer(t, nil, nil)
		if _, err := newAccountsTestClient(t, srv).GetAdStrength(context.Background(), id); err == nil {
			t.Errorf("id %q accepted", id)
		}
		if n := len(queries()); n != 0 {
			t.Errorf("id %q: %d queries sent, want 0", id, n)
		}
	}
}

func TestGetAdStrength_RefusesDuplicateKeys(t *testing.T) {
	row := json.RawMessage(`{"campaign":{"id":"555"},"campaign":{"id":"555"},"adGroup":{"id":"11"},"adGroupAd":{"ad":{"id":"1"}}}`)
	srv, _, _ := adStrengthServer(t, []json.RawMessage{row}, nil)
	if _, err := newAccountsTestClient(t, srv).GetAdStrength(context.Background(), "555"); err == nil {
		t.Fatal("a row with a duplicate key was accepted")
	}
}

// An absent or removed campaign is (nil, nil) — the caller reports it gone — and the ad and
// asset group reads are never sent, so it can never read as "no ads".
func TestGetAdStrength_AbsentCampaignIsNilWithoutReadingAds(t *testing.T) {
	srv, queries, _ := adStrengthServerWith(t, []json.RawMessage{}, []json.RawMessage{adRow("555", "11", "101", "GOOD")}, nil)
	got, err := newAccountsTestClient(t, srv).GetAdStrength(context.Background(), "555")
	if err != nil || got != nil {
		t.Fatalf("got %+v, %v; want nil, nil", got, err)
	}
	if n := len(queries()); n != 1 {
		t.Errorf("queries = %d, want only the campaign check", n)
	}
}

func TestGetAdStrength_RefusesAForeignCampaignRow(t *testing.T) {
	srv, _, _ := adStrengthServerWith(t, []json.RawMessage{json.RawMessage(`{"campaign":{"id":"999"}}`)}, nil, nil)
	if _, err := newAccountsTestClient(t, srv).GetAdStrength(context.Background(), "555"); err == nil {
		t.Fatal("a campaign row for another campaign was accepted")
	}
}

// #814: the ad read selects the ad's policy summary and returns its approval and review status;
// a value outside the v23 enum reads UNKNOWN, and an ad with no policy summary keeps both nil.
func TestGetAdStrength_ReadsPolicySummary(t *testing.T) {
	withPolicy := json.RawMessage(`{"campaign":{"id":"555"},"adGroup":{"id":"11","name":"K8s"},
		"adGroupAd":{"status":"ENABLED","policySummary":{"approvalStatus":"DISAPPROVED","reviewStatus":"SOMETHING_NEW"},
		"ad":{"id":"101","type":"RESPONSIVE_SEARCH_AD"}}}`)
	srv, queries, _ := adStrengthServer(t, []json.RawMessage{withPolicy, adRow("555", "12", "102", "")}, nil)
	got, err := newAccountsTestClient(t, srv).GetAdStrength(context.Background(), "555")
	if err != nil {
		t.Fatalf("GetAdStrength: %v", err)
	}
	a, b := got.Ads[0], got.Ads[1]
	if a.ApprovalStatus == nil || *a.ApprovalStatus != "DISAPPROVED" || a.ReviewStatus == nil || *a.ReviewStatus != "UNKNOWN" {
		t.Errorf("policy = %v / %v, want DISAPPROVED / UNKNOWN", a.ApprovalStatus, a.ReviewStatus)
	}
	if b.ApprovalStatus != nil || b.ReviewStatus != nil {
		t.Errorf("ad with no policy summary = %v / %v, want nil / nil", b.ApprovalStatus, b.ReviewStatus)
	}
	q := queries()[1]
	for _, want := range []string{"ad_group_ad.policy_summary.approval_status", "ad_group_ad.policy_summary.review_status"} {
		if !strings.Contains(q, want) {
			t.Errorf("ad query missing %q: %s", want, q)
		}
	}
}
