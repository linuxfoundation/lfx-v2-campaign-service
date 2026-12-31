// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

var _ service.TargetingReader = (*MetaDispatcher)(nil)

func (s *metaTargetingStub) read(c *model.Campaign) (*model.CampaignTargetingReadback, error) {
	return s.d.ReadTargeting(context.Background(), "proj", model.ProviderMetaAds, c)
}

func notEditableMembers(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func allMetaTargetingMembers() []string {
	var out []string
	for _, p := range metaTargetingProbes() {
		out = append(out, p.member)
	}
	slices.Sort(out)
	return out
}

func TestMeta_ReadTargeting_ReportsWhatMetaHolds(t *testing.T) {
	s := newMetaTargetingStub(t, metaTargetingAnswers{held: `{"age_min":25,"age_max":54,"genders":[2],"locales":[6],
		"custom_audiences":[{"id":"901","name":"Past attendees"}],"excluded_custom_audiences":[{"id":"902"}],
		"flexible_spec":[{"interests":[{"id":"11","name":"Kubernetes"}],"behaviors":[{"id":"12","name":"Admins"}],"work_positions":[{"id":"13","name":7}]}],
		"geo_locations":{"countries":["US"],"regions":[{"key":"3847","name":"Ontario"}],"cities":[{"key":"77","name":"Paris","radius":10}],"location_types":["home"]},
		"targeting_automation":{"advantage_audience":0},"publisher_platforms":["facebook"]}`})
	rb, err := s.read(metaTargetingCampaign())
	if err != nil {
		t.Fatalf("ReadTargeting: %v", err)
	}
	assertNoMetaWrite(t, s.requests())
	off := false
	want := &model.CampaignTargetingReadback{PlatformCampaignID: "555", Editable: true, Meta: &model.MetaTargetingReadback{AdSets: []model.MetaAdSetTargetingReadback{{
		AdSetID: "777", AgeMin: 25, AgeMax: 54, Genders: []string{"female"}, Locales: []int{6}, AdvantageAudience: &off,
		CustomAudiences: []model.MetaTargetingRef{{ID: "901", Name: "Past attendees"}}, ExcludedCustomAudiences: []model.MetaTargetingRef{{ID: "902"}},
		Interests: []model.MetaTargetingRef{{ID: "11", Name: "Kubernetes"}}, Behaviors: []model.MetaTargetingRef{{ID: "12", Name: "Admins"}},
		WorkPositions: []model.MetaTargetingRef{{ID: "13"}}, Countries: []string{"US"},
		Regions: []model.MetaTargetingRef{{ID: "3847", Name: "Ontario"}}, Cities: []model.MetaTargetingRef{{ID: "77", Name: "Paris"}},
		NotEditable: map[string]string{}, ClearOnly: map[string]string{},
	}}}}
	if !reflect.DeepEqual(rb, want) {
		t.Errorf("readback =\n %+v\nwant\n %+v", rb.Meta, want.Meta)
	}

	// What Meta does not report is its default: every age and gender, nothing named, Advantage+ unsaid.
	s = newMetaTargetingStub(t, metaTargetingAnswers{held: `{"genders":[1,2],"geo_locations":{"countries":["US"]}}`})
	if rb, err = s.read(metaTargetingCampaign()); err != nil {
		t.Fatal(err)
	}
	if a := rb.Meta.AdSets[0]; a.AgeMin != 18 || a.AgeMax != 65 || len(a.Genders) != 0 || a.AdvantageAudience != nil || len(a.Interests) != 0 {
		t.Errorf("defaults = %+v", a)
	}
}

// Each member the update would refuse, or only let be cleared, is listed with why, and only those.
func TestMeta_ReadTargeting_NotEditable(t *testing.T) {
	detailed, geo := []string{"behaviors", "interests", "work_positions"}, []string{"cities", "countries", "regions"}
	held := func(more string) string { return `{"geo_locations":{"countries":["US"]}` + more + `}` }
	calls := func(c *model.Campaign) {
		c.ConfigSnapshot = []byte(`{"callPhoneNumber":"+14155550100"}`)
	}
	for _, tc := range []struct {
		name    string
		a       metaTargetingAnswers
		off     string
		row     func(*model.Campaign)
		members []string
		clear   []string
		reason  string
	}{
		{name: "nothing in the way", members: []string{}},
		{name: "narrowed", a: metaTargetingAnswers{held: held(`,"flexible_spec":[{"interests":[{"id":"1"}]},{"interests":[{"id":"2"}]}]`)}, members: detailed, reason: "narrowed"},
		{name: "postal codes", a: metaTargetingAnswers{held: `{"geo_locations":{"zips":[{"key":"US:94105"}]}}`}, members: geo, reason: "postal codes"},
		{name: "excluded places", a: metaTargetingAnswers{held: held(`,"excluded_geo_locations":{"regions":[{"key":"1"}]}`)}, members: geo, reason: "excludes places"},
		{name: "an unknown gender code", a: metaTargetingAnswers{held: held(`,"genders":[9]`)}, members: []string{"genders"}, reason: "cannot replace safely"},
		{name: "a create flag off", off: constants.EnvMetaInterestTargetingEnabled, members: []string{}, clear: []string{"interests"}, reason: constants.EnvMetaInterestTargetingEnabled},
		{name: "a flag off for a location", off: constants.EnvMetaRegionTargetingEnabled, members: []string{}, clear: []string{"cities", "regions"}, reason: constants.EnvMetaRegionTargetingEnabled},
		{name: "a phone call campaign", row: calls, members: geo, reason: "phone number"},
		{name: "archived ad set", a: metaTargetingAnswers{adSet: `{"id":"777","campaign_id":"555","status":"ARCHIVED"}`}, members: allMetaTargetingMembers(), reason: "deleted or archived"},
		{name: "no status", a: metaTargetingAnswers{adSet: `{"id":"777","campaign_id":"555"}`}, members: allMetaTargetingMembers(), reason: "did not report"},
		{name: "a special ad category", a: metaTargetingAnswers{campaign: `{"id":"555","status":"PAUSED","account_id":"777","special_ad_categories":["HOUSING"]}`},
			members: geo, clear: []string{"advantage_audience", "age_max", "age_min", "behaviors", "genders", "interests", "work_positions"}, reason: "special ad category"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newMetaTargetingStub(t, tc.a)
			if tc.off != "" {
				t.Setenv(tc.off, "false")
			}
			c := metaTargetingCampaign()
			if tc.row != nil {
				tc.row(c)
			}
			rb, err := s.read(c)
			if err != nil {
				t.Fatalf("ReadTargeting: %v", err)
			}
			got := rb.Meta.AdSets[0]
			if !slices.Equal(notEditableMembers(got.NotEditable), tc.members) || !slices.Equal(notEditableMembers(got.ClearOnly), tc.clear) {
				t.Errorf("not editable = %v, want %v; clear only = %v, want %v", got.NotEditable, tc.members, got.ClearOnly, tc.clear)
			}
			for _, reasons := range []map[string]string{got.NotEditable, got.ClearOnly} {
				for m, reason := range reasons {
					if !strings.Contains(reason, tc.reason) {
						t.Errorf("%s: %q does not say %q", m, reason, tc.reason)
					}
				}
			}
			if all := len(tc.members) == len(allMetaTargetingMembers()); rb.Editable == all || (rb.NotEditableReason != "") != all {
				t.Errorf("editable = %v, %q", rb.Editable, rb.NotEditableReason)
			}
		})
	}
}

