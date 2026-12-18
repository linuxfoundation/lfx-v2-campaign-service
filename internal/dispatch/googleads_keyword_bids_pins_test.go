// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// G8/G11 (#869): keywords[].cpcBid and headlinePins/descriptionPins in the dispatch config
// reach the criteria and ad creates. A mapper that dropped either would create a campaign
// that bids the ad group's bid on every keyword, or rotates every line, with no error.
func TestGoogleAds_KeywordBidsAndPinsReachTheAPI(t *testing.T) {
	opts, cap := servingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	cfg := json.RawMessage(`{"googleAdsConfig":{
		"budget":50,
		"keywords":[{"text":"kubecon tickets","matchType":"EXACT","cpcBid":1.5},{"text":"kubecon","matchType":"BROAD"}],
		"headlines":["KubeCon NA","Register now","Cloud native"],
		"descriptions":["Join us.","Talks and labs."],
		"headlinePins":[{"text":"KubeCon NA","pinnedField":"HEADLINE_1"}],
		"descriptionPins":[{"text":"Join us.","pinnedField":"DESCRIPTION_1"}]
	}}`)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, cfg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()

	criteria := string(cap.adGroupCriteria)
	if !strings.Contains(criteria, `"cpcBidMicros":1500000`) {
		t.Errorf("criteria body = %s, want the keyword's cpcBidMicros 1500000", criteria)
	}
	if strings.Count(criteria, "cpcBidMicros") != 1 {
		t.Errorf("criteria body = %s, want cpcBidMicros on the bid keyword only", criteria)
	}
	ad := string(cap.adGroupAd)
	for _, want := range []string{
		`{"text":"KubeCon NA","pinnedField":"HEADLINE_1"}`,
		`{"text":"Join us.","pinnedField":"DESCRIPTION_1"}`,
		`{"text":"Register now"}`,
	} {
		if !strings.Contains(ad, want) {
			t.Errorf("ad body = %s, want it to contain %s", ad, want)
		}
	}
}

// The per-ad pins in adGroups[].ads[] reach that ad's AdTextAssets through googleAdsAds, and
// an ad group keyword's cpcBid reaches its criterion.
func TestGoogleAds_AdGroupAdPinsAndKeywordBidsReachTheAPI(t *testing.T) {
	opts, cap := servingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	cfg := json.RawMessage(`{"googleAdsConfig":{
		"budget":50,
		"adGroups":[{
			"name":"Training",
			"keywords":[{"text":"cka exam","matchType":"EXACT","cpcBid":2}],
			"ads":[{
				"headlines":["Train with us","Hands-on labs","Certify"],
				"descriptions":["Learn from maintainers.","Labs included."],
				"headlinePins":[{"text":"Certify","pinnedField":"HEADLINE_3"}],
				"descriptionPins":[{"text":"Labs included.","pinnedField":"DESCRIPTION_1"}]
			}]
		}]
	}}`)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, cfg); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()

	ad := string(cap.adGroupAd)
	for _, want := range []string{
		`{"text":"Certify","pinnedField":"HEADLINE_3"}`,
		`{"text":"Labs included.","pinnedField":"DESCRIPTION_1"}`,
	} {
		if !strings.Contains(ad, want) {
			t.Errorf("ad body = %s, want it to contain %s", ad, want)
		}
	}
	if !strings.Contains(string(cap.adGroupCriteria), `"cpcBidMicros":2000000`) {
		t.Errorf("criteria body = %s, want the ad group keyword's cpcBidMicros 2000000", cap.adGroupCriteria)
	}
}
