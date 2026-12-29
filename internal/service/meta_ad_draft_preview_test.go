// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	briefsserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
	goahttp "goa.design/goa/v3/http"
)

type adDraftDispatcher struct {
	err     error
	reached int
	got     model.MetaAdDraft
}

func (d *adDraftDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *adDraftDispatcher) PreviewMetaAdDraft(_ context.Context, _ string, _ model.Provider, _ *model.CampaignBrief, draft model.MetaAdDraft) (*model.MetaAdPreview, bool, error) {
	d.reached++
	d.got = draft
	if d.err != nil {
		return nil, true, d.err
	}
	return &model.MetaAdPreview{Format: draft.Format, URL: "https://www.facebook.com/ads/api/preview_iframe.php?d=x",
		ReadAt: time.Date(2026, 12, 29, 9, 30, 0, 0, time.UTC)}, true, nil
}

func draftService(t *testing.T, d PlatformDispatcher, status model.BriefStatus) *BriefService {
	t.Helper()
	t.Setenv(constants.EnvMetaAdDraftPreviewEnabled, "true")
	repo, jobs, campaigns := newFakeBriefRepo(), newFakeJobRepo(), &toggleCampaignRepo{}
	repo.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{ID: "b1", ProjectID: "cncf", Status: status}
	return NewBriefService(repo, campaigns, jobs, NewOrchestrator(campaigns, jobs, map[model.Provider]PlatformDispatcher{model.ProviderMetaAds: d}))
}

func draftPayload() *briefs.PreviewMetaAdDraftPayload {
	return &briefs.PreviewMetaAdDraftPayload{ProjectID: "cncf", BriefID: "b1", PrimaryText: "Join us", Headline: "KubeCon",
		CallToAction: strp("SIGN_UP"), Format: "facebook_feed"}
}

func TestPreviewMetaAdDraft_RendersTheResponse(t *testing.T) {
	d := &adDraftDispatcher{}
	res, err := draftService(t, d, model.BriefApproved).PreviewMetaAdDraft(context.Background(), draftPayload())
	if err != nil {
		t.Fatalf("PreviewMetaAdDraft: %v", err)
	}
	if want := (model.MetaAdDraft{PrimaryText: "Join us", Headline: "KubeCon", CallToAction: "SIGN_UP", Format: "facebook_feed"}); d.got != want {
		t.Errorf("adapter got %+v, want %+v", d.got, want)
	}
	rec := httptest.NewRecorder()
	if err := briefsserver.EncodePreviewMetaAdDraftResponse(goahttp.ResponseEncoder)(context.Background(), rec, res); err != nil {
		t.Fatalf("encode: %v", err)
	}
	want := `{"format":"facebook_feed","preview_url":"https://www.facebook.com/ads/api/preview_iframe.php?d=x","read_at":"2026-12-29T09:30:00Z"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("body = %s, Cache-Control = %q\nwant   %s, no-store", got, rec.Header().Get("Cache-Control"), want)
	}
}

func TestPreviewMetaAdDraft_RefusedBeforeTheAdapter(t *testing.T) {
	for name, tc := range map[string]struct {
		flag, format, brief string
		status              model.BriefStatus
		code                int
		want                string
	}{
		"flag off":     {"TRUE", "facebook_feed", "b1", model.BriefApproved, 400, constants.EnvMetaAdDraftPreviewEnabled},
		"format":       {"true", "x", "b1", model.BriefApproved, 400, "format must be one of"},
		"no brief":     {"true", "facebook_feed", "b2", model.BriefApproved, 404, ""},
		"not approved": {"true", "facebook_feed", "b1", model.BriefDraft, 400, "must be approved"},
	} {
		t.Run(name, func(t *testing.T) {
			d := &adDraftDispatcher{}
			s := draftService(t, d, tc.status)
			t.Setenv(constants.EnvMetaAdDraftPreviewEnabled, tc.flag)
			p := draftPayload()
			p.Format, p.BriefID = tc.format, tc.brief
			_, err := s.PreviewMetaAdDraft(context.Background(), p)
			if !isStatus(err, tc.code) || !strings.Contains(errMessage(err), tc.want) || d.reached != 0 {
				t.Fatalf("err = %T %q, reached = %d; want %d %q", err, errMessage(err), d.reached, tc.code, tc.want)
			}
		})
	}
}

func TestPreviewMetaAdDraft_StatusMapping(t *testing.T) {
	const secret = "upstream-secret"
	for _, tc := range []struct {
		name string
		err  error
		code int
		want string
	}{
		{"refusal", domain.PreflightRefusalf("the headline is too long"), 400, "the headline is too long"},
		{"format", domain.ErrMetaAdPreviewFormatInvalid, 400, "format must be one of"},
		{"no connection", errors.Join(domain.ErrNotFound, domain.ErrConnectionAbsent), 404, "no Meta connection"},
		{"unusable connection", domain.ErrConnectionNotUsable, 409, "not usable"},
		{"no memory", errors.Join(domain.ErrMetaAdAddBusy, domain.PreflightRefusalf("x")), 503, "busy"},
		{"decryption", domain.ErrCredentialDecryptionFailed, 500, "no ad was created"},
		{"any upstream failure", errors.New("failed (400)"), 503, "no ad was created"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &adDraftDispatcher{err: fmt.Errorf("%s: %w", secret, tc.err)}
			_, err := draftService(t, d, model.BriefApproved).PreviewMetaAdDraft(context.Background(), draftPayload())
			if !isStatus(err, tc.code) || !strings.Contains(errMessage(err), tc.want) || strings.Contains(errMessage(err), secret) {
				t.Fatalf("err = %T %q, want %d %q without upstream text", err, errMessage(err), tc.code, tc.want)
			}
		})
	}
	t.Run("no adapter", func(t *testing.T) {
		_, err := draftService(t, &noAdSetDispatcher{}, model.BriefApproved).PreviewMetaAdDraft(context.Background(), draftPayload())
		if !isStatus(err, 400) || !strings.Contains(errMessage(err), "not available") {
			t.Fatalf("err = %T %q", err, errMessage(err))
		}
	})
}
