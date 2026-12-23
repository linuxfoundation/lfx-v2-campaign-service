// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

var _ service.TargetingWriter = (*MetaDispatcher)(nil)

const metaHeldTargeting = `{"geo_locations":{"countries":["US"]},"publisher_platforms":["facebook"],"targeting_automation":{"advantage_audience":0}}`

// metaTargetingStub answers the campaign (/555), the ad set (/777: its settings, or its targeting
// when that is asked for), the read-only lookups, and every POST with postStatus/postBody.
type metaTargetingStub struct {
	d    *MetaDispatcher
	mu   sync.Mutex
	seen []budgetRequest
}

type metaTargetingAnswers struct {
	campaign, adSet, held, heldLater, dsa, search, audience string
	postStatus                                              int
	postBody                                                string
}

func newMetaTargetingStub(t *testing.T, a metaTargetingAnswers) *metaTargetingStub {
	t.Helper()
	for _, env := range []string{constants.EnvMetaTargetingUpdateEnabled, constants.EnvMetaAudienceTargetingEnabled, constants.EnvMetaLocaleTargetingEnabled,
		constants.EnvMetaInterestTargetingEnabled, constants.EnvMetaBehaviorTargetingEnabled, constants.EnvMetaRegionTargetingEnabled} {
		t.Setenv(env, "true")
	}
	def := func(v *string, d string) {
		if *v == "" {
			*v = d
		}
	}
	def(&a.campaign, metaSchedCampaign)
	def(&a.adSet, metaSchedAdSet)
	def(&a.held, metaHeldTargeting)
	def(&a.postBody, `{"success":true}`)
	if a.postStatus == 0 {
		a.postStatus = http.StatusOK
	}
	s := &metaTargetingStub{}
	var targetingReads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.seen = append(s.seen, budgetRequest{Method: r.Method, Path: r.URL.Path, Body: string(body)})
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost:
			w.WriteHeader(a.postStatus)
			_, _ = io.WriteString(w, a.postBody)
		case r.URL.Path == "/555":
			_, _ = io.WriteString(w, a.campaign)
		case r.URL.Path == "/777" && strings.Contains(r.URL.Query().Get("fields"), "targeting"):
			held := a.held
			if a.heldLater != "" && targetingReads.Add(1) > 1 {
				held = a.heldLater
			}
			_, _ = io.WriteString(w, `{"id":"777","targeting":`+held+a.dsa+`}`)
		case r.URL.Path == "/777":
			_, _ = io.WriteString(w, a.adSet)
		case r.URL.Path == "/search" && a.search != "":
			_, _ = io.WriteString(w, a.search)
		case (r.URL.Path == "/901" || r.URL.Path == "/902") && a.audience != "":
			_, _ = io.WriteString(w, a.audience)
		default:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"down","code":2}}`)
		}
	}))
	t.Cleanup(srv.Close)
	s.d = NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{}, meta.WithBaseURL(srv.URL))
	return s
}

func (s *metaTargetingStub) requests() []budgetRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]budgetRequest(nil), s.seen...)
}

func (s *metaTargetingStub) write(c *model.Campaign, m *model.MetaTargetingChange) error {
	return s.d.WriteTargeting(context.Background(), "proj", model.ProviderMetaAds, c, model.TargetingChange{Meta: m})
}

func metaAge30() *int { v := 30; return &v }

func metaTargetingCampaign() *model.Campaign {
	c := metaBudgetCampaign()
	c.ConfigSnapshot = json.RawMessage(`{"budget":300,"geoTargets":["US"],"targeting":{"ageMin":21,"locales":[6]}}`)
	return c
}

func assertSnapshot(t *testing.T, c *model.Campaign, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(c.ConfigSnapshot, &g); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("snapshot = %s, want %s", c.ConfigSnapshot, want)
	}
}

func TestMeta_WriteTargeting_PostsTheWholeTargetingAndRecordsIt(t *testing.T) {
	s := newMetaTargetingStub(t, metaTargetingAnswers{search: `{"data":[{"id":"11","valid":true}]}`})
	c := metaTargetingCampaign()
	if err := s.write(c, &model.MetaTargetingChange{Interests: []string{"11"}, Locales: []int{}, Countries: []string{"US", "CA"}}); err != nil {
		t.Fatalf("WriteTargeting: %v", err)
	}
	w := metaWrites(s.requests())
	const want = `{"targeting":{"flexible_spec":[{"interests":[{"id":"11"}]}],"geo_locations":{"countries":["US","CA"]},"publisher_platforms":["facebook"],"targeting_automation":{"advantage_audience":0}}}`
	if len(w) != 1 || w[0].Path != "/777" || w[0].Body != want {
		t.Fatalf("want one targeting POST to /777, got %+v", w)
	}
	assertSnapshot(t, c, `{"budget":300,"geoTargets":["US","CA"],"targeting":{"ageMin":21,"locales":[],"interests":["11"]}}`)
}

// A targeting the ad set already has is recorded with no write and no status rule.
func TestMeta_WriteTargeting_HeldTargetingIsRecordedWithoutAWrite(t *testing.T) {
	s := newMetaTargetingStub(t, metaTargetingAnswers{campaign: `{"id":"555","status":"ARCHIVED","account_id":"777"}`})
	c := metaTargetingCampaign()
	if err := s.write(c, &model.MetaTargetingChange{Countries: []string{"US"}, Locales: []int{}}); err != nil {
		t.Fatalf("WriteTargeting: %v", err)
	}
	assertNoMetaWrite(t, s.requests())
	assertSnapshot(t, c, `{"budget":300,"geoTargets":["US"],"targeting":{"ageMin":21,"locales":[]}}`)
}

func TestMeta_WriteTargeting_RefusalsWriteNothing(t *testing.T) {
	ages := &model.MetaTargetingChange{AgeMin: metaAge30()}
	country := func(cc string) *model.MetaTargetingChange { return &model.MetaTargetingChange{Countries: []string{cc}} }
	for _, tc := range []struct {
		name   string
		a      metaTargetingAnswers
		m      *model.MetaTargetingChange
		want   error
		reason string
	}{
		{"no meta_targeting", metaTargetingAnswers{}, nil, domain.ErrTargetingRejected, "meta_targeting"},
		{"nothing named", metaTargetingAnswers{}, &model.MetaTargetingChange{}, domain.ErrTargetingRejected, "nothing to change"},
		{"archived ad set", metaTargetingAnswers{adSet: `{"id":"777","campaign_id":"555","status":"ARCHIVED"}`}, ages, domain.ErrTargetingUnwritable, "deleted or archived"},
		{"another account", metaTargetingAnswers{campaign: `{"id":"555","status":"PAUSED","account_id":"999"}`}, ages, domain.ErrCampaignAccountMismatch, ""},
		{"ad set of another campaign", metaTargetingAnswers{adSet: `{"id":"777","campaign_id":"999"}`}, ages, domain.ErrTargetingUnwritable, "not reported under it"},
		{"targeting unreadable", metaTargetingAnswers{held: `null`}, ages, domain.ErrTargetingUnwritable, "cannot replace safely"},
		{"narrowed", metaTargetingAnswers{held: `{"flexible_spec":[{},{}]}`}, &model.MetaTargetingChange{Interests: []string{"11"}}, domain.ErrTargetingUnwritable, "narrowed"},
		{"retired interest", metaTargetingAnswers{search: `{"data":[{"id":"11","valid":false}]}`}, &model.MetaTargetingChange{Interests: []string{"11"}}, domain.ErrTargetingRejected, "nothing was changed"},
		{"foreign audience", metaTargetingAnswers{audience: `{"id":"901","account_id":"999","subtype":"CUSTOM"}`}, &model.MetaTargetingChange{ExcludedCustomAudiences: []string{"901"}}, domain.ErrTargetingRejected, "excluded_custom_audiences"},
		{"EU country without the disclosures", metaTargetingAnswers{}, country("DE"), domain.ErrTargetingRejected, "DSA"},
		{"EU region without the disclosures", metaTargetingAnswers{search: `{"data":{"regions":{"77":{"key":"77","type":"region","country_code":"DE"}}}}`}, &model.MetaTargetingChange{Regions: []string{"77"}}, domain.ErrTargetingRejected, "add them in Meta Ads Manager first"},
		{"changed on Meta meanwhile", metaTargetingAnswers{heldLater: `{"geo_locations":{"countries":["CA"]}}`}, ages, domain.ErrTargetingUnwritable, "retry"},
		{"region inside a held country", metaTargetingAnswers{search: `{"data":{"regions":{"3847":{"key":"3847","type":"region","country_code":"US"}}}}`}, &model.MetaTargetingChange{Regions: []string{"3847"}}, domain.ErrTargetingRejected, "overlapping"},
		{"ages", metaTargetingAnswers{held: `{"age_max":25,"geo_locations":{"countries":["US"]}}`}, ages, domain.ErrTargetingRejected, "age_min 30 is above age_max 25"},
		{"Meta refuses", metaTargetingAnswers{postStatus: 400, postBody: `{"error":{"message":"secret","code":100,"error_subcode":1487}}`}, ages, domain.ErrTargetingRejected, "Meta refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newMetaTargetingStub(t, tc.a)
			c := metaTargetingCampaign()
			before := string(c.ConfigSnapshot)
			err := s.write(c, tc.m)
			if !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
			if tc.a.postStatus == 0 {
				assertNoMetaWrite(t, s.requests())
			}
			var reason string
			if r := new(rejectedTargetingError); errors.As(err, &r) {
				reason = r.reason
			} else if u := new(unwritableTargetingError); errors.As(err, &u) {
				reason = u.reason
			}
			if !strings.Contains(reason, tc.reason) || strings.Contains(reason, "metaConfig") || strings.Contains(reason, "created;") || strings.Contains(reason, "secret") {
				t.Errorf("reason = %q, want it to say %q in the update's words", reason, tc.reason)
			}
			if string(c.ConfigSnapshot) != before {
				t.Errorf("a refusal changed the snapshot: %s", c.ConfigSnapshot)
			}
		})
	}
}

// With both disclosures on the ad set an EU country is accepted.
func TestMeta_WriteTargeting_DisclosedEUCountry(t *testing.T) {
	s := newMetaTargetingStub(t, metaTargetingAnswers{dsa: `,"dsa_beneficiary":"LF","dsa_payor":"LF"`})
	if err := s.write(metaTargetingCampaign(), &model.MetaTargetingChange{Countries: []string{"DE"}}); err != nil {
		t.Fatalf("WriteTargeting: %v", err)
	}
	if n := len(metaWrites(s.requests())); n != 1 {
		t.Errorf("want one write, got %d", n)
	}
}

// A lookup that fails is a plain failure (nothing changed), and a write Meta did not confirm is
// unconfirmed; neither is recorded.
func TestMeta_WriteTargeting_FailedReadAndUnconfirmedWrite(t *testing.T) {
	s := newMetaTargetingStub(t, metaTargetingAnswers{})
	err := s.write(metaTargetingCampaign(), &model.MetaTargetingChange{Interests: []string{"11"}})
	if err == nil || errors.Is(err, domain.ErrTargetingRejected) || errors.Is(err, domain.ErrTargetingUnwritable) || errors.As(err, new(*unconfirmedTargetingWriteError)) {
		t.Errorf("failed lookup: %v", err)
	}
	assertNoMetaWrite(t, s.requests())

	for _, a := range []metaTargetingAnswers{{postBody: `{}`}, {postStatus: 500, postBody: `{}`}} {
		s := newMetaTargetingStub(t, a)
		c := metaTargetingCampaign()
		before := string(c.ConfigSnapshot)
		if err := s.write(c, &model.MetaTargetingChange{AgeMin: metaAge30()}); !errors.As(err, new(*unconfirmedTargetingWriteError)) {
			t.Errorf("%+v: want unconfirmed, got %v", a, err)
		}
		if n := len(metaWrites(s.requests())); n != 1 || string(c.ConfigSnapshot) != before {
			t.Errorf("%d write(s), snapshot %s", n, c.ConfigSnapshot)
		}
	}
}

// Each member needs create's flag as well as the update's; nothing is requested while one is off,
// and a clear needs only the update's.
func TestMeta_WriteTargeting_Gates(t *testing.T) {
	on := true
	for _, tc := range []struct {
		env string
		m   *model.MetaTargetingChange
	}{
		{constants.EnvMetaTargetingUpdateEnabled, &model.MetaTargetingChange{Countries: []string{"US"}}},
		{constants.EnvMetaAudienceTargetingEnabled, &model.MetaTargetingChange{AgeMin: metaAge30()}},
		{constants.EnvMetaAudienceTargetingEnabled, &model.MetaTargetingChange{AgeMax: metaAge30()}},
		{constants.EnvMetaAudienceTargetingEnabled, &model.MetaTargetingChange{Genders: []string{"male"}}},
		{constants.EnvMetaAudienceTargetingEnabled, &model.MetaTargetingChange{CustomAudiences: []string{"11"}}},
		{constants.EnvMetaAudienceTargetingEnabled, &model.MetaTargetingChange{ExcludedCustomAudiences: []string{"11"}}},
		{constants.EnvMetaAudienceTargetingEnabled, &model.MetaTargetingChange{AdvantageAudience: &on}},
		{constants.EnvMetaLocaleTargetingEnabled, &model.MetaTargetingChange{Locales: []int{6}}},
		{constants.EnvMetaInterestTargetingEnabled, &model.MetaTargetingChange{Interests: []string{"11"}}},
		{constants.EnvMetaBehaviorTargetingEnabled, &model.MetaTargetingChange{Behaviors: []string{"11"}}},
		{constants.EnvMetaBehaviorTargetingEnabled, &model.MetaTargetingChange{WorkPositions: []string{"11"}}},
		{constants.EnvMetaRegionTargetingEnabled, &model.MetaTargetingChange{Regions: []string{"11"}}},
		{constants.EnvMetaRegionTargetingEnabled, &model.MetaTargetingChange{Cities: []string{"11"}}},
	} {
		s := newMetaTargetingStub(t, metaTargetingAnswers{})
		t.Setenv(tc.env, "false")
		if err := s.write(metaTargetingCampaign(), tc.m); !errors.Is(err, domain.ErrTargetingRejected) || len(s.requests()) != 0 {
			t.Errorf("%s off, %+v: %v after %d request(s)", tc.env, *tc.m, err, len(s.requests()))
		}
	}
	s := newMetaTargetingStub(t, metaTargetingAnswers{held: `{"geo_locations":{"countries":["US"]},"locales":[6]}`})
	t.Setenv(constants.EnvMetaLocaleTargetingEnabled, "false")
	if err := s.write(metaTargetingCampaign(), &model.MetaTargetingChange{Locales: []int{}}); err != nil || len(metaWrites(s.requests())) != 1 {
		t.Errorf("clearing with the member's flag off: %v", err)
	}
}
