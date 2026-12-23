// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// C9 (#1006): manual CPC on Display behind GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED.

const displayManualCPCConfig = `{"googleAdsConfig":{"budget":50,"channel":"display","biddingStrategy":"manual-cpc","cpcBid":1.5}}`

// Anything but exactly "true" keeps Display refusing manual CPC before the budget.
func TestGoogleAds_DisplayManualCPCGateOffRefuses(t *testing.T) {
	for _, env := range []string{unsetEnv, "", "false", "TRUE"} {
		t.Run("env="+env, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsDisplayManualCPCEnabled, env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(displayManualCPCConfig))
			if err == nil || !strings.Contains(err.Error(), "GOOGLE_ADS_DISPLAY_MANUAL_CPC_ENABLED") {
				t.Fatalf("err = %v, want the Display CPC bid refusal naming the flag", err)
			}
			cap.mu.Lock()
			defer cap.mu.Unlock()
			if cap.sawBudget || len(cap.campaigns) != 0 {
				t.Error("a refused manual CPC reached Google; the refusal must land before the budget")
			}
		})
	}
}

// With the flag on, the Display campaign bids manualCpc and its ad group carries the bid.
func TestGoogleAds_DisplayManualCPCReachesTheAdGroup(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsDisplayManualCPCEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(displayManualCPCConfig)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if len(cap.campaigns) != 1 || !strings.Contains(string(cap.campaigns[0]), `"manualCpc":{}`) {
		t.Fatalf("campaign create = %q, want manualCpc", cap.campaigns)
	}
	if len(cap.adGroups) != 1 || !strings.Contains(string(cap.adGroups[0]), `"cpcBidMicros":1500000`) {
		t.Fatalf("ad group create = %q, want cpcBidMicros 1500000", cap.adGroups)
	}
}

// displayAdGroups[].cpcBid maps to each group's DisplayAdGroup.CPCBid, and reaches the client's
// preflight: a second group's out-of-range bid is refused by position, before the budget.
func TestGoogleAds_DisplayManualCPCPerGroupBids(t *testing.T) {
	var cfg googleAdsConfig
	if err := json.Unmarshal([]byte(`{"displayAdGroups":[{"name":"Retargeting"},{"name":"Prospecting","cpcBid":2.25}]}`), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	groups := googleAdsDisplayAdGroups(cfg.DisplayAdGroups)
	if len(groups) != 2 || groups[0].CPCBid != 0 || groups[1].CPCBid != 2.25 {
		t.Fatalf("mapped groups = %+v, want CPCBid 0 then 2.25", groups)
	}

	setGateEnv(t, constants.EnvGoogleAdsDisplayManualCPCEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	raw, err := json.Marshal(map[string]any{"googleAdsConfig": map[string]any{
		"budget": 50, "channel": "display", "biddingStrategy": "manual-cpc", "cpcBid": 1.5,
		"displayAdGroups": []any{
			map[string]any{"name": "Retargeting", "creative": displayWireCreative()},
			map[string]any{"name": "Prospecting", "creative": displayWireCreative(), "cpcBid": 2_500_000},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, raw)
	if err == nil || !strings.Contains(err.Error(), "Display ad group 2") {
		t.Fatalf("err = %v, want the second group's out-of-range bid refused", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if cap.sawBudget {
		t.Error("the group bid refusal landed after the budget")
	}
}

// Flag on, manual CPC with no bid anywhere: refused before the budget, never defaulted.
func TestGoogleAds_DisplayManualCPCRequiresABid(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsDisplayManualCPCEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds,
		json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"display","biddingStrategy":"manual-cpc"}}`))
	if err == nil || !strings.Contains(err.Error(), "has no CPC bid") {
		t.Fatalf("err = %v, want the missing-bid refusal", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if cap.sawBudget {
		t.Error("the missing-bid refusal landed after the budget")
	}
}

// A bid edit after create on a manual-CPC Display campaign with ONE ad group writes that group's
// bid, as on Search: the edit path keys on MANUAL_CPC and the recorded ad group, not the channel.
func TestGoogleAds_WriteBid_DisplayOneAdGroup(t *testing.T) {
	d, requests := bidDispatcher(t, bidSearchJSON("MANUAL_CPC"), http.StatusOK, okBidMutate)
	camp := bidCampaign()
	// The single-group Display create records adGroupId only (no adGroups list).
	camp.Result = []byte(`{"customerId":"1234567890","adGroupId":"654"}`)
	if err := d.WriteBid(context.Background(), "proj", model.ProviderGoogleAds, camp,
		model.BidChange{Amount: 2, Type: model.BidTypeCPC}); err != nil {
		t.Fatalf("WriteBid: %v", err)
	}
	calls := adGroupMutateCalls(requests())
	if len(calls) != 1 || !strings.Contains(calls[0].Body, `"cpcBidMicros":2000000`) {
		t.Fatalf("adGroups:mutate = %+v, want one update to 2000000 micros", calls)
	}
	if !strings.Contains(calls[0].Body, "customers/1234567890/adGroups/654") {
		t.Errorf("the update does not name the recorded ad group: %s", calls[0].Body)
	}
}

// Several Display ad groups: a campaign-level bid edit names no single group, so it is refused
// and nothing is written.
func TestGoogleAds_WriteBid_DisplaySeveralAdGroupsAreRefused(t *testing.T) {
	d, requests := bidDispatcher(t, bidSearchJSON("MANUAL_CPC"), http.StatusOK, okBidMutate)
	camp := bidCampaign()
	camp.Result = []byte(`{"customerId":"1234567890","adGroupId":"654",` +
		`"adGroups":[{"name":"Retargeting","id":"654"},{"name":"Prospecting","id":"655"}]}`)
	err := d.WriteBid(context.Background(), "proj", model.ProviderGoogleAds, camp,
		model.BidChange{Amount: 2, Type: model.BidTypeCPC})
	if !errors.Is(err, domain.ErrBidUnwritable) {
		t.Fatalf("err = %v, want ErrBidUnwritable", err)
	}
	assertNoBidMutate(t, requests())
}
