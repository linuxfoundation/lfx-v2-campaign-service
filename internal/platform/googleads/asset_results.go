// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// ---------------------------------------------------------------------------
// Results per asset (#1034, C22, gap G23): ONE campaign's delivery per asset (each headline,
// description, image, logo and video), so an operator can replace the weak ones without opening
// Google Ads. Ad Strength, per ad and per asset group, is GetAdStrength's and is not repeated.
//
// Search (responsive search ads) and Demand Gen are read from ad_group_ad_asset_view (v26: one row
// per ad and asset slot, with Google's performance label, the pin and whether the asset is
// enabled). Google documents that the view does not support responsive display ads, so a Display
// campaign is refused rather than answered with an empty list. Performance Max is read from
// asset_group_asset (v26: metrics selectable, a status, and no performance label, ad or ad group):
// those fields are named in MissingFields rather than reported as zero or false.
//
// Strictly read-only: two GAQL searches, nothing mutated and nothing persisted.
// ---------------------------------------------------------------------------

// ErrAssetResultsCampaignType reports that Google holds the campaign as a type this read does not
// serve. Refused, never answered with an empty list.
var ErrAssetResultsCampaignType = errors.New("results per asset apply to Search, Demand Gen and Performance Max campaigns only")

// ErrAssetResultsDisplay reports a Display campaign: its responsive display ads are not reported
// per asset by ad_group_ad_asset_view (v26 reference: "It does not support Responsive Display Ads").
var ErrAssetResultsDisplay = errors.New("results per asset are not reported by Google for responsive display ads")

// maxAssetResultRows caps the read, with one probe row more, as GetPlacements does.
const maxAssetResultRows = 200

// The Google views a results-per-asset readback is read from (AssetResults.Source).
const (
	AssetResultSourceAdView    = "ad_group_ad_asset_view"
	AssetResultSourceGroupView = "asset_group_asset"
)

// The row fields each view does not report at v26, in wire names.
var (
	adAssetViewMissingFields    = []string{"asset_group_id", "status"}
	groupAssetViewMissingFields = []string{"ad_group_id", "ad_id", "performance_label", "pinned_field", "enabled"}
)

// AssetResultRow is one asset's delivery in one slot over the window: in one ad on
// ad_group_ad_asset_view, in one asset group on asset_group_asset. Fields the view does not
// report are "" (strings) or nil (Enabled).
type AssetResultRow struct {
	AssetID          string
	AssetType        string
	FieldType        string
	Text             string
	Name             string
	ImageURL         string
	YouTubeVideoID   string
	AdGroupID        string
	AdID             string
	AssetGroupID     string
	PerformanceLabel string
	PinnedField      string
	Enabled          *bool
	Status           string
	Impressions      int64
	Clicks           int64
	CostMicros       int64
	Conversions      float64
}

// AssetResults is the whole readback for one campaign. CampaignType is Google's
// advertising_channel_type. Currency is customer.currency_code, "" when Google did not name one
// consistently. Source names the view read and MissingFields the row fields it does not report
// (never nil). Truncated reports that the campaign had more rows than Rows carries.
type AssetResults struct {
	CampaignID    string
	CampaignType  string
	Window        model.MonitorWindow
	Currency      string
	Source        string
	MissingFields []string
	Rows          []AssetResultRow
	Truncated     bool
}

// gaqlAssetResultRow is one googleAds:search row of either asset query.
type gaqlAssetResultRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	AdGroup struct {
		ID string `json:"id"`
	} `json:"adGroup"`
	AdGroupAd struct {
		Ad struct {
			ID string `json:"id"`
		} `json:"ad"`
	} `json:"adGroupAd"`
	AssetGroup struct {
		ID string `json:"id"`
	} `json:"assetGroup"`
	Customer struct {
		CurrencyCode json.RawMessage `json:"currencyCode"`
	} `json:"customer"`
	Asset struct {
		ID        string `json:"id"`
		Type      string `json:"type"`
		Name      string `json:"name"`
		TextAsset struct {
			Text string `json:"text"`
		} `json:"textAsset"`
		ImageAsset struct {
			FullSize struct {
				URL string `json:"url"`
			} `json:"fullSize"`
		} `json:"imageAsset"`
		YoutubeVideoAsset struct {
			YoutubeVideoID string `json:"youtubeVideoId"`
		} `json:"youtubeVideoAsset"`
	} `json:"asset"`
	AdGroupAdAssetView struct {
		FieldType        string `json:"fieldType"`
		PerformanceLabel string `json:"performanceLabel"`
		PinnedField      string `json:"pinnedField"`
		// Absent is false: proto3 JSON omits a bool's zero value.
		Enabled bool `json:"enabled"`
	} `json:"adGroupAdAssetView"`
	AssetGroupAsset struct {
		FieldType string `json:"fieldType"`
		Status    string `json:"status"`
	} `json:"assetGroupAsset"`
	Metrics gaqlMetricRowMetrics `json:"metrics"`
}

