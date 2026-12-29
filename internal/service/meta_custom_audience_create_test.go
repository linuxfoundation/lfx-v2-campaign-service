// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

type mockMetaAudienceCreator struct {
	res   *model.MetaCustomAudienceCreated
	err   error
	calls int
	got   meta.CustomAudienceSpec
}

func (m *mockMetaAudienceCreator) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (m *mockMetaAudienceCreator) CreateMetaCustomAudience(_ context.Context, _ string, _ model.Provider, s meta.CustomAudienceSpec) (*model.MetaCustomAudienceCreated, bool, error) {
	m.calls++
	m.got = s
	return m.res, true, m.err
}

func intPtrTo(v int) *int { return &v }

func metaAudiencePayload() *conn.CreateMetaAdsCustomAudiencePayload {
	return &conn.CreateMetaAdsCustomAudiencePayload{ProjectID: "cncf", Name: "Visitors", Kind: "website",
		PixelID: strPtr("55"), URLContains: []string{"example.org"}, RetentionDays: intPtrTo(90)}
}

// Every payload field reaches the platform's spec, and the created audience is mapped back.
func TestCreateMetaAdsCustomAudience_MapsEveryField(t *testing.T) {
	t.Setenv(constants.EnvMetaAudienceCreateEnabled, "true")
	d := &mockMetaAudienceCreator{res: &model.MetaCustomAudienceCreated{AccountID: "act_1", ID: "9", Name: "Visitors"}}
	res, err := metaLeadFormService(d, &fakeMarketingOps{allow: true}).CreateMetaAdsCustomAudience(opsActor, metaAudiencePayload())
	if err != nil || *res != (conn.MetaAdsCustomAudienceCreated{AccountID: "act_1", ID: "9", Name: "Visitors"}) {
		t.Fatalf("created %+v, %v", res, err)
	}
	if d.calls != 1 || d.got.PixelID != "55" {
		t.Errorf("calls %d, spec %+v", d.calls, d.got)
	}
	// All at once, which no create accepts, so that a dropped line shows.
	spec, err := metaCustomAudienceSpec(&conn.CreateMetaAdsCustomAudiencePayload{Name: "n", Description: strPtr("d"), Kind: "k",
		RetentionDays: intPtrTo(1), PixelID: strPtr("2"), URLContains: []string{"3"}, Event: strPtr("4"), InstagramUserID: strPtr("5"),
		LeadFormID: strPtr("6"), OriginAudienceID: strPtr("7"), Countries: []string{"8"}, RatioPercent: intPtrTo(9), StartingRatioPercent: intPtrTo(10)})
	got, _ := json.Marshal(spec)
	const want = `{"Name":"n","Description":"d","Kind":"k","RetentionDays":1,"PixelID":"2","URLContains":["3"],"Event":"4","InstagramUserID":"5",` +
		`"LeadFormID":"6","OriginAudienceID":"7","Countries":["8"],"RatioPercent":9,"StartingRatioPercent":10}`
	if err != nil || string(got) != want {
		t.Errorf("spec = %s, %v", got, err)
	}
}

