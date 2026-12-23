// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// ─── conversion performance (#938) ───

const liConversionAnalyticsJSON = `{"elements":[` +
	`{"pivotValues":["urn:lla:llaPartnerConversion:104004"],"externalWebsiteConversions":3,"conversionValueInLocalCurrency":"30.00"},` +
	`{"pivotValues":["urn:lla:llaPartnerConversion:104012"],"externalWebsiteConversions":12,"externalWebsitePostClickConversions":10,"externalWebsitePostViewConversions":2}]}`

// The account's rules: 104012 is named, 104004 is not on the list (another account's or deleted).
const liConversionRulesJSON = `{"elements":[` +
	`{"id":104012,"name":"KubeCon registration","type":"REGISTRATION","enabled":true,"account":"urn:li:sponsoredAccount:123456789"},` +
	`{"id":104099,"name":"Unused rule","type":"LEAD","enabled":false,"account":"urn:li:sponsoredAccount:123456789"}]}`

// One analytics read, one conversion-rules read (the names) and one ad account read (the
// currency), rows carried onto the model with the names resolved where the account holds the rule.
func TestLinkedIn_ReadConversionPerformance_ReadsTheCampaignsRules(t *testing.T) {
	d, api := liLeverDispatcher(t, map[string]settingsRoute{
		"/adAnalytics": {status: 200, body: liConversionAnalyticsJSON},
		"/conversions": {status: 200, body: liConversionRulesJSON},
		liAccountPath:  {status: 200, body: `{"id":123456789,"currency":"EUR"}`},
	})
	perf, err := d.ReadConversionPerformance(context.Background(), "proj", model.ProviderLinkedInAds, liRow(), model.TrailingDays(30))
	if err != nil {
		t.Fatalf("ReadConversionPerformance: %v", err)
	}
	reqs := api.requests()
	if len(reqs) != 3 || reqs[0].Path != "/adAnalytics" || reqs[1].Path != "/conversions" || reqs[2].Path != liAccountPath {
		t.Fatalf("requests = %+v, want analytics, conversions, then the account", reqs)
	}
	for _, r := range reqs {
		if r.Method != http.MethodGet {
			t.Fatalf("a %s was sent; the read must only GET", r.Method)
		}
	}
	if perf.CampaignID != "camp-1" || perf.PlatformCampaignID != "777" || perf.Days != 30 || perf.Currency != "EUR" || perf.ReadAt.IsZero() {
		t.Errorf("envelope = %+v", perf)
	}
	if len(perf.Rules) != 2 || perf.Rules[0].RuleID != "104012" || perf.Rules[1].RuleID != "104004" {
		t.Fatalf("rules = %+v, want 104012 then 104004", perf.Rules)
	}
	r := perf.Rules[0]
	if r.RuleName != "KubeCon registration" || *r.Conversions != 12 || *r.PostClickConversions != 10 || *r.PostViewConversions != 2 || r.Value != nil {
		t.Errorf("rule 104012 = %+v", r)
	}
	if perf.Rules[1].RuleName != "" || *perf.Rules[1].Value != 30 {
		t.Errorf("rule 104004 = %+v, want no name (not on the account's list) and value 30", perf.Rules[1])
	}
}

// Failed name and currency reads leave both absent and do not fail the rules.
func TestLinkedIn_ReadConversionPerformance_NameAndCurrencyFailuresKeepTheRows(t *testing.T) {
	d, _ := liLeverDispatcher(t, map[string]settingsRoute{
		"/adAnalytics": {status: 200, body: liConversionAnalyticsJSON},
		"/conversions": {status: 500, body: `{}`},
		liAccountPath:  {status: 500, body: `{}`},
	})
	perf, err := d.ReadConversionPerformance(context.Background(), "proj", model.ProviderLinkedInAds, liRow(), model.TrailingDays(7))
	if err != nil || perf.Currency != "" || len(perf.Rules) != 2 || perf.Rules[0].RuleName != "" {
		t.Fatalf("got %+v, %v; want both rows, no names and no currency", perf, err)
	}
}

// No rule reported: no name or currency read follows.
func TestLinkedIn_ReadConversionPerformance_EmptyMakesOneRequest(t *testing.T) {
	d, api := liLeverDispatcher(t, map[string]settingsRoute{"/adAnalytics": {status: 200, body: `{"elements":[]}`}})
	perf, err := d.ReadConversionPerformance(context.Background(), "proj", model.ProviderLinkedInAds, liRow(), model.TrailingDays(30))
	if err != nil || perf == nil || perf.Rules == nil || len(perf.Rules) != 0 {
		t.Fatalf("got %+v, %v; want a non-nil empty list", perf, err)
	}
	if n := len(api.requests()); n != 1 {
		t.Errorf("requests = %d, want 1", n)
	}
}

// Provenance is checked before LinkedIn is contacted.
func TestLinkedIn_ReadConversionPerformance_ProvenanceRefusedBeforeAnyRequest(t *testing.T) {
	unrecorded := liRow()
	unrecorded.Result = []byte(`{"campaignId":"777"}`)
	other := liRow()
	other.Result = []byte(`{"accountId":"987654321","campaignId":"777"}`)
	badID := liRow()
	badID.PlatformCampaignID = "urn:li:sponsoredCampaign:777"
	for name, tc := range map[string]struct {
		row  *model.Campaign
		want error
	}{
		"unrecorded account": {unrecorded, domain.ErrCampaignProvenanceUnknown},
		"other account":      {other, domain.ErrCampaignAccountMismatch},
		"non-canonical id":   {badID, domain.ErrCampaignUpstreamIdentityMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			d, api := liLeverDispatcher(t, map[string]settingsRoute{"/adAnalytics": {status: 200, body: liConversionAnalyticsJSON}})
			_, err := d.ReadConversionPerformance(context.Background(), "proj", model.ProviderLinkedInAds, tc.row, model.TrailingDays(30))
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			for _, r := range api.requests() {
				if r.Path == "/adAnalytics" {
					t.Fatalf("LinkedIn analytics was read: %+v", api.requests())
				}
			}
		})
	}
}

// An upstream failure is an error the service answers 503 (it matches none of the domain arms).
func TestLinkedIn_ReadConversionPerformance_UpstreamFailure(t *testing.T) {
	d, _ := liLeverDispatcher(t, map[string]settingsRoute{"/adAnalytics": {status: 502, body: `{}`}})
	_, err := d.ReadConversionPerformance(context.Background(), "proj", model.ProviderLinkedInAds, liRow(), model.TrailingDays(30))
	if err == nil || errors.Is(err, domain.ErrConnectionNotUsable) || errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want a plain upstream error", err)
	}
}
