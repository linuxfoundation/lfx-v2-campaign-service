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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

type mockRedditConversionSender struct {
	res   *model.RedditConversionEventsSent
	err   error
	calls int

	gotProject string
	got        reddit.ConversionEventsSpec
}

func (m *mockRedditConversionSender) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (m *mockRedditConversionSender) SendRedditConversionEvents(_ context.Context, projectID string, _ model.Provider, spec reddit.ConversionEventsSpec) (*model.RedditConversionEventsSent, bool, error) {
	m.calls++
	m.gotProject, m.got = projectID, spec
	return m.res, true, m.err
}

// redditConversionService is a connection service whose Reddit dispatcher is d and whose role checker is ops.
func redditConversionService(d PlatformDispatcher, ops MarketingOpsChecker) *ConnectionService {
	svc := redditLookupService(d)
	svc.SetPlatformActionRepo(&fakePlatformActions{})
	if ops != nil {
		svc.SetMarketingOpsChecker(ops)
	}
	return svc
}

func redditConversionPayload() *conn.SendRedditAdsConversionEventsPayload {
	return &conn.SendRedditAdsConversionEventsPayload{ProjectID: "cncf", PixelID: "t2_5", ConsentConfirmed: true, Events: []*conn.RedditAdsConversionEvent{{
		TrackingType: "LEAD", EventID: "r-1", EventTime: time.Now().Add(-time.Hour).Format(time.RFC3339),
		EventSourceURL: "https://example.org/thanks", ClickID: strPtr("31")}}}
}

// Every payload field reaches the platform's spec, and the outcome is mapped back.
func TestSendRedditAdsConversionEvents_MapsEveryField(t *testing.T) {
	t.Setenv(constants.EnvRedditConversionEventsEnabled, "true")
	for _, processed := range []*int{nil, new(int)} {
		d := &mockRedditConversionSender{res: &model.RedditConversionEventsSent{AccountID: "t2_a", PixelID: "t2_5", Sent: 2, Processed: processed}}
		p := redditConversionPayload()
		p.TestID = strPtr("T1")
		res, err := redditConversionService(d, &fakeMarketingOps{allow: true}).SendRedditAdsConversionEvents(opsActor, p)
		if err != nil || *res != (conn.RedditAdsConversionEventsSent{AccountID: "t2_a", PixelID: "t2_5", EventsSent: 2, EventsProcessed: processed}) {
			t.Fatalf("sent %+v, %v", res, err)
		}
		if d.calls != 1 || d.gotProject != "cncf" || d.got.PixelID != "t2_5" || d.got.TestID != "T1" || len(d.got.Events) != 1 || d.got.Events[0].ClickID != "31" {
			t.Errorf("%d calls, project %q, spec %+v", d.calls, d.gotProject, d.got)
		}
	}
	value, items, ldu := 3.5, 4, true
	spec, err := redditConversionEventsSpec(&conn.SendRedditAdsConversionEventsPayload{PixelID: "1", TestID: strPtr("2"), Events: []*conn.RedditAdsConversionEvent{{
		TrackingType: "a", CustomEventName: strPtr("b"), EventID: "c", EventTime: "2026-12-29T10:15:00Z", EventSourceURL: "d", HashedEmail: strPtr("e"),
		HashedPhone: strPtr("f"), HashedExternalID: strPtr("g"), ClientIPAddress: strPtr("h"), ClientUserAgent: strPtr("i"), ClickID: strPtr("j"), RdtUUID: strPtr("k"),
		Value: &value, Currency: strPtr("l"), ItemCount: &items, LimitedDataUse: &ldu, DataUseCountry: strPtr("m"), DataUseRegion: strPtr("n")}}})
	got, _ := json.Marshal(spec)
	const want = `{"PixelID":"1","TestID":"2","Events":[{"TrackingType":"a","CustomName":"b","ID":"c","Time":"2026-12-29T10:15:00Z","SourceURL":"d",` +
		`"HashedEmail":"e","HashedPhone":"f","HashedExternalID":"g","ClientIPAddress":"h","ClientUserAgent":"i","ClickID":"j","UUID":"k",` +
		`"Value":3.5,"Currency":"l","ItemCount":4,"LimitedDataUse":true,"Country":"m","Region":"n"}]}`
	if err != nil || string(got) != want {
		t.Errorf("spec = %s, %v", got, err)
	}
}