// The scope, the flag, the role and the audience are checked in that order, all before the dispatcher.
func TestCreateMetaAdsCustomAudience_RefusedBeforeTheDispatcher(t *testing.T) {
	allow := &fakeMarketingOps{allow: true}
	noPixel := func(p *conn.CreateMetaAdsCustomAudiencePayload) { p.PixelID = nil }
	for name, tc := range map[string]struct {
		flag string
		ops  MarketingOpsChecker
		ctx  context.Context
		mut  func(*conn.CreateMetaAdsCustomAudiencePayload)
		want string
		msg  string
	}{
		"flag off":         {flag: "", ops: allow, ctx: opsActor, want: "400", msg: "disabled on this deployment"},
		"flag typo":        {flag: "TRUE", ops: allow, ctx: opsActor, want: "400", msg: "disabled on this deployment"},
		"not ops, invalid": {flag: "true", ops: &fakeMarketingOps{}, ctx: opsActor, mut: noPixel, want: "403"},
		"check failed":     {flag: "true", ops: &fakeMarketingOps{err: errors.New("nats down")}, ctx: opsActor, want: "503"},
		"no checker":       {flag: "true", ctx: opsActor, want: "503"},
		"no actor":         {flag: "true", ops: allow, ctx: context.Background(), want: "503"},
		"invalid":          {flag: "true", ops: allow, ctx: opsActor, mut: noPixel, want: "400", msg: "pixel_id must be"},
		"blank text": {flag: "true", ops: allow, ctx: opsActor, want: "400", msg: "event must not be blank",
			mut: func(p *conn.CreateMetaAdsCustomAudiencePayload) { p.Event = strPtr(" ") }},
		"a zero": {flag: "true", ops: allow, ctx: opsActor, want: "400", msg: "ratio_percent must not be 0",
			mut: func(p *conn.CreateMetaAdsCustomAudiencePayload) { p.RatioPercent = intPtrTo(0) }},
		"reserved scope": {flag: "", ops: allow, ctx: opsActor, want: "404",
			mut: func(p *conn.CreateMetaAdsCustomAudiencePayload) { p.ProjectID = model.SystemProjectID }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(constants.EnvMetaAudienceCreateEnabled, tc.flag)
			d := &mockMetaAudienceCreator{}
			p := metaAudiencePayload()
			if tc.mut != nil {
				tc.mut(p)
			}
			_, err := metaLeadFormService(d, tc.ops).CreateMetaAdsCustomAudience(tc.ctx, p)
			code := errCode(err)
			var forbidden *conn.ForbiddenError
			if errors.As(err, &forbidden) {
				code = forbidden.Code
			}
			if code != tc.want || !strings.Contains(connErrMessage(err), tc.msg) || d.calls != 0 {
				t.Errorf("err = %v (%s) after %d calls, want %s %q", err, connErrMessage(err), d.calls, tc.want, tc.msg)
			}
		})
	}
}

func TestCreateMetaAdsCustomAudience_ErrorMapping(t *testing.T) {
	t.Setenv(constants.EnvMetaAudienceCreateEnabled, "true")
	for name, tc := range map[string]struct {
		err            error
		code, contains string
	}{
		"unconfirmed":    {audienceUnconfirmedErr{}, "503", "may have been created; check list-meta-custom-audiences"},
		"refused":        {&meta.APIError{StatusCode: 400, Code: 100, Message: "secret text"}, "400", "meta refused the custom audience (HTTP 400, code 100); no audience was created"},
		"after the read": {domain.PreflightRefusalf("another account's audience"), "400", "another account's audience"},
		"read refused":   {&meta.CustomAudienceNotCreatedError{Definite: true}, "400", "check the id"},
		"read failed":    {&meta.CustomAudienceNotCreatedError{}, "503", "retry"},
		"invalid":        {fmt.Errorf("%w: name must be shorter", meta.ErrAudienceInvalid), "400", "the custom audience is not valid: name must be shorter"},
		"no connection":  {domain.ErrNotFound, "404", "no meta ads connection"},
		"no result":      {nil, "503", "could not be completed"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := metaLeadFormService(&mockMetaAudienceCreator{err: tc.err}, &fakeMarketingOps{allow: true}).CreateMetaAdsCustomAudience(opsActor, metaAudiencePayload())
			if msg := connErrMessage(err); errCode(err) != tc.code || !strings.Contains(msg, tc.contains) || strings.Contains(msg, "secret") {
				t.Fatalf("err = %T %q, want %s containing %q", err, msg, tc.code, tc.contains)
			}
		})
	}
}

// A refusal after the read is recorded as an answered call.
func TestCreateMetaCustomAudience_RecordsARefusalAsAnswered(t *testing.T) {
	rec := &recordingMetrics{}
	o := &Orchestrator{dispatchers: map[model.Provider]PlatformDispatcher{model.ProviderMetaAds: &mockMetaAudienceCreator{err: domain.PreflightRefusalf("no")}}}
	o.SetMetrics(rec)
	if _, err := o.CreateMetaCustomAudience(context.Background(), "cncf", model.ProviderMetaAds, meta.CustomAudienceSpec{}); err == nil {
		t.Fatal("want the refusal")
	}
	if calls := rec.upstreamCalls(); len(calls) != 1 || calls[0].operation != opCreateMetaCustomAudience || calls[0].outcome != callOutcomeOK {
		t.Errorf("recorded %+v", calls)
	}
}
