// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

// Search campaign image, business-logo and business-name assets (#477).
//
// The live KubeCon NA 2026 Search campaign carries seven image assets, a business logo and a
// business name, all linked to the CAMPAIGN as campaign assets. An LFX-built Search campaign
// carried none of them. This file adds the three field types, and only the three:
//
//   - AD_IMAGE, in two shapes under the one field type: square (1:1, min 300x300, adImages)
//     and landscape (1.91:1, min 600x314, landscapeAdImages, #538), at most twenty together.
//   - BUSINESS_LOGO, at most one, square, min 128x128.
//   - BUSINESS_NAME, at most one, at most 25 display-width units, sent as a TEXT asset.
//
// The images reuse the machinery every other image-bearing creative here uses: the slot table
// shape, validateImageEntries for the entry strings, fetchSlotImages for the bytes (one bounded
// pass, before the budget mutate), validateImageBytes for decode and geometry, and the stored-
// asset entries the dispatcher resolves. What is new is only the slot table and the request.
//
// # One atomic request
//
// The assets and their campaign links go in ONE googleAds:mutate. Each asset is created under a
// TEMPORARY resource name (a negative id), which the campaignAsset link in the same request
// names; Google substitutes the real id. partialFailure is left off, so the request is atomic:
// either every asset exists with its link, or nothing in it was applied. That is the reason for
// the shape rather than the two calls the extension assets take (assets.go): a definite refusal
// here leaves no unlinked account-level asset behind.
//
// # What was verified, and what was not
//
// The 2026-11-03 validateOnly probes (v23, recorded on #477) accepted: a campaignAsset with
// AD_IMAGE and one with BUSINESS_LOGO, each naming an EXISTING square image asset; and a
// BUSINESS_NAME campaignAsset naming a text asset created by temporary id in the same
// googleAds:mutate. A 2026-11-05 validateOnly probe of standalone image asset creation
// (assets:mutate, #491) found the field every image create was missing: Google refuses an
// image asset with no name (NAME_REQUIRED_FOR_ASSET_TYPE) and accepts the same bytes named,
// so the creates below now carry imageAssetName. A 2026-11-06 validateOnly probe (#514, v23)
// then accepted the exact shape sent below, on a paused LFX Search campaign: ONE
// googleAds:mutate creating two named 1:1 AD_IMAGE image assets, one named 1:1 BUSINESS_LOGO
// image asset and one BUSINESS_NAME text asset, each under a temporary id, followed by the
// four campaignAsset links naming those temporary ids (eight operations). A live create on
// 2026-11-06 (#520) then persisted that request on paused probe campaign 24444541804: GAQL read
// back two AD_IMAGE, one BUSINESS_LOGO and one BUSINESS_NAME campaign_asset rows, all ENABLED
// and naming the assets the response returned. Google answered the BUSINESS_NAME create with
// an EXISTING text asset of the same text, which is the reuse case the result check accepts.
//
// The slot geometry and the counts were then probed at their boundaries (#538, 2026-11-06,
// validateOnly googleAds:mutate on account 8666746580, v23, sending buildSearchAssets' own
// operations under a temporary-id PAUSED campaign). Google enforces them on the campaignAsset
// link's field_type, as mediaUploadError, and the count as resourceCountLimitExceededError
// RESOURCE_LIMIT on the first link over the cap:
//
//   - AD_IMAGE square: 300x300 accepted; 299x299, 300x299 and 299x300 refused
//     DIMENSIONS_NOT_ALLOWED; 303x300 (exactly +1%) accepted, 304x300 refused
//     ASPECT_RATIO_NOT_ALLOWED.
//   - AD_IMAGE landscape: 600x314 and 1200x628 accepted; 599x314 and 600x313 refused
//     IMAGE_CONSTRAINTS_VIOLATED; 1188x628 (-0.96%) and 1209x628 accepted, 1218x628 (+1.5%) and
//     2:1 refused ASPECT_RATIO_NOT_ALLOWED. Until #538 this client refused the landscape shape.
//   - Twenty AD_IMAGE links accepted and the twenty-first refused, whether square, landscape
//     or mixed (19 + 2): ONE cap over both shapes.
//   - BUSINESS_LOGO: one accepted, a second refused RESOURCE_LIMIT; 130x128 and 4:1 refused
//     ASPECT_RATIO_NOT_ALLOWED. Google's API floor is 16x16 (15x15 refused
//     DIMENSIONS_NOT_ALLOWED); this client keeps 128x128, Google's documented business-logo
//     specification, as a deliberate floor above the API's — see searchImageSlots.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
)

