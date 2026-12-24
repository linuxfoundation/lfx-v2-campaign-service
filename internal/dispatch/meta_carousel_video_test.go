// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

const metaCardThumbnailID = "6f1c2d3e-4a5b-4c7d-8e9f-0a1b2c3d4e5e"

// carouselVideoConfig is a carousel create whose first card is an image and second has the given fields.
func carouselVideoConfig(card string) string {
	return `{"metaConfig":{"budget":100,"startDate":"2099-01-01","endDate":"2099-02-01","geoTargets":["US"],"format":"carousel","variants":[
	{"primaryText":"Meet the speakers","headline":"Keynotes","imageUrl":"https://cdn.example.org/k.png"},{"headline":"Clip",` + card + `}]}}`
}

// TestMeta_PreflightCreate_CarouselVideo: a video card is a 400 naming the first flag that is off, and with
// them all on it obeys a video variant's rules.
func TestMeta_PreflightCreate_CarouselVideo(t *testing.T) {
	const video = `"videoAssetId":"` + metaVideoAssetID + `"`
	const thumbnail = `,"imageAssetId":"` + metaCardThumbnailID + `"`
	off := func(field, flag string) string {
		return `metaConfig.` + field + ` is disabled on this deployment (` + flag + ` is not "true")`
	}
	for _, tc := range []struct {
		name                                 string
		carousel, video, cardVideo, ownStill string
		card, want                           string
	}{
		{"card video off", "true", "true", "TRUE", "true", video, off("variants[].videoAssetId in a carousel", "META_CAROUSEL_VIDEO_ENABLED")},
		{"video off", "true", "", "true", "true", video, off("variants[].videoAssetId", "META_VIDEO_ENABLED")},
		{"carousel off", "", "true", "true", "true", video, off("format", "META_CAROUSEL_ENABLED")},
		{"thumbnail off", "true", "true", "true", "", video + thumbnail, off("variants[].imageAssetId on a video variant", "META_VIDEO_THUMBNAIL_ENABLED")},
		{"thumbnail off, none given", "true", "true", "true", "", video, ""},
		{"image cards need no video flag", "true", "", "", "", `"imageUrl":"https://cdn.example.org/s.png"`, ""},
		{"video", "true", "true", "true", "true", video, ""},
		{"video with a thumbnail", "true", "true", "true", "true", video + thumbnail, ""},
		{"image url alongside", "true", "true", "true", "true", video + `,"imageUrl":"https://cdn.example.org/s.png"`, "metaConfig.variants[1].videoAssetId: a video variant carries no imageUrl"},
		{"malformed id", "true", "true", "true", "true", `"videoAssetId":"clip.mp4"`, `metaConfig.variants[1].videoAssetId: "clip.mp4" is not a valid asset id`},
		{"malformed thumbnail id", "true", "true", "true", "true", video + `,"imageAssetId":"still.png"`, `metaConfig.variants[1].imageAssetId: "still.png" is not a valid asset id`},
		{"wrong type", "true", "true", "true", "true", `"videoAssetId":7`, "metaConfig.variants[1].videoAssetId must be a string"},
		{"no media", "true", "true", "true", "true", `"description":"D"`, "metaConfig.variants[1]: a carousel card needs an image"},
	} {
		t.Setenv(constants.EnvMetaCarouselEnabled, tc.carousel)
		t.Setenv(constants.EnvMetaVideoEnabled, tc.video)
		t.Setenv(constants.EnvMetaCarouselVideoEnabled, tc.cardVideo)
		t.Setenv(constants.EnvMetaVideoThumbnailEnabled, tc.ownStill)
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: tc.name, config: carouselVideoConfig(tc.card), want: tc.want}})
	}
	t.Setenv(constants.EnvMetaLeadFormsEnabled, "true")
	withForm := strings.Replace(carouselVideoConfig(video), `"budget":100`, `"budget":100,"objective":"leads","leadFormId":"1234567890"`, 1)
	runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
		{name: "lead form", config: withForm, want: "metaConfig.variants[].videoAssetId with leadFormId is disabled on this deployment (META_LEAD_FORM_MEDIA_ENABLED is not \"true\")"}})
}

func setCarouselVideoFlags(t *testing.T, cardVideo string) {
	t.Helper()
	t.Setenv(constants.EnvMetaCarouselEnabled, "true")
	t.Setenv(constants.EnvMetaVideoEnabled, "true")
	t.Setenv(constants.EnvMetaVideoThumbnailEnabled, "true")
	t.Setenv(constants.EnvMetaCarouselVideoEnabled, cardVideo)
}

func carouselVideoDispatcher(url string, assets creativeAssetReader) *MetaDispatcher {
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{},
		meta.WithBaseURL(url), meta.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }),
		meta.WithVideoPolling(time.Millisecond, 5*time.Millisecond))
	d.SetCreativeAssetRepo(assets)
	return d
}

