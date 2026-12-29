// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

type mockMetaConversionSender struct {
	res   *model.MetaConversionEventsSent
	err   error
	calls int

	gotProject string
	got        meta.ConversionEventsSpec
}

func (m *mockMetaConversionSender) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (m *mockMetaConversionSender) SendMetaConversionEvents(_ context.Context, projectID string, _ model.Provider, spec meta.ConversionEventsSpec) (*model.MetaConversionEventsSent, bool, error) {
	m.calls++
	m.gotProject, m.got = projectID, spec
	return m.res, true, m.err
}

func metaConversionPayload() *conn.SendMetaAdsConversionEventsPayload {
	return &conn.SendMetaAdsConversionEventsPayload{ProjectID: "cncf", PixelID: "55", ConsentConfirmed: true, Events: []*conn.MetaAdsConversionEvent{{
		EventName: "Lead", EventID: "r-1", EventTime: time.Now().Add(-time.Hour).Format(time.RFC3339),
		EventSourceURL: "https://example.org/thanks", ClientUserAgent: "UA", Fbp: strPtr("fb.1.1.2")}}}
}

// Every payload field reaches the platform's spec, and the outcome is mapped back.
func TestSendMetaAdsConversionEvents_MapsEveryField(t *testing.T) {
	t.Setenv(constants.EnvMetaConversionEventsEnabled, "true")
	d := &mockMetaConversionSender{res: &model.MetaConversionEventsSent{AccountID: "act_1", PixelID: "55", Sent: 2, Received: 1}}
	p := metaConversionPayload()
	p.TestEventCode = strPtr("TEST1")
	res, err := metaLeadFormService(d, &fakeMarketingOps{allow: true}).SendMetaAdsConversionEvents(opsActor, p)
	if err != nil || *res != (conn.MetaAdsConversionEventsSent{AccountID: "act_1", PixelID: "55", EventsSent: 2, EventsReceived: 1}) {
		t.Fatalf("sent %+v, %v", res, err)
	}
	if d.calls != 1 || d.gotProject != "cncf" || d.got.PixelID != "55" || d.got.TestEventCode != "TEST1" || len(d.got.Events) != 1 ||
		d.got.Events[0].ID != "r-1" || d.got.Events[0].FBP != "fb.1.1.2" {
		t.Errorf("%d calls, project %q, spec %+v", d.calls, d.gotProject, d.got)
	}
	value, ldu := 3.5, true
	spec, err := metaConversionEventsSpec(&conn.SendMetaAdsConversionEventsPayload{PixelID: "1", TestEventCode: strPtr("2"), Events: []*conn.MetaAdsConversionEvent{{
		EventName: "a", EventID: "b", EventTime: "2026-12-29T10:15:00Z", EventSourceURL: "c", HashedEmails: []string{"d"}, HashedPhones: []string{"e"},
		HashedExternalIds: []string{"f"}, HashedFirstName: strPtr("g"), HashedLastName: strPtr("h"), HashedCity: strPtr("i"), HashedState: strPtr("j"),
		HashedZip: strPtr("k"), HashedCountry: strPtr("l"), ClientIPAddress: strPtr("m"), ClientUserAgent: "n", Fbc: strPtr("o"), Fbp: strPtr("p"),
		Value: &value, Currency: strPtr("q"), LimitedDataUse: &ldu}}})
	got, _ := json.Marshal(spec)
	const want = `{"PixelID":"1","TestEventCode":"2","Events":[{"Name":"a","ID":"b","Time":"2026-12-29T10:15:00Z","SourceURL":"c","HashedEmails":["d"],` +
		`"HashedPhones":["e"],"HashedExternalIDs":["f"],"HashedFirstName":"g","HashedLastName":"h","HashedCity":"i","HashedState":"j","HashedZip":"k",` +
		`"HashedCountry":"l","ClientIPAddress":"m","ClientUserAgent":"n","FBC":"o","FBP":"p","Value":3.5,"Currency":"q","LimitedDataUse":true}]}`
	if err != nil || string(got) != want {
		t.Errorf("spec = %s, %v", got, err)
	}
}

