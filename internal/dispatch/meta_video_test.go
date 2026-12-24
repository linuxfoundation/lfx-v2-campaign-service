// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

const metaVideoAssetID = "6f1c2d3e-4a5b-4c7d-8e9f-0a1b2c3d4e5f"

// TestMeta_PreflightCreate_VideoVariants: a videoAssetId is a synchronous 400 naming the flag while
// META_VIDEO_ENABLED is not exactly "true"; with it on, a non-uuid id and an imageUrl alongside are
// 400s too, and a well-formed video variant passes. An imageAssetId alongside, the thumbnail, needs
// META_VIDEO_THUMBNAIL_ENABLED as well.
func TestMeta_PreflightCreate_VideoVariants(t *testing.T) {
	for _, v := range []string{"", "TRUE", "1"} {
		t.Run("flag="+v, func(t *testing.T) {
			t.Setenv(constants.EnvMetaVideoEnabled, v)
			runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
				{name: "no video", config: `{"metaConfig":{"variants":[{"headline":"K","primaryText":"J"}]}}`},
				{name: "blank video", config: `{"metaConfig":{"variants":[{"videoAssetId":"  "}]}}`},
				{name: "numeric video", config: `{"metaConfig":{"variants":[{},{"videoAssetId":123}]}}`,
					want: "metaConfig.variants[1].videoAssetId must be a string"},
				{name: "video", config: `{"metaConfig":{"variants":[{"videoAssetId":"` + metaVideoAssetID + `"}]}}`,
					want: "metaConfig.variants[].videoAssetId is disabled on this deployment (META_VIDEO_ENABLED is not \"true\")"},
			})
		})
	}
	t.Run("flag on", func(t *testing.T) {
		t.Setenv(constants.EnvMetaVideoEnabled, "true")
		t.Setenv(constants.EnvMetaLeadFormsEnabled, "true")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "video", config: `{"metaConfig":{"variants":[{"videoAssetId":"` + metaVideoAssetID + `"}]}}`},
			{name: "not a uuid", config: `{"metaConfig":{"variants":[{},{"videoAssetId":"clip.mp4"}]}}`,
				want: `metaConfig.variants[1].videoAssetId: "clip.mp4" is not a valid asset id`},
			{name: "image url alongside", config: `{"metaConfig":{"variants":[{"videoAssetId":"` + metaVideoAssetID + `","imageUrl":"https://cdn.example.org/a.png"}]}}`,
				want: "a video variant carries no imageUrl"},
			{name: "image asset alongside", config: `{"metaConfig":{"variants":[{"videoAssetId":"` + metaVideoAssetID + `","imageAssetId":"` + metaVideoAssetID + `"}]}}`,
				want: "metaConfig.variants[].imageAssetId on a video variant is disabled on this deployment (META_VIDEO_THUMBNAIL_ENABLED is not \"true\")"},
			{name: "lead form alongside", config: `{"metaConfig":{"objective":"leads","leadFormId":"1234567890","variants":[{"videoAssetId":"` + metaVideoAssetID + `"}]}}`,
				want: "metaConfig.variants[].videoAssetId with leadFormId is disabled on this deployment (META_LEAD_FORM_MEDIA_ENABLED is not \"true\")"},
		})
	})
	t.Run("thumbnail flag on", func(t *testing.T) {
		t.Setenv(constants.EnvMetaVideoEnabled, "true")
		t.Setenv(constants.EnvMetaVideoThumbnailEnabled, "true")
		runBiddingPreflight(t, &MetaDispatcher{}, model.ProviderMetaAds, []biddingPreflightCase{
			{name: "thumbnail", config: `{"metaConfig":{"variants":[{"videoAssetId":"` + metaVideoAssetID + `","imageAssetId":"` + metaVideoAssetID + `"}]}}`},
			{name: "not a uuid", config: `{"metaConfig":{"variants":[{"videoAssetId":"` + metaVideoAssetID + `","imageAssetId":"still.png"}]}}`,
				want: `metaConfig.variants[0].imageAssetId: "still.png" is not a valid asset id`},
			{name: "image url stays refused", config: `{"metaConfig":{"variants":[{"videoAssetId":"` + metaVideoAssetID + `","imageUrl":"https://cdn.example.org/a.png"}]}}`,
				want: "a video variant carries no imageUrl"},
			{name: "numeric thumbnail", config: `{"metaConfig":{"variants":[{"imageAssetId":123,"videoAssetId":"` + metaVideoAssetID + `"}]}}`,
				want: "metaConfig.variants[0].imageAssetId must be a string"},
		})
	})
}

