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
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// adSetEditAPI fakes campaign 555 with the ad sets 901, 902 and 903, all alike until answers replaces
// one: "budget 902", "bid 902", "targeting 902" or "settings 902" for a read, "POST 902" for a write.
type adSetEditAPI struct {
	d       *MetaDispatcher
	mu      sync.Mutex
	seen    []budgetRequest
	answers map[string]metaAddAnswer
}

func newAdSetEditAPI(t *testing.T, answers map[string]metaAddAnswer) *adSetEditAPI {
	t.Helper()
	for _, env := range []string{constants.EnvMetaScheduleUpdateEnabled, constants.EnvMetaTargetingUpdateEnabled, constants.EnvMetaAudienceTargetingEnabled, constants.EnvMetaSpecialAdCategoriesEnabled} {
		t.Setenv(env, "true")
	}
	a := &adSetEditAPI{answers: answers}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.seen = append(a.seen, budgetRequest{Method: r.Method, Path: r.URL.Path, Body: string(body)})
		id, fields := strings.TrimPrefix(r.URL.Path, "/"), r.URL.Query().Get("fields")
		head := `{"id":"` + id + `","campaign_id":"555","status":"PAUSED"`
		key, answer := "settings "+id, head+`,"daily_budget":"1000","start_time":"2027-01-01T00:00:00+0000","end_time":"2027-01-31T23:59:59+0000"}`
		switch {
		case r.Method == http.MethodPost:
			key, answer = "POST "+id, `{"success":true}`
		case id == "act_777":
			answer = `{"name":"LF","account_status":1,"currency":"USD"}`
		case id == "555":
			answer = `{"id":"555","name":"n","status":"PAUSED","account_id":"777"}`
		case strings.Contains(fields, "bid_amount"):
			key, answer = "bid "+id, head+`,"bid_strategy":"LOWEST_COST_WITHOUT_CAP"}`
		case strings.Contains(fields, "campaign{"):
			key, answer = "budget "+id, head+`,"daily_budget":"1000"}`
		case strings.Contains(fields, "targeting"):
			key, answer = "targeting "+id, `{"id":"`+id+`","targeting":`+metaHeldTargeting+`}`
		}
		w.Header().Set("Content-Type", "application/json")
		if ans, ok := a.answers[key]; ok {
			answer = ans.body
			if ans.status != 0 {
				w.WriteHeader(ans.status)
			}
		}
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)
	a.d = NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{}, meta.WithBaseURL(srv.URL))
	a.d.settingsNow = func() time.Time { return time.Date(2027, 1, 10, 12, 0, 0, 0, time.UTC) }
	return a
}

func (a *adSetEditAPI) requests() []budgetRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.seen)
}

// writes is every POST as "path body".
func (a *adSetEditAPI) writes() []string {
	var out []string
	for _, r := range metaWrites(a.requests()) {
		out = append(out, r.Path+" "+r.Body)
	}
	return out
}

func adSetEditRow() *model.Campaign {
	budget := 30.0
	return &model.Campaign{
		PlatformCampaignID: "555", BudgetAmount: &budget,
		Result:         []byte(`{"AccountID":"act_777","CampaignID":"555","AdSetID":"","AdSets":[{"AdSetID":"901","Name":"US","Budget":10},{"AdSetID":"902","Name":"UK","Budget":10},{"AdSetID":"903","Name":"JP","Budget":10}]}`),
		ConfigSnapshot: []byte(`{"endDate":"2027-01-31","adSets":[{"name":"US","budget":10,"geoTargets":["US"]},{"name":" UK ","budget":10,"geoTargets":["GB"],"targeting":{"ageMin":21}},{"name":"JP","budget":10}]}`),
	}
}