// The scope, the flag, the role, the consent and the events are checked in that order, all before the dispatcher.
func TestSendMetaAdsConversionEvents_RefusedBeforeTheDispatcher(t *testing.T) {
	allow := &fakeMarketingOps{allow: true}
	type payload = conn.SendMetaAdsConversionEventsPayload
	noConsent := func(p *payload) { p.ConsentConfirmed = false }
	for name, tc := range map[string]struct {
		flag string
		ops  MarketingOpsChecker
		ctx  context.Context
		mut  func(*payload)
		want string
		msg  string
	}{
		"flag off":     {flag: "", ops: allow, ctx: opsActor, want: "400", msg: "disabled on this deployment"},
		"flag typo":    {flag: "TRUE", ops: allow, ctx: opsActor, want: "400", msg: "disabled on this deployment"},
		"not ops":      {flag: "true", ops: &fakeMarketingOps{}, ctx: opsActor, mut: noConsent, want: "403"},
		"check failed": {flag: "true", ops: &fakeMarketingOps{err: errors.New("nats down")}, ctx: opsActor, want: "503"},
		"no checker":   {flag: "true", ctx: opsActor, want: "503"},
		"no actor":     {flag: "true", ops: allow, ctx: context.Background(), want: "503"},
		"no consent":   {flag: "true", ops: allow, ctx: opsActor, mut: noConsent, want: "400", msg: "consent_confirmed must be true"},
		"no match":     {flag: "true", ops: allow, ctx: opsActor, mut: func(p *payload) { p.Events[0].Fbp = nil }, want: "400", msg: "events are not valid: events[0].client_ip_address"},
		"not a time":   {flag: "true", ops: allow, ctx: opsActor, mut: func(p *payload) { p.Events[0].EventTime = "secret" }, want: "400", msg: "events[0].event_time must be an RFC 3339"},
		"no event":     {flag: "true", ops: allow, ctx: opsActor, mut: func(p *payload) { p.Events[0] = nil }, want: "400", msg: "events[0] must be an event"},
		"reserved scope": {flag: "", ops: allow, ctx: opsActor, want: "404",
			mut: func(p *payload) { p.ProjectID = model.SystemProjectID }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(constants.EnvMetaConversionEventsEnabled, tc.flag)
			d := &mockMetaConversionSender{}
			p := metaConversionPayload()
			if tc.mut != nil {
				tc.mut(p)
			}
			_, err := metaLeadFormService(d, tc.ops).SendMetaAdsConversionEvents(tc.ctx, p)
			code, msg := errCode(err), connErrMessage(err)
			var forbidden *conn.ForbiddenError
			if errors.As(err, &forbidden) {
				code = forbidden.Code
			}
			if code != tc.want || !strings.Contains(msg, tc.msg) || strings.Contains(msg, "secret") || d.calls != 0 {
				t.Errorf("err = %v (%s) after %d calls, want %s %q", err, msg, d.calls, tc.want, tc.msg)
			}
		})
	}
}

func TestSendMetaAdsConversionEvents_ErrorMapping(t *testing.T) {
	t.Setenv(constants.EnvMetaConversionEventsEnabled, "true")
	for name, tc := range map[string]struct {
		err            error
		code, contains string
	}{
		"unconfirmed":     {audienceUnconfirmedErr{}, "503", "send the same events again with the same event_id"},
		"refused":         {&meta.APIError{StatusCode: 400, Code: 100, Message: "secret text"}, "400", "meta refused the conversion events (HTTP 400, code 100). Meta may have taken some"},
		"another pixel":   {domain.PreflightRefusalf("not that pixel"), "400", "not that pixel"},
		"check refused":   {&meta.ConversionEventsNotSentError{Definite: true}, "400", "check the connection's access"},
		"check failed":    {&meta.ConversionEventsNotSentError{}, "503", "retry"},
		"too old by then": {meta.ErrConversionEventsInvalid, "400", "the conversion events are not valid"},
		"no connection":   {domain.ErrNotFound, "404", "no meta ads connection"},
		"no result":       {nil, "503", "could not be completed"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := metaLeadFormService(&mockMetaConversionSender{err: tc.err}, &fakeMarketingOps{allow: true}).SendMetaAdsConversionEvents(opsActor, metaConversionPayload())
			if msg := connErrMessage(err); errCode(err) != tc.code || !strings.Contains(msg, tc.contains) || strings.Contains(msg, "secret") {
				t.Fatalf("err = %T %q, want %s containing %q", err, msg, tc.code, tc.contains)
			}
		})
	}
}

