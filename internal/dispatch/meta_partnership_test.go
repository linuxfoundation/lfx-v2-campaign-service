// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

const (
	metaPartnerVariant = `"variants":[{"primaryText":"P","headline":"H"}]`
	metaPartnerFields  = `"partnerPageId":"4242","partnerInstagramUserId":"1784",` + metaPartnerVariant
)

func TestMeta_PreflightCreate_Partner(t *testing.T) {
	t.Setenv(constants.EnvMetaPartnershipAdsEnabled, "true")
	t.Setenv(constants.EnvMetaBoostPostEnabled, "true")
	runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
		{name: "both", config: metaBoostConfig(metaPartnerFields)},
		{name: "null and blank", config: metaBoostConfig(`"partnerPageId":null,"partnerInstagramUserId":" ",` + metaPartnerVariant)},
		{name: "a number", config: metaBoostConfig(`"partnerPageId":4242,` + metaPartnerVariant), want: `"partnerPageId" must be a string`},
		{name: "a name", config: metaBoostConfig(`"partnerInstagramUserId":"acme",` + metaPartnerVariant), want: "metaConfig.partnerInstagramUserId: must be the partner's numeric id"},
		{name: "our own account", config: metaBoostConfig(`"instagramUserId":"1784",` + metaPartnerFields), want: "is instagramUserId"},
		{name: "a boost", config: metaBoostConfig(metaBoostFields + `,"partnerPageId":"4242"`), want: "cannot be combined with format boost"},
	})
}

// Only the exact "true" lets either field through; Dispatch checks it again and sends nothing.
func TestMeta_PartnerRefusedWhileTheFlagIsOff(t *testing.T) {
	for _, v := range []string{"", "false", "TRUE", "1", " true"} {
		t.Setenv(constants.EnvMetaPartnershipAdsEnabled, v)
		for _, field := range []string{`"partnerPageId":"4242",`, `"partnerInstagramUserId":"1784",`} {
			api := &metaBoostAPI{}
			d, cfg := api.start(t, "987654321"), json.RawMessage(metaBoostConfig(field+metaPartnerVariant))
			if err := d.PreflightCreate(context.Background(), "cncf", model.ProviderMetaAds, cfg); !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), constants.EnvMetaPartnershipAdsEnabled) {
				t.Errorf("flag %q, %s: PreflightCreate = %v, want a 400 naming the flag", v, field, err)
			}
			if camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg); camp != nil || !isNoUpstreamCreate(err) || len(api.requests()) != 0 {
				t.Errorf("flag %q, %s: Dispatch = %+v, %v after %v; want nothing sent", v, field, camp, err, api.requests())
			}
		}
	}
}

// The partner reaches the creative, the result and the config snapshot. The connection's own Page is
// refused in the job, with nothing created.
func TestMeta_PartnerDispatch(t *testing.T) {
	t.Setenv(constants.EnvMetaPartnershipAdsEnabled, "true")
	cfg := json.RawMessage(metaBoostConfig(metaPartnerFields))
	api := &metaBoostAPI{}
	camp, err := api.start(t, "987654321").Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	for _, want := range []string{`"PartnerPageID":"4242"`, `"PartnerInstagramUserID":"1784"`} {
		if !strings.Contains(string(camp.Result), want) {
			t.Errorf("result has no %s: %s", want, camp.Result)
		}
	}
	for _, want := range []string{`"partnerPageId":"4242"`, `"partnerInstagramUserId":"1784"`} {
		if !strings.Contains(string(camp.ConfigSnapshot), want) {
			t.Errorf("snapshot has no %s: %s", want, camp.ConfigSnapshot)
		}
	}
	api.mu.Lock()
	if !reflect.DeepEqual(api.creative["facebook_branded_content"], map[string]any{"sponsor_page_id": "4242"}) ||
		!reflect.DeepEqual(api.creative["instagram_branded_content"], map[string]any{"sponsor_id": "1784"}) {
		t.Errorf("creative = %v", api.creative)
	}
	api.mu.Unlock()

	own := &metaBoostAPI{}
	if camp, err := own.start(t, "4242").Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg); camp != nil || !isNoUpstreamCreate(err) || len(own.requests()) != 0 {
		t.Errorf("own Page: Dispatch = %+v, %v after %v; want nothing sent", camp, err, own.requests())
	}
}

// An added ad names the campaign's partner, while the snapshot and the create's result agree on it and
// the flag is on.
func TestMeta_AddMetaAd_Partner(t *testing.T) {
	const snapshot, result = `{"objective":"traffic","partnerPageId":" 4242","partnerInstagramUserId":"1784","variants":[{"Headline":"H"}]}`, `{"AccountID":"act_777","CampaignID":"555","AdSetID":"888","PartnerPageID":"4242","PartnerInstagramUserID":"1784"}`
	for name, tc := range map[string]struct{ snapshot, result, flag, want string }{
		"named":            {snapshot, result, "true", ""},
		"flag off":         {snapshot, result, "", constants.EnvMetaPartnershipAdsEnabled},
		"only in snapshot": {snapshot, string(metaAddRow().Result), "true", "do not name the same partner"},
		"only in result":   {metaAddSnapshotJSON, result, "true", "do not name the same partner"},
		"another account":  {strings.Replace(snapshot, "1784", "1785", 1), result, "true", "do not name the same partner"},
		"account added":    {snapshot, strings.Replace(result, `,"PartnerInstagramUserID":"1784"`, "", 1), "true", "do not name the same partner"},
		"another":          {strings.Replace(snapshot, "4242", "4243", 1), result, "true", "do not name the same partner"},
	} {
		t.Run(name, func(t *testing.T) {
			metaAddFlags(t)
			t.Setenv(constants.EnvMetaPartnershipAdsEnabled, tc.flag)
			row, api := metaAddRow(), &metaAddAPI{}
			row.ConfigSnapshot, row.Result = []byte(tc.snapshot), []byte(tc.result)
			_, err := runMetaAdd(t, api, row, metaAddBrief(), metaAdd(), nil)
			if tc.want != "" {
				var refusal *domain.PreflightRefusal
				if !errors.Is(err, domain.ErrMetaAdAddUnfit) || !errors.As(err, &refusal) || !strings.Contains(refusal.OperatorMessage(), tc.want) || len(api.requests()) != 0 {
					t.Errorf("AddMetaAd: %v after %v; want a refusal with %q", err, api.requests(), tc.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			body := api.body("POST /act_777/adcreatives")
			if !reflect.DeepEqual(body["facebook_branded_content"], map[string]any{"sponsor_page_id": "4242"}) ||
				!reflect.DeepEqual(body["instagram_branded_content"], map[string]any{"sponsor_id": "1784"}) {
				t.Errorf("creative = %v", body)
			}
		})
	}
}

// The audience estimate refuses a partner the create would.
func TestMeta_EstimateInputChecksThePartner(t *testing.T) {
	for flag, want := range map[string]string{"": constants.EnvMetaPartnershipAdsEnabled, "true": "must be the partner's numeric id"} {
		t.Setenv(constants.EnvMetaPartnershipAdsEnabled, flag)
		if _, err := metaEstimateInput(json.RawMessage(`{"metaConfig":{"partnerPageId":"acme"}}`)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("flag %q: %v, want a refusal with %q", flag, err, want)
		}
	}
}
