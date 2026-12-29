// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// Every kind of creative names the partner it is given, trimmed, and the result records it with the step
// that says the ads may wait for the partner. Without one, no creative has either field.
func TestCreateCampaign_Partner(t *testing.T) {
	inputs := map[string]func() CampaignInput{"variants": metaFieldInput, "carousel": carouselInput, "dynamic": dynamicInput,
		"several ad sets": func() CampaignInput { return adSetsInput(2) }}
	for name, input := range inputs {
		for _, tc := range []struct{ page, instagram string }{{"", ""}, {" 4242 ", ""}, {"", "1784"}, {"4242", "1784"}} {
			t.Run(name+" "+tc.page+"/"+tc.instagram, func(t *testing.T) {
				srv := newAdSetsServer(t, nil)
				in := input()
				in.PartnerPageID, in.PartnerInstagramUserID = tc.page, tc.instagram
				r, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
				if err != nil {
					t.Fatal(err)
				}
				var facebook, instagram any
				page := strings.TrimSpace(tc.page)
				if page != "" {
					facebook = map[string]any{"sponsor_page_id": page}
				}
				if tc.instagram != "" {
					instagram = map[string]any{"sponsor_id": tc.instagram}
				}
				sent := srv.bodies("adcreatives")
				if len(sent) == 0 {
					t.Fatal("no creative was sent")
				}
				for i, body := range sent {
					if !reflect.DeepEqual(body["facebook_branded_content"], facebook) || !reflect.DeepEqual(body["instagram_branded_content"], instagram) {
						t.Errorf("creative %d: %v, %v; want %v, %v", i+1, body["facebook_branded_content"], body["instagram_branded_content"], facebook, instagram)
					}
				}
				if r.PartnerPageID != page || r.PartnerInstagramUserID != tc.instagram {
					t.Errorf("result partner = %q, %q", r.PartnerPageID, r.PartnerInstagramUserID)
				}
				if got := slices.Contains(r.Steps, partnerStep); got != (facebook != nil || instagram != nil) {
					t.Errorf("partner step present = %v: %q", got, r.Steps)
				}
			})
		}
	}
}

// A partner that cannot be used is refused before any request.
func TestCreateCampaign_PartnerRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*CampaignInput)
		want string
	}{
		"a name":                {func(in *CampaignInput) { in.PartnerPageID = "acme" }, "metaConfig.partnerPageId: must be the partner's numeric id"},
		"a link":                {func(in *CampaignInput) { in.PartnerInstagramUserID = "https://instagram.com/acme" }, "metaConfig.partnerInstagramUserId: must be"},
		"too long":              {func(in *CampaignInput) { in.PartnerPageID = strings.Repeat("1", maxMetaIDDigits+1) }, "metaConfig.partnerPageId: must be"},
		"our own Page":          {func(in *CampaignInput) { in.PartnerPageID = " 987654321" }, "is the connection's own Page"},
		"our Instagram account": {func(in *CampaignInput) { in.InstagramUserID, in.PartnerInstagramUserID = "1784", "1784 " }, "is instagramUserId"},
		"a boost":               {func(in *CampaignInput) { *in = boostInput(); in.PartnerPageID = "4242" }, "cannot be combined with format boost"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := newAdSetsServer(t, nil)
			in := metaFieldInput()
			tc.edit(&in)
			r, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
			_, ok := domain.AsPreflightRefusal(err)
			if r != nil || !ok || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("CreateCampaign = %+v, %v; want a refusal with %q", r, err, tc.want)
			}
			if sent := append(srv.sent("POST"), srv.sent("GET")...); len(sent) != 0 {
				t.Errorf("requests = %v, want none", sent)
			}
		})
	}
}