// TestMeta_DispatchVideoRefusalsBeforeAnySpend: Dispatch re-checks the gate (a path that skipped the
// pre-check), and a video slot naming an image asset is refused before anything is created, with
// the claim released.
func TestMeta_DispatchVideoRefusalsBeforeAnySpend(t *testing.T) {
	for _, tc := range []struct {
		name, flag string
		asset      *model.CreativeAsset
		want       string
	}{
		{"flag off", "false", &model.CreativeAsset{Bytes: []byte("....ftypisom"), MimeType: model.MimeTypeMP4}, "META_VIDEO_ENABLED"},
		{"image asset in the video slot", "true", &model.CreativeAsset{Bytes: []byte("\x89PNG"), MimeType: model.MimeTypePNG}, "as its video, but it is not an MP4 video"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvMetaVideoEnabled, tc.flag)
			var mutations int32
			srv := countingMetaServer(t, &mutations)
			defer srv.Close()
			d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{},
				meta.WithBaseURL(srv.URL), meta.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }))
			d.SetCreativeAssetRepo(&fakeCreativeAssets{asset: tc.asset})
			camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, metaConfigWithVariant(`"videoAssetId":"`+metaVideoAssetID+`"`))
			assertPreSpendRefusal(t, camp, err, atomic.LoadInt32(&mutations), tc.want)
		})
	}
}