// Every send records who asked before Meta is called, then how it ended. A send that cannot be recorded is not made.
func TestSendMetaAdsConversionEvents_RecordsWhoSent(t *testing.T) {
	t.Setenv(constants.EnvMetaConversionEventsEnabled, "true")
	want := []model.PlatformAction{{ProjectID: "cncf", Platform: model.ProviderMetaAds, Action: opSendMetaConversionEvents, TargetID: "55", ActorUsername: "ops"}}
	for name, tc := range map[string]struct {
		err     error
		outcome model.PlatformActionOutcome
	}{
		"sent":        {nil, model.PlatformActionDone},
		"unconfirmed": {audienceUnconfirmedErr{}, model.PlatformActionUnconfirmed},
		"refused":     {&meta.APIError{StatusCode: 400, Code: 100}, model.PlatformActionUnconfirmed},
		"not sent":    {&meta.ConversionEventsNotSentError{}, model.PlatformActionFailed},
		"wrong pixel": {domain.PreflightRefusalf("no"), model.PlatformActionFailed},
	} {
		d := &mockMetaConversionSender{res: &model.MetaConversionEventsSent{}, err: tc.err}
		svc := metaLeadFormService(d, &fakeMarketingOps{allow: true})
		f := &fakePlatformActions{onBegin: func() {
			if d.calls != 0 {
				t.Errorf("%s: Meta was called before the send was recorded", name)
			}
		}}
		svc.SetPlatformActionRepo(f)
		_, err := svc.SendMetaAdsConversionEvents(opsActor, metaConversionPayload())
		if (err == nil) != (tc.err == nil) || !reflect.DeepEqual(f.begun, want) || !reflect.DeepEqual(f.finished, []string{"row-1 " + string(tc.outcome) + ` "" <nil>`}) {
			t.Errorf("%s: %v, begun %+v, finished %v", name, err, f.begun, f.finished)
		}
	}
	for name, repo := range map[string]domain.PlatformActionRepository{"store fails": &fakePlatformActions{beginErr: errors.New("x")}, "no store": nil} {
		d := &mockMetaConversionSender{}
		svc := metaLeadFormService(d, &fakeMarketingOps{allow: true})
		svc.SetPlatformActionRepo(repo)
		if _, err := svc.SendMetaAdsConversionEvents(opsActor, metaConversionPayload()); errCode(err) != "503" || !strings.Contains(connErrMessage(err), "no event was sent") || d.calls != 0 {
			t.Errorf("%s: %v, %d calls", name, err, d.calls)
		}
	}
}

// A refusal after the pixel check is recorded as an answered call.
func TestSendMetaConversionEvents_RecordsARefusalAsAnswered(t *testing.T) {
	rec := &recordingMetrics{}
	o := &Orchestrator{dispatchers: map[model.Provider]PlatformDispatcher{model.ProviderMetaAds: &mockMetaConversionSender{err: domain.PreflightRefusalf("no")}}}
	o.SetMetrics(rec)
	if _, err := o.SendMetaConversionEvents(context.Background(), "cncf", model.ProviderMetaAds, meta.ConversionEventsSpec{}); err == nil {
		t.Fatal("want the refusal")
	}
	if calls := rec.upstreamCalls(); len(calls) != 1 || calls[0].operation != opSendMetaConversionEvents || calls[0].outcome != callOutcomeOK {
		t.Errorf("recorded %+v", calls)
	}
}
