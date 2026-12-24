// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// C27 part 2 (#1104): viewable CPM on Display behind GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED.

const displayViewableCPMConfig = `{"googleAdsConfig":{"budget":50,"channel":"display","biddingStrategy":"manual-cpm","cpmBid":4}}`

// Anything but exactly "true" keeps Display refusing viewable CPM before the budget.
func TestGoogleAds_DisplayViewableCPMGateOffRefuses(t *testing.T) {
	for _, env := range []string{unsetEnv, "", "false", "TRUE"} {
		t.Run("env="+env, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsDisplayViewableCPMEnabled, env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(displayViewableCPMConfig))
			if err == nil || !strings.Contains(err.Error(), "GOOGLE_ADS_DISPLAY_VIEWABLE_CPM_ENABLED") {
				t.Fatalf("err = %v, want the Display CPM refusal naming the flag", err)
			}
			cap.mu.Lock()
			defer cap.mu.Unlock()
			if cap.sawBudget || len(cap.campaigns) != 0 {
				t.Error("a refused viewable CPM reached Google; the refusal must land before the budget")
			}
		})
	}
}

// With the flag on, the Display campaign sends manualCpm and its ad group the CPM bid.
func TestGoogleAds_DisplayViewableCPMReachesTheAdGroup(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsDisplayViewableCPMEnabled, "true")
	opts, cap := targetingServers(t)
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
	if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(displayViewableCPMConfig)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	cap.mu.Lock()
	defer cap.mu.Unlock()
	if len(cap.campaigns) != 1 || !strings.Contains(string(cap.campaigns[0]), `"manualCpm":{}`) {
		t.Fatalf("campaign create = %q, want manualCpm", cap.campaigns)
	}
	if len(cap.adGroups) != 1 || !strings.Contains(string(cap.adGroups[0]), `"cpmBidMicros":4000000`) {
		t.Fatalf("ad group create = %q, want cpmBidMicros 4000000", cap.adGroups)
	}
}

// displayAdGroups[].cpmBid maps to each group's DisplayAdGroup.CPMBid.
func TestGoogleAds_DisplayViewableCPMPerGroupBids(t *testing.T) {
	var cfg googleAdsConfig
	if err := json.Unmarshal([]byte(`{"cpmBid":4,"displayAdGroups":[{"name":"Retargeting"},{"name":"Prospecting","cpmBid":6.5}]}`), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	groups := googleAdsDisplayAdGroups(cfg.DisplayAdGroups)
	if cfg.CPMBid != 4 || len(groups) != 2 || groups[0].CPMBid != 0 || groups[1].CPMBid != 6.5 {
		t.Fatalf("cpmBid %v, mapped groups = %+v, want 4 and CPMBid 0 then 6.5", cfg.CPMBid, groups)
	}
}

// Flag on: viewable CPM off Display, or a CPM bid under another strategy, is refused before the
// budget, never dropped.
func TestGoogleAds_DisplayViewableCPMRefusals(t *testing.T) {
	setGateEnv(t, constants.EnvGoogleAdsDisplayViewableCPMEnabled, "true")
	for name, tc := range map[string]struct{ cfg, want string }{
		"search":             {`{"googleAdsConfig":{"budget":50,"channel":"search","biddingStrategy":"manual-cpm","cpmBid":4}}`, "a CPM bid is not supported on"},
		"no bid":             {`{"googleAdsConfig":{"budget":50,"channel":"display","biddingStrategy":"manual-cpm"}}`, "has no CPM bid"},
		"automated with bid": {`{"googleAdsConfig":{"budget":50,"channel":"display","cpmBid":4}}`, "a CPM bid is used only by"},
	} {
		t.Run(name, func(t *testing.T) {
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, json.RawMessage(tc.cfg))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			cap.mu.Lock()
			defer cap.mu.Unlock()
			if cap.sawBudget {
				t.Error("the refusal landed after the budget")
			}
		})
	}
}