// TestMeta_DispatchVideoAssetBecomesAVideoAd: with the flag on, a stored MP4 is resolved scoped to
// the brief, its bytes reach /advideos, the creative carries video_data, and the persisted result
// names the video.
func TestMeta_DispatchVideoAssetBecomesAVideoAd(t *testing.T) {
	t.Setenv(constants.EnvMetaVideoEnabled, "true")
	videoBytes := []byte("\x00\x00\x00\x18ftypisom-FAKEVIDEO")
	var (
		mu         sync.Mutex
		uploadBody []byte
		creative   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/thumbnails"):
			_, _ = io.WriteString(w, `{"data":[{"uri":"https://scontent.example/t.jpg","is_preferred":true}]}`)
		case r.Method == http.MethodGet && r.URL.Query().Get("fields") == "status":
			_, _ = io.WriteString(w, `{"status":{"video_status":"ready"}}`)
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
		case strings.HasSuffix(r.URL.Path, "/advideos"):
			uploadBody, _ = io.ReadAll(r.Body)
			_, _ = io.WriteString(w, `{"id":"9100000000001"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000123"}`)
		case strings.HasSuffix(r.URL.Path, "/adsets"):
			_, _ = io.WriteString(w, `{"id":"120200000000456"}`)
		case strings.HasSuffix(r.URL.Path, "/adcreatives"):
			b, _ := io.ReadAll(r.Body)
			creative = string(b)
			_, _ = io.WriteString(w, `{"id":"creative_1"}`)
		case strings.HasSuffix(r.URL.Path, "/ads"):
			_, _ = io.WriteString(w, `{"id":"ad_1"}`)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	assets := &fakeCreativeAssets{asset: &model.CreativeAsset{ID: metaVideoAssetID, Bytes: videoBytes, MimeType: model.MimeTypeMP4}}
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{},
		meta.WithBaseURL(srv.URL), meta.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }),
		meta.WithVideoPolling(time.Millisecond, 5*time.Millisecond))
	d.SetCreativeAssetRepo(assets)
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds, metaConfigWithVariant(`"videoAssetId":"`+metaVideoAssetID+`"`))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if camp.Status != campaignStatusCreated {
		t.Fatalf("status = %q, want %q", camp.Status, campaignStatusCreated)
	}
	if got := assets.calls; len(got) != 1 || got[0] != "cncf/brief-1/"+metaVideoAssetID {
		t.Fatalf("asset lookup = %v, want the brief-scoped read", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if !bytes.Contains(uploadBody, videoBytes) {
		t.Fatal("the /advideos upload does not carry the stored video's bytes")
	}
	if !strings.Contains(creative, `"video_id":"9100000000001"`) || strings.Contains(creative, "link_data") || strings.Contains(creative, "FAKEVIDEO") {
		t.Fatalf("creative body = %s; want video_data naming the uploaded video and no bytes", creative)
	}
	var res meta.CampaignResult
	if err := json.Unmarshal(camp.Result, &res); err != nil || res.VideoIDs[metaVideoAssetID] != "9100000000001" {
		t.Fatalf("persisted result VideoIDs = %v (%v), want the asset mapped to the video id", res.VideoIDs, err)
	}
	if !strings.Contains(string(camp.ConfigSnapshot), metaVideoAssetID) || strings.Contains(string(camp.ConfigSnapshot), "FAKEVIDEO") {
		t.Fatalf("snapshot = %s; want the asset id kept and no bytes", camp.ConfigSnapshot)
	}
}

// assetsByID serves a different stored asset per id, for a variant that names two.
type assetsByID struct {
	byID map[string]*model.CreativeAsset
}

func (f *assetsByID) GetAsset(_ context.Context, _, _, assetID string) (*model.CreativeAsset, error) {
	if a := f.byID[assetID]; a != nil {
		return a, nil
	}
	return nil, domain.ErrNotFound
}

func (f *assetsByID) GetAssetSize(_ context.Context, _, _, assetID string) (int64, error) {
	if a := f.byID[assetID]; a != nil {
		return int64(len(a.Bytes)), nil
	}
	return 0, domain.ErrNotFound
}

// TestMeta_DispatchVideoThumbnailAssetReachesTheCreative: with both flags on, a video variant's
// imageAssetId is resolved to its stored image, uploaded to /adimages, and sent as the video's
// thumbnail (#1031, PR #1042 review).
func TestMeta_DispatchVideoThumbnailAssetReachesTheCreative(t *testing.T) {
	t.Setenv(constants.EnvMetaVideoEnabled, "true")
	t.Setenv(constants.EnvMetaVideoThumbnailEnabled, "true")
	const thumbnailID = "6f1c2d3e-4a5b-4c7d-8e9f-0a1b2c3d4e5e"
	thumbnail := []byte("\x89PNG-FAKETHUMB")
	var (
		mu              sync.Mutex
		image, creative string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		b, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Get("fields") == "status":
			_, _ = io.WriteString(w, `{"status":{"video_status":"ready"}}`)
		case r.Method == http.MethodGet && !strings.HasSuffix(r.URL.Path, "/thumbnails"):
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
		case strings.HasSuffix(r.URL.Path, "/advideos"):
			_, _ = io.WriteString(w, `{"id":"9100000000001"}`)
		case strings.HasSuffix(r.URL.Path, "/adimages"):
			image = string(b)
			_, _ = io.WriteString(w, `{"images":{"creative.png":{"hash":"HASH_OK"}}}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns"):
			_, _ = io.WriteString(w, `{"id":"120100000000123"}`)
		case strings.HasSuffix(r.URL.Path, "/adsets"):
			_, _ = io.WriteString(w, `{"id":"120200000000456"}`)
		case strings.HasSuffix(r.URL.Path, "/adcreatives"):
			creative = string(b)
			_, _ = io.WriteString(w, `{"id":"creative_1"}`)
		case strings.HasSuffix(r.URL.Path, "/ads"):
			_, _ = io.WriteString(w, `{"id":"ad_1"}`)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{},
		meta.WithBaseURL(srv.URL), meta.WithClock(func() time.Time { return time.Date(2098, 1, 1, 0, 0, 0, 0, time.UTC) }),
		meta.WithVideoPolling(time.Millisecond, 5*time.Millisecond))
	d.SetCreativeAssetRepo(&assetsByID{byID: map[string]*model.CreativeAsset{
		metaVideoAssetID: {ID: metaVideoAssetID, Bytes: []byte("\x00\x00\x00\x18ftypisom-FAKEVIDEO"), MimeType: model.MimeTypeMP4},
		thumbnailID:      {ID: thumbnailID, Bytes: thumbnail, MimeType: model.MimeTypePNG},
	}})
	camp, err := d.Dispatch(context.Background(), testBrief(), model.ProviderMetaAds,
		metaConfigWithVariant(`"videoAssetId":"`+metaVideoAssetID+`","imageAssetId":"`+thumbnailID+`"`))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if camp.Status != campaignStatusCreated {
		t.Fatalf("status = %q, want %q; result %s", camp.Status, campaignStatusCreated, camp.Result)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(image, string(thumbnail)) {
		t.Fatal("the /adimages upload does not carry the stored thumbnail's bytes")
	}
	if !strings.Contains(creative, `"video_id":"9100000000001"`) || !strings.Contains(creative, `"image_hash":"HASH_OK"`) || strings.Contains(creative, "image_url") {
		t.Fatalf("creative body = %s; want video_data with the uploaded thumbnail's hash", creative)
	}
}

// TestCheckMetaSlotMime: an image slot takes only PNG or JPEG — a video or a PDF (#665) is refused
// — and a video slot only an MP4.
func TestCheckMetaSlotMime(t *testing.T) {
	for _, tc := range []struct {
		mime  string
		video bool
		want  string // "" accepted
	}{
		{model.MimeTypePNG, false, ""},
		{model.MimeTypeJPEG, false, ""},
		{model.MimeTypeMP4, false, "which is a video, not an image"},
		{model.MimeTypePDF, false, "which is a PDF document, not an image"},
		{model.MimeTypeMP4, true, ""},
		{model.MimeTypePDF, true, "it is not an MP4 video"},
		{model.MimeTypePNG, true, "it is not an MP4 video"},
	} {
		err := checkMetaSlotMime("variant", 0, "a1", tc.mime, tc.video)
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s video=%v refused: %v", tc.mime, tc.video, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s video=%v: err = %v, want %q", tc.mime, tc.video, err, tc.want)
		}
	}
}
