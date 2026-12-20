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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

type mockRedditAudienceCreator struct {
	res       *model.RedditRetargetingAudience
	err       error
	notCalled bool
	calls     int
	got       model.RedditRetargetingAudienceRequest
}

func (m *mockRedditAudienceCreator) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, nil
}

func (m *mockRedditAudienceCreator) CreateRedditRetargetingAudience(_ context.Context, _ string, _ model.Provider, in model.RedditRetargetingAudienceRequest) (*model.RedditRetargetingAudience, bool, error) {
	m.calls++
	m.got = in
	return m.res, !m.notCalled, m.err
}

// upstreamRefusal stands in for the Reddit client's HTTP error: a status and an identifier-shaped
// reason, never a body.
type upstreamRefusal struct {
	status int
	reason string
}

func (e upstreamRefusal) Error() string          { return fmt.Sprintf("reddit API POST -> %d", e.status) }
func (e upstreamRefusal) UpstreamStatus() int    { return e.status }
func (e upstreamRefusal) UpstreamReason() string { return e.reason }

type audienceUnconfirmedErr struct{}

func (audienceUnconfirmedErr) Error() string     { return "may have applied" }
func (audienceUnconfirmedErr) Unconfirmed() bool { return true }

// connErrMessage is the Message of a connections-service error (Goa's Error() returns none).
func connErrMessage(err error) string {
	var (
		nf *conn.NotFoundError
		br *conn.BadRequestError
		su *conn.ConnServiceUnavailableError
		ie *conn.InternalServerError
	)
	switch {
	case errors.As(err, &nf):
		return nf.Message
	case errors.As(err, &br):
		return br.Message
	case errors.As(err, &su):
		return su.Message
	case errors.As(err, &ie):
		return ie.Message
	}
	return ""
}

func pixelPayload() *conn.CreateRedditAdsRetargetingAudiencePayload {
	return &conn.CreateRedditAdsRetargetingAudiencePayload{ProjectID: "cncf", Name: " Visitors ", Type: reddit.RetargetingTypePixel,
		LookbackWindowDays: 30, ConversionEvents: []string{"PAGE_VISIT", "SIGN_UP"}}
}

func TestCreateRedditAdsRetargetingAudience_MapsTheCreatedAudience(t *testing.T) {
	t.Setenv(constants.EnvRedditAudienceCreateEnabled, "true")
	d := &mockRedditAudienceCreator{res: &model.RedditRetargetingAudience{AccountID: "t2_acct", ID: "ca.1", Name: "Visitors", Type: "PIXEL_RETARGETING", Status: "PENDING"}}
	res, err := redditLookupService(d).CreateRedditAdsRetargetingAudience(context.Background(), pixelPayload())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if res.AccountID != "t2_acct" || res.ID != "ca.1" || res.Name != "Visitors" || res.Type != "PIXEL_RETARGETING" || res.Status == nil || *res.Status != "PENDING" {
		t.Errorf("res = %+v", res)
	}
	if d.got.Type != reddit.RetargetingTypePixel || d.got.LookbackWindowDays != 30 || len(d.got.ConversionEvents) != 2 {
		t.Errorf("the dispatcher got %+v", d.got)
	}
}

// Invalid input and the deployment gate are 400s that never reach the dispatcher, and an invalid
// input's message holds no caller value.
func TestCreateRedditAdsRetargetingAudience_RefusedBeforeTheDispatcher(t *testing.T) {
	for name, tc := range map[string]struct {
		flag string
		mut  func(*conn.CreateRedditAdsRetargetingAudiencePayload)
		want string
	}{
		"flag off":         {"", func(*conn.CreateRedditAdsRetargetingAudiencePayload) {}, "not supported"},
		"flag typo":        {"TRUE", func(*conn.CreateRedditAdsRetargetingAudiencePayload) {}, "not supported"},
		"pixel lookback":   {"true", func(p *conn.CreateRedditAdsRetargetingAudiencePayload) { p.LookbackWindowDays = 91 }, "lookback_window_days must be 1-90"},
		"campaigns on px":  {"true", func(p *conn.CreateRedditAdsRetargetingAudiencePayload) { p.CampaignIds = []string{"1"} }, "campaign_ids"},
		"bad name":         {"true", func(p *conn.CreateRedditAdsRetargetingAudiencePayload) { p.Name = "SECRET\x00" }, "control character"},
		"engagement shape": {"true", func(p *conn.CreateRedditAdsRetargetingAudiencePayload) { p.Type = reddit.RetargetingTypeEngagement }, "conversion_events is for"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditAudienceCreateEnabled, tc.flag)
			d := &mockRedditAudienceCreator{}
			p := pixelPayload()
			tc.mut(p)
			_, err := redditLookupService(d).CreateRedditAdsRetargetingAudience(context.Background(), p)
			if errCode(err) != "400" || d.calls != 0 || !strings.Contains(connErrMessage(err), tc.want) {
				t.Fatalf("err = %v (calls %d), want a 400 naming %q and no dispatch", err, d.calls, tc.want)
			}
			if strings.Contains(connErrMessage(err), "SECRET") {
				t.Errorf("the 400 echoes the caller's name: %v", err)
			}
		})
	}
	if _, err := redditLookupService(&mockRedditAudienceCreator{}).CreateRedditAdsRetargetingAudience(context.Background(),
		&conn.CreateRedditAdsRetargetingAudiencePayload{ProjectID: model.SystemProjectID}); err == nil {
		t.Error("the reserved LF scope must be refused")
	}
}