const (
	// assetFieldAdImage and assetFieldBusinessLogo are the AssetFieldType values the campaign
	// links carry. BUSINESS_NAME is assetFieldBusinessName, shared with Performance Max.
	assetFieldAdImage      = "AD_IMAGE"
	assetFieldBusinessLogo = "BUSINESS_LOGO"

	// maxSearchAdImages bounds the AD_IMAGE links, square and landscape TOGETHER: Google
	// accepted twenty and refused the twenty-first with RESOURCE_LIMIT whatever the mix of
	// shapes (#538). The live reference campaign carries seven.
	maxSearchAdImages = 20

	// maxSearchBusinessLogos is one: Google refused a second BUSINESS_LOGO link with
	// RESOURCE_LIMIT (#538).
	maxSearchBusinessLogos = 1

	// maxSearchBusinessNameWeight is the business name's limit in display-width units, the
	// same 25 and the same double-width accounting as the Demand Gen and Display business
	// names. Spelled out rather than aliased, for the reason display_creative.go gives.
	maxSearchBusinessNameWeight = 25
)

// SearchCampaignAssets are the campaign-level image, logo and business-name assets a Search
// campaign links (#477). SEARCH ONLY: refused at preflight on every other channel.
//
// Every field is optional and each is independent: a logo without a name, or images alone, is
// accepted. Left empty, nothing is fetched and no request is sent, which is the pre-#477 shape.
type SearchCampaignAssets struct {
	// AdImages are square AD_IMAGE assets: 1:1, at least 300x300. Each entry is an https URL
	// this client fetches or a stored-asset entry the caller resolved (ResolvedImageRefPrefix),
	// exactly as on the other creatives. At most twenty together with LandscapeAdImages.
	AdImages []string
	// LandscapeAdImages are landscape AD_IMAGE assets: 1.91:1, at least 600x314, linked under
	// the same AD_IMAGE field type as AdImages (#538). Entries as AdImages.
	LandscapeAdImages []string
	// BusinessLogoImages is the BUSINESS_LOGO asset: at most one square (1:1) image, at least
	// 128x128. A list so it shares the slot machinery; more than one is refused.
	BusinessLogoImages []string
	// BusinessName is the BUSINESS_NAME text asset, at most 25 display-width units.
	BusinessName string
}

// empty reports whether the caller asked for no Search campaign asset at all.
func (a SearchCampaignAssets) empty() bool {
	return len(a.AdImages) == 0 && len(a.LandscapeAdImages) == 0 &&
		len(a.BusinessLogoImages) == 0 &&
		strings.TrimSpace(a.BusinessName) == ""
}

// searchImageSlots is the Search campaign's image slots, in the order the assets are sent.
// Each label names its channel, as every slot table here does, because the validators and the
// fetcher are shared and a bare "logo image" would not say which creative was wrong.
//
// Every row is Google's own boundary as probed on #538, except the logo's minimum: the API
// accepts a BUSINESS_LOGO down to 16x16, and 128x128 is the business-logo size Google's
// asset specification documents. The floor is kept there on purpose, so a logo too small for
// that specification is sent back to the designer rather than shipped.
var searchImageSlots = []imageSlot{
	{label: "Search ad image", jsonKey: "adImages",
		ratioW: 1, ratioH: 1, minW: 300, minH: 300},
	{label: "Search landscape ad image", jsonKey: "landscapeAdImages",
		ratioW: 191, ratioH: 100, minW: 600, minH: 314},
	{label: "Search business logo", jsonKey: "businessLogoImages",
		ratioW: 1, ratioH: 1, minW: 128, minH: 128, logo: true},
}

// Indices into searchImageSlots, so the rules naming a slot address it by position rather than
// by label.
const (
	searchAdImageSlotIndex          = 0
	searchLandscapeAdImageSlotIndex = 1
	searchBusinessLogoSlotIndex     = 2
)

// searchImageSlotFieldTypes is the campaignAsset field type each slot links under, positionally
// parallel to searchImageSlots.
var searchImageSlotFieldTypes = []string{assetFieldAdImage, assetFieldAdImage, assetFieldBusinessLogo}

