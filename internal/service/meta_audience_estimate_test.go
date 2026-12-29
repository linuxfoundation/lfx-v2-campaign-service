// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

type mockMetaAudienceEstimator struct {
	res    *model.MetaAudienceEstimate
	err    error
	calls  int
	config string
}

func (m *mockMetaAudienceEstimator) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (m *mockMetaAudienceEstimator) EstimateMetaAudience(_ context.Context, _ string, _ model.Provider, config json.RawMessage) (*model.MetaAudienceEstimate, bool, error) {
	m.calls++
	m.config = string(config)
	return m.res, true, m.err
}

func estimatePayload(metaConfig any) *conn.EstimateMetaAdsAudiencePayload {
	return &conn.EstimateMetaAdsAudiencePayload{ProjectID: "cncf", MetaConfig: metaConfig}
}

func TestEstimateMetaAdsAudience(t *testing.T) {
	t.Setenv(constants.EnvMetaAudienceEstimateEnabled, "true")
	lo, hi := int64(1200), int64(1400)
	d := &mockMetaAudienceEstimator{res: &model.MetaAudienceEstimate{AccountID: "act_777", Status: "available", Lower: &lo, Upper: &hi, Countries: []string{"US"}}}
	res, err := metaLookupService(d).EstimateMetaAdsAudience(context.Background(), estimatePayload(map[string]any{"geoTargets": []any{"US"}}))
	if err != nil {
		t.Fatal(err)
	}
	if res.AccountID != "act_777" || res.Status != "available" || *res.AudienceSizeLowerBound != lo || *res.AudienceSizeUpperBound != hi || len(res.Countries) != 1 {
		t.Errorf("res = %+v", res)
	}
	if want := `{"metaConfig":{"geoTargets":["US"]}}`; d.config != want {
		t.Errorf("config = %s, want %s", d.config, want)
	}
	// Not ready carries no size at all, never a 0.
	d.res = &model.MetaAudienceEstimate{AccountID: "act_777", Status: "not_ready"}
	res, err = metaLookupService(d).EstimateMetaAdsAudience(context.Background(), estimatePayload(map[string]any{}))
	if err != nil || res.Status != "not_ready" || res.AudienceSizeLowerBound != nil || res.AudienceSizeUpperBound != nil || res.Countries == nil {
		t.Errorf("not ready: res = %+v, err = %v", res, err)
	}
}

// Refused before the dispatcher runs: the flag, the reserved scope and a metaConfig that is no object.
func TestEstimateMetaAdsAudience_RefusedLocally(t *testing.T) {
	object := map[string]any{}
	for name, tc := range map[string]struct {
		flag string
		p    *conn.EstimateMetaAdsAudiencePayload
		want string
	}{
		"flag unset":    {"", estimatePayload(object), constants.EnvMetaAudienceEstimateEnabled},
		"flag false":    {"false", estimatePayload(object), constants.EnvMetaAudienceEstimateEnabled},
		"flag TRUE":     {"TRUE", estimatePayload(object), constants.EnvMetaAudienceEstimateEnabled},
		"system scope":  {"true", &conn.EstimateMetaAdsAudiencePayload{ProjectID: model.SystemProjectID, MetaConfig: object}, ""},
		"null config":   {"true", estimatePayload(nil), "must be an object"},
		"string config": {"true", estimatePayload("US"), "must be an object"},
	} {
		t.Setenv(constants.EnvMetaAudienceEstimateEnabled, tc.flag)
		d := &mockMetaAudienceEstimator{res: &model.MetaAudienceEstimate{}}
		_, err := metaLookupService(d).EstimateMetaAdsAudience(context.Background(), tc.p)
		var bad *conn.BadRequestError
		if err == nil || d.calls != 0 || (tc.want != "" && (!errors.As(err, &bad) || !strings.Contains(bad.Message, tc.want))) {
			t.Errorf("%s: err = %T %v after %d calls, want a refusal with %q", name, err, err, d.calls, tc.want)
		}
	}
}