// Narrowed detailed targeting still shows: every group's entries, once each.
func TestMeta_ReadTargeting_ShowsNarrowedInterests(t *testing.T) {
	s := newMetaTargetingStub(t, metaTargetingAnswers{held: `{"interests":[{"id":"3"}],"flexible_spec":[{"interests":[{"id":"1"}]},{"interests":[{"id":"1"},{"id":"2"}]}]}`})
	rb, err := s.read(metaTargetingCampaign())
	if err != nil {
		t.Fatal(err)
	}
	if got := rb.Meta.AdSets[0].Interests; !reflect.DeepEqual(got, []model.MetaTargetingRef{{ID: "3"}, {ID: "1"}, {ID: "2"}}) {
		t.Errorf("interests = %v", got)
	}
}

func TestMeta_ReadTargeting_Refusals(t *testing.T) {
	adopted := metaTargetingCampaign()
	adopted.Result = []byte(`{"accountId":"777"}`)
	for _, tc := range []struct {
		name     string
		gate     string
		a        metaTargetingAnswers
		c        *model.Campaign
		want     error
		requests bool
	}{
		{"gate off", "", metaTargetingAnswers{}, metaTargetingCampaign(), domain.ErrTargetingRejected, false},
		{"gate not exactly true", "TRUE", metaTargetingAnswers{}, metaTargetingCampaign(), domain.ErrTargetingRejected, false},
		{"adopted", "true", metaTargetingAnswers{}, adopted, domain.ErrTargetingUnwritable, false},
		{"another account", "true", metaTargetingAnswers{campaign: `{"id":"555","status":"PAUSED","account_id":"999"}`}, metaTargetingCampaign(), domain.ErrCampaignAccountMismatch, true},
		{"ad set of another campaign", "true", metaTargetingAnswers{adSet: `{"id":"777","campaign_id":"999"}`}, metaTargetingCampaign(), domain.ErrTargetingUnwritable, true},
		{"no targeting", "true", metaTargetingAnswers{held: `null`}, metaTargetingCampaign(), domain.ErrTargetingUnwritable, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newMetaTargetingStub(t, tc.a)
			t.Setenv(constants.EnvMetaTargetingUpdateEnabled, tc.gate)
			if _, err := s.read(tc.c); !errors.Is(err, tc.want) || len(s.requests()) > 0 != tc.requests {
				t.Fatalf("want %v (requests: %v), got %v after %d", tc.want, tc.requests, err, len(s.requests()))
			}
			assertNoMetaWrite(t, s.requests())
		})
	}
}

// Every recorded ad set is read, in create order, with the name it was created with.
func TestMeta_ReadTargeting_SeveralAdSets(t *testing.T) {
	t.Setenv(constants.EnvMetaTargetingUpdateEnabled, "true")
	var writes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
		}
		id := strings.TrimPrefix(r.URL.Path, "/")
		country := map[string]string{"901": "US", "902": "GB"}[id]
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"`+id+`","campaign_id":"23847290","account_id":"777","status":"PAUSED","targeting":{"geo_locations":{"countries":["`+country+`"]}}}`)
	}))
	t.Cleanup(srv.Close)
	rb, err := cascadeDispatcher(srv).ReadTargeting(context.Background(), "proj", model.ProviderMetaAds, severalAdSetsRow())
	if err != nil {
		t.Fatalf("ReadTargeting: %v", err)
	}
	var got []string
	for _, a := range rb.Meta.AdSets {
		got = append(got, a.AdSetID+" "+a.Name+" "+strings.Join(a.Countries, ","))
	}
	if !reflect.DeepEqual(got, []string{"901 US US", "902 UK GB"}) || writes.Load() != 0 {
		t.Errorf("ad sets = %v after %d writes", got, writes.Load())
	}
}
