// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// The orchestrator finds the read by this capability (ReadCampaignTargeting).
var _ service.TargetingReader = (*RedditDispatcher)(nil)

func readRedditTargeting(s *rtuStub, c *model.Campaign) (*model.CampaignTargetingReadback, error) {
	return s.d.ReadTargeting(context.Background(), "proj", model.ProviderRedditAds, c)
}

// onlyGets fails the test when the read sent anything but GETs.
func onlyGets(t *testing.T, s *rtuStub) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.seen {
		if r.Method != http.MethodGet {
			t.Errorf("the read sent %s %s", r.Method, r.Path)
		}
	}
}

// Every refusal decided on the gate or the row is made before any request: the gate is a 400
// (rejected), an adopted row or an unaddressable id the update's 409.
func TestReddit_ReadTargeting_RefusesBeforeAnyRequest(t *testing.T) {
	adopted := redditBudgetCampaign()
	adopted.Result = []byte(`{"accountId":"t2_acct"}`)
	badCampaignID := redditBudgetCampaign()
	badCampaignID.PlatformCampaignID = "t3/../c"
	badAdGroupID := redditBudgetCampaign()
	badAdGroupID.Result = []byte(`{"accountId":"t2_acct","adGroups":[{"id":"t5/../x"}]}`)
	noProvenance := redditBudgetCampaign()
	noProvenance.Result = []byte(`{"adGroupId":"t5_ag"}`)
	cases := []struct {
		name string
		gate string
		c    *model.Campaign
		want error
	}{
		{"gate off", "", redditBudgetCampaign(), domain.ErrTargetingRejected},
		{"gate not exactly true", "TRUE", redditBudgetCampaign(), domain.ErrTargetingRejected},
		{"adopted", "true", adopted, domain.ErrTargetingUnwritable},
		{"unaddressable campaign id", "true", badCampaignID, domain.ErrTargetingUnwritable},
		{"unaddressable ad group id", "true", badAdGroupID, domain.ErrTargetingUnwritable},
		{"no provenance", "true", noProvenance, domain.ErrCampaignProvenanceUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditTargetingUpdateEnabled, tc.gate)
			s := newRTUStub(t, map[string][]kwtReply{rtuCampPath: {{http.StatusOK, rtuCampaignActive}}}, nil)
			_, err := readRedditTargeting(s, tc.c)
			if !errors.Is(err, tc.want) || s.count() != 0 {
				t.Fatalf("want %v with zero requests, got %v after %d", tc.want, err, s.count())
			}
			if r := targetingReason(err); tc.want != domain.ErrCampaignProvenanceUnknown && (!strings.Contains(r, "Reddit") || strings.Contains(r, "LinkedIn")) {
				t.Errorf("reason is not Reddit's: %q", r)
			}
		})
	}
}

// A split create: communities and interests come from the subreddit ad group only, geography is
// the union over both ad groups with the differ flags, and nothing is written.
func TestReddit_ReadTargeting_SplitCampaign(t *testing.T) {
	enableRedditTargetingUpdate(t)
	t.Setenv(constants.EnvRedditTargetingExclusionsEnabled, "true")
	s := newRTUStub(t, map[string][]kwtReply{
		rtuCampPath: {{http.StatusOK, rtuCampaignActive}},
		rtuCommPath: {{http.StatusOK, rtuAdGroup("t5_c", "t3_c", rtuTargeting(`"communities":["r/Kubernetes","golang","kubernetes"],"interests":["technology_v3"],"geolocations":["us","CA"],"excluded_geolocations":["FR"]`))}},
		rtuKwPath:   {{http.StatusOK, rtuAdGroup("t5_k", "t3_c", rtuTargeting(`"communities":["ignored"],"interests":["ignored_v1"],"geolocations":["US"],"excluded_geolocations":["FR"]`))}},
	}, nil)
	rb, err := readRedditTargeting(s, rtuSplitCampaign())
	if err != nil {
		t.Fatalf("ReadTargeting: %v", err)
	}
	onlyGets(t, s)
	r := rb.Reddit
	if r == nil || rb.PlatformCampaignID != "t3_c" || !rb.Editable || rb.NotEditableReason != "" {
		t.Fatalf("readback = %+v", rb)
	}
	want := &model.RedditTargetingReadback{
		Communities: []string{"Kubernetes", "golang"}, Interests: []string{"technology_v3"},
		Geolocations: []string{"US", "CA"}, ExcludedGeolocations: []string{"FR"},
		GeolocationsDiffer: true, NotEditable: map[string]string{},
	}
	if !reflect.DeepEqual(r, want) {
		t.Errorf("reddit readback\n got %+v\nwant %+v", r, want)
	}
}

