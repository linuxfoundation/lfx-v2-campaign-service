// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
)

func TestMeta_ReadMetaLeads(t *testing.T) {
	ads := func(account string) map[string]metaAddAnswer {
		return map[string]metaAddAnswer{
			"GET /555/ads": {body: `{"data":[{"id":"901","campaign_id":"555","account_id":"` + account + `"}]}`},
			"GET /901/leads": {body: `{"data":[{"id":"1","created_time":"2026-12-02T10:00:00+0000","ad_id":"901","form_id":"66","field_data":[{"name":"email","values":["person@example.com"]}],` +
				`"custom_disclaimer_responses":[{"checkbox_key":"optional_1","is_checked":"1"}]}]}`},
		}
	}
	read := func(api *metaAddAPI, row *model.Campaign) ([]model.MetaLead, error) {
		d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{}, meta.WithBaseURL(api.start(t)))
		return d.ReadMetaLeads(context.Background(), "cncf", model.ProviderMetaAds, row, meta.LeadRange{})
	}
	got, err := read(&metaAddAPI{answers: ads("777")}, metaAddRow())
	want := []model.MetaLead{{ID: "1", CreatedAt: time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC), AdID: "901", FormID: "66",
		Answers: []model.MetaLeadAnswer{{Name: "email", Values: []string{"person@example.com"}}}, Consents: []model.MetaLeadConsent{{Key: "optional_1", Checked: true}}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("leads = %+v, %v", got, err)
	}
	if _, err := read(&metaAddAPI{answers: ads("778")}, metaAddRow()); !errors.Is(err, domain.ErrCampaignUpstreamIdentityMismatch) {
		t.Errorf("another account's ad: %v", err)
	}
	for name, tc := range map[string]struct {
		edit func(*model.Campaign)
		want error
	}{
		"no canonical id": {func(c *model.Campaign) { c.PlatformCampaignID = "555/ads" }, domain.ErrStoredPlatformIDInvalid},
		"no ad account":   {func(c *model.Campaign) { c.Result = nil }, domain.ErrCampaignProvenanceUnknown},
		"another account": {func(c *model.Campaign) { c.Result = []byte(`{"AccountID":"act_778","CampaignID":"555"}`) }, domain.ErrCampaignAccountMismatch},
	} {
		api, row := &metaAddAPI{}, metaAddRow()
		tc.edit(row)
		if _, err := read(api, row); !errors.Is(err, tc.want) || len(api.requests()) != 0 {
			t.Errorf("%s: %v after %v, want %v and no request", name, err, api.requests(), tc.want)
		}
	}
}
