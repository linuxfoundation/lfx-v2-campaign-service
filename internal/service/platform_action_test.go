// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// fakePlatformActions records each action and its outcome, in order.
type fakePlatformActions struct {
	begun     []model.PlatformAction
	finished  []string
	beginErr  error
	finishErr error
	onBegin   func()
}

func (f *fakePlatformActions) Begin(_ context.Context, a model.PlatformAction) (string, error) {
	if f.onBegin != nil {
		f.onBegin()
	}
	f.begun = append(f.begun, a)
	return "row-1", f.beginErr
}

func (f *fakePlatformActions) Finish(ctx context.Context, id string, outcome model.PlatformActionOutcome, targetID string) error {
	f.finished = append(f.finished, fmt.Sprintf("%s %s %q %v", id, outcome, targetID, ctx.Err()))
	return f.finishErr
}

// Every rule write records who asked before Meta is called, then how it ended, and no log line names the caller.
func TestMetaRuleWrites_RecordWhoAsked(t *testing.T) {
	t.Setenv(constants.EnvMetaAdRulesEnabled, "true")
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	actions := map[string]model.PlatformAction{
		"CREATED 15": {Action: opCreateMetaRule},
		"APPLIED 11": {Action: opSetMetaRuleStatus, TargetID: "11"},
		"DELETED 11": {Action: opDeleteMetaRule, TargetID: "11"},
	}
	for _, tc := range []struct {
		err     error
		outcome model.PlatformActionOutcome
	}{
		{nil, model.PlatformActionDone},
		{model.NewMetaRuleWriteError(model.MetaRuleWriteError{OutcomeUnknown: true}, errors.New("x")), model.PlatformActionUnconfirmed},
		{model.NewMetaRuleWriteError(model.MetaRuleWriteError{Refused: true}, errors.New("x")), model.PlatformActionFailed},
		{errors.New("x"), model.PlatformActionFailed},
	} {
		for name, want := range actions {
			d := &ruleTestDispatcher{err: tc.err}
			s := ruleService(d, recordedMetaRow())
			f := &fakePlatformActions{finishErr: errors.New("x"), onBegin: func() {
				if d.calls != 0 {
					t.Errorf("%s: Meta was called before the action was recorded", name)
				}
			}}
			s.SetPlatformActionRepo(f)
			if _, err := ruleWrites(s)[name](); (err == nil) != (tc.err == nil) {
				t.Errorf("%s: err = %v; a lost outcome must not change the answer", name, err)
			}
			want.ProjectID, want.CampaignID, want.Platform, want.ActorUsername = "cncf", "c1", model.ProviderMetaAds, "alice"
			created := ""
			if name == "CREATED 15" {
				created = "15"
			}
			if !reflect.DeepEqual(f.begun, []model.PlatformAction{want}) || !reflect.DeepEqual(f.finished, []string{fmt.Sprintf("row-1 %s %q <nil>", tc.outcome, created)}) {
				t.Errorf("%s, %v: begun %+v, finished %v", name, tc.err, f.begun, f.finished)
			}
		}
	}
	if out := logs.String(); strings.Contains(out, "alice") || strings.Contains(out, "CANARY") || !strings.Contains(out, "was not recorded") {
		t.Errorf("logs = %s", out)
	}
}

// A write that cannot be recorded is not made.
func TestMetaRuleWrites_RefusedWhenUnrecorded(t *testing.T) {
	t.Setenv(constants.EnvMetaAdRulesEnabled, "true")
	for name, bind := range map[string]func(*BriefService){
		"store fails": func(s *BriefService) { s.SetPlatformActionRepo(&fakePlatformActions{beginErr: errors.New("CANARY")}) },
		"no store":    func(s *BriefService) { s.SetPlatformActionRepo(nil) },
	} {
		d := &ruleTestDispatcher{}
		s := ruleService(d, recordedMetaRow())
		bind(s)
		for write, call := range ruleWrites(s) {
			if _, err := call(); !isStatus(err, 503) || !strings.Contains(errMessage(err), "nothing was changed on Meta") || d.calls != 0 {
				t.Errorf("%s, %s: %v (%s), %d calls", name, write, err, errMessage(err), d.calls)
			}
		}
	}
	d := &ruleTestDispatcher{}
	if _, err := ruleService(d, recordedMetaRow()).CreateMetaRule(context.Background(), rulePayload()); !isStatus(err, 503) || d.calls != 0 {
		t.Errorf("no caller: %v, %d calls", err, d.calls)
	}
}

// The outcome is still written after the caller hung up.
func TestBeginPlatformAction_FinishOutlivesTheCaller(t *testing.T) {
	f := &fakePlatformActions{}
	ctx, cancel := context.WithCancel(ruleCtx())
	finish, err := beginPlatformAction(ctx, f, model.PlatformAction{Action: "x"})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	finish(model.PlatformActionDone, "")
	if !reflect.DeepEqual(f.finished, []string{`row-1 done "" <nil>`}) {
		t.Errorf("finished = %v", f.finished)
	}
}