// The single untyped ad group of a create that did not split carries every member; members it
// lacks are empty lists, never nil.
func TestReddit_ReadTargeting_SingleAdGroup(t *testing.T) {
	enableRedditTargetingUpdate(t)
	s := newRTUStub(t, map[string][]kwtReply{
		rtuCampPath:   {{http.StatusOK, rtuCampaignActive}},
		rtuSinglePath: {{http.StatusOK, rtuAdGroup("t5_ag", "t3_c", rtuTargeting(`"communities":["golang"],"geolocations":["US"]`))}},
	}, nil)
	rb, err := readRedditTargeting(s, redditBudgetCampaign())
	if err != nil {
		t.Fatalf("ReadTargeting: %v", err)
	}
	r := rb.Reddit
	if !reflect.DeepEqual(r.Communities, []string{"golang"}) || r.Interests == nil || len(r.Interests) != 0 ||
		r.ExcludedGeolocations == nil || len(r.ExcludedGeolocations) != 0 || r.GeolocationsDiffer || r.ExcludedGeolocationsDiffer ||
		len(r.NotEditable) != 0 || !rb.Editable {
		t.Errorf("readback = %+v / %+v", rb, r)
	}
}

// Each member is editable exactly when the update would accept it sent back unchanged.
func TestReddit_ReadTargeting_Editability(t *testing.T) {
	keywordOnly := redditBudgetCampaign()
	keywordOnly.Result = []byte(`{"accountId":"t2_acct","adGroups":[{"id":"t5_k","targeting":"keywords"}]}`)
	cases := []struct {
		name      string
		c         *model.Campaign
		path      string
		adGroup   string
		campaign  string
		off       map[string]string // member -> substring of its reason
		editable  bool
		rowReason string
	}{
		{"keyword ad group only", keywordOnly, rtuKwPath, rtuAdGroup("t5_k", "t3_c", rtuTargeting(`"geolocations":["US"]`)), rtuCampaignActive,
			map[string]string{reddit.MemberCommunities: "only a keyword ad group", reddit.MemberInterests: "only a keyword ad group"}, true, ""},
		{"no community on the single ad group", redditBudgetCampaign(), rtuSinglePath, rtuAdGroup("t5_ag", "t3_c", rtuTargeting(`"geolocations":["US"]`)), rtuCampaignActive,
			map[string]string{reddit.MemberCommunities: "targets no community"}, true, ""},
		{"community also excluded", redditBudgetCampaign(), rtuSinglePath, rtuAdGroup("t5_ag", "t3_c", rtuTargeting(`"communities":["golang"],"excluded_communities":["GoLang"],"geolocations":["US"]`)), rtuCampaignActive,
			map[string]string{reddit.MemberCommunities: "both targeted and excluded"}, true, ""},
		{"country exclusions gate off", redditBudgetCampaign(), rtuSinglePath, rtuAdGroup("t5_ag", "t3_c", rtuTargeting(`"communities":["golang"],"geolocations":["US"],"excluded_geolocations":["FR"]`)), rtuCampaignActive,
			map[string]string{reddit.MemberExcludedGeolocations: constants.EnvRedditTargetingExclusionsEnabled}, true, ""},
		{"sub-country gate off", redditBudgetCampaign(), rtuSinglePath, rtuAdGroup("t5_ag", "t3_c", rtuTargeting(`"communities":["golang"],"geolocations":["US-CA"]`)), rtuCampaignActive,
			map[string]string{reddit.MemberGeolocations: constants.EnvRedditSubCountryGeoEnabled}, true, ""},
		{"no geolocation", redditBudgetCampaign(), rtuSinglePath, rtuAdGroup("t5_ag", "t3_c", rtuTargeting(`"communities":["golang"]`)), rtuCampaignActive,
			map[string]string{reddit.MemberGeolocations: "at least one geolocation"}, true, ""},
		{"archived", redditBudgetCampaign(), rtuSinglePath, rtuAdGroup("t5_ag", "t3_c", rtuTargeting(`"communities":["golang"],"geolocations":["US"]`)),
			`{"data":{"id":"t3_c","ad_account_id":"t2_acct","configured_status":"ARCHIVED"}}`,
			map[string]string{reddit.MemberCommunities: "archived", reddit.MemberInterests: "archived", reddit.MemberGeolocations: "archived", reddit.MemberExcludedGeolocations: "archived"}, false, "archived"},
		{"status unreported", redditBudgetCampaign(), rtuSinglePath, rtuAdGroup("t5_ag", "t3_c", rtuTargeting(`"communities":["golang"],"geolocations":["US"]`)),
			`{"data":{"id":"t3_c","ad_account_id":"t2_acct"}}`,
			map[string]string{reddit.MemberCommunities: "status", reddit.MemberInterests: "status", reddit.MemberGeolocations: "status", reddit.MemberExcludedGeolocations: "status"}, false, "status"},
		{"status blank", redditBudgetCampaign(), rtuSinglePath, rtuAdGroup("t5_ag", "t3_c", rtuTargeting(`"communities":["golang"],"geolocations":["US"]`)),
			`{"data":{"id":"t3_c","ad_account_id":"t2_acct","configured_status":""}}`,
			map[string]string{reddit.MemberCommunities: "does not recognise", reddit.MemberInterests: "does not recognise", reddit.MemberGeolocations: "does not recognise", reddit.MemberExcludedGeolocations: "does not recognise"}, false, "does not recognise"},
		{"status unrecognised", redditBudgetCampaign(), rtuSinglePath, rtuAdGroup("t5_ag", "t3_c", rtuTargeting(`"communities":["golang"],"geolocations":["US"]`)),
			`{"data":{"id":"t3_c","ad_account_id":"t2_acct","configured_status":"active"}}`,
			map[string]string{reddit.MemberCommunities: "does not recognise", reddit.MemberInterests: "does not recognise", reddit.MemberGeolocations: "does not recognise", reddit.MemberExcludedGeolocations: "does not recognise"}, false, "does not recognise"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			enableRedditTargetingUpdate(t)
			s := newRTUStub(t, map[string][]kwtReply{
				rtuCampPath: {{http.StatusOK, tc.campaign}},
				tc.path:     {{http.StatusOK, tc.adGroup}},
			}, nil)
			rb, err := readRedditTargeting(s, tc.c)
			if err != nil {
				t.Fatalf("ReadTargeting: %v", err)
			}
			onlyGets(t, s)
			got := rb.Reddit.NotEditable
			if len(got) != len(tc.off) {
				t.Errorf("not editable = %v, want members %v", got, tc.off)
			}
			for m, sub := range tc.off {
				if !strings.Contains(got[m], sub) {
					t.Errorf("%s reason = %q, want it to mention %q", m, got[m], sub)
				}
			}
			if rb.Editable != tc.editable || !strings.Contains(rb.NotEditableReason, tc.rowReason) || (tc.editable && rb.NotEditableReason != "") {
				t.Errorf("editable = %v (%q)", rb.Editable, rb.NotEditableReason)
			}
		})
	}
}

