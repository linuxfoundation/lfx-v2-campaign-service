// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

type mockRedditCustomerLists struct {
	res   *model.RedditRetargetingAudience
	err   error
	calls int

	gotProject, gotName string
	gotChange           reddit.CustomerListChange
}

func (m *mockRedditCustomerLists) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (m *mockRedditCustomerLists) CreateRedditCustomerList(_ context.Context, projectID string, _ model.Provider, name string) (*model.RedditRetargetingAudience, bool, error) {
	m.calls++
	m.gotProject, m.gotName = projectID, name
	return m.res, true, m.err
}

func (m *mockRedditCustomerLists) ChangeRedditCustomerList(_ context.Context, projectID string, _ model.Provider, change reddit.CustomerListChange) (string, bool, error) {
	m.calls++
	m.gotProject, m.gotChange = projectID, change
	return "t2_a", true, m.err
}

var customerListHash = strings.Repeat("ab", 32)

func redditCustomerListChange() *conn.ChangeRedditAdsCustomerListPayload {
	yes := true
	return &conn.ChangeRedditAdsCustomerListPayload{ProjectID: "cncf", AudienceID: "ca.5", Action: "ADD", ConsentConfirmed: &yes, HashedEmails: []string{customerListHash}}
}

func TestRedditAdsCustomerLists_MapEveryField(t *testing.T) {
	t.Setenv(constants.EnvRedditCustomerListsEnabled, "true")
	d := &mockRedditCustomerLists{res: &model.RedditRetargetingAudience{AccountID: "t2_a", ID: "ca.5", Name: "KubeCon", Status: "PENDING"}}
	svc := redditConversionService(d, &fakeMarketingOps{allow: true})
	made, err := svc.CreateRedditAdsCustomerList(opsActor, &conn.CreateRedditAdsCustomerListPayload{ProjectID: "cncf", Name: " KubeCon "})
	if err != nil || !reflect.DeepEqual(made, &conn.RedditAdsCustomerList{AccountID: "t2_a", ID: "ca.5", Name: "KubeCon", Status: strPtr("PENDING")}) {
		t.Fatalf("made %+v, %v", made, err)
	}
	if d.calls != 1 || d.gotProject != "cncf" || d.gotName != "KubeCon" {
		t.Errorf("%d calls, project %q, name %q", d.calls, d.gotProject, d.gotName)
	}
	remove := redditCustomerListChange()
	remove.Action, remove.ConsentConfirmed = "REMOVE", nil // Taking people off needs no consent.
	for _, p := range []*conn.ChangeRedditAdsCustomerListPayload{redditCustomerListChange(), remove} {
		got, err := svc.ChangeRedditAdsCustomerList(opsActor, p)
		if err != nil || *got != (conn.RedditAdsCustomerListChanged{AccountID: "t2_a", AudienceID: "ca.5", Action: p.Action, HashesSent: 1}) {
			t.Fatalf("%s: %+v, %v", p.Action, got, err)
		}
		if want := (reddit.CustomerListChange{AudienceID: "ca.5", Action: p.Action, HashedEmails: []string{customerListHash}}); !reflect.DeepEqual(d.gotChange, want) {
			t.Errorf("%s: sent %+v", p.Action, d.gotChange)
		}
	}
}

