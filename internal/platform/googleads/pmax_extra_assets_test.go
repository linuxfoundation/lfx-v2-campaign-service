// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// anyAssetMutate answers an assets:mutate with one asset resource per operation, numbered from
// first, whatever asset type each operation carries.
func anyAssetMutate(first int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var req struct {
			Operations []json.RawMessage `json:"operations"`
		}
		_ = json.Unmarshal(b, &req)
		parts := make([]string, 0, len(req.Operations))
		for i := range req.Operations {
			parts = append(parts, `{"resourceName":"customers/1234567890/assets/`+strconv.Itoa(first+i)+`"}`)
		}
		_, _ = io.WriteString(w, `{"results":[`+strings.Join(parts, ",")+`]}`)
	}
}

// C15 (#1102): call, promotion, price and lead form assets on Performance Max, each behind its
// own flag.

// With its flag on, each type is linked at the campaign level with its field type, before the
// asset group, through the same asset and link mutates Search uses.
func TestCreatePerformanceMaxCampaign_ExtraAssetsLinkWhenEnabled(t *testing.T) {
	for _, tc := range []struct {
		name, field, arm string
		set              func(*CampaignInput)
	}{
		{"call", "CALL", `"callAsset"`, func(in *CampaignInput) {
			in.CallExtensions = []CallExtension{sampleCallExtension()}
			in.PMaxCallAssets = true
		}},
		{"promotion", "PROMOTION", `"promotionAsset"`, func(in *CampaignInput) {
			in.Promotions = []PromotionExtension{samplePromotion()}
			in.PMaxPromotionAssets = true
		}},
		{"price", "PRICE", `"priceAsset"`, func(in *CampaignInput) {
			in.Prices = []PriceExtension{samplePrice()}
			in.PMaxPriceAssets = true
		}},
		{"lead form", "LEAD_FORM", `"leadFormAsset"`, func(in *CampaignInput) {
			in.LeadForms = []LeadFormExtension{sampleLeadForm()}
			in.PMaxLeadFormAssets = true
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recorded{}
			extAssetH := anyAssetMutate(800)
			c, base := pmaxSignalServer(t, rec, failSignals(t), extAssetH, okExtensionLinks)
			in := demandGenInput()
			in.PerformanceMaxCreative = pmaxCreativeAt(base)
			tc.set(&in)
			res, err := c.CreatePerformanceMaxCampaign(context.Background(), in)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			want := `{"operations":[{"create":{"campaign":"customers/1234567890/campaigns/222","asset":"customers/1234567890/assets/800","fieldType":"` + tc.field + `"}}]}`
			if got := rec.get("extensionLinks"); got != want {
				t.Errorf("campaignAssets body =\n%s\nwant\n%s", got, want)
			}
			if assets := rec.get("extensionAssets"); strings.Count(assets, tc.arm) != 1 {
				t.Errorf("extension assets body = %s, want one %s", assets, tc.arm)
			}
			if order := strings.Join(rec.order(), ","); order != "extensionAssets,extensionLinks,groupAssets,group" {
				t.Errorf("request order = %s, want the extension before the asset group", order)
			}
			if res.AssetGroupID != "555" {
				t.Errorf("AssetGroupID = %q", res.AssetGroupID)
			}
		})
	}
}

// One type's flag does not open another: a promotion is still refused with only the call flag
// on, naming the promotion flag.
func TestValidateAssetPlan_PMaxExtraAssetFlagsAreIndependent(t *testing.T) {
	in := sampleInput()
	in.CallExtensions = []CallExtension{sampleCallExtension()}
	in.Promotions = []PromotionExtension{samplePromotion()}
	in.PMaxCallAssets = true
	_, err := validateAssetPlan(campaignKindPerformanceMax, in)
	if err == nil || !strings.Contains(err.Error(), `GOOGLE_ADS_PMAX_PROMOTION_ASSETS_ENABLED is not "true"`) {
		t.Fatalf("err = %v, want the promotion refused by its own flag", err)
	}
	in.PMaxPromotionAssets = true
	plan, err := validateAssetPlan(campaignKindPerformanceMax, in)
	if err != nil || plan.count() != 2 {
		t.Fatalf("both flags on: plan %d, err %v; want both assets", plan.count(), err)
	}
	// The flags never widen another channel: Demand Gen still takes sitelinks alone.
	if _, err := validateAssetPlan(campaignKindDemandGen, in); err == nil {
		t.Error("Demand Gen accepted a call extension with the PMax flag on")
	}
}