// TestMeta_DispatchCarouselVideo: the stored video and its thumbnail reach one creative, the one ad is the
// full count, the result names each card's media, and the snapshot keeps the ids and no bytes.
func TestMeta_DispatchCarouselVideo(t *testing.T) {
	setCarouselVideoFlags(t, "true")
	var mu sync.Mutex
	var creative string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		b, _ := io.ReadAll(r.Body)
		switch r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:] {
		case "9100000000001":
			_, _ = io.WriteString(w, `{"status":{"video_status":"ready"}}`)
		case "advideos":
			_, _ = io.WriteString(w, `{"id":"9100000000001"}`)
		case "adimages":
			_, _ = io.WriteString(w, `{"images":{"creative.png":{"hash":"HASH_OK"}}}`)
		case "campaigns":
			_, _ = io.WriteString(w, `{"id":"120100000000123"}`)
		case "adsets":
			_, _ = io.WriteString(w, `{"id":"120200000000456"}`)
		case "adcreatives":
			creative = string(b)
			_, _ = io.WriteString(w, `{"id":"creative_1"}`)
		case "ads":
			_, _ = io.WriteString(w, `{"id":"ad_1"}`)
		default:
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
		}
	}))
	defer srv.Close()
	d := carouselVideoDispatcher(srv.URL, &assetsByID{byID: map[string]*model.CreativeAsset{
		metaVideoAssetID:    {ID: metaVideoAssetID, Bytes: []byte("ftypisom-FAKEVIDEO"), MimeType: model.MimeTypeMP4},
		metaCardThumbnailID: {ID: metaCardThumbnailID, Bytes: []byte("\x89PNG-FAKETHUMB"), MimeType: model.MimeTypePNG},
	}})
	cfg := json.RawMessage(carouselVideoConfig(`"videoAssetId":"` + metaVideoAssetID + `","imageAssetId":"` + metaCardThumbnailID + `"`))
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, cfg)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if camp.Status != campaignStatusCreated {
		t.Fatalf("status = %q, want %q; result %s", camp.Status, campaignStatusCreated, camp.Result)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(creative, `"video_id":"9100000000001"`) || !strings.Contains(creative, `"image_hash":"HASH_OK"`) || strings.Contains(creative, "video_data") {
		t.Errorf("creative = %s", creative)
	}
	var res meta.CampaignResult
	if err := json.Unmarshal(camp.Result, &res); err != nil || len(res.Ads) != 1 || res.VideoIDs[metaVideoAssetID] != "9100000000001" ||
		!slices.Equal(res.Ads[0].CardVideoIDs, []string{"", "9100000000001"}) || !slices.Equal(res.Ads[0].CardImageHashes, []string{"", "HASH_OK"}) {
		t.Errorf("result = %s (%v)", camp.Result, err)
	}
	if s := string(camp.ConfigSnapshot); !strings.Contains(s, metaVideoAssetID) || !strings.Contains(s, metaCardThumbnailID) || strings.Contains(s, "FAKE") {
		t.Errorf("snapshot = %s; want both asset ids and no bytes", s)
	}
}

// sizedVideos reports every asset as a 30 MiB video, the store's largest, without holding one.
type sizedVideos struct{ loads int }

func (f *sizedVideos) GetAssetSize(context.Context, string, string, string) (int64, error) {
	return 30 << 20, nil
}

func (f *sizedVideos) GetAsset(_ context.Context, _, _, id string) (*model.CreativeAsset, error) {
	f.loads++
	return &model.CreativeAsset{ID: id, Bytes: []byte("ftyp" + id), MimeType: model.MimeTypeMP4}, nil
}

// TestMeta_DispatchCarouselVideoRefusalsBeforeAnySpend: the flag is checked again at dispatch, a card's
// assets must be of the right kind, and ten of the largest videos exceed the 240 MiB bound at the ninth.
func TestMeta_DispatchCarouselVideoRefusalsBeforeAnySpend(t *testing.T) {
	const video = `"videoAssetId":"` + metaVideoAssetID + `"`
	var ten []string
	for i := range 10 {
		ten = append(ten, fmt.Sprintf(`{"primaryText":"P","headline":"H","videoAssetId":"6f1c2d3e-4a5b-4c7d-8e9f-0a1b2c3d4e%02d"}`, i))
	}
	big := &sizedVideos{}
	for _, tc := range []struct {
		name, flag, config, want string
		assets                   creativeAssetReader
	}{
		{"flag off", "false", carouselVideoConfig(video), "META_CAROUSEL_VIDEO_ENABLED", big},
		{"image as the video", "true", carouselVideoConfig(video), "meta variant 2 references creative asset " + metaVideoAssetID + " as its video, but it is not an MP4 video",
			&fakeCreativeAssets{asset: &model.CreativeAsset{Bytes: []byte("\x89PNG"), MimeType: model.MimeTypePNG}}},
		{"video as the thumbnail", "true", carouselVideoConfig(video + `,"imageAssetId":"` + metaCardThumbnailID + `"`), "which is a video, not an image", &sizedVideos{}},
		{"ten large videos", "true", `{"metaConfig":{"budget":100,"startDate":"2099-01-01","endDate":"2099-02-01","geoTargets":["US"],"format":"carousel","variants":[` + strings.Join(ten, ",") + `]}}`,
			"at variant 9", big},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setCarouselVideoFlags(t, tc.flag)
			var mutations int32
			srv := countingMetaServer(t, &mutations)
			defer srv.Close()
			camp, err := carouselVideoDispatcher(srv.URL, tc.assets).Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, json.RawMessage(tc.config))
			assertPreSpendRefusal(t, camp, err, atomic.LoadInt32(&mutations), tc.want)
		})
	}
	if big.loads != 8 {
		t.Errorf("%d videos loaded, want 8: none before the flag check, and not the one over the bound", big.loads)
	}
}