// The scope, the flag, the role, the consent and the events are checked in that order, all before the dispatcher.
func TestSendRedditAdsConversionEvents_RefusedBeforeTheDispatcher(t *testing.T) {
	allow := &fakeMarketingOps{allow: true}
	type payload = conn.SendRedditAdsConversionEventsPayload
	noConsent := func(p *payload) { p.ConsentConfirmed = false }
	// Each refused case would also fail the next check, so the order is what decides its answer.
	for name, tc := range map[string]struct {
		flag string
		ops  MarketingOpsChecker
		ctx  context.Context
		mut  func(*payload)
		want string
		msg  string
	}{
		"flag off":     {flag: "", ops: &fakeMarketingOps{}, ctx: opsActor, want: "400", msg: "disabled on this deployment"},
		"flag typo":    {flag: "TRUE", ops: &fakeMarketingOps{}, ctx: opsActor, want: "400", msg: "disabled on this deployment"},
		"not ops":      {flag: "true", ops: &fakeMarketingOps{}, ctx: opsActor, mut: noConsent, want: "403"},
		"check failed": {flag: "true", ops: &fakeMarketingOps{err: errors.New("nats down")}, ctx: opsActor, want: "503"},
		"no checker":   {flag: "true", ctx: opsActor, want: "503"},
		"no consent":   {flag: "true", ops: allow, ctx: opsActor, mut: func(p *payload) { p.ConsentConfirmed, p.Events[0].ClickID = false, nil }, want: "400", msg: "consent_confirmed must be true"},
		"no match":     {flag: "true", ops: allow, ctx: opsActor, mut: func(p *payload) { p.Events[0].ClickID = nil }, want: "400", msg: "events are not valid: events[0].click_id"},
		"not a time":   {flag: "true", ops: allow, ctx: opsActor, mut: func(p *payload) { p.Events[0].EventTime = "secret" }, want: "400", msg: "events[0].event_time must be an RFC 3339"},
		"no event":     {flag: "true", ops: allow, ctx: opsActor, mut: func(p *payload) { p.Events[0] = nil }, want: "400", msg: "events[0] must be an event"},
		"reserved scope": {flag: "", ops: allow, ctx: opsActor, want: "404",
			mut: func(p *payload) { p.ProjectID = model.SystemProjectID }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditConversionEventsEnabled, tc.flag)
			d := &mockRedditConversionSender{}
			p := redditConversionPayload()
			if tc.mut != nil {
				tc.mut(p)
			}
			_, err := redditConversionService(d, tc.ops).SendRedditAdsConversionEvents(tc.ctx, p)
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

func TestSendRedditAdsConversionEvents_ErrorMapping(t *testing.T) {
	t.Setenv(constants.EnvRedditConversionEventsEnabled, "true")
	for name, tc := range map[string]struct {
		err            error
		code, contains string
	}{
		"unconfirmed":     {audienceUnconfirmedErr{}, "503", "send the same events again with the same event_id"},
		"refused":         {upstreamRefusal{status: 400, reason: "400 events[0].type"}, "400", "reddit refused the conversion events (HTTP 400, 400 events[0].type). Reddit may have taken some"},
		"unsafe reason":   {upstreamRefusal{status: 400, reason: "secret=1"}, "400", "(HTTP 400). Reddit may"},
		"no permission":   {upstreamRefusal{status: 403}, "400", "needs Reddit's adsconversions permission"},
		"another pixel":   {domain.PreflightRefusalf("not that pixel"), "400", "not that pixel"},
		"check refused":   {&reddit.ConversionEventsNotSentError{Definite: true}, "400", ""},
		"check failed":    {&reddit.ConversionEventsNotSentError{}, "503", "retry"},
		"too old by then": {reddit.ErrConversionEventsInvalid, "400", "the conversion events are not valid"},
		"no connection":   {domain.ErrNotFound, "404", "no reddit ads connection"},
		"no result":       {nil, "503", "could not be completed"},
	} {
		t.Run(name, func(t *testing.T) {
			d := &mockRedditConversionSender{err: tc.err}
			_, err := redditConversionService(d, &fakeMarketingOps{allow: true}).SendRedditAdsConversionEvents(opsActor, redditConversionPayload())
			if msg := connErrMessage(err); errCode(err) != tc.code || !strings.Contains(msg, tc.contains) || strings.Contains(msg, "secret") {
				t.Fatalf("err = %T %q, want %s containing %q", err, msg, tc.code, tc.contains)
			}
		})
	}
}

// Every send records who asked before Reddit is called, then how it ended. A send that cannot be recorded is not made.
func TestSendRedditAdsConversionEvents_RecordsWhoSent(t *testing.T) {
	t.Setenv(constants.EnvRedditConversionEventsEnabled, "true")
	want := []model.PlatformAction{{ProjectID: "cncf", Platform: model.ProviderRedditAds, Action: opSendRedditConversionEvents, TargetID: "t2_5", ActorUsername: "ops"}}
	for name, tc := range map[string]struct {
		err     error
		outcome model.PlatformActionOutcome
	}{
		"sent":          {nil, model.PlatformActionDone},
		"unconfirmed":   {audienceUnconfirmedErr{}, model.PlatformActionUnconfirmed},
		"refused":       {upstreamRefusal{status: 400}, model.PlatformActionUnconfirmed},
		"no permission": {upstreamRefusal{status: 403}, model.PlatformActionFailed},
		"not sent":      {&reddit.ConversionEventsNotSentError{}, model.PlatformActionFailed},
		"wrong pixel":   {domain.PreflightRefusalf("no"), model.PlatformActionFailed},
	} {
		d := &mockRedditConversionSender{res: &model.RedditConversionEventsSent{}, err: tc.err}
		svc := redditConversionService(d, &fakeMarketingOps{allow: true})
		f := &fakePlatformActions{onBegin: func() {
			if d.calls != 0 {
				t.Errorf("%s: Reddit was called before the send was recorded", name)
			}
		}}
		svc.SetPlatformActionRepo(f)
		_, err := svc.SendRedditAdsConversionEvents(opsActor, redditConversionPayload())
		if (err == nil) != (tc.err == nil) || !reflect.DeepEqual(f.begun, want) || !reflect.DeepEqual(f.finished, []string{"row-1 " + string(tc.outcome) + ` "" <nil>`}) {
			t.Errorf("%s: %v, begun %+v, finished %v", name, err, f.begun, f.finished)
		}
	}
	d := &mockRedditConversionSender{}
	svc := redditConversionService(d, &fakeMarketingOps{allow: true})
	svc.SetPlatformActionRepo(&fakePlatformActions{beginErr: errors.New("x")})
	if _, err := svc.SendRedditAdsConversionEvents(opsActor, redditConversionPayload()); errCode(err) != "503" || !strings.Contains(connErrMessage(err), "no event was sent") || d.calls != 0 {
		t.Errorf("unrecorded: %v, %d calls", err, d.calls)
	}
}

// A refusal after the pixel check is recorded as an answered call.
func TestSendRedditConversionEvents_RecordsARefusalAsAnswered(t *testing.T) {
	rec := &recordingMetrics{}
	o := &Orchestrator{dispatchers: map[model.Provider]PlatformDispatcher{model.ProviderRedditAds: &mockRedditConversionSender{err: domain.PreflightRefusalf("no")}}}
	o.SetMetrics(rec)
	if _, err := o.SendRedditConversionEvents(context.Background(), "cncf", model.ProviderRedditAds, reddit.ConversionEventsSpec{}); err == nil {
		t.Fatal("want the refusal")
	}
	if calls := rec.upstreamCalls(); len(calls) != 1 || calls[0].operation != opSendRedditConversionEvents || calls[0].outcome != callOutcomeOK {
		t.Errorf("recorded %+v", calls)
	}
}
