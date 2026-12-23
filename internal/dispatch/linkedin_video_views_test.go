// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// TestLinkedIn_VideoViewsReachesTheWire (#1000): a video create with objective "video_views" is a
// SINGLE_VIDEO campaign under VIDEO_VIEW / MAX_VIDEO_VIEW / CPV with no unitCost, named Video Views.
func TestLinkedIn_VideoViewsReachesTheWire(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsVideoEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsVideoViewsEnabled, "true")
	api := newLIVideoAPI(t)
	d := newLIVideoDispatcher(api, liMP4Asset(), nil)
	cfg := withLIObjective(t, liImageConfig(liVariant(`"videoAssetId":"`+msAssetID+`"`)), "video_views")
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, cfg)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	var body map[string]any
	for _, c := range api.find("POST /adAccounts/") {
		if strings.Contains(c.path, "/adCampaigns?") {
			body = decodeJSON(t, c.body)
		}
	}
	if body == nil {
		t.Fatal("no campaign was created")
	}
	if body["format"] != "SINGLE_VIDEO" || body["objectiveType"] != "VIDEO_VIEW" || body["optimizationTargetType"] != "MAX_VIDEO_VIEW" || body["costType"] != "CPV" {
		t.Fatalf("campaign POST format=%v objectiveType=%v optimizationTargetType=%v costType=%v, want SINGLE_VIDEO/VIDEO_VIEW/MAX_VIDEO_VIEW/CPV",
			body["format"], body["objectiveType"], body["optimizationTargetType"], body["costType"])
	}
	if _, has := body["unitCost"]; has {
		t.Errorf("unitCost sent for an automatic video views create: %v", body["unitCost"])
	}
	if name, _ := body["name"].(string); !strings.Contains(name, " | Video Views | ") {
		t.Errorf("campaign name %q lacks the Video Views segment", name)
	}
	if got := linkedinResultObjective(context.Background(), camp); got == nil || *got != "VIDEO_VIEW" {
		t.Errorf("recorded objective = %v, want VIDEO_VIEW", got)
	}
}

// TestLinkedIn_VideoViewsPreflight pins the synchronous 400s of objective "video_views" (#1000): the
// deployment gate, video creates only, automatic bidding only. An accepted video create is not
// applicable.
func TestLinkedIn_VideoViewsPreflight(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsVideoEnabled, "true")
	const manual = `"bidding":{"strategy":"manual","bidAmount":4.5}`
	for _, tc := range []struct{ name, flag, extra, want string }{
		{"flag off", "", `"objective":"video_views"`, constants.EnvLinkedInAdsVideoViewsEnabled},
		{"flag TRUE (wrong case)", "TRUE", `"objective":"video_views"`, constants.EnvLinkedInAdsVideoViewsEnabled},
		{"image create", "true", `"objective":"video_views"`, "video ads only"},
		{"text", "true", `"objective":"video_views","format":"text",` + manual, "video ads only"},
		{"boost", "true", `"objective":"video_views","format":"boost","boostPost":"urn:li:share:1"`, "video ads only"},
		{"carousel", "true", `"objective":"video_views","format":"carousel"`, "video ads only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsVideoViewsEnabled, tc.flag)
			d := NewLinkedInDispatcher(fakeConnReader{}, identityEncryptor{})
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderLinkedInAds, linkedInObjectiveConfig(tc.extra))
			msg, pre := domain.AsPreflightRefusal(err)
			if !errors.Is(err, domain.ErrCreateConfigInvalid) || !pre || !strings.Contains(msg, tc.want) {
				t.Fatalf("PreflightCreate = %v, want a pre-flight 400 containing %q", err, tc.want)
			}
		})
	}
	// The bidding and variant rules, on the fixture with its image variant replaced by variants.
	const imageVariant = `{"introText":"Join us — it's great and long enough","headline":"KubeCon 2099"}`
	videoVariant := `{"introText":"Join us — it's great and long enough","headline":"KubeCon 2099","videoAssetId":"` + msAssetID + `"}`
	blankVariant := `{"introText":"Join us — it's great and long enough","headline":"KubeCon 2099","videoAssetId":" "}`
	withVariants := func(extra, variants string) []byte {
		cfg := string(linkedInObjectiveConfig(extra))
		return []byte(strings.Replace(cfg, `"variants":[`+imageVariant+`]`, `"variants":[`+variants+`]`, 1))
	}
	t.Setenv(constants.EnvLinkedInAdsVideoViewsEnabled, "true")
	t.Setenv(constants.EnvLinkedInAdsTargetCostEnabled, "true")
	d := NewLinkedInDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, tc := range []struct{ name, extra, variants, want string }{
		{"video automatic", `"objective":"video_views"`, videoVariant, ""},
		{"video manual", `"objective":"video_views",` + manual, videoVariant, "automatic bidding (MAX_VIDEO_VIEW) only"},
		{"video target cost", `"objective":"video_views","bidding":{"strategy":"automatic","targetAmount":10}`, videoVariant, "video views"},
		{"blank videoAssetId", `"objective":"video_views"`, blankVariant, "video ads only"},
		{"image first, then video", `"objective":"video_views"`, imageVariant + "," + videoVariant, "video ads only"},
		{"video first, then image", `"objective":"video_views"`, videoVariant + "," + imageVariant, "mixes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderLinkedInAds, withVariants(tc.extra, tc.variants))
			if tc.want == "" {
				if errors.Is(err, domain.ErrCreateConfigInvalid) {
					t.Fatalf("PreflightCreate = %v, want no config refusal", err)
				}
				return
			}
			msg, pre := domain.AsPreflightRefusal(err)
			if !errors.Is(err, domain.ErrCreateConfigInvalid) || !pre || !strings.Contains(msg, tc.want) {
				t.Fatalf("PreflightCreate = %v, want a pre-flight 400 containing %q", err, tc.want)
			}
		})
	}
}

// TestLinkedIn_VideoViewsRefusedByDispatchSendsNothing: the refusals, reached through Dispatch,
// fail not-created with no LinkedIn request.
func TestLinkedIn_VideoViewsRefusedByDispatchSendsNothing(t *testing.T) {
	for _, tc := range []struct{ name, flag, extra string }{
		{"flag off", "", `"objective":"video_views"`},
		{"image create", "true", `"objective":"video_views"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvLinkedInAdsVideoViewsEnabled, tc.flag)
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
			defer srv.Close()
			d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{}, linkedin.WithBaseURL(srv.URL))
			_, err := d.Dispatch(context.Background(), testBrief(), model.ProviderLinkedInAds, linkedInObjectiveConfig(tc.extra))
			var nuc interface{ NoUpstreamCreate() bool }
			if !errors.Is(err, domain.ErrCreateConfigInvalid) || !errors.As(err, &nuc) || !nuc.NoUpstreamCreate() {
				t.Fatalf("Dispatch = %v, want a not-created config refusal", err)
			}
			if n := calls.Load(); n != 0 {
				t.Errorf("%d LinkedIn requests for a refused create", n)
			}
		})
	}
}