// The scope, the flag, the role, the consent and the input are checked in that order, all before the dispatcher.
func TestRedditAdsCustomerLists_RefusedBeforeTheDispatcher(t *testing.T) {
	allow, deny, no := &fakeMarketingOps{allow: true}, &fakeMarketingOps{}, false
	// Each refused case would also fail the next check, so the order is what decides its answer.
	for name, tc := range map[string]struct {
		flag    string
		ops     MarketingOpsChecker
		project string
		mut     func(*conn.ChangeRedditAdsCustomerListPayload)
		want    string
		msg     string
		create  bool // the create answers the same
	}{
		"reserved scope": {project: model.SystemProjectID, ops: deny, want: "404", create: true},
		"flag off":       {ops: deny, want: "400", msg: "disabled on this deployment", create: true},
		"flag typo":      {flag: "TRUE", ops: deny, want: "400", msg: "disabled on this deployment", create: true},
		"not ops":        {flag: "true", ops: deny, want: "403", create: true},
		"check failed":   {flag: "true", ops: &fakeMarketingOps{err: errors.New("nats down")}, want: "503", create: true},
		"no checker":     {flag: "true", want: "503", create: true},
		"bad input": {flag: "true", ops: allow, want: "400", msg: "the customer list request is not valid: ", create: true,
			mut: func(p *conn.ChangeRedditAdsCustomerListPayload) { p.HashedEmails = []string{"secret"} }},
		"no consent": {flag: "true", ops: allow, want: "400", msg: "consent_confirmed must be true",
			mut: func(p *conn.ChangeRedditAdsCustomerListPayload) { p.ConsentConfirmed, p.HashedEmails = nil, nil }},
		"consent denied": {flag: "true", ops: allow, want: "400", msg: "consent_confirmed must be true",
			mut: func(p *conn.ChangeRedditAdsCustomerListPayload) { p.ConsentConfirmed, p.HashedEmails = &no, nil }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditCustomerListsEnabled, tc.flag)
			d := &mockRedditCustomerLists{}
			svc := redditConversionService(d, tc.ops)
			project := "cncf"
			if tc.project != "" {
				project = tc.project
			}
			p := redditCustomerListChange()
			if tc.mut != nil {
				tc.mut(p)
			} else {
				p.ConsentConfirmed = nil
			}
			p.ProjectID = project
			_, changeErr := svc.ChangeRedditAdsCustomerList(opsActor, p)
			errs := map[string]error{"change": changeErr}
			if tc.create {
				_, errs["create"] = svc.CreateRedditAdsCustomerList(opsActor, &conn.CreateRedditAdsCustomerListPayload{ProjectID: project, Name: "s@secret"})
			}
			for route, err := range errs {
				code, msg := errCode(err), connErrMessage(err)
				var forbidden *conn.ForbiddenError
				if errors.As(err, &forbidden) {
					code = forbidden.Code
				}
				if code != tc.want || !strings.Contains(msg, tc.msg) || strings.Contains(msg, "secret") || d.calls != 0 {
					t.Errorf("%s: err = %v (%s) after %d calls, want %s %q", route, err, msg, d.calls, tc.want, tc.msg)
				}
			}
		})
	}
}

func TestRedditAdsCustomerLists_ErrorMapping(t *testing.T) {
	t.Setenv(constants.EnvRedditCustomerListsEnabled, "true")
	for name, tc := range map[string]struct {
		err            error
		code           string
		create, change string // what each answer contains
	}{
		"unconfirmed":        {audienceUnconfirmedErr{}, "503", retargetingAudienceMayExist, "send the same change again"},
		"refused":            {upstreamRefusal{status: 400, reason: "400 data.name"}, "400", "(HTTP 400, 400 data.name)", "(HTTP 400, 400 data.name). Reddit may have changed some"},
		"no permission":      {upstreamRefusal{status: 403}, "400", "(HTTP 403): the reddit ads connection needs Reddit's adsedit permission", "(HTTP 403): the reddit ads connection needs Reddit's adsedit permission"},
		"not authorized":     {upstreamRefusal{status: 401}, "400", "adsedit permission", "adsedit permission"},
		"unsafe reason":      {upstreamRefusal{status: 400, reason: "secret=1"}, "400", "(HTTP 400)", "(HTTP 400). Reddit may"},
		"another account's":  {domain.PreflightRefusalf("not that account's"), "400", "", "not that account's"},
		"not sent, definite": {&reddit.CustomerListNotChangedError{Definite: true}, "400", "", ""},
		"not sent":           {&reddit.CustomerListNotChangedError{}, "503", "retry", "retry"},
		"no connection":      {domain.ErrNotFound, "404", "no reddit ads connection", "no reddit ads connection"},
	} {
		t.Run(name, func(t *testing.T) {
			svc := redditConversionService(&mockRedditCustomerLists{err: tc.err}, &fakeMarketingOps{allow: true})
			_, createErr := svc.CreateRedditAdsCustomerList(opsActor, &conn.CreateRedditAdsCustomerListPayload{ProjectID: "cncf", Name: "KubeCon"})
			_, changeErr := svc.ChangeRedditAdsCustomerList(opsActor, redditCustomerListChange())
			for _, got := range []struct {
				err  error
				want string
			}{{createErr, tc.create}, {changeErr, tc.change}} {
				if msg := connErrMessage(got.err); errCode(got.err) != tc.code || !strings.Contains(msg, got.want) || strings.Contains(msg, "secret") {
					t.Errorf("err = %T %q, want %s containing %q", got.err, msg, tc.code, got.want)
				}
			}
		})
	}
}

