// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
)

func TestLinkedinEditionYear(t *testing.T) {
	for _, tc := range []struct {
		name, slug, details, want string
	}{
		{"the slug's year segment", "kubecon-europe-2027", `{"dates":"1-4 April 2026"}`, "2027"},
		{"a year segment mid-slug", "kubecon-2028-europe", "", "2028"},
		{"no slug year: the dates", "kubecon-europe", `{"dates":"23-26 March 2027"}`, "2027"},
		{"ISO dates", "", `{"dates":"2028-03-23"}`, "2028"},
		{"no year anywhere", "kubecon-europe", `{"dates":"March"}`, ""},
		{"digits that are not a year segment", "kubecon-europe-12027", `{"dates":"x12027"}`, ""},
		{"event details of another shape", "kubecon", `["not an object"]`, ""},
		{"no event details", "", "", ""},
	} {
		brief := &model.CampaignBrief{EventSlug: tc.slug}
		if tc.details != "" {
			brief.EventDetails = json.RawMessage(tc.details)
		}
		if got := linkedinEditionYear(brief); got != tc.want {
			t.Errorf("%s: linkedinEditionYear = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestLinkedIn_NamesCarryTheEdition: the dispatcher hands the client the stored brief's id and
// edition year (#721), so a year-less event's campaign name carries the year and its group the
// brief id.
func TestLinkedIn_NamesCarryTheEdition(t *testing.T) {
	brief := testBrief()
	brief.ID = "3f2a9c1b-7d4e-4a11-9b2c-0e5f6a7b8c9d"
	brief.EventSlug = "kubecon-na-2027"
	brief.EventDetails = json.RawMessage(`{"eventName":"KubeCon NA","registrationUrl":"https://events.example/kc"}`)
	w := &liWire{}
	camp, err := w.dispatcher(t).Dispatch(slotCtx(model.FirstSlotVersion, &model.Campaign{}), brief, model.ProviderLinkedInAds, linkedInMultiCfg)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if want := "Events | KubeCon NA 2027 | NA | Traffic | Prospecting | Static | cncf | MoFU"; camp.CampaignName != want {
		t.Errorf("campaign name = %q, want %q", camp.CampaignName, want)
	}
	var result linkedin.CampaignResult
	if err := json.Unmarshal(camp.Result, &result); err != nil {
		t.Fatalf("result blob: %v", err)
	}
	if want := "Events | KubeCon NA 2027 | cncf | 3f2a9c1b7d4e"; result.CampaignGroupName != want {
		t.Errorf("campaign group name = %q, want %q", result.CampaignGroupName, want)
	}
}
