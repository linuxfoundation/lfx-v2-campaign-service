// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"testing"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/creative"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// The stored role and the classifier's role are the same strings in two packages that may not
// import each other; classifierAssets copies one into the other unchanged, so they must agree.
func TestCreativeAssetRoles_MatchTheClassifier(t *testing.T) {
	if model.CreativeAssetRoleLogo != creative.RoleLogo || model.CreativeAssetRoleImage != creative.RoleImage {
		t.Fatalf("model roles (%q, %q) differ from creative roles (%q, %q)",
			model.CreativeAssetRoleLogo, model.CreativeAssetRoleImage, creative.RoleLogo, creative.RoleImage)
	}
}

// The upload carries the role to the repository and echoes it back; absent stays unset (no
// field), and a value outside the allow-list is a 400 before anything is stored.
func TestUploadCreativeAsset_CarriesRole(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	str := func(s string) *string { return &s }

	for _, tc := range []struct {
		name    string
		role    *string
		want    string
		wantErr bool
	}{
		{name: "logo", role: str("logo"), want: model.CreativeAssetRoleLogo},
		{name: "image", role: str("image"), want: model.CreativeAssetRoleImage},
		{name: "absent is unset", role: nil, want: ""},
		{name: "unknown is refused", role: str("banner"), wantErr: true},
		{name: "empty is refused", role: str(""), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &fakeCreativeAssetRepo{}
			s := NewBriefService(nil, nil, nil, nil)
			s.SetCreativeAssetRepo(repo)

			out, err := s.UploadCreativeAsset(context.Background(), &briefs.UploadCreativeAssetPayload{
				ProjectID: "cncf", BriefID: "b1", ContentType: model.MimeTypePNG, Bytes: b64(buf.Bytes()), Role: tc.role,
			})
			if tc.wantErr {
				var bad *briefs.BadRequestError
				if !errors.As(err, &bad) {
					t.Fatalf("err = %v, want a 400", err)
				}
				if repo.stored != nil {
					t.Error("a refused role must store nothing")
				}
				return
			}
			if err != nil {
				t.Fatalf("UploadCreativeAsset: %v", err)
			}
			if repo.stored.Role != tc.want {
				t.Errorf("stored role = %q, want %q", repo.stored.Role, tc.want)
			}
			switch {
			case tc.want == "" && out.Role != nil:
				t.Errorf("result role = %q, want absent for an unset role", *out.Role)
			case tc.want != "" && (out.Role == nil || *out.Role != tc.want):
				t.Errorf("result role = %v, want %q", out.Role, tc.want)
			}
		})
	}
}

// The stored role reaches the plan: a logo-role square fills only logo slots and an image-role
// square only ad-image ones. An unset square (planned on its own, so nothing outranks it) fills
// ad-image slots by shape but never a logo slot (#772): a photo stored before roles existed must
// not make a logo look covered.
func TestGetAssetPlan_RoleReachesThePlan(t *testing.T) {
	logoSlots := map[string]bool{}
	for _, spec := range slotCatalogs()["google-ads"].Slots {
		logoSlots[spec.Key()] = spec.Logo
	}
	placements := func(plan *briefs.CreativeAssetPlan, id string) (inLogo, inImage bool) {
		for _, a := range plan.Assignments {
			for _, got := range a.AssetIds {
				if got != id {
					continue
				}
				if logoSlots[a.SlotKey] {
					inLogo = true
				} else {
					inImage = true
				}
			}
		}
		return inLogo, inImage
	}

	logo := planAsset("logo", 1200, 1200)
	logo.Role = model.CreativeAssetRoleLogo
	photo := planAsset("photo", 1200, 1200)
	photo.Role = model.CreativeAssetRoleImage
	plan := getPlan(t, planService(logo, photo), "google-ads")
	if inLogo, inImage := placements(plan, "logo"); !inLogo || inImage {
		t.Errorf("logo-role asset: in logo slot=%v, in ad-image slot=%v; want only logo slots", inLogo, inImage)
	}
	if inLogo, inImage := placements(plan, "photo"); inLogo || !inImage {
		t.Errorf("image-role asset: in logo slot=%v, in ad-image slot=%v; want only ad-image slots", inLogo, inImage)
	}

	plain := getPlan(t, planService(planAsset("plain", 1200, 1200)), "google-ads")
	if inLogo, inImage := placements(plain, "plain"); inLogo || !inImage {
		t.Errorf("unset asset: in logo slot=%v, in ad-image slot=%v; want only ad-image slots", inLogo, inImage)
	}
}
