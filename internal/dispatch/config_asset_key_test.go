// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
)

// snapshotAssetIDKey is postgres.snapshotAssetIDKey, repeated here because it is a CONTRACT
// between two packages that cannot import one another's unexported names, not a shared helper.
// See the test below for what keeps the two copies honest.
const snapshotAssetIDKey = "imageassetid"

// snapshotVideoAssetIDKey is postgres.snapshotVideoAssetIDKey (#586), repeated for the same
// reason: a LinkedIn video variant, a Reddit video post (#549) and a Meta video variant (#550) name
// their stored MP4 under it.
// snapshotThumbnailAssetIDKey is postgres's third key: a Reddit video post's stored thumbnail.
// snapshotDocumentAssetIDKey is postgres's fourth key: a LinkedIn document ad's PDF (#665).
const (
	snapshotVideoAssetIDKey     = "videoassetid"
	snapshotThumbnailAssetIDKey = "thumbnailassetid"
	snapshotDocumentAssetIDKey  = "documentassetid"
	// snapshotCaptionsAssetIDKey is postgres's fifth key: a LinkedIn video variant's SRT (#1068).
	snapshotCaptionsAssetIDKey = "captionsassetid"
	// snapshotStoryImageAssetIDKey is postgres's sixth key: a Meta variant's Stories image (#1167).
	snapshotStoryImageAssetIDKey = "storyimageassetid"
)

// TestPlatformConfigsNameTheirAssetUnderOneKey pins the assumption the campaign repo's
// dangling-reference check is built on: every platform config that can reference a stored
// creative asset marshals that reference under a key equal, ignoring case, to `imageAssetId`.
//
// WHY A TEST AND NOT A COMMENT. ReplaceCampaign refuses a config_snapshot that newly names an
// asset which no longer exists (postgres.checkNewSnapshotAssetRefs), and it finds those
// references BY KEY. A platform whose config spelled the key differently would not be refused —
// it would be skipped, silently, and the guard would read as passing. That is the failure mode
// this file exists to make loud, and the moment it can appear is when a SIXTH platform is added
// to this package, which is why the test lives here rather than beside the extractor. Google is
// that sixth platform (LFXV2-2665), and it is the one the test was written for: its slot entries
// have to be OBJECTS carrying the key precisely because a flat list of ids would be skipped.
//
// The key is matched case-insensitively on purpose and both live spellings are represented
// below: the three configs in this package tag the field `json:"imageAssetId"`, while
// meta.AdVariant and linkedin.CreativeVariant carry no tag at all and so marshal as PascalCase
// `ImageAssetID`. encoding/json binds all of these on the way back in, so all of them are real
// references.
func TestPlatformConfigsNameTheirAssetUnderOneKey(t *testing.T) {
	const assetID = "11111111-1111-4111-8111-111111111111"
	for name, config := range map[string]any{
		"reddit":  redditConfig{ImageAssetID: assetID},
		"twitter": twitterConfig{ImageAssetID: assetID},
		"x-video": twitterConfig{VideoAssetID: assetID}, // #564 gap 7: the second key
		// The LinkedIn video variant (#586) names its asset under the same second key.
		"linkedin-video": linkedinConfig{Variants: []linkedin.CreativeVariant{{VideoAssetID: assetID}}},
		// A Reddit video post (#549) names its video and its thumbnail under the second and third keys.
		"reddit-video":     redditConfig{VideoAssetID: assetID},
		"reddit-thumbnail": redditConfig{ThumbnailAssetID: assetID},
		// A Reddit carousel card (#661) names its image under the first key.
		"reddit-carousel": redditConfig{CarouselCards: []redditCarouselCard{{ImageAssetID: assetID}}},
		"microsoft":       microsoftConfig{ImageAssetID: assetID},
		"meta":            metaConfig{Variants: []meta.AdVariant{{ImageAssetID: assetID}}},
		// A Meta dynamic creative's image (#1154) names its asset under the first key.
		"meta-dynamic": metaConfig{DynamicCreative: &meta.DynamicCreative{Images: []meta.DynamicImage{{ImageAssetID: assetID}}}},
		// The Meta video variant (#550) names its asset under the second key.
		"meta-video": metaConfig{Variants: []meta.AdVariant{{VideoAssetID: assetID}}},
		// A Meta variant's Stories image (#1167) is named under the sixth key.
		"meta-story": metaConfig{Variants: []meta.AdVariant{{StoryImageAssetID: assetID}}},
		"linkedin":   linkedinConfig{Variants: []linkedin.CreativeVariant{{ImageAssetID: assetID}}},
		// A LinkedIn carousel card (#665) names its image under the first key.
		"linkedin-carousel": linkedinConfig{CarouselCards: []linkedin.CarouselCard{{ImageAssetID: assetID}}},
		// A LinkedIn document ad (#665) names its PDF under the fourth key.
		"linkedin-document": linkedinConfig{DocumentAssetID: assetID},
		// A LinkedIn video variant's captions (#1068) are named under the fifth key.
		"linkedin-captions": linkedinConfig{Variants: []linkedin.CreativeVariant{{CaptionsAssetID: assetID}}},
		// EVERY Google slot, not one of them: they are separate fields on several structs,
		// and one more slot declared as a bare []string would carry no key on its elements
		// at all.
		// Built through googleAdsCreativeSlots so a slot added later is covered by construction
		// rather than by someone remembering to extend this literal.
		"google": googleAdsConfigWithAssetInEverySlot(assetID),
	} {
		raw, err := json.Marshal(config)
		if err != nil {
			t.Fatalf("%s: marshal: %v", name, err)
		}
		var decoded any
		if uerr := json.Unmarshal(raw, &decoded); uerr != nil {
			t.Fatalf("%s: unmarshal: %v", name, uerr)
		}
		keys := keysNaming(decoded, assetID)
		if len(keys) == 0 {
			t.Errorf("%s: marshalled config carries %s under no key at all:\n%s", name, assetID, raw)
			continue
		}
		for _, k := range keys {
			if !strings.EqualFold(k, snapshotAssetIDKey) && !strings.EqualFold(k, snapshotVideoAssetIDKey) &&
				!strings.EqualFold(k, snapshotThumbnailAssetIDKey) && !strings.EqualFold(k, snapshotDocumentAssetIDKey) &&
				!strings.EqualFold(k, snapshotCaptionsAssetIDKey) && !strings.EqualFold(k, snapshotStoryImageAssetIDKey) {
				t.Errorf("%s: asset id is marshalled under %q, which postgres.snapshotAssetIDs will not extract; "+
					"either tag the field `json:\"imageAssetId\"` or widen snapshotAssetIDKey", name, k)
			}
		}
	}
}