func TestMeta_WriteBudget_NamedAdSet(t *testing.T) {
	bid := func(rest string) map[string]metaAddAnswer {
		cap := metaAddAnswer{body: `{"id":"901","campaign_id":"555","bid_strategy":"COST_CAP","bid_amount":999999}`}
		return map[string]metaAddAnswer{"bid 901": cap, "bid 902": {body: `{"id":"902","campaign_id":"555",` + rest + `}`}}
	}
	const clicks = `"bid_strategy":"LOWEST_COST_WITH_BID_CAP","billing_event":"LINK_CLICKS","optimization_goal":"LINK_CLICKS","bid_amount":500`
	for name, tc := range map[string]struct {
		answers map[string]metaAddAnswer
		amount  float64
		want    string // "" is a write
	}{
		"automatic bid":                       {amount: 25},
		"above the cost cap":                  {bid(`"bid_strategy":"COST_CAP","bid_amount":2499`), 25, ""},
		"at the cost cap":                     {bid(`"bid_strategy":"COST_CAP","bid_amount":2500`), 25, "cost cap of 25.00"},
		"cost cap not reported":               {bid(`"bid_strategy":"COST_CAP"`), 25, "without a readable bid_amount"},
		"strategy not reported":               {bid(`"bid_amount":2500`), 25, "incomplete bid"},
		"bid cap without a goal":              {bid(`"bid_strategy":"LOWEST_COST_WITH_BID_CAP","billing_event":"LINK_CLICKS","bid_amount":500`), 25, "incomplete bid"},
		"bid cap without billing":             {bid(`"bid_strategy":"LOWEST_COST_WITH_BID_CAP","optimization_goal":"LINK_CLICKS","bid_amount":500`), 25, "incomplete bid"},
		"five times the bid cap":              {bid(clicks), 25, ""},
		"under five times the bid cap":        {bid(clicks), 24.99, "at least 5 times the bid"},
		"a bid cap that is not a click's":     {bid(`"bid_strategy":"LOWEST_COST_WITH_BID_CAP","billing_event":"IMPRESSIONS","optimization_goal":"REACH","bid_amount":2500`), 25, ""},
		"an ad set moved to another campaign": {map[string]metaAddAnswer{"budget 902": {body: `{"id":"902","campaign_id":"556","daily_budget":"1000"}`}}, 25, "belongs to 556"},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAdSetEditAPI(t, tc.answers)
			err := a.d.WriteBudget(context.Background(), "proj", model.ProviderMetaAds, adSetEditRow(), model.BudgetChange{Amount: tc.amount, Type: model.BudgetDaily, AdSetID: "902"})
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) || len(a.writes()) != 0 {
					t.Errorf("err = %v, writes %v", err, a.writes())
				}
				if strings.Contains(tc.want, "cost cap") && !errors.Is(err, domain.ErrBudgetAmountRejected) {
					t.Errorf("not a rejected amount: %v", err)
				}
				return
			}
			if err != nil || !slices.Equal(a.writes(), []string{`/902 {"daily_budget":"2500"}`}) {
				t.Errorf("err = %v, writes %v", err, a.writes())
			}
			for _, r := range a.requests() {
				if r.Path == "/901" || r.Path == "/903" {
					t.Errorf("another ad set was addressed: %+v", r)
				}
			}
		})
	}
}

// A campaign with one ad set sends the same requests with its id as without one.
func TestMeta_Edits_OneAdSetTakesItsOwnID(t *testing.T) {
	run := func(id string) []budgetRequest {
		a := newAdSetEditAPI(t, nil)
		row := metaBudgetCampaign()
		row.Result = []byte(`{"AccountID":"act_777","AdSetID":"901"}`)
		row.ConfigSnapshot = []byte(`{"geoTargets":["US"]}`)
		if err := a.d.WriteBudget(context.Background(), "proj", model.ProviderMetaAds, row, model.BudgetChange{Amount: 25, Type: model.BudgetDaily, AdSetID: id}); err != nil {
			t.Fatal(err)
		}
		if err := a.d.WriteTargeting(context.Background(), "proj", model.ProviderMetaAds, row, model.TargetingChange{Meta: &model.MetaTargetingChange{AdSetID: id, AgeMin: metaAge30()}}); err != nil {
			t.Fatal(err)
		}
		assertSnapshot(t, row, `{"geoTargets":["US"],"targeting":{"ageMin":30}}`)
		return a.requests()
	}
	if without, with := run(""), run("901"); !slices.Equal(without, with) || len(metaWrites(with)) != 2 {
		t.Errorf("requests without the id %v, with it %v", without, with)
	}
	// Its budget is not checked against the bid, so the bid is not read and a cost cap does not refuse it.
	a := newAdSetEditAPI(t, map[string]metaAddAnswer{"bid 901": {body: `{"id":"901","campaign_id":"555","bid_strategy":"COST_CAP","bid_amount":999999}`}})
	row := metaBudgetCampaign()
	row.Result = []byte(`{"AccountID":"act_777","AdSetID":"901"}`)
	if err := a.d.WriteBudget(context.Background(), "proj", model.ProviderMetaAds, row, model.BudgetChange{Amount: 25, Type: model.BudgetDaily, AdSetID: "901"}); err != nil || len(a.writes()) != 1 {
		t.Errorf("one ad set with a cost cap: %v, writes %v", err, a.writes())
	}
	a = newAdSetEditAPI(t, nil)
	err := a.d.WriteBudget(context.Background(), "proj", model.ProviderMetaAds, row, model.BudgetChange{Amount: 25, Type: model.BudgetDaily, AdSetID: "902"})
	if !errors.Is(err, domain.ErrMetaAdSetNotRecorded) || len(a.requests()) != 0 {
		t.Errorf("another id: %v, requests %v", err, a.requests())
	}
	// An adopted row keeps its own refusal, id or not.
	row.Result = []byte(`{"AccountID":"act_777"}`)
	err = a.d.WriteBudget(context.Background(), "proj", model.ProviderMetaAds, row, model.BudgetChange{Amount: 25, Type: model.BudgetDaily, AdSetID: "902"})
	if !errors.Is(err, domain.ErrCampaignNotProvisioned) || len(a.requests()) != 0 {
		t.Errorf("adopted: %v, requests %v", err, a.requests())
	}
}