// searchAssetPlan is the validated input: the per-slot entries (parallel to searchImageSlots),
// the trimmed business name and the caller's resolved bytes.
type searchAssetPlan struct {
	urls         [][]string
	businessName string
	resolved     map[string][]byte
	present      bool
}

// validateSearchAssets resolves the Search campaign assets WITHOUT sending or fetching anything.
// Called from preflightCampaignKind, so the adoption path refuses exactly what the create path
// refuses. Whether a URL serves a decodable square image is fetchSearchAssetImages' job, which
// still runs before the budget mutate.
func validateSearchAssets(kind string, in CampaignInput) (searchAssetPlan, error) {
	a := in.SearchAssets
	if a.empty() {
		return searchAssetPlan{}, nil
	}
	// Refused as a channel capability: only the Search cascade links these, so accepting them
	// elsewhere would validate and fetch the images and then drop them. Performance Max, Demand
	// Gen and Display carry their own business name and logo on their own creatives.
	if kind != campaignKindSearch {
		return searchAssetPlan{}, fmt.Errorf("google-ads Search campaign assets (ad images, "+
			"business logo, business name) are supported on Search campaigns only, not on %s; "+
			"omit SearchAssets, or use the channel's own creative", kind)
	}
	plan := searchAssetPlan{
		present:  true,
		urls:     make([][]string, len(searchImageSlots)),
		resolved: in.ResolvedImages,
	}
	raw := [][]string{a.AdImages, a.LandscapeAdImages, a.BusinessLogoImages}
	for i, slot := range searchImageSlots {
		entries, err := validateImageEntries(slot, raw[i], in.ResolvedImages)
		if err != nil {
			return searchAssetPlan{}, err
		}
		plan.urls[i] = entries
	}
	if n := plan.adImageCount(); n > maxSearchAdImages {
		return searchAssetPlan{}, fmt.Errorf(
			"google-ads Search campaign accepts at most %d ad images (square and landscape "+
				"together), got %d", maxSearchAdImages, n)
	}
	if n := len(plan.urls[searchBusinessLogoSlotIndex]); n > maxSearchBusinessLogos {
		return searchAssetPlan{}, fmt.Errorf(
			"google-ads Search campaign accepts at most %d business logo, got %d",
			maxSearchBusinessLogos, n)
	}
	name := strings.TrimSpace(a.BusinessName)
	if w := textWeight(name); w > maxSearchBusinessNameWeight {
		return searchAssetPlan{}, fmt.Errorf(
			"google-ads Search business name %q has a display width of %d, exceeding the %d limit",
			capForError(name), w, maxSearchBusinessNameWeight)
	}
	plan.businessName = name
	return plan, nil
}

// adImageCount is the number of AD_IMAGE links the plan asks for, both shapes together.
func (p searchAssetPlan) adImageCount() int {
	return len(p.urls[searchAdImageSlotIndex]) + len(p.urls[searchLandscapeAdImageSlotIndex])
}

// fetchSearchAssetImages downloads and shape-checks every image the plan names, through the
// shared fetcher. A one-line wrapper for the reason fetchDisplayImages is one: the slot table
// is the channel-specific part.
func (c *Client) fetchSearchAssetImages(
	ctx context.Context, plan searchAssetPlan,
) ([]fetchedImage, error) {
	if !plan.present {
		return nil, nil
	}
	return c.fetchSlotImages(ctx, searchImageSlots, plan.urls, plan.resolved)
}

// searchAssetCreate is an Asset create inside googleAds:mutate: a temporary resource name and
// exactly one of an image or a text arm. Kept separate from assets.go's assetCreate (the
// extension oneof) and performanceMaxAssetCreate for the reason demandGenAssetCreate states: a
// struct spanning two uses makes every reader work out which half applies.
type searchAssetCreate struct {
	ResourceName string `json:"resourceName"`
	// Name is set on an image asset, which Google refuses without one (imageAssetName);
	// the business-name text asset sends none.
	Name       string            `json:"name,omitempty"`
	ImageAsset *imageAssetCreate `json:"imageAsset,omitempty"`
	TextAsset  *textAssetCreate  `json:"textAsset,omitempty"`
}

// pendingSearchAsset pairs one asset create with the field type its campaign link carries.
type pendingSearchAsset struct {
	create    searchAssetCreate
	fieldType string
}

