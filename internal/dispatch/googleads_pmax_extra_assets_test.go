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

// C15 (#1102) through Dispatch: each Performance Max extension type is refused before the budget
// while its own flag is not exactly "true", and with it on is linked at the campaign level.
func TestGoogleAds_PMaxExtraAssetFlags(t *testing.T) {
	call := map[string]any{"callExtensions": []map[string]any{{"countryCode": "US", "phoneNumber": "+1 415 555 0100"}}}
	for _, env := range []string{unsetEnv, "", "false", "TRUE"} {
		t.Run("env="+env, func(t *testing.T) {
			setGateEnv(t, constants.EnvGoogleAdsPMaxCallAssetsEnabled, env)
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, pmaxSignalsConfig(t, "performance-max", call))
			if err == nil || !strings.Contains(err.Error(), constants.EnvGoogleAdsPMaxCallAssetsEnabled) {
				t.Fatalf("err = %v, want the refusal naming the flag", err)
			}
			cap.mu.Lock()
			defer cap.mu.Unlock()
			if cap.sawBudget {
				t.Error("the refusal must happen BEFORE the budget mutate")
			}
		})
	}

}

// Each flag, alone, opens its own type end to end: a line dropped from the dispatcher's
// CampaignInput mapping, or two constants swapped, fails here.
func TestGoogleAds_PMaxExtraAssetFlagOpensItsOwnType(t *testing.T) {
	all := []string{
		constants.EnvGoogleAdsPMaxCallAssetsEnabled, constants.EnvGoogleAdsPMaxPromotionAssetsEnabled,
		constants.EnvGoogleAdsPMaxPriceAssetsEnabled, constants.EnvGoogleAdsPMaxLeadFormAssetsEnabled,
	}
	offering := func(h string) string {
		return `{"header": "` + h + `", "description": "Full access", "amount": 650, "currencyCode": "USD", "unit": "PER_DAY", "finalUrl": "https://events.example.org/` + h + `"}`
	}
	for _, tc := range []struct {
		env, field, fieldType, entry string
	}{
		{constants.EnvGoogleAdsPMaxCallAssetsEnabled, "callExtensions", "CALL", `{"countryCode": "US", "phoneNumber": "+1 415 555 0147"}`},
		{constants.EnvGoogleAdsPMaxPromotionAssetsEnabled, "promotions", "PROMOTION", `{"promotionTarget": "Conference passes", "discountPercent": 25, "finalUrl": "https://events.example.org/register"}`},
		{constants.EnvGoogleAdsPMaxPriceAssetsEnabled, "prices", "PRICE", `{"type": "EVENTS", "languageCode": "en", "priceQualifier": "FROM", "offerings": [` +
			offering("attendee") + `,` + offering("speaker") + `,` + offering("sponsor") + `]}`},
		{constants.EnvGoogleAdsPMaxLeadFormAssetsEnabled, "leadForms", "LEAD_FORM", `{"businessName": "Linux Foundation", "headline": "Register",
			"description": "Four days of talks", "callToActionType": "SIGN_UP", "callToActionDescription": "Save your seat",
			"privacyPolicyUrl": "https://policy.example.org/privacy", "fields": ["FULL_NAME", "EMAIL"]}`},
	} {
		t.Run(tc.field, func(t *testing.T) {
			for _, env := range all {
				setGateEnv(t, env, unsetEnv)
			}
			setGateEnv(t, tc.env, "true")
			var entry map[string]any
			if err := json.Unmarshal([]byte(tc.entry), &entry); err != nil {
				t.Fatalf("fixture: %v", err)
			}
			opts, cap := targetingServers(t)
			d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
			cfg := pmaxSignalsConfig(t, "performance-max", map[string]any{tc.field: []map[string]any{entry}})
			if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, cfg); err != nil {
				t.Fatalf("Dispatch with only %s on: %v", tc.env, err)
			}
			cap.mu.Lock()
			defer cap.mu.Unlock()
			if links := string(cap.campaignAssets); !strings.Contains(links, `"fieldType":"`+tc.fieldType+`"`) {
				t.Errorf("campaignAssets body = %s, want the %s asset linked", links, tc.fieldType)
			}
		})
	}
}

// The client names its flags by string (it does not import pkg/constants); they must be the
// dispatcher's constants exactly.
func TestGoogleAds_PMaxExtraAssetFlagNamesMatch(t *testing.T) {
	for _, env := range []string{
		constants.EnvGoogleAdsPMaxCallAssetsEnabled, constants.EnvGoogleAdsPMaxPromotionAssetsEnabled,
		constants.EnvGoogleAdsPMaxPriceAssetsEnabled, constants.EnvGoogleAdsPMaxLeadFormAssetsEnabled,
	} {
		setGateEnv(t, env, unsetEnv)
	}
	for field, env := range map[string]string{
		"promotions": constants.EnvGoogleAdsPMaxPromotionAssetsEnabled,
		"prices":     constants.EnvGoogleAdsPMaxPriceAssetsEnabled,
		"leadForms":  constants.EnvGoogleAdsPMaxLeadFormAssetsEnabled,
	} {
		opts, _ := targetingServers(t)
		d := NewGoogleAdsDispatcher(fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{}, opts...)
		cfg := pmaxSignalsConfig(t, "performance-max", map[string]any{field: []map[string]any{{}}})
		if _, err := d.Dispatch(context.Background(), testBrief(), model.ProviderGoogleAds, cfg); err == nil || !strings.Contains(err.Error(), env) {
			t.Errorf("%s: err = %v, want the refusal naming %s", field, err, env)
		}
	}
}