func TestMeta_WriteTargeting_NamedAdSet(t *testing.T) {
	write := func(a *adSetEditAPI, row *model.Campaign, m model.MetaTargetingChange) error {
		m.AdSetID = "902"
		return a.d.WriteTargeting(context.Background(), "proj", model.ProviderMetaAds, row, model.TargetingChange{Meta: &m})
	}
	a, row := newAdSetEditAPI(t, nil), adSetEditRow()
	if err := write(a, row, model.MetaTargetingChange{AgeMin: metaAge30()}); err != nil {
		t.Fatal(err)
	}
	if w := a.writes(); len(w) != 1 || !strings.HasPrefix(w[0], "/902 ") || !strings.Contains(w[0], `"age_min":30`) {
		t.Errorf("writes = %v", w)
	}
	assertSnapshot(t, row, `{"endDate":"2027-01-31","adSets":[{"name":"US","budget":10,"geoTargets":["US"]},{"name":" UK ","budget":10,"geoTargets":["GB"],"targeting":{"ageMin":30}},{"name":"JP","budget":10}]}`)

	// The snapshot update-campaign replaced has no entry of that name, or two: it is left alone.
	for _, snap := range []string{`{"adSets":[{"name":"US"},{"name":"Other"}]}`, `{"adSets":[{"name":"UK"},{"name":"UK"}]}`, `{"geoTargets":["US"]}`} {
		a, row := newAdSetEditAPI(t, nil), adSetEditRow()
		row.ConfigSnapshot = []byte(snap)
		if err := write(a, row, model.MetaTargetingChange{AgeMin: metaAge30()}); err != nil || string(row.ConfigSnapshot) != snap {
			t.Errorf("%s: %v, snapshot %s", snap, err, row.ConfigSnapshot)
		}
	}

	// The disclosures checked are the named ad set's: 901 has them, 902 does not, and the reverse.
	disclosed := metaAddAnswer{body: `{"id":"%","targeting":` + metaHeldTargeting + `,"dsa_beneficiary":"LF","dsa_payor":"LF"}`}
	for id, ok := range map[string]bool{"901": false, "902": true} {
		ans := disclosed
		ans.body = strings.Replace(ans.body, "%", id, 1)
		a := newAdSetEditAPI(t, map[string]metaAddAnswer{"targeting " + id: ans})
		err := write(a, adSetEditRow(), model.MetaTargetingChange{Countries: []string{"DE"}})
		if ok && (err != nil || len(a.writes()) != 1) {
			t.Errorf("902 has the disclosures: %v, writes %v", err, a.writes())
		}
		if !ok && (!errors.Is(err, domain.ErrTargetingRejected) || len(a.writes()) != 0) {
			t.Errorf("only 901 has the disclosures: %v, writes %v", err, a.writes())
		}
	}
	// A special ad category is the campaign's, so it binds the named ad set too.
	a = newAdSetEditAPI(t, map[string]metaAddAnswer{"settings 555": {body: `{"id":"555","status":"PAUSED","account_id":"777","special_ad_categories":["HOUSING"],"special_ad_category_country":["US"]}`}})
	if err := write(a, adSetEditRow(), model.MetaTargetingChange{AgeMin: metaAge30()}); !errors.Is(err, domain.ErrTargetingRejected) || len(a.writes()) != 0 {
		t.Errorf("special ad category: %v, writes %v", err, a.writes())
	}
}

