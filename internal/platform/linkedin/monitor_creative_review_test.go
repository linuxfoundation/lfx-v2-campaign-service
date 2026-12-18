// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// reviewEl is one creatives finder element carrying the review fields (#874): extra is spliced in
// after the id and campaign, e.g. `"isServing":false,"review":{"status":"REJECTED"}`.
func reviewEl(creative, campaign, extra string) string {
	return `{"id":"urn:li:sponsoredCreative:` + creative + `","campaign":"urn:li:sponsoredCampaign:` + campaign + `",` + extra + `}`
}

// TestCreativeStatus_StateDecisionTable pins the order model.LinkedInCreative* documents: the
// first state that applies wins, and a field of the wrong type reads as unknown rather than
// failing anything.
func TestCreativeStatus_StateDecisionTable(t *testing.T) {
	tests := []struct {
		name   string
		fields string
		want   string
	}{
		{"serving wins over everything", `"isServing":true,"review":{"status":"REJECTED"},"intendedStatus":"ARCHIVED"`, model.LinkedInCreativeServing},
		{"archived when not serving", `"isServing":false,"intendedStatus":"ARCHIVED","servingHoldReasons":["REJECTED"]`, model.LinkedInCreativeArchived},
		{"removed is archived", `"isServing":false,"intendedStatus":"REMOVED"`, model.LinkedInCreativeArchived},
		{"isServing absent is unknown", `"review":{"status":"REJECTED"}`, model.LinkedInCreativeUnknown},
		{"isServing of the wrong type is unknown", `"isServing":"false","review":{"status":"REJECTED"}`, model.LinkedInCreativeUnknown},
		{"review REJECTED", `"isServing":false,"review":{"status":"REJECTED"},"servingHoldReasons":["STOPPED"]`, model.LinkedInCreativeRejected},
		{"REJECTED hold with no review", `"isServing":false,"servingHoldReasons":["CAMPAIGN_STOPPED","REJECTED"]`, model.LinkedInCreativeRejected},
		{"review PENDING", `"isServing":false,"review":{"status":"PENDING"},"intendedStatus":"ACTIVE"`, model.LinkedInCreativeInReview},
		{"paused while in review is paused", `"isServing":false,"review":{"status":"PENDING"},"servingHoldReasons":["STOPPED","UNDER_REVIEW"]`, model.LinkedInCreativePaused},
		{"paused while held is paused", `"isServing":false,"intendedStatus":"PAUSED","servingHoldReasons":["FORM_HOLD"]`, model.LinkedInCreativePaused},
		{"rejected wins over paused", `"isServing":false,"intendedStatus":"PAUSED","review":{"status":"REJECTED"}`, model.LinkedInCreativeRejected},
		{"review NEEDS_REVIEW", `"isServing":false,"review":{"status":"NEEDS_REVIEW"}`, model.LinkedInCreativeInReview},
		{"UNDER_REVIEW hold, the finder's sample", `"isServing":false,"intendedStatus":"ACTIVE","servingHoldReasons":["UNDER_REVIEW","CAMPAIGN_STOPPED","ACCOUNT_SERVING_HOLD","CAMPAIGN_GROUP_STATUS_HOLD"]`, model.LinkedInCreativeInReview},
		{"PROCESSING hold", `"isServing":false,"servingHoldReasons":["PROCESSING"]`, model.LinkedInCreativeInReview},
		{"FORM_HOLD is held", `"isServing":false,"review":{"status":"APPROVED"},"intendedStatus":"ACTIVE","servingHoldReasons":["FORM_HOLD","CAMPAIGN_STOPPED"]`, model.LinkedInCreativeHeld},
		{"PROCESSING_FAILED is held", `"isServing":false,"servingHoldReasons":["PROCESSING_FAILED"]`, model.LinkedInCreativeHeld},
		{"STOPPED is paused", `"isServing":false,"review":{"status":"APPROVED"},"servingHoldReasons":["STOPPED","CAMPAIGN_TOTAL_BUDGET_HOLD"]`, model.LinkedInCreativePaused},
		{"intended PAUSED is paused", `"isServing":false,"intendedStatus":"PAUSED"`, model.LinkedInCreativePaused},
		{"intended DRAFT is paused", `"isServing":false,"intendedStatus":"DRAFT"`, model.LinkedInCreativePaused},
		{"only a campaign hold", `"isServing":false,"review":{"status":"APPROVED"},"intendedStatus":"ACTIVE","servingHoldReasons":["CAMPAIGN_END_DATE_HOLD"]`, model.LinkedInCreativeCampaignHold},
		{"not serving with no reason", `"isServing":false,"review":{"status":"APPROVED"},"intendedStatus":"ACTIVE"`, model.LinkedInCreativeUnknown},
		{"only an unknown hold", `"isServing":false,"servingHoldReasons":["SOMETHING_NEW"]`, model.LinkedInCreativeUnknown},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var f creativeReviewFields
			if err := json.Unmarshal([]byte("{"+tc.fields+"}"), &f); err != nil {
				t.Fatalf("fixture: %v", err)
			}
			if got := creativeStatus("1", f).State; got != tc.want {
				t.Errorf("state = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestCreativeStatus_StableAndRawFields: each stable field sits beside the raw value it came from;
// an unknown value is "other" with its raw kept, and a value that is not an enum token is never
// passed on.
func TestCreativeStatus_StableAndRawFields(t *testing.T) {
	var f creativeReviewFields
	body := `{"isServing":false,"intendedStatus":"ACTIVE",
		"review":{"status":"REJECTED","rejectionReasons":["MISLEADING_CLAIMS","<b>x</b>","TEST_ADS"]},
		"servingHoldReasons":["REJECTED","BRAND_NEW_HOLD","not a token",7]}`
	if err := json.Unmarshal([]byte(body), &f); err != nil {
		t.Fatal(err)
	}
	got := creativeStatus("42", f)
	notServing := false
	want := model.LinkedInCreativeStatus{
		CreativeID: "42", State: model.LinkedInCreativeRejected,
		ReviewStatus: "rejected", ReviewStatusRaw: "REJECTED",
		RejectionReasons:      []string{"MISLEADING_CLAIMS", "TEST_ADS"},
		IsServing:             &notServing,
		ServingHoldReasons:    []string{"rejected", "other", "other", "other"},
		ServingHoldReasonsRaw: []string{"REJECTED", "BRAND_NEW_HOLD", "", ""},
		IntendedStatus:        "ACTIVE",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("status =\n %+v\nwant\n %+v", got, want)
	}

	if err := json.Unmarshal([]byte(`{"isServing":false,"review":{"status":"ESCALATED"}}`), &f); err != nil {
		t.Fatal(err)
	}
	if got := creativeStatus("1", f); got.ReviewStatus != "other" || got.ReviewStatusRaw != "ESCALATED" {
		t.Errorf("unknown review status = %q / %q, want other / ESCALATED", got.ReviewStatus, got.ReviewStatusRaw)
	}
	f = creativeReviewFields{}
	if err := json.Unmarshal([]byte(`{"isServing":false,"review":{"status":"rejected; drop"}}`), &f); err != nil {
		t.Fatal(err)
	}
	if got := creativeStatus("1", f); got.ReviewStatus != "other" || got.ReviewStatusRaw != "" {
		t.Errorf("malformed review status = %q / %q, want other with no raw", got.ReviewStatus, got.ReviewStatusRaw)
	}

	many := make([]string, 30)
	for i := range many {
		many[i] = `"STOPPED"`
	}
	f = creativeReviewFields{}
	if err := json.Unmarshal([]byte(`{"isServing":false,"servingHoldReasons":[`+strings.Join(many, ",")+`]}`), &f); err != nil {
		t.Fatal(err)
	}
	if got := creativeStatus("1", f); len(got.ServingHoldReasonsRaw) != model.MaxLinkedInReasonTokens {
		t.Errorf("hold reasons = %d, want capped at %d", len(got.ServingHoldReasonsRaw), model.MaxLinkedInReasonTokens)
	}
}

// TestSummarizeCreativeReview_ServingStateDecisionTable pins model.LinkedInServingState*: a
// campaign whose ads are all rejected or held reads differently from one whose ads are paused.
func TestSummarizeCreativeReview_ServingStateDecisionTable(t *testing.T) {
	s := func(states ...string) []model.LinkedInCreativeStatus {
		out := make([]model.LinkedInCreativeStatus, len(states))
		for i, st := range states {
			out[i] = model.LinkedInCreativeStatus{CreativeID: fmt.Sprint(i + 1), State: st}
		}
		return out
	}
	const (
		srv = model.LinkedInCreativeServing
		rej = model.LinkedInCreativeRejected
		rev = model.LinkedInCreativeInReview
		hld = model.LinkedInCreativeHeld
		pau = model.LinkedInCreativePaused
		cmp = model.LinkedInCreativeCampaignHold
		arc = model.LinkedInCreativeArchived
		unk = model.LinkedInCreativeUnknown
	)
	tests := []struct {
		name   string
		states []string
		want   string
	}{
		{"one serving is serving", []string{rej, rej, srv}, model.LinkedInServingStateServing},
		{"serving beats unknown", []string{unk, srv}, model.LinkedInServingStateServing},
		{"unknown when one is unknown", []string{rej, unk}, model.LinkedInServingStateUnknown},
		{"all rejected", []string{rej, rej}, model.LinkedInServingStateAllRejected},
		{"all rejected, archived ones aside", []string{rej, arc}, model.LinkedInServingStateAllRejected},
		{"rejected and in review is held", []string{rej, rev}, model.LinkedInServingStateAdsHeld},
		{"only in review is held", []string{rev, rev}, model.LinkedInServingStateAdsHeld},
		{"held by LinkedIn", []string{hld}, model.LinkedInServingStateAdsHeld},
		{"campaign hold", []string{cmp, pau}, model.LinkedInServingStateCampaignHold},
		{"rejected and paused is paused", []string{rej, pau}, model.LinkedInServingStateAdsPaused},
		{"all paused", []string{pau, pau}, model.LinkedInServingStateAdsPaused},
		{"all archived is paused", []string{arc, arc}, model.LinkedInServingStateAdsPaused},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := summarizeCreativeReview(s(tc.states...)).ServingState; got != tc.want {
				t.Errorf("serving state = %q, want %q", got, tc.want)
			}
		})
	}
	if summarizeCreativeReview(nil) != nil {
		t.Error("no creatives: want a nil review")
	}
}

// TestSummarizeCreativeReview_CountsOrderAndCap: every creative is counted; only the ones neither
// serving nor archived are listed, rejected first and by numeric id, capped with a flag.
func TestSummarizeCreativeReview_CountsOrderAndCap(t *testing.T) {
	in := []model.LinkedInCreativeStatus{
		{CreativeID: "10", State: model.LinkedInCreativePaused},
		{CreativeID: "9", State: model.LinkedInCreativeRejected},
		{CreativeID: "100", State: model.LinkedInCreativeRejected},
		{CreativeID: "5", State: model.LinkedInCreativeServing},
		{CreativeID: "6", State: model.LinkedInCreativeArchived},
		{CreativeID: "7", State: model.LinkedInCreativeHeld},
	}
	rv := summarizeCreativeReview(in)
	if rv.Serving != 1 || rv.Rejected != 2 || rv.Held != 1 || rv.Paused != 1 || rv.Archived != 1 || rv.InReview != 0 || rv.Unknown != 0 {
		t.Errorf("counts = %+v", rv)
	}
	var ids []string
	for _, c := range rv.Creatives {
		ids = append(ids, c.CreativeID)
	}
	if got := strings.Join(ids, ","); got != "9,100,7,10" || rv.CreativesTruncated {
		t.Errorf("listed = %s truncated %v, want 9,100,7,10 untruncated", got, rv.CreativesTruncated)
	}

	var big []model.LinkedInCreativeStatus
	for i := range model.MaxLinkedInCreativeStatuses + 5 {
		big = append(big, model.LinkedInCreativeStatus{CreativeID: fmt.Sprint(i + 1), State: model.LinkedInCreativeRejected})
	}
	rv = summarizeCreativeReview(big)
	if len(rv.Creatives) != model.MaxLinkedInCreativeStatuses || !rv.CreativesTruncated || rv.Rejected != len(big) {
		t.Errorf("listed %d truncated %v rejected %d, want %d / true / %d", len(rv.Creatives), rv.CreativesTruncated, rv.Rejected, model.MaxLinkedInCreativeStatuses, len(big))
	}
}

// TestFillCreativeCounts_ReadsCreativeReview: the review rides the same finder call as the count
// against a fake LinkedIn server: one request, a review on each campaign with creatives, none on a
// campaign with none, and none at all when the listing is not trusted.
func TestFillCreativeCounts_ReadsCreativeReview(t *testing.T) {
	srv, uris := creativesServer(t, nil, creativesPage{body: creativesBody("",
		reviewEl("1", "111", `"isServing":false,"intendedStatus":"ACTIVE","review":{"status":"REJECTED","rejectionReasons":["MISLEADING_CLAIMS"]},"servingHoldReasons":["REJECTED"]`),
		reviewEl("2", "111", `"isServing":false,"intendedStatus":"ACTIVE","review":{"status":"REJECTED"},"servingHoldReasons":["REJECTED"]`),
		// The legacy fixture element carries no review fields at all: still counted, read as unknown.
		creativeEl("3", "222"),
	)})
	c := NewClient(Credentials{AccessToken: "tok-secret-abc"}, RuntimeConfig{}, WithBaseURL(srv.URL))
	rows := append(monitorCreativeRows(), AccountCampaignRow{CampaignID: "555", Status: "ACTIVE"})
	c.FillCreativeCounts(context.Background(), "512345678", rows)
	if n := len(uris()); n != 1 {
		t.Fatalf("requests = %d, want the one finder call the count already makes", n)
	}
	byID := map[string]AccountCampaignRow{}
	for _, r := range rows {
		byID[r.CampaignID] = r
	}
	rv := byID["111"].CreativeReview
	if rv == nil || rv.ServingState != model.LinkedInServingStateAllRejected || rv.Rejected != 2 || len(rv.Creatives) != 2 {
		t.Fatalf("111 review = %+v, want all_rejected with 2 listed", rv)
	}
	if got := rv.Creatives[0]; got.CreativeID != "1" || got.ReviewStatus != "rejected" || !reflect.DeepEqual(got.RejectionReasons, []string{"MISLEADING_CLAIMS"}) {
		t.Errorf("first listed = %+v", got)
	}
	if rv := byID["222"].CreativeReview; rv == nil || rv.ServingState != model.LinkedInServingStateUnknown || rv.Unknown != 1 {
		t.Errorf("222 review = %+v, want unknown (the element carried no isServing)", rv)
	}
	for _, id := range []string{"333", "444", "555"} {
		if byID[id].CreativeReview != nil {
			t.Errorf("campaign %s review = %+v, want nil (not read, or no creatives)", id, byID[id].CreativeReview)
		}
	}

	srv2, _ := creativesServer(t, nil, creativesPage{body: `{"elements":[` +
		reviewEl("1", "111", `"isServing":false,"review":{"status":"REJECTED"}`) + `]}`})
	c2 := NewClient(Credentials{AccessToken: "tok-secret-abc"}, RuntimeConfig{}, WithBaseURL(srv2.URL))
	rows2 := monitorCreativeRows()
	c2.FillCreativeCounts(context.Background(), "512345678", rows2)
	if rows2[0].CreativeReview != nil || rows2[0].CreativeCount != nil {
		t.Errorf("untrusted listing: review %+v count %v, want both nil", rows2[0].CreativeReview, rows2[0].CreativeCount)
	}
}
