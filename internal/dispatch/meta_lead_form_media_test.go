// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// Video and carousel ads with an Instant Form (#1166).

func leadMediaConfig(fields string) string {
	return `{"metaConfig":{"budget":100,"startDate":"2099-01-01","endDate":"2099-02-01","geoTargets":["US"],"objective":"leads","leadFormId":"5550001",` + fields + `}}`
}

const (
	leadVideoVariant     = `"variants":[{"primaryText":"P","headline":"H","videoAssetId":"` + metaVideoAssetID + `"}]`
	leadVideoThumbnail   = `"variants":[{"primaryText":"P","headline":"H","videoAssetId":"` + metaVideoAssetID + `","imageAssetId":"` + metaCardThumbnailID + `"}]`
	leadCarousel         = `"format":"carousel",` + carouselCards
	leadCarouselOf       = `"format":"carousel","variants":[{"primaryText":"P","headline":"H","imageUrl":"https://cdn.example.org/k.png"},{"headline":"H2",`
	leadMediaVideoOff    = `metaConfig.variants[].videoAssetId with leadFormId is disabled on this deployment (META_LEAD_FORM_MEDIA_ENABLED is not "true")`
	leadMediaCarouselOff = `metaConfig.leadFormId in a carousel is disabled on this deployment (META_LEAD_FORM_MEDIA_ENABLED is not "true")`
)

func setLeadMediaFlags(t *testing.T, media string) {
	t.Helper()
	setCarouselVideoFlags(t, "true")
	t.Setenv(constants.EnvMetaLeadFormsEnabled, "true")
	t.Setenv(constants.EnvMetaCarouselCardLinksEnabled, "true")
	t.Setenv(constants.EnvMetaCallToActionEnabled, "true")
	t.Setenv(constants.EnvMetaLeadFormMediaEnabled, media)
}

// Off, a video or a carousel beside a form is a 400 naming the flag, and an image is not touched. On, both
// pass, the other flags and the form's rules still hold, and a card may be neither a video nor linked.
func TestMeta_PreflightCreate_LeadFormMedia(t *testing.T) {
	for _, off := range []string{"", "TRUE"} {
		setLeadMediaFlags(t, off)
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "off, video", config: leadMediaConfig(leadVideoVariant), want: leadMediaVideoOff},
			{name: "off, carousel", config: leadMediaConfig(leadCarousel), want: leadMediaCarouselOff},
			{name: "off, image", config: leadMediaConfig(`"variants":[{"primaryText":"P","headline":"H"}]`)},
		})
	}
	setLeadMediaFlags(t, "true")
	runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
		{name: "video", config: leadMediaConfig(leadVideoVariant)},
		{name: "video with a thumbnail", config: leadMediaConfig(leadVideoThumbnail)},
		{name: "carousel", config: leadMediaConfig(leadCarousel)},
		{name: "video card", config: leadMediaConfig(leadCarouselOf + `"videoAssetId":"` + metaVideoAssetID + `"}]`),
			want: "metaConfig.variants[1].videoAssetId: a carousel with leadFormId takes only image cards"},
		{name: "card link", config: leadMediaConfig(leadCarouselOf + `"imageUrl":"https://cdn.example.org/s.png","linkUrl":"https://events.example.org/schedule"}]`),
			want: "metaConfig.variants[1].linkUrl: every card of a carousel with leadFormId opens the form"},
		{name: "button", config: leadMediaConfig(`"callToAction":"WATCH_MORE",` + leadVideoVariant), want: `"WATCH_MORE" is not a button an Instant Form lead ad can carry`},
		{name: "manual bidding", config: leadMediaConfig(`"bidding":{"strategy":"manual","bidAmount":1},` + leadCarousel), want: "which an Instant Form lead ad (leadFormId) cannot carry"},
	})
	t.Setenv(constants.EnvMetaVideoThumbnailEnabled, "")
	runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
		{name: "thumbnail flag off", config: leadMediaConfig(leadVideoThumbnail), want: "META_VIDEO_THUMBNAIL_ENABLED"}})
	t.Setenv(constants.EnvMetaLeadFormsEnabled, "")
	runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
		{name: "lead forms off", config: leadMediaConfig(leadVideoVariant), want: "META_LEAD_FORMS_ENABLED"}})
}

// Dispatch checks the flag again before any request.
func TestMeta_DispatchLeadFormMediaFlagOff(t *testing.T) {
	setLeadMediaFlags(t, "false")
	for name, fields := range map[string]string{"video": leadVideoVariant, "carousel": leadCarousel} {
		var mutations int32
		srv := countingMetaServer(t, &mutations)
		camp, err := carouselVideoDispatcher(srv.URL, &fakeCreativeAssets{}).Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, json.RawMessage(leadMediaConfig(fields)))
		assertPreSpendRefusal(t, camp, err, atomic.LoadInt32(&mutations), "META_LEAD_FORM_MEDIA_ENABLED")
		srv.Close()
		if t.Failed() {
			t.Fatalf("case %s", name)
		}
	}
}

// Dispatch sends the form on a video and on a carousel, and records it, so the metrics read reports leads.
func TestMeta_DispatchLeadFormMedia(t *testing.T) {
	setLeadMediaFlags(t, "true")
	for name, tc := range map[string]struct {
		fields, want string
		forms        int
	}{
		"video":    {leadVideoVariant, `"value":{"lead_gen_form_id":"5550001","link":"http://fb.me/"}`, 1},
		"carousel": {leadCarousel, `"value":{"lead_gen_form_id":"5550001"}`, 3},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var creative string
			answers := map[string]string{
				"5550001": `{"id":"5550001","page":{"id":"987654321"},"status":"ACTIVE"}`, "9100000000001": `{"status":{"video_status":"ready"}}`,
				"thumbnails": `{"data":[{"uri":"https://scontent.example/t.jpg"}]}`, "advideos": `{"id":"9100000000001"}`,
				"campaigns": `{"id":"120100000000123"}`, "adsets": `{"id":"120200000000456"}`, "adcreatives": `{"id":"creative_1"}`, "ads": `{"id":"ad_1"}`,
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				edge := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				if edge == "adcreatives" {
					mu.Lock()
					creative = string(b)
					mu.Unlock()
				}
				w.Header().Set("Content-Type", "application/json")
				answer, ok := answers[edge]
				if !ok {
					answer = `{"name":"LF Core","account_status":1,"currency":"USD"}`
				}
				_, _ = io.WriteString(w, answer)
			}))
			defer srv.Close()
			d := carouselVideoDispatcher(srv.URL, &fakeCreativeAssets{asset: &model.CreativeAsset{ID: metaVideoAssetID, Bytes: []byte("MP4"), MimeType: model.MimeTypeMP4}})
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, json.RawMessage(leadMediaConfig(tc.fields)))
			if err != nil || camp.Status != campaignStatusCreated {
				t.Fatalf("Dispatch = %+v, %v", camp, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if strings.Count(creative, tc.want) != tc.forms || strings.Count(creative, "lead_gen_form_id") != tc.forms {
				t.Errorf("creative = %s; want %s %d time(s)", creative, tc.want, tc.forms)
			}
			if !metaUsesLeadForm(camp) || !strings.Contains(string(camp.ConfigSnapshot), `"leadFormId":"5550001"`) {
				t.Errorf("the form is not recorded: result %s, snapshot %s", camp.Result, camp.ConfigSnapshot)
			}
		})
	}
}