func TestMeta_WriteSchedule_SeveralAdSets(t *testing.T) {
	const refusal902 = "Meta refused it for ad set 902 (for example, a lifetime budget too small for the longer flight), which keeps its old end date"
	const end = ` {"end_time":"2027-03-31T23:59:59+0000"}`
	refused := metaAddAnswer{http.StatusBadRequest, `{"error":{"message":"no","code":100}}`}
	denied := metaAddAnswer{http.StatusForbidden, `{"error":{"message":"no","code":200}}`}
	unclear := metaAddAnswer{http.StatusInternalServerError, `{"error":{"message":"down","code":2}}`}
	settings := func(id, status, end string) metaAddAnswer {
		return metaAddAnswer{body: `{"id":"` + id + `","campaign_id":"555","status":"` + status + `","start_time":"2027-01-01T00:00:00+0000","end_time":"` + end + `"}`}
	}
	gone := func(id, status string) metaAddAnswer { return settings(id, status, "2027-01-31T23:59:59+0000") }
	ended := func(id string) metaAddAnswer { return settings(id, "DELETED", "2027-03-31T23:59:59+0000") }
	has := func(id string) metaAddAnswer { return settings(id, "PAUSED", "2027-03-31T23:59:59+0000") }
	for name, tc := range map[string]struct {
		answers     map[string]metaAddAnswer
		writes      []string
		reason      string // the reason of a partial change
		advice      string // what that reason tells the caller to do
		unconfirmed bool
		refusal     string // the reason of a refusal that changed nothing
	}{
		"all":                {writes: []string{"/901" + end, "/902" + end, "/903" + end}},
		"one has it already": {answers: map[string]metaAddAnswer{"settings 901": has("901")}, writes: []string{"/902" + end, "/903" + end}},
		"all have it":        {answers: map[string]metaAddAnswer{"settings 901": has("901"), "settings 902": has("902"), "settings 903": has("903")}},
		"the first refused":  {answers: map[string]metaAddAnswer{"POST 901": refused}, writes: []string{"/901" + end}, refusal: "ad set 901: Meta refused"},
		"the second refused": {answers: map[string]metaAddAnswer{"POST 902": refused}, writes: []string{"/901" + end, "/902" + end},
			reason: "the new end date is set on ad set 901; " + refusal902 + "; ad set 903 was not changed;", advice: "Fix that ad set"},
		"resent, and refused again": {answers: map[string]metaAddAnswer{"settings 901": has("901"), "POST 902": refused}, writes: []string{"/902" + end},
			reason: "the new end date is set on ad set 901; " + refusal902 + "; ad set 903 was not changed;", advice: "Fix that ad set"},
		"the second not permitted": {answers: map[string]metaAddAnswer{"POST 902": denied}, writes: []string{"/901" + end, "/902" + end},
			reason: "the new end date is set on ad set 901; ad set 902 did not take it and keeps its old end date; ad set 903 was not changed;", advice: "send the same end date again to finish"},
		"the second unclear": {answers: map[string]metaAddAnswer{"POST 902": unclear}, writes: []string{"/901" + end, "/902" + end}, unconfirmed: true,
			reason: "the new end date is set on ad set 901; whether it reached ad set 902 is UNCONFIRMED; ad set 903 was not changed;"},
		"the first unclear": {answers: map[string]metaAddAnswer{"POST 901": unclear}, writes: []string{"/901" + end}, unconfirmed: true,
			reason: "whether it reached ad set 901 is UNCONFIRMED; each of ad sets 902, 903 was not changed;"},
		"the last deleted":   {answers: map[string]metaAddAnswer{"settings 903": gone("903", "DELETED")}, writes: []string{"/901" + end, "/902" + end}},
		"the first archived": {answers: map[string]metaAddAnswer{"settings 901": gone("901", "ARCHIVED")}, writes: []string{"/902" + end, "/903" + end}},
		"all deleted": {answers: map[string]metaAddAnswer{"settings 901": gone("901", "DELETED"), "settings 902": gone("902", "DELETED"), "settings 903": gone("903", "ARCHIVED")},
			refusal: "every ad set of this campaign is deleted"},
		"all deleted, with the end already": {answers: map[string]metaAddAnswer{"settings 901": ended("901"), "settings 902": ended("902"), "settings 903": ended("903")},
			refusal: "every ad set of this campaign is deleted"},
		"the last ended":        {answers: map[string]metaAddAnswer{"settings 903": settings("903", "PAUSED", "2027-01-05T23:59:59+0000")}, refusal: "ad set 903: the campaign has already ended"},
		"the last not reported": {answers: map[string]metaAddAnswer{"settings 903": {http.StatusBadRequest, `{"error":{"message":"gone","code":100,"error_subcode":33}}`}}, refusal: "ad set 903: Meta does not report"},
	} {
		t.Run(name, func(t *testing.T) {
			a, row := newAdSetEditAPI(t, tc.answers), adSetEditRow()
			err := a.d.WriteSchedule(context.Background(), "proj", model.ProviderMetaAds, row, model.ScheduleChange{EndDate: "2027-03-31"})
			if !slices.Equal(a.writes(), tc.writes) {
				t.Errorf("writes = %v, want %v", a.writes(), tc.writes)
			}
			var snap struct{ EndDate string }
			_ = json.Unmarshal(row.ConfigSnapshot, &snap)
			if recorded := row.EndDate != nil && snap.EndDate == "2027-03-31"; recorded != (tc.reason+tc.refusal == "") {
				t.Errorf("row end %v, snapshot %s", row.EndDate, snap.EndDate)
			}
			var partial *partialScheduleError
			var refusal *scheduleRefusalError
			switch {
			case tc.reason != "":
				if !errors.As(err, &partial) || !strings.HasPrefix(partial.reason, tc.reason) || !strings.Contains(partial.reason, tc.advice) || partial.unconfirmed != tc.unconfirmed {
					t.Errorf("err = %v", err)
				}
			case tc.refusal != "":
				if !errors.As(err, &refusal) || !strings.HasPrefix(refusal.reason, tc.refusal) {
					t.Errorf("err = %v", err)
				}
			case err != nil:
				t.Error(err)
			}
		})
	}
}