// The loop above only proves that the keys it FOUND are the right key; it passes when a slot
// contributes no key at all, as long as one other slot does. For Google that is the whole risk —
// every slot the fixture enumerates, one of which could be declared as a bare []string and
// silently contribute nothing — so count them: one key per enumerated slot, no more and no fewer.
func TestGoogleAdsConfigNamesItsAssetInEverySlot(t *testing.T) {
	const assetID = "11111111-1111-4111-8111-111111111111"
	cfg := googleAdsConfigWithAssetInEverySlot(assetID)
	want := len(googleAdsCreativeSlots(&cfg))
	if want == 0 {
		t.Fatal("googleAdsCreativeSlots enumerated no slots; the fixture is not exercising anything")
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded any
	if uerr := json.Unmarshal(raw, &decoded); uerr != nil {
		t.Fatalf("unmarshal: %v", uerr)
	}
	if got := len(keysNaming(decoded, assetID)); got != want {
		t.Errorf("the marshalled config names the asset %d times, want once per slot (%d):\n%s", got, want, raw)
	}
}

// googleAdsConfigWithAssetInEverySlot returns a config naming assetID once in each of the image
// slots googleAdsCreativeSlots enumerates, with every creative present — the three channels,
// the Demand Gen video ad, one Demand Gen ad group carrying both creative kinds (#460), an
// ad list carrying both, on the campaign and on the group (#474), and one Display ad group
// (#475), and the Search campaign assets (#477) — so the enumeration returns all of them.
func googleAdsConfigWithAssetInEverySlot(assetID string) googleAdsConfig {
	cfg := googleAdsConfig{
		DemandGenCreative:      &googleAdsDemandGenCreativeConfig{},
		PerformanceMaxCreative: &googleAdsPerformanceMaxCreativeConfig{},
		DisplayCreative:        &googleAdsDisplayCreativeConfig{},
		DemandGenVideoCreative: &googleAdsDemandGenVideoCreativeConfig{},
		DemandGenAdGroups: []googleAdsDemandGenAdGroupConfig{{
			Creative:      &googleAdsDemandGenCreativeConfig{},
			VideoCreative: &googleAdsDemandGenVideoCreativeConfig{},
			Ads: []googleAdsDemandGenAdConfig{{
				Creative:      &googleAdsDemandGenCreativeConfig{},
				VideoCreative: &googleAdsDemandGenVideoCreativeConfig{},
			}},
		}},
		DemandGenAds: []googleAdsDemandGenAdConfig{{
			Creative:      &googleAdsDemandGenCreativeConfig{},
			VideoCreative: &googleAdsDemandGenVideoCreativeConfig{},
		}},
		DisplayAdGroups: []googleAdsDisplayAdGroupConfig{
			{Creative: &googleAdsDisplayCreativeConfig{}},
		},
		SearchAssets: &googleAdsSearchAssetsConfig{},
	}
	for _, slot := range googleAdsCreativeSlots(&cfg) {
		*slot.refs = googleAdsImageRefs{{ImageAssetID: assetID}}
	}
	return cfg
}

// keysNaming returns every object key anywhere in v whose value is exactly want.
func keysNaming(v any, want string) []string {
	var out []string
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if s, ok := val.(string); ok {
				if s == want {
					out = append(out, k)
				}
				continue
			}
			out = append(out, keysNaming(val, want)...)
		}
	case []any:
		for _, val := range t {
			out = append(out, keysNaming(val, want)...)
		}
	}
	return out
}