// What Reddit reports about the campaign or an ad group refuses the read as it refuses the update:
// an ad group gone, under another campaign, or with an illegible member is a 409; a campaign gone
// is ErrPlatformCampaignAbsent; one under another account a mismatch.
func TestReddit_ReadTargeting_UpstreamRefusals(t *testing.T) {
	cases := []struct {
		name     string
		campaign kwtReply
		adGroup  kwtReply
		want     error
	}{
		{"ad group gone", kwtReply{http.StatusOK, rtuCampaignActive}, kwtReply{http.StatusNotFound, `{}`}, domain.ErrTargetingUnwritable},
		{"ad group under another campaign", kwtReply{http.StatusOK, rtuCampaignActive}, kwtReply{http.StatusOK, rtuAdGroup("t5_ag", "t3_other", rtuTargeting(`"geolocations":["US"]`))}, domain.ErrTargetingUnwritable},
		{"ad group under no campaign", kwtReply{http.StatusOK, rtuCampaignActive}, kwtReply{http.StatusOK, rtuAdGroup("t5_ag", "", rtuTargeting(`"geolocations":["US"]`))}, domain.ErrTargetingUnwritable},
		{"ad group under another account", kwtReply{http.StatusOK, rtuCampaignActive}, kwtReply{http.StatusOK, `{"data":{"id":"t5_ag","ad_account_id":"t2_other","campaign_id":"t3_c","targeting":{}}}`}, domain.ErrTargetingUnwritable},
		{"illegible member", kwtReply{http.StatusOK, rtuCampaignActive}, kwtReply{http.StatusOK, rtuAdGroup("t5_ag", "t3_c", rtuTargeting(`"geolocations":"US"`))}, domain.ErrTargetingUnwritable},
		{"campaign gone", kwtReply{http.StatusNotFound, `{}`}, kwtReply{http.StatusOK, rtuAdGroup("t5_ag", "t3_c", rtuTargeting(`"geolocations":["US"]`))}, domain.ErrPlatformCampaignAbsent},
		{"campaign under another account", kwtReply{http.StatusOK, `{"data":{"id":"t3_c","ad_account_id":"t2_other","configured_status":"ACTIVE"}}`}, kwtReply{http.StatusOK, `{}`}, domain.ErrCampaignAccountMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			enableRedditTargetingUpdate(t)
			s := newRTUStub(t, map[string][]kwtReply{rtuCampPath: {tc.campaign}, rtuSinglePath: {tc.adGroup}}, nil)
			_, err := readRedditTargeting(s, redditBudgetCampaign())
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
			onlyGets(t, s)
		})
	}
}