func TestMeta_AddMetaAd_NamedAdSet(t *testing.T) {
	metaAddFlags(t)
	row := func(goal string) *model.Campaign {
		c := metaAddRow()
		c.Result = []byte(`{"AccountID":"act_777","CampaignID":"555","OptimizationGoal":"` + goal + `","AdSets":[{"AdSetID":"887"},{"AdSetID":"888"}],"Ads":[{"AdSetID":"887","AdID":"900","VideoID":"5"},{"AdSetID":"888","AdID":"901"}]}`)
		return c
	}
	into := func(id string) model.MetaAdAdd {
		return metaAdd(func(a *model.MetaAdAdd) { a.AdSetID, a.Activate, a.ReplacesAdID = id, true, "901" })
	}
	api := &metaAddAPI{}
	got, err := runMetaAdd(t, api, row(""), metaAddBrief(), into("888"), nil)
	if err != nil || got.AdSetID != "888" || api.body("POST /act_777/ads")["adset_id"] != "888" {
		t.Fatalf("result %+v, %v, ad %v", got, err, api.body("POST /act_777/ads"))
	}
	if want := []string{"GET /555", "GET /888", "GET /901", "GET /888/ads", "POST /act_777/adcreatives", "POST /act_777/ads", "POST /903"}; !slices.Equal(api.requests(), want) {
		t.Errorf("requests = %v, want %v", api.requests(), want)
	}
	// Ad 901 is in 888, so it cannot be replaced through 887.
	api = &metaAddAPI{answers: map[string]metaAddAnswer{"GET /887": {body: `{"id":"887","campaign_id":"555","status":"PAUSED"}`}}}
	if _, err := runMetaAdd(t, api, row(""), metaAddBrief(), into("887"), nil); !errors.Is(err, domain.ErrMetaAdNotInAdSet) || len(api.writes()) != 0 {
		t.Errorf("replace across ad sets: %v, writes %v", err, api.writes())
	}
	// Ad recall takes one kind of ad per ad set, and only the named ad set's ads decide it.
	api = &metaAddAPI{answers: map[string]metaAddAnswer{"GET /888": {body: `{"id":"888","campaign_id":"555","status":"PAUSED"}`}}}
	if _, err := runMetaAdd(t, api, row(meta.OptimizationAdRecallLift), metaAddBrief(), into("888"), nil); err != nil {
		t.Errorf("an image ad beside 888's image ad: %v", err)
	}
	api = &metaAddAPI{}
	if _, err := runMetaAdd(t, api, row(meta.OptimizationAdRecallLift), metaAddBrief(), into("887"), nil); !errors.Is(err, domain.ErrMetaAdAddInvalid) || len(api.requests()) != 0 {
		t.Errorf("an image ad beside 887's video ad: %v, requests %v", err, api.requests())
	}
}
