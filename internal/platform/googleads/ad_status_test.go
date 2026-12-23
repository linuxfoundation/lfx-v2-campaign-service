// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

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
)

// adStatusServer fakes the campaign read, the ad read and adGroupAds:mutate. adRows are the
// ad_group_ad rows; mutateStatus and mutateBody shape the mutate's answer. It returns the
// mutate bodies received.
func adStatusServer(t *testing.T, campaign string, adRows []string, mutateStatus int, mutateBody string) (*httptest.Server, func() []string) {
	t.Helper()
	var (
		mu      sync.Mutex
		mutates []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if writeAccountsToken(w, r) {
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "adGroupAds:mutate") {
			mu.Lock()
			mutates = append(mutates, string(body))
			mu.Unlock()
			if mutateStatus != 0 {
				w.WriteHeader(mutateStatus)
			}
			_, _ = io.WriteString(w, mutateBody)
			return
		}
		var req searchRequest
		_ = json.Unmarshal(body, &req)
		rows := []string{}
		switch {
		case strings.Contains(req.Query, "FROM ad_group_ad"):
			// Like GAQL, a REMOVED ad (or ad group) is returned only when the query opts it in.
			optIn := strings.Contains(req.Query, "ad_group.status IN ('ENABLED', 'PAUSED', 'REMOVED')") &&
				strings.Contains(req.Query, "ad_group_ad.status IN ('ENABLED', 'PAUSED', 'REMOVED')")
			for _, row := range adRows {
				if optIn || !strings.Contains(row, `"REMOVED"`) {
					rows = append(rows, row)
				}
			}
		case campaign != "":
			rows = []string{campaign}
		}
		_, _ = io.WriteString(w, `{"results":[`+strings.Join(rows, ",")+`]}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), mutates...)
	}
}

const adStatusCampaignRow = `{"campaign":{"id":"555","status":"ENABLED","advertisingChannelType":"SEARCH"}}`

func adStatusRow(campaign, group, ad, status string) string {
	return `{"campaign":{"id":"` + campaign + `"},"adGroup":{"id":"` + group + `","name":"G","status":"ENABLED"},"adGroupAd":{"status":"` + status + `","ad":{"id":"` + ad + `","type":"RESPONSIVE_SEARCH_AD"}}}`
}

func TestListCampaignAds_ReadsEveryAd(t *testing.T) {
	srv, _ := adStatusServer(t, adStatusCampaignRow, []string{adStatusRow("555", "11", "21", "ENABLED"), adStatusRow("555", "11", "22", "REMOVED")}, 0, "")
	got, err := newAccountsTestClient(t, srv).ListCampaignAds(context.Background(), "555")
	if err != nil {
		t.Fatalf("ListCampaignAds: %v", err)
	}
	if got.Status != "ENABLED" || got.ChannelType != "SEARCH" || len(got.Ads) != 2 ||
		got.Ads[0].AdID != "21" || got.Ads[0].Status != "ENABLED" || got.Ads[1].Status != "REMOVED" || got.Ads[0].AdType != "RESPONSIVE_SEARCH_AD" {
		t.Fatalf("got %+v", got)
	}
}

func TestListCampaignAds_NoCampaignIsAbsent(t *testing.T) {
	srv, _ := adStatusServer(t, "", nil, 0, "")
	got, err := newAccountsTestClient(t, srv).ListCampaignAds(context.Background(), "555")
	if err != nil || got != nil {
		t.Fatalf("got %+v, %v; want nil, nil", got, err)
	}
}

// TestListCampaignAds_RefusesUntrustedRows: an ad of another campaign, a non-numeric id or a
// repeated ad would let the lever or the campaign resume decide on the wrong set.
func TestListCampaignAds_RefusesUntrustedRows(t *testing.T) {
	cases := map[string][]string{
		"another campaign":   {adStatusRow("556", "11", "21", "ENABLED")},
		"non-numeric ad id":  {adStatusRow("555", "11", "2x", "ENABLED")},
		"repeated ad":        {adStatusRow("555", "11", "21", "ENABLED"), adStatusRow("555", "11", "21", "PAUSED")},
		"duplicate json key": {`{"campaign":{"id":"555","id":"555"},"adGroup":{"id":"11"},"adGroupAd":{"status":"ENABLED","ad":{"id":"21"}}}`},
	}
	for name, rows := range cases {
		t.Run(name, func(t *testing.T) {
			srv, _ := adStatusServer(t, adStatusCampaignRow, rows, 0, "")
			if got, err := newAccountsTestClient(t, srv).ListCampaignAds(context.Background(), "555"); err == nil {
				t.Fatalf("got %+v, want refused", got)
			}
		})
	}
}

func TestUpdateAdStatus_OneStatusOnlyMutate(t *testing.T) {
	srv, mutates := adStatusServer(t, "", nil, 0, `{"results":[{"resourceName":"customers/1234567890/adGroupAds/11~21"}]}`)
	if err := newAccountsTestClient(t, srv).UpdateAdStatus(context.Background(), "11", "21", StatusPaused); err != nil {
		t.Fatalf("UpdateAdStatus: %v", err)
	}
	m := mutates()
	if len(m) != 1 || !strings.Contains(m[0], `"resourceName":"customers/1234567890/adGroupAds/11~21"`) ||
		!strings.Contains(m[0], `"status":"PAUSED"`) || !strings.Contains(m[0], `"updateMask":"status"`) {
		t.Fatalf("mutates = %v", m)
	}
}

func TestUpdateAdStatus_Outcomes(t *testing.T) {
	t.Run("definite 400 is refused", func(t *testing.T) {
		srv, _ := adStatusServer(t, "", nil, http.StatusBadRequest, `{"error":{"code":400,"status":"INVALID_ARGUMENT"}}`)
		err := newAccountsTestClient(t, srv).UpdateAdStatus(context.Background(), "11", "21", StatusPaused)
		if !errors.Is(err, ErrAdStatusRefused) || IsOutcomeUnconfirmed(err) {
			t.Fatalf("err = %v, want a definite refusal", err)
		}
	})
	t.Run("2xx for another ad is unconfirmed", func(t *testing.T) {
		srv, _ := adStatusServer(t, "", nil, 0, `{"results":[{"resourceName":"customers/1234567890/adGroupAds/11~22"}]}`)
		err := newAccountsTestClient(t, srv).UpdateAdStatus(context.Background(), "11", "21", StatusPaused)
		if !IsOutcomeUnconfirmed(err) {
			t.Fatalf("err = %v, want unconfirmed", err)
		}
	})
	t.Run("5xx is unconfirmed", func(t *testing.T) {
		srv, _ := adStatusServer(t, "", nil, http.StatusInternalServerError, `{}`)
		err := newAccountsTestClient(t, srv).UpdateAdStatus(context.Background(), "11", "21", StatusPaused)
		if !IsOutcomeUnconfirmed(err) || errors.Is(err, ErrAdStatusRefused) {
			t.Fatalf("err = %v, want unconfirmed", err)
		}
	})
}

// TestUpdateAdGroupsAndAdsStatus_NoAdsGroupSendsNoAd: a group whose every ad is held is enabled
// alone, and a cascade of only such groups sends no adGroupAds:mutate.
func TestUpdateAdGroupsAndAdsStatus_NoAdsGroupSendsNoAd(t *testing.T) {
	var paths []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if writeAccountsToken(w, r) {
			return
		}
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/adGroups/11"}]}`)
	}))
	t.Cleanup(srv.Close)
	c := newAccountsTestClient(t, srv)
	if err := c.UpdateAdGroupsAndAdsStatus(context.Background(), []AdGroupStatusTarget{{AdGroupID: "11", NoAds: true}}, StatusEnabled); err != nil {
		t.Fatalf("UpdateAdGroupsAndAdsStatus: %v", err)
	}
	mu.Lock()
	sent := append([]string(nil), paths...)
	mu.Unlock()
	for _, p := range sent {
		if strings.Contains(p, "adGroupAds:mutate") {
			t.Fatalf("an ad mutate was sent for a NoAds group: %v", sent)
		}
	}
	if err := c.UpdateAdGroupsAndAdsStatus(context.Background(), []AdGroupStatusTarget{{AdGroupID: "11", AdIDs: []string{"21"}, NoAds: true}}, StatusEnabled); err == nil {
		t.Fatal("NoAds with ad ids was accepted")
	}
}