// A refusal is the create's 400; anything else is classified without Meta's text.
func TestEstimateMetaAdsAudience_Errors(t *testing.T) {
	t.Setenv(constants.EnvMetaAudienceEstimateEnabled, "true")
	run := func(d *mockMetaAudienceEstimator) (int, error) {
		rec := &recordingMetrics{}
		o := &Orchestrator{dispatchers: map[model.Provider]PlatformDispatcher{model.ProviderMetaAds: d}}
		o.SetMetrics(rec)
		svc := metaLookupService(d)
		svc.SetOrchestrator(o)
		_, err := svc.EstimateMetaAdsAudience(context.Background(), estimatePayload(map[string]any{}))
		failed := 0
		for _, c := range rec.upstreamCalls() {
			if c.operation != opEstimateMetaAudience {
				t.Errorf("recorded as %s", c.operation)
			}
			if c.outcome == callOutcomeError {
				failed++
			}
		}
		return failed, err
	}
	var bad *conn.BadRequestError
	if failed, err := run(&mockMetaAudienceEstimator{err: domain.PreflightRefusalf("interest 6003 is retired")}); !errors.As(err, &bad) || bad.Message != "interest 6003 is retired" || failed != 0 {
		t.Errorf("refusal: err = %T %v, %d failed calls recorded", err, err, failed)
	}
	var nf *conn.NotFoundError
	if _, err := run(&mockMetaAudienceEstimator{err: domain.ErrNotFound}); !errors.As(err, &nf) {
		t.Errorf("no connection: err = %T %v, want a 404", err, err)
	}
	var su *conn.ConnServiceUnavailableError
	for _, d := range []*mockMetaAudienceEstimator{{err: errors.New("meta said SECRET")}, {}} {
		if _, err := run(d); !errors.As(err, &su) || strings.Contains(su.Message, "SECRET") {
			t.Errorf("err = %T %v, want a 503 without Meta's text", err, err)
		}
	}
}

// Inputs naming a resource of the shared Meta account need global_marketing_ops, fail closed, before
// the dispatcher runs; other targeting needs no role check.
func TestEstimateMetaAdsAudience_SharedResourcesNeedMarketingOps(t *testing.T) {
	t.Setenv(constants.EnvMetaAudienceEstimateEnabled, "true")
	t.Setenv(constants.EnvMetaConversionsPixelRoleEnabled, "true") // #1171
	pixel := map[string]any{"objective": "conversions", "pixelId": "4242"}
	audiences := map[string]any{"targeting": map[string]any{"customAudiences": []any{"111"}}}
	excluded := map[string]any{"targeting": map[string]any{"excludedCustomAudiences": []any{"111"}}}
	form := map[string]any{"leadFormId": "555"}
	custom := map[string]any{"objective": "conversions", "customConversionId": "7788"}
	lists := map[string]any{"brandSafety": map[string]any{"excludedPublisherListIds": []any{"111"}}}
	ctx := ctxWithActor(&model.Actor{Username: "ed"})
	for _, tc := range []struct {
		name    string
		config  map[string]any
		checker MarketingOpsChecker
		want    string // "ok", "403" or "503"
	}{
		{"granted", audiences, &fakeMarketingOps{allow: true}, "ok"},
		{"audiences denied", audiences, &fakeMarketingOps{}, "403"},
		{"exclusions denied", excluded, &fakeMarketingOps{}, "403"},
		{"lead form denied", form, &fakeMarketingOps{}, "403"},
		{"custom conversion denied", custom, &fakeMarketingOps{}, "403"},
		{"custom conversion, check failed", custom, &fakeMarketingOps{err: errors.New("nats down")}, "503"},
		{"conversions pixel denied", pixel, &fakeMarketingOps{}, "403"},
		{"conversions pixel, check failed", pixel, &fakeMarketingOps{err: errors.New("nats down")}, "503"},
		{"block lists denied", lists, &fakeMarketingOps{}, "403"},
		{"check failed", audiences, &fakeMarketingOps{err: errors.New("nats down")}, "503"},
		{"no checker", audiences, nil, "503"},
		{"nothing shared", map[string]any{"targeting": map[string]any{"ageMin": 25}}, nil, "ok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &mockMetaAudienceEstimator{res: &model.MetaAudienceEstimate{Status: "not_ready"}}
			svc := metaLookupService(d)
			if tc.checker != nil {
				svc.SetMarketingOpsChecker(tc.checker)
			}
			_, err := svc.EstimateMetaAdsAudience(ctx, estimatePayload(tc.config))
			var forbidden *conn.ForbiddenError
			var unavailable *conn.ConnServiceUnavailableError
			if tc.want == "ok" && (err != nil || d.calls != 1) ||
				tc.want == "403" && !errors.As(err, &forbidden) || tc.want == "503" && !errors.As(err, &unavailable) {
				t.Errorf("err = %T %v after %d calls, want %s", err, err, d.calls, tc.want)
			}
			if tc.want != "ok" && d.calls != 0 {
				t.Errorf("the dispatcher ran on a refusal")
			}
		})
	}
}