// searchTempAssetName is the temporary resource name of the i-th asset in the request: -1, -2,
// and so on. Google treats a negative id as a placeholder scoped to the one request.
func (c *Client) searchTempAssetName(i int) string {
	return "customers/" + c.account.CustomerID + "/assets/-" + strconv.Itoa(i+1)
}

// buildSearchAssets turns the plan and the fetched images into the asset list, in a FIXED
// order: images in slot order (square ad images, landscape ad images, then the logo), then the
// business name. The order is what the positional result check below reads, and a test pins
// it.
func (c *Client) buildSearchAssets(
	plan searchAssetPlan, images []fetchedImage,
) []pendingSearchAsset {
	out := make([]pendingSearchAsset, 0, len(images)+1)
	for _, img := range images {
		// Named from the bytes, never the URL, for the reason buildPerformanceMaxAssets
		// gives; Google refuses an image asset with no name (#491).
		out = append(out, pendingSearchAsset{
			create: searchAssetCreate{
				ResourceName: c.searchTempAssetName(len(out)),
				Name:         imageAssetName(img.data),
				ImageAsset:   &imageAssetCreate{Data: base64Image(img.data)},
			},
			fieldType: searchImageSlotFieldTypes[img.slot],
		})
	}
	if plan.businessName != "" {
		out = append(out, pendingSearchAsset{
			create: searchAssetCreate{
				ResourceName: c.searchTempAssetName(len(out)),
				TextAsset:    &textAssetCreate{Text: plan.businessName},
			},
			fieldType: assetFieldBusinessName,
		})
	}
	return out
}