// An unconfirmed outcome is a 503 saying the audience may exist; a definite refusal is a 400 with
// only Reddit's status and reason; a connection with no pixel is a 400.
func TestCreateRedditAdsRetargetingAudience_ErrorMapping(t *testing.T) {
	t.Setenv(constants.EnvRedditAudienceCreateEnabled, "true")
	for _, tc := range []struct {
		name     string
		err      error
		code     string
		contains string
	}{
		{"flag off in dispatcher", fmt.Errorf("off: %w", domain.ErrTargetingLookupUnsupported), "400", "not supported"},
		{"no pixel", reddit.ErrConnectionPixelMissing, "400", "conversion_pixel_id"},
		{"invalid from dispatcher", fmt.Errorf("x: %w: name is blank", reddit.ErrRetargetingAudienceInvalid), "400", "name is blank"},
		{"2xx without id", fmt.Errorf("x: %w: no id", reddit.ErrRetargetingAudienceUnconfirmed), "503", "may have been created"},
		{"unconfirmed", audienceUnconfirmedErr{}, "503", "may have been created"},
		{"refused with reason", upstreamRefusal{400, "reddit error code INVALID_INPUT; fields: pixel_ids"}, "400", "HTTP 400): reddit error code INVALID_INPUT; fields: pixel_ids"},
		{"refused without reason", upstreamRefusal{422, ""}, "400", "HTTP 422"},
		{"credential refused (401)", upstreamRefusal{401, ""}, "503", "could not be completed"},
		{"scope refused (403)", upstreamRefusal{403, "reddit error code FORBIDDEN"}, "503", "could not be completed"},
		{"system row has no pixel", fmt.Errorf("%w: %w: %w", domain.ErrSystemConnectionNotUsable, domain.ErrConnectionNotUsable, reddit.ErrConnectionPixelMissing), "500", "could not be completed"},
		{"no connection", fmt.Errorf("x: %w", domain.ErrNotFound), "404", ""},
		{"other failure", errors.New("boom"), "503", "could not be completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &mockRedditAudienceCreator{err: tc.err}
			_, err := redditLookupService(d).CreateRedditAdsRetargetingAudience(context.Background(), pixelPayload())
			if errCode(err) != tc.code || !strings.Contains(connErrMessage(err), tc.contains) {
				t.Fatalf("err = %T %v, want %s containing %q", err, err, tc.code, tc.contains)
			}
		})
	}
}

// Only a create that reached Reddit is recorded, and a nil result is an error.
func TestCreateRedditRetargetingAudience_RecordsOnlyCallsThatReachedReddit(t *testing.T) {
	for _, tc := range []struct {
		name string
		d    *mockRedditAudienceCreator
		want int
	}{
		{"local refusal", &mockRedditAudienceCreator{err: reddit.ErrConnectionPixelMissing, notCalled: true}, 0},
		{"success", &mockRedditAudienceCreator{res: &model.RedditRetargetingAudience{ID: "1"}}, 1},
		{"upstream failure", &mockRedditAudienceCreator{err: errors.New("reddit 500")}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordingMetrics{}
			o := NewOrchestrator(&fakeCampaignRepo{}, newFakeJobRepo(), map[model.Provider]PlatformDispatcher{model.ProviderRedditAds: tc.d})
			o.SetMetrics(rec)
			_, _ = o.CreateRedditRetargetingAudience(context.Background(), "cncf", model.ProviderRedditAds, model.RedditRetargetingAudienceRequest{})
			if got := len(rec.upstream); got != tc.want {
				t.Errorf("recorded %d upstream call(s), want %d", got, tc.want)
			}
		})
	}
	o := &Orchestrator{dispatchers: map[model.Provider]PlatformDispatcher{model.ProviderRedditAds: &mockRedditAudienceCreator{}}}
	if _, err := o.CreateRedditRetargetingAudience(context.Background(), "cncf", model.ProviderRedditAds, model.RedditRetargetingAudienceRequest{}); err == nil {
		t.Error("a nil result must not be reported as a success")
	}
	if _, err := lookupService(&mockLookupDispatcher{}).CreateRedditAdsRetargetingAudience(context.Background(), pixelPayload()); errCode(err) != "400" {
		t.Errorf("a platform without the capability: %v, want 400", err)
	}
}
