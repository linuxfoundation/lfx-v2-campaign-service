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
	goahttp "goa.design/goa/v3/http"
)

// adPreviewDispatcher stands in for the Meta adapter's ad preview.
type adPreviewDispatcher struct {
	err     error
	read    *model.MetaAdPreview
	reached int
	got     []string
}

func (d *adPreviewDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *adPreviewDispatcher) ReadMetaAdPreview(_ context.Context, _ string, _ model.Provider, _ *model.Campaign, adSetID, adID, format string) (*model.MetaAdPreview, error) {
	d.reached++
	d.got = []string{adSetID, adID, format}
	return d.read, d.err
}

func adPreviewPayload() *briefs.GetMetaAdPreviewPayload {
	return &briefs.GetMetaAdPreviewPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", AdSetID: "888", AdID: "901", Format: "instagram_reels"}
}

// The response as sent: the body holds the address and size, and the header forbids caching.
func TestGetMetaAdPreview_RendersTheResponse(t *testing.T) {
	width := 274
	d := &adPreviewDispatcher{read: &model.MetaAdPreview{
		PlatformCampaignID: "555", AdSetID: "888", AdID: "901", Format: "instagram_reels",
		URL: "https://www.facebook.com/ads/api/preview_iframe.php?d=x", Width: &width,
		ReadAt: time.Date(2026, 12, 24, 9, 30, 0, 0, time.UTC),
	}}
	s, _ := adSetService(metaCampaignRow(), model.ProviderMetaAds, d)
	res, err := s.GetMetaAdPreview(context.Background(), adPreviewPayload())
	if err != nil {
		t.Fatalf("GetMetaAdPreview: %v", err)
	}
	if strings.Join(d.got, " ") != "888 901 instagram_reels" {
		t.Errorf("adapter got %v", d.got)
	}
	rec := httptest.NewRecorder()
	if err := briefsserver.EncodeGetMetaAdPreviewResponse(goahttp.ResponseEncoder)(context.Background(), rec, res); err != nil {
		t.Fatalf("encode: %v", err)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	want := `{"campaign_id":"c1","platform_campaign_id":"555","ad_set_id":"888","ad_id":"901","format":"instagram_reels",` +
		`"preview_url":"https://www.facebook.com/ads/api/preview_iframe.php?d=x","width":274,"read_at":"2026-12-24T09:30:00Z"}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s\nwant   %s", got, want)
	}
}

func TestGetMetaAdPreview_ValidatesInputBeforeAnything(t *testing.T) {
	for name, tc := range map[string]struct {
		set  func(*briefs.GetMetaAdPreviewPayload)
		want string
	}{
		"ad set id": {func(p *briefs.GetMetaAdPreviewPayload) { p.AdSetID = "0888" }, "ad_set_id must be"},
		"ad id":     {func(p *briefs.GetMetaAdPreviewPayload) { p.AdID = "90/1" }, "ad_id must be"},
		"format":    {func(p *briefs.GetMetaAdPreviewPayload) { p.Format = "INSTAGRAM_REELS" }, "format must be one of: facebook_feed, "},
	} {
		t.Run(name, func(t *testing.T) {
			d := &adPreviewDispatcher{}
			s, repo := adSetService(metaCampaignRow(), model.ProviderMetaAds, d)
			// A row read would answer 404 instead.
			repo.getErr = domain.ErrNotFound
			p := adPreviewPayload()
			tc.set(p)
			_, err := s.GetMetaAdPreview(context.Background(), p)
			if !isStatus(err, 400) || !strings.Contains(errMessage(err), tc.want) || d.reached != 0 {
				t.Fatalf("err = %T %q, reached = %d; want 400 %q", err, errMessage(err), d.reached, tc.want)
			}
		})
	}
}

func TestGetMetaAdPreview_StatusMapping(t *testing.T) {
	t.Run("non-meta campaign", func(t *testing.T) {
		d := &noAdSetDispatcher{}
		row := metaCampaignRow()
		row.Platform = model.ProviderGoogleAds
		s, _ := adSetService(row, model.ProviderGoogleAds, d)
		_, err := s.GetMetaAdPreview(context.Background(), adPreviewPayload())
		if !isStatus(err, 400) || !strings.Contains(errMessage(err), "Meta campaigns only") || d.reached {
			t.Fatalf("err = %T %q, reached = %v", err, errMessage(err), d.reached)
		}
	})
	t.Run("unprovisioned row", func(t *testing.T) {
		d := &adPreviewDispatcher{}
		row := metaCampaignRow()
		row.PlatformCampaignID = ""
		s, _ := adSetService(row, model.ProviderMetaAds, d)
		_, err := s.GetMetaAdPreview(context.Background(), adPreviewPayload())
		if !isStatus(err, 409) || !strings.Contains(errMessage(err), "no ad to preview") || d.reached != 0 {
			t.Fatalf("err = %T %q, reached = %d", err, errMessage(err), d.reached)
		}
	})
	t.Run("missing campaign row", func(t *testing.T) {
		d := &adPreviewDispatcher{}
		s, repo := adSetService(metaCampaignRow(), model.ProviderMetaAds, d)
		repo.getErr = domain.ErrNotFound
		if _, err := s.GetMetaAdPreview(context.Background(), adPreviewPayload()); !isStatus(err, 404) || d.reached != 0 {
			t.Fatalf("err = %T %v, reached = %d", err, err, d.reached)
		}
	})
	const secret = "upstream-secret"
	for _, tc := range []struct {
		name string
		err  error
		code int
		want string
	}{
		{"foreign ad", domain.ErrMetaAdNotInAdSet, 409, "the ad does not belong to this ad set"},
		{"ad id", domain.ErrMetaAdInvalid, 400, "ad_id must be"},
		{"ad set id", domain.ErrMetaAdSetInvalid, 400, "ad_set_id must be"},
		{"format", domain.ErrMetaAdPreviewFormatInvalid, 400, "format must be one of"},
		{"unknown provenance", errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch), 409, "does not record which ad account"},
		{"account mismatch", domain.ErrCampaignAccountMismatch, 409, "different ad account"},
		{"no connection", errors.Join(domain.ErrNotFound, domain.ErrConnectionAbsent), 404, "no connection"},
		{"decryption", domain.ErrCredentialDecryptionFailed, 500, "preview could not be read"},
		{"any upstream failure", errors.New("meta API GET /901/previews failed (400)"), 503, "preview could not be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &adPreviewDispatcher{err: fmt.Errorf("%s: %w", secret, tc.err)}
			s, _ := adSetService(metaCampaignRow(), model.ProviderMetaAds, d)
			_, err := s.GetMetaAdPreview(context.Background(), adPreviewPayload())
			if !isStatus(err, tc.code) || !strings.Contains(errMessage(err), tc.want) || strings.Contains(errMessage(err), secret) {
				t.Fatalf("err = %T %q, want %d %q without upstream text", err, errMessage(err), tc.code, tc.want)
			}
		})
	}
}