// createSearchCampaignAssets creates the Search campaign's image, logo and business-name assets
// and links each to the campaign, in ONE atomic googleAds:mutate — see the file comment.
//
// It returns the created asset ids. Outcomes, by the partial-result contract every step past the
// campaign create follows:
//
//   - a definite refusal: nothing in the request was applied, so no id is returned;
//   - an ambiguous failure (5xx, 429, transport): UNCONFIRMED, and no id is known — the assets
//     were named only by temporary ids;
//   - a 2xx that does not describe every asset and every link as the operation at its index
//     asked: UNCONFIRMED, with every well-formed same-account asset id the response did carry,
//     because the request answered 2xx and so its assets exist.
func (c *Client) createSearchCampaignAssets(
	ctx context.Context, campaignResource, campaignID string,
	plan searchAssetPlan, images []fetchedImage,
) ([]string, error) {
	pending := c.buildSearchAssets(plan, images)
	if len(pending) == 0 {
		return nil, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("google-ads Search campaign assets aborted before any request "+
			"(context already done; campaign %s has none of them): %w", campaignID, ctxErr)
	}

	ops := make([]googleAdsMutateOperation, 0, 2*len(pending))
	for i := range pending {
		ops = append(ops, googleAdsMutateOperation{
			AssetOperation: &mutateOperation{Create: pending[i].create},
		})
	}
	for i := range pending {
		ops = append(ops, googleAdsMutateOperation{
			CampaignAssetOperation: &mutateOperation{Create: campaignAssetCreate{
				Campaign:  campaignResource,
				Asset:     pending[i].create.ResourceName,
				FieldType: pending[i].fieldType,
			}},
		})
	}
	resp, err := c.doRequest(ctx, http.MethodPost, c.customerPath("googleAds:mutate"),
		googleAdsMutateRequest{MutateOperations: ops}, false)
	if err != nil {
		if createOutcomeAmbiguous(err) {
			return nil, fmt.Errorf("google-ads Search campaign assets UNCONFIRMED (campaign %s; "+
				"%d asset(s) and their links may exist — verify in Google Ads before retrying): %w",
				campaignID, len(pending), err)
		}
		return nil, fmt.Errorf("google-ads Search campaign asset creation failed (campaign %s "+
			"created; the %d asset(s) and their links are one atomic request, so none of them "+
			"exists): %w", campaignID, len(pending), err)
	}

	var results googleAdsMutateResponse
	if uErr := json.Unmarshal(resp, &results); uErr != nil {
		return nil, fmt.Errorf("google-ads Search campaign assets UNCONFIRMED (campaign %s; 2xx "+
			"with a malformed mutate response — the %d asset(s) and their links may exist — "+
			"verify in Google Ads before retrying)", campaignID, len(pending))
	}
	ids := c.searchAssetResultIDs(results, len(pending))
	if len(results.MutateOperationResponses) != len(ops) {
		return ids, fmt.Errorf("google-ads Search campaign assets UNCONFIRMED (campaign %s; 2xx "+
			"returned %d result(s) for %d operation(s) — verify in Google Ads before retrying)",
			campaignID, len(results.MutateOperationResponses), len(ops))
	}
	assetIDs := make([]string, 0, len(pending))
	seen := newResultIDSet(len(pending))
	for i := range pending {
		r := results.MutateOperationResponses[i].AssetResult
		id := ""
		if r != nil {
			id = c.assetID(r.ResourceName)
		}
		if id == "" {
			return ids, fmt.Errorf("google-ads Search campaign assets UNCONFIRMED (campaign %s; "+
				"result %d is not an asset of this account — verify in Google Ads before "+
				"retrying)", campaignID, i)
		}
		// A repeat of the SAME content is Google returning the existing asset (result_ids.go),
		// and its link at this index names it under this index's field type. Any other repeat
		// leaves an operation unaccounted for.
		if _, dup := seen.reuse(id, i, func(j int) bool {
			return sameSearchAsset(pending[j].create, pending[i].create)
		}); dup != "" {
			return ids, fmt.Errorf("google-ads Search campaign assets UNCONFIRMED (campaign %s; "+
				"%s — verify in Google Ads before retrying)", campaignID, dup)
		}
		// Positional, repeats included: link i is checked against the asset at index i.
		assetIDs = append(assetIDs, id)
	}
	// Each link result must name exactly the link its operation asked for: this campaign, the
	// asset created at the same index, and the field type. A 2xx naming anything else is not
	// proof that link exists.
	for i := range pending {
		r := results.MutateOperationResponses[len(pending)+i].CampaignAssetResult
		if r == nil {
			return uniqueIDs(assetIDs), fmt.Errorf("google-ads Search campaign asset linking "+
				"UNCONFIRMED (campaign %s; result %d carries no campaign asset — verify in "+
				"Google Ads before retrying)", campaignID, len(pending)+i)
		}
		gotCampaign, gotAsset, gotField := c.campaignAssetID(r.ResourceName)
		if gotCampaign != campaignID || gotAsset != assetIDs[i] ||
			!strings.EqualFold(gotField, pending[i].fieldType) {
			return uniqueIDs(assetIDs), fmt.Errorf("google-ads Search campaign asset linking "+
				"UNCONFIRMED (campaign %s; campaignAsset resource name %q at index %d is not "+
				"the %s link of asset %s — verify in Google Ads before retrying)",
				campaignID, r.ResourceName, i, pending[i].fieldType, assetIDs[i])
		}
	}
	// Reported once each, as every creative-asset path reports its ids (uniqueIDs).
	return uniqueIDs(assetIDs), nil
}

// searchAssetResultIDs is every well-formed same-account asset id among the first n results,
// for the UNCONFIRMED arms whose response nonetheless parsed. A wrong-account or malformed name
// is skipped, never recorded.
func (c *Client) searchAssetResultIDs(results googleAdsMutateResponse, n int) []string {
	var out []string
	for i, r := range results.MutateOperationResponses {
		if i >= n {
			break
		}
		if r.AssetResult == nil {
			continue
		}
		if id := c.assetID(r.AssetResult.ResourceName); id != "" {
			out = append(out, id)
		}
	}
	return uniqueIDs(out)
}

// sameSearchAsset reports whether two asset creates carry the same content: the same image
// bytes or the same text. The temporary resource names always differ, so they are not compared.
func sameSearchAsset(a, b searchAssetCreate) bool {
	a.ResourceName, b.ResourceName = "", ""
	return reflect.DeepEqual(a, b)
}

// searchAssetStep summarises the linked assets for the step list, naming only what was asked.
func searchAssetStep(plan searchAssetPlan) string {
	parts := make([]string, 0, 3)
	if n := plan.adImageCount(); n > 0 {
		parts = append(parts, fmt.Sprintf("%d ad image(s)", n))
	}
	if len(plan.urls[searchBusinessLogoSlotIndex]) > 0 {
		parts = append(parts, "a business logo")
	}
	if plan.businessName != "" {
		parts = append(parts, "a business name")
	}
	return strings.Join(parts, ", ")
}
