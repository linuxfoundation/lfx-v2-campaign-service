// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

func runMetaDraft(t *testing.T, conn *model.Connection, brief *model.CampaignBrief, asset *model.CreativeAsset, mut func(*model.MetaAdDraft)) (*model.MetaAdPreview, bool, []string, error) {
	t.Helper()
	api := &metaAddAPI{answers: map[string]metaAddAnswer{
		"GET /act_777/generatepreviews": {body: adPreviewRoutes(adStatePaused)["GET /901/previews"].body},
	}}
	d := NewMetaDispatcher(fakeConnReader{conn: conn}, identityEncryptor{}, meta.WithBaseURL(api.start(t)))
	d.SetCreativeAssetRepo(&fakeCreativeAssets{asset: asset})
	draft := model.MetaAdDraft{PrimaryText: "Join us", Headline: "KubeCon", Format: model.MetaAdPreviewInstagramFeed}
	if mut != nil {
		mut(&draft)
	}
	got, called, err := d.PreviewMetaAdDraft(context.Background(), "cncf", model.ProviderMetaAds, brief, draft)
	return got, called, api.requests(), err
}

func withDraftImage(d *model.MetaAdDraft) { d.ImageAssetID = metaVideoAssetID }

// Only the image upload is a write: no creative and no ad is sent.
func TestMeta_PreviewMetaAdDraft_UploadsTheImageThenReadsThePreview(t *testing.T) {
	got, called, reqs, err := runMetaDraft(t, activeMetaConn(goodMetaCreds), metaAddBrief(), metaAddImage, withDraftImage)
	if err != nil || !called || got.URL != adPreviewURL || got.Format != "instagram_feed" || got.ReadAt.IsZero() {
		t.Fatalf("got %+v, called %t, %v", got, called, err)
	}
	if want := "POST /act_777/adimages,GET /act_777/generatepreviews"; strings.Join(reqs, ",") != want {
		t.Fatalf("requests = %v, want %s", reqs, want)
	}
}

// The create's checks name metaConfig fields and numbered variants, which this request does not have.
func TestMeta_PreviewMetaAdDraft_RefusalsNameTheRequestsFields(t *testing.T) {
	t.Setenv(constants.EnvMetaCallToActionEnabled, "true")
	for want, mut := range map[string]func(*model.MetaAdDraft){
		"call_to_action": func(d *model.MetaAdDraft) { d.CallToAction = "NOPE" },
		"the new ad":     func(d *model.MetaAdDraft) { d.PrimaryText = " " },
	} {
		_, _, _, err := runMetaDraft(t, activeMetaConn(goodMetaCreds), metaAddBrief(), metaAddImage, mut)
		msg, ok := domain.AsPreflightRefusal(err)
		if !ok || !strings.Contains(msg, want) || strings.Contains(msg, "metaConfig") || strings.Contains(msg, "variant") {
			t.Errorf("refusal = %q, want one naming %q", msg, want)
		}
	}
}

func TestMeta_PreviewMetaAdDraft_RefusalsSendNothing(t *testing.T) {
	noPage := activeMetaConn(goodMetaCreds)
	noPage.ProviderConfig = map[string]string{"page_id": "x"}
	noName := metaAddBrief()
	noName.EventDetails = json.RawMessage(`{"registrationUrl":"https://events.example.org/register"}`)
	video := &model.CreativeAsset{ID: metaVideoAssetID, Bytes: []byte("MP4"), MimeType: "video/mp4"}
	for name, tc := range map[string]struct {
		conn   *model.Connection
		brief  *model.CampaignBrief
		asset  *model.CreativeAsset
		mut    func(*model.MetaAdDraft)
		refuse bool
		want   error
	}{
		"button while off": {mut: func(d *model.MetaAdDraft) { d.CallToAction = "SIGN_UP" }, refuse: true},
		"long headline":    {mut: func(d *model.MetaAdDraft) { d.Headline = strings.Repeat("a", 41) }, refuse: true},
		"brief, no name":   {brief: noName, refuse: true},
		"a video":          {asset: video, mut: withDraftImage, refuse: true},
		"format":           {mut: func(d *model.MetaAdDraft) { d.Format = "x" }, want: domain.ErrMetaAdPreviewFormatInvalid},
		"no page":          {conn: noPage, want: domain.ErrConnectionNotUsable},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(constants.EnvMetaCallToActionEnabled, "")
			if tc.conn == nil {
				tc.conn = activeMetaConn(goodMetaCreds)
			}
			if tc.brief == nil {
				tc.brief = metaAddBrief()
			}
			if tc.asset == nil {
				tc.asset = metaAddImage
			}
			got, called, reqs, err := runMetaDraft(t, tc.conn, tc.brief, tc.asset, tc.mut)
			_, refused := domain.AsPreflightRefusal(err)
			if got != nil || called || err == nil || len(reqs) != 0 || refused != tc.refuse || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("got %+v, called %t, %d requests, %v", got, called, len(reqs), err)
			}
		})
	}
}
