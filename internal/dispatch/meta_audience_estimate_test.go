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
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// The estimate is made for the account a create would use: the project's own, else the LF system one.
func TestMeta_EstimateAudienceReadsTheCreatesAccount(t *testing.T) {
	t.Setenv(constants.EnvMetaAudienceTargetingEnabled, "true")
	sys := activeMetaConn(goodMetaCreds)
	sys.AccountID = "act_999"
	for account, repo := range map[string]connReader{
		"act_777": fakeConnReader{conn: activeMetaConn(goodMetaCreds)},
		"act_999": &scopedConnReader{rows: map[string]*model.Connection{model.SystemProjectID: sys}},
	} {
		t.Run(account, func(t *testing.T) {
			ready := true
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/"+account+"/delivery_estimate" || !strings.Contains(r.URL.Query().Get("targeting_spec"), `"age_min":25`) {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				w.Header().Set("Content-Type", "application/json")
				if ready {
					_, _ = io.WriteString(w, `{"data":[{"estimate_ready":true,"estimate_mau_lower_bound":1200,"estimate_mau_upper_bound":1400}]}`)
					return
				}
				_, _ = io.WriteString(w, `{"data":[{"estimate_ready":false,"estimate_mau_lower_bound":0,"estimate_mau_upper_bound":0}]}`)
			}))
			defer srv.Close()
			d := NewMetaDispatcher(repo, identityEncryptor{}, meta.WithBaseURL(srv.URL))
			// Fields that do not decide the audience are not needed and not judged.
			config := json.RawMessage(`{"metaConfig":{"geoTargets":["US","IR"],"targeting":{"ageMin":25},"budget":-1,"callToAction":"nope"}}`)
			res, called, err := d.EstimateMetaAudience(context.Background(), "cncf", model.ProviderMetaAds, config)
			if err != nil || !called {
				t.Fatalf("called=%v err=%v", called, err)
			}
			if res.AccountID != account || res.Status != "available" || res.Lower == nil || *res.Lower != 1200 ||
				res.Upper == nil || *res.Upper != 1400 || !slices.Equal(res.Countries, []string{"US"}) {
				t.Fatalf("res = %+v", res)
			}
			ready = false
			if res, _, err = d.EstimateMetaAudience(context.Background(), "cncf", model.ProviderMetaAds, config); err != nil || res.Status != "not_ready" || res.Lower != nil || res.Upper != nil {
				t.Fatalf("not ready: res = %+v, err = %v; want no bounds", res, err)
			}
		})
	}
}

// With every create flag off, an option is refused with PreflightCreate's own sentence, and nothing
// is sent. So is a field of the wrong type.
func TestMeta_EstimateAudienceRefusesInTheCreatesWords(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected Meta request %s", r.URL)
	}))
	defer srv.Close()
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{}, meta.WithBaseURL(srv.URL))
	for name, tc := range map[string]struct{ fields, want string }{
		"targeting off":            {`"targeting":{"ageMin":25}`, constants.EnvMetaAudienceTargetingEnabled},
		"special category off":     {`"specialAdCategories":["EMPLOYMENT"]`, "is not \"true\""},
		"advantage placements off": {`"advantagePlacements":true`, "is not \"true\""},
		"more placements off":      {`"placements":{"InstagramExplore":false}`, constants.EnvMetaMorePlacementsEnabled},
		"audience network alone":   {`"placements":{"FacebookFeed":false,"InstagramFeed":false,"AudienceNetwork":true}`, "placements.AudienceNetwork"},
		"placement as text":        {`"placements":{"Reels":"yes"}`, `"placements" must be an object of booleans`},
		"brand safety off":         {`"brandSafety":{"contentFilterLevels":["FACEBOOK_STRICT"]}`, "is not \"true\""},
		"optimization goal off":    {`"optimizationGoal":"LANDING_PAGE_VIEWS"`, "is not \"true\""},
		"lead form off":            {`"objective":"leads","leadFormId":"555"`, "is not \"true\""},
		"targeting as text":        {`"targeting":"25-54"`, `"targeting" must be an object`},
	} {
		config := json.RawMessage(`{"metaConfig":{` + tc.fields + `}}`)
		cerr := d.PreflightCreate(context.Background(), "cncf", model.ProviderMetaAds, config)
		res, called, err := d.EstimateMetaAudience(context.Background(), "cncf", model.ProviderMetaAds, config)
		msg, refused := domain.AsPreflightRefusal(err)
		if res != nil || called || !refused || !strings.Contains(msg, tc.want) {
			t.Errorf("%s: = %+v, called=%v, err=%v; want a refusal with %q", name, res, called, err, tc.want)
			continue
		}
		if cerr == nil || cerr.Error() != err.Error() {
			t.Errorf("%s: refusal %q, want the create's %v", name, err, cerr)
		}
	}
	// The create fails its strict decode in the job; here it is a refusal that names the field.
	_, called, err := d.EstimateMetaAudience(context.Background(), "cncf", model.ProviderMetaAds, json.RawMessage(`{"metaConfig":{"geoTargets":"US"}}`))
	if msg, ok := domain.AsPreflightRefusal(err); !ok || called || !strings.Contains(msg, "geoTargets has the wrong type") {
		t.Errorf("wrong type: called=%v err=%v", called, err)
	}
}

// A connection a create could not use is refused before anything is sent.
func TestMeta_EstimateAudienceLocalRefusals(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected Meta request %s", r.URL)
	}))
	defer srv.Close()
	noAccount, badAccount, noPage, badPage := activeMetaConn(goodMetaCreds), activeMetaConn(goodMetaCreds), activeMetaConn(goodMetaCreds), activeMetaConn(goodMetaCreds)
	noAccount.AccountID, badAccount.AccountID, noPage.ProviderConfig = "", "act_7/7", nil
	badPage.ProviderConfig = map[string]string{"page_id": "not-a-page"}
	for name, tc := range map[string]struct {
		repo connReader
		want error
	}{
		"no connection":        {fakeConnReader{err: domain.ErrNotFound}, domain.ErrNotFound},
		"no ad account":        {fakeConnReader{conn: noAccount}, domain.ErrAccountNotSelected},
		"malformed ad account": {fakeConnReader{conn: badAccount}, domain.ErrConnectionNotUsable},
		"no page":              {fakeConnReader{conn: noPage}, domain.ErrProviderConfigInvalid},
		"malformed page":       {fakeConnReader{conn: badPage}, domain.ErrProviderConfigInvalid},
	} {
		d := NewMetaDispatcher(tc.repo, identityEncryptor{}, meta.WithBaseURL(srv.URL))
		res, called, err := d.EstimateMetaAudience(context.Background(), "cncf", model.ProviderMetaAds, json.RawMessage(`{"metaConfig":{}}`))
		if res != nil || called || !errors.Is(err, tc.want) {
			t.Errorf("%s: = %+v, called=%v, err=%v; want %v", name, res, called, err, tc.want)
		}
		if _, refused := domain.AsPreflightRefusal(err); refused {
			t.Errorf("%s: %v blames the request for a connection it cannot repair", name, err)
		}
	}
}
