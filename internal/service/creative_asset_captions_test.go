// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// TestBriefService_UploadCreativeAsset_StoresSRT pins the captions arm (#1068): a valid SRT file
// declared application/x-subrip is stored as that type with no dimensions, and an SRT declared as
// an image, video or PDF, or other bytes declared as SRT, is a 400 that stores nothing.
func TestBriefService_UploadCreativeAsset_StoresSRT(t *testing.T) {
	srt := []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n")
	repo := &fakeCreativeAssetRepo{}
	s := NewBriefService(nil, nil, nil, nil)
	s.SetCreativeAssetRepo(repo)
	out, err := s.UploadCreativeAsset(context.Background(), &briefs.UploadCreativeAssetPayload{
		ProjectID: "cncf", BriefID: "b1", ContentType: model.MimeTypeSRT, Bytes: b64(srt),
	})
	if err != nil {
		t.Fatalf("UploadCreativeAsset: %v", err)
	}
	if repo.stored == nil || repo.stored.MimeType != model.MimeTypeSRT || repo.stored.ByteSize != int64(len(srt)) {
		t.Fatalf("stored = %+v, want application/x-subrip of %d bytes", repo.stored, len(srt))
	}
	if repo.stored.Width != 0 || repo.stored.Height != 0 || out.Width != nil || out.Height != nil {
		t.Errorf("an SRT must carry no dimensions: stored %dx%d", repo.stored.Width, repo.stored.Height)
	}

	for name, p := range map[string]*briefs.UploadCreativeAssetPayload{
		"srt declared as png": {ProjectID: "cncf", BriefID: "b1", ContentType: model.MimeTypePNG, Bytes: b64(srt)},
		"srt declared as mp4": {ProjectID: "cncf", BriefID: "b1", ContentType: model.MimeTypeMP4, Bytes: b64(srt)},
		"srt declared as pdf": {ProjectID: "cncf", BriefID: "b1", ContentType: model.MimeTypePDF, Bytes: b64(srt)},
		"png declared as srt": {ProjectID: "cncf", BriefID: "b1", ContentType: model.MimeTypeSRT, Bytes: b64(pngBytes(t))},
		"pdf declared as srt": {ProjectID: "cncf", BriefID: "b1", ContentType: model.MimeTypeSRT, Bytes: b64(testPDFFile())},
		"webvtt as srt":       {ProjectID: "cncf", BriefID: "b1", ContentType: model.MimeTypeSRT, Bytes: b64([]byte("WEBVTT\n\n00:00.000 --> 00:01.000\nHi\n"))},
	} {
		t.Run(name, func(t *testing.T) {
			repo := &fakeCreativeAssetRepo{}
			s := NewBriefService(nil, nil, nil, nil)
			s.SetCreativeAssetRepo(repo)
			_, err := s.UploadCreativeAsset(context.Background(), p)
			var bad *briefs.BadRequestError
			if !errors.As(err, &bad) {
				t.Fatalf("err = %v, want a 400", err)
			}
			if strings.Contains(bad.Message, "Hello") {
				t.Errorf("the refusal quotes the uploaded bytes: %q", bad.Message)
			}
			if repo.stored != nil {
				t.Error("a refused upload stored an asset")
			}
		})
	}
}