// Every write records who asked before Reddit is called, then how it ended. A write that cannot be recorded is not made.
func TestRedditAdsCustomerLists_RecordWhoAsked(t *testing.T) {
	t.Setenv(constants.EnvRedditCustomerListsEnabled, "true")
	writes := map[string]func(*ConnectionService) error{
		opCreateRedditCustomerList: func(s *ConnectionService) error {
			_, err := s.CreateRedditAdsCustomerList(opsActor, &conn.CreateRedditAdsCustomerListPayload{ProjectID: "cncf", Name: "KubeCon"})
			return err
		},
		"add_to_reddit_customer_list": func(s *ConnectionService) error {
			_, err := s.ChangeRedditAdsCustomerList(opsActor, redditCustomerListChange())
			return err
		},
		"remove_from_reddit_customer_list": func(s *ConnectionService) error {
			p := redditCustomerListChange()
			p.Action = "REMOVE"
			_, err := s.ChangeRedditAdsCustomerList(opsActor, p)
			return err
		},
	}
	for name, tc := range map[string]struct {
		err            error
		create, change model.PlatformActionOutcome
	}{
		"done":          {nil, model.PlatformActionDone, model.PlatformActionDone},
		"unconfirmed":   {audienceUnconfirmedErr{}, model.PlatformActionUnconfirmed, model.PlatformActionUnconfirmed},
		"refused":       {upstreamRefusal{status: 400}, model.PlatformActionFailed, model.PlatformActionUnconfirmed},
		"no permission": {upstreamRefusal{status: 403}, model.PlatformActionFailed, model.PlatformActionFailed},
		"not changed":   {&reddit.CustomerListNotChangedError{}, model.PlatformActionFailed, model.PlatformActionFailed},
	} {
		for action, write := range writes {
			d := &mockRedditCustomerLists{res: &model.RedditRetargetingAudience{ID: "ca.9"}, err: tc.err}
			svc := redditConversionService(d, &fakeMarketingOps{allow: true})
			f := &fakePlatformActions{onBegin: func() {
				if d.calls != 0 {
					t.Errorf("%s, %s: Reddit was called before the write was recorded", name, action)
				}
			}}
			svc.SetPlatformActionRepo(f)
			err := write(svc)
			want, outcome, made := model.PlatformAction{ProjectID: "cncf", Platform: model.ProviderRedditAds, Action: action, TargetID: "ca.5", ActorUsername: "ops"}, tc.change, ""
			if action == opCreateRedditCustomerList {
				want.TargetID, outcome = "", tc.create
				if tc.err == nil {
					made = "ca.9"
				}
			}
			if (err == nil) != (tc.err == nil) || !reflect.DeepEqual(f.begun, []model.PlatformAction{want}) || !reflect.DeepEqual(f.finished, []string{fmt.Sprintf("row-1 %s %q <nil>", outcome, made)}) {
				t.Errorf("%s, %s: %v, begun %+v, finished %v", name, action, err, f.begun, f.finished)
			}
		}
	}
	for action, write := range writes {
		d := &mockRedditCustomerLists{}
		svc := redditConversionService(d, &fakeMarketingOps{allow: true})
		svc.SetPlatformActionRepo(&fakePlatformActions{beginErr: errors.New("x")})
		if err := write(svc); errCode(err) != "503" || !strings.Contains(connErrMessage(err), "could not be recorded") || d.calls != 0 {
			t.Errorf("%s, unrecorded: %v, %d calls", action, err, d.calls)
		}
	}
}

// A refusal after the audience check is recorded as an answered call.
func TestChangeRedditCustomerList_RecordsARefusalAsAnswered(t *testing.T) {
	rec := &recordingMetrics{}
	o := &Orchestrator{dispatchers: map[model.Provider]PlatformDispatcher{model.ProviderRedditAds: &mockRedditCustomerLists{err: domain.PreflightRefusalf("no")}}}
	o.SetMetrics(rec)
	if _, err := o.ChangeRedditCustomerList(context.Background(), "cncf", model.ProviderRedditAds, reddit.CustomerListChange{}); err == nil {
		t.Fatal("want the refusal")
	}
	if calls := rec.upstreamCalls(); len(calls) != 1 || calls[0].operation != opChangeRedditCustomerList || calls[0].outcome != callOutcomeOK {
		t.Errorf("recorded %+v", calls)
	}
}