// assetContentFields are the asset attributes both queries select.
const assetContentFields = "asset.id, asset.type, asset.name, asset.text_asset.text, " +
	"asset.image_asset.full_size.url, asset.youtube_video_asset.youtube_video_id"

// enumOrUnspecified returns a trimmed enum value, UNSPECIFIED when Google omitted it (proto3 JSON
// omits an enum's zero value).
func enumOrUnspecified(v string) string {
	if v = strings.TrimSpace(v); v != "" {
		return v
	}
	return "UNSPECIFIED"
}

// GetAssetResults reads ONE Search, Demand Gen or Performance Max campaign's results per asset
// over window (the account monitor's trailing-days window, resolved by the caller).
//
// The campaign is checked live first (readLiveCampaign, with its channel type), with
// GetPlacements' contract:
//
//   - a live Search, DG or PMax campaign -> (results, nil)
//   - absent or removed                  -> (nil, nil)   — the caller reports the campaign as gone
//   - Display                            -> (nil, ErrAssetResultsDisplay wrapping ErrAssetResultsCampaignType)
//   - another campaign type              -> (nil, ErrAssetResultsCampaignType)
//   - anything unverifiable              -> (nil, error)
//
// segments.date is filtered by BETWEEN but not selected, so Google aggregates over the window:
// one row per (ad, asset, field type), or per (asset group, asset, field type) on the PMax view.
// Every row must name the requested campaign.
func (c *Client) GetAssetResults(ctx context.Context, campaignID string, window model.MonitorWindow) (*AssetResults, error) {
	const op = "results per asset"
	if err := c.validateAccountIDs(); err != nil {
		return nil, err
	}
	if window.Start.IsZero() || window.End.IsZero() || window.End.Before(window.Start) {
		return nil, fmt.Errorf("google-ads %s: window %s..%s is not a valid date range", op,
			window.Start.Format("2006-01-02"), window.End.Format("2006-01-02"))
	}
	// Validated before interpolation: GAQL has no parameters.
	scope, inScope, err := campaignScopePredicate([]string{campaignID}, "get "+op)
	if err != nil {
		return nil, err
	}
	live, channel, err := c.readLiveCampaign(ctx, scope, inScope, op, true)
	if err != nil || !live {
		return nil, err
	}
	var pmax bool
	switch channel {
	case advertisingChannelSearch, advertisingChannelDemandGen:
	case advertisingChannelPerformanceMax:
		pmax = true
	case advertisingChannelDisplay:
		return nil, fmt.Errorf("google-ads %s: campaign %s is %s: %w", op, campaignID, channel,
			errors.Join(ErrAssetResultsDisplay, ErrAssetResultsCampaignType))
	default:
		return nil, fmt.Errorf("google-ads %s: campaign %s is %s: %w", op, campaignID, channel, ErrAssetResultsCampaignType)
	}

	selectFrom := "SELECT campaign.id, ad_group.id, ad_group_ad.ad.id, customer.currency_code, " + assetContentFields + ", " +
		"ad_group_ad_asset_view.field_type, ad_group_ad_asset_view.performance_label, " +
		"ad_group_ad_asset_view.pinned_field, ad_group_ad_asset_view.enabled, " +
		"metrics.impressions, metrics.clicks, metrics.cost_micros, metrics.conversions FROM ad_group_ad_asset_view "
	// Ties on impressions are broken in the query by the same keys the sort below uses, so which
	// rows survive the LIMIT at the cap does not depend on Google's order either.
	orderBy := "metrics.impressions DESC, ad_group.id, ad_group_ad.ad.id, asset.id, ad_group_ad_asset_view.field_type"
	if pmax {
		selectFrom = "SELECT campaign.id, asset_group.id, customer.currency_code, " + assetContentFields + ", " +
			"asset_group_asset.field_type, asset_group_asset.status, " +
			"metrics.impressions, metrics.clicks, metrics.cost_micros, metrics.conversions FROM asset_group_asset "
		orderBy = "metrics.impressions DESC, asset_group.id, asset.id, asset_group_asset.field_type"
	}
	rows, err := c.gaqlSearch(ctx, fmt.Sprintf(
		"%sWHERE segments.date BETWEEN '%s' AND '%s' AND %s ORDER BY %s LIMIT %d",
		selectFrom, window.Start.Format("2006-01-02"), window.End.Format("2006-01-02"), scope, orderBy, maxAssetResultRows+1))
	if err != nil {
		return nil, fmt.Errorf("google-ads %s: %w", op, err)
	}
	out := &AssetResults{
		CampaignID:    campaignID,
		CampaignType:  channel,
		Window:        window,
		Source:        AssetResultSourceAdView,
		MissingFields: append([]string(nil), adAssetViewMissingFields...),
		Rows:          make([]AssetResultRow, 0, min(len(rows), maxAssetResultRows)),
	}
	if pmax {
		out.Source = AssetResultSourceGroupView
		out.MissingFields = append([]string(nil), groupAssetViewMissingFields...)
	}
	seen := make(map[string]struct{}, len(rows))
	currencyOK := true
	// Every row is decoded and checked, the probe row included; only the append is capped.
	for i, raw := range rows {
		var row gaqlAssetResultRow
		if err := c.decodeGuardedRow(raw, i, op, "asset", &row); err != nil {
			return nil, err
		}
		describe := fmt.Sprintf("get %s: row %d", op, i)
		if err := assertCampaignInScope(row.Campaign.ID, inScope, describe); err != nil {
			return nil, err
		}
		// Ids are published under the design's ^[1-9][0-9]{0,18}$; checked raw, as campaign ids are.
		if canonicalCampaignID(row.Asset.ID) == "" {
			return nil, fmt.Errorf("%s: has no canonical asset id", describe)
		}
		r := AssetResultRow{
			AssetID:        row.Asset.ID,
			AssetType:      enumOrUnspecified(row.Asset.Type),
			Text:           row.Asset.TextAsset.Text,
			Name:           strings.TrimSpace(row.Asset.Name),
			ImageURL:       strings.TrimSpace(row.Asset.ImageAsset.FullSize.URL),
			YouTubeVideoID: strings.TrimSpace(row.Asset.YoutubeVideoAsset.YoutubeVideoID),
		}
		var key string
		if pmax {
			if canonicalCampaignID(row.AssetGroup.ID) == "" {
				return nil, fmt.Errorf("%s: has no canonical asset group id", describe)
			}
			r.AssetGroupID = row.AssetGroup.ID
			r.FieldType = enumOrUnspecified(row.AssetGroupAsset.FieldType)
			r.Status = enumOrUnspecified(row.AssetGroupAsset.Status)
			key = r.AssetGroupID + "\x00" + r.AssetID + "\x00" + r.FieldType
		} else {
			if canonicalCampaignID(row.AdGroup.ID) == "" || canonicalCampaignID(row.AdGroupAd.Ad.ID) == "" {
				return nil, fmt.Errorf("%s: has no canonical ad group or ad id", describe)
			}
			enabled := row.AdGroupAdAssetView.Enabled
			r.AdGroupID, r.AdID, r.Enabled = row.AdGroup.ID, row.AdGroupAd.Ad.ID, &enabled
			r.FieldType = enumOrUnspecified(row.AdGroupAdAssetView.FieldType)
			r.PerformanceLabel = enumOrUnspecified(row.AdGroupAdAssetView.PerformanceLabel)
			// UNSPECIFIED (or omitted) means the asset is not pinned: published as absent.
			if p := strings.TrimSpace(row.AdGroupAdAssetView.PinnedField); p != "UNSPECIFIED" {
				r.PinnedField = p
			}
			key = r.AdGroupID + "\x00" + r.AdID + "\x00" + r.AssetID + "\x00" + r.FieldType
		}
		// Without a date segment there is one row per slot, so a repeat means the rows are not what
		// they seem; summing or dropping it would publish a figure Google did not report.
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("%s: repeats an asset in the same slot; refusing to trust this response", describe)
		}
		seen[key] = struct{}{}
		impressions, clicks, costMicros, conversions, err := parseRowMetrics(row.Metrics, describe)
		if err != nil {
			return nil, err
		}
		if impressions < 0 || clicks < 0 || costMicros < 0 {
			return nil, fmt.Errorf("%s: a negative metric; refusing to trust this response", describe)
		}
		r.Impressions, r.Clicks, r.CostMicros, r.Conversions = impressions, clicks, costMicros, conversions
		code := model.NormalizeCurrencyCode(monitorCurrencyField(row.Customer.CurrencyCode))
		if code == "" || (i > 0 && code != out.Currency) {
			currencyOK = false
		}
		out.Currency = code
		if i >= maxAssetResultRows {
			out.Truncated = true
			continue
		}
		out.Rows = append(out.Rows, r)
	}
	if !currencyOK {
		out.Currency = ""
	}
	// Google orders by impressions; ties are broken here so the published order does not depend
	// on Google's.
	// No status filter on either view: an asset removed partway through the window still had
	// that window's delivery, and a PMax row's status says REMOVED.
	slices.SortStableFunc(out.Rows, func(a, b AssetResultRow) int {
		return cmp.Or(cmp.Compare(b.Impressions, a.Impressions), cmp.Compare(a.AdGroupID+a.AssetGroupID, b.AdGroupID+b.AssetGroupID),
			cmp.Compare(a.AdID, b.AdID), cmp.Compare(a.AssetID, b.AssetID), cmp.Compare(a.FieldType, b.FieldType))
	})
	return out, nil
}
