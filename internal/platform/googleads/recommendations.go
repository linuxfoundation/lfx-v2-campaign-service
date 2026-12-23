// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// ---------------------------------------------------------------------------
// Recommendations (#1098, C30 part 1, gap G35): Google's recommendations for ONE campaign and the
// campaign's optimization score, so an operator sees what Google suggests without opening Google
// Ads.
//
// Two GAQL searches, both read-only: the campaign row (ENABLED or PAUSED, with its channel type,
// campaign.optimization_score, campaign.optimization_score_weight and customer.currency_code),
// then the recommendation resource filtered on recommendation.campaign. Nothing is mutated and
// nothing is persisted. Applying or dismissing one is part 2, behind its own flag.
//
// Every field Google leaves out stays absent: the optimization score is not computed for every
// campaign, and a recommendation's impact metrics are proto3 `optional`, so an absent metric is
// "not estimated", never zero.
// ---------------------------------------------------------------------------

// maxRecommendationRows caps the read. One row more is asked for as the truncation probe, as
// GetPlacements does; Truncated says when the campaign had more.
const maxRecommendationRows = 100

// maxRecommendationResourceNameLen bounds the opaque recommendation id segment. Google's ids are
// far shorter; the bound keeps a corrupt row from being echoed to an operator.
const maxRecommendationResourceNameLen = 512

// maxRecommendationTypeLen bounds the RecommendationType echoed to an operator; Google's enum
// names are far shorter.
const maxRecommendationTypeLen = 128

// ErrRecommendationResourceName reports a recommendation resource name that is not
// customers/{this customer}/recommendations/{id}.
var ErrRecommendationResourceName = errors.New("not a recommendation resource name of this customer")

// RecommendationMetrics is one side of a recommendation's impact estimate
// (RecommendationMetrics at v26). A nil field is one Google did not estimate.
type RecommendationMetrics struct {
	Impressions      *float64
	Clicks           *float64
	CostMicros       *int64
	Conversions      *float64
	ConversionsValue *float64
}

// RecommendationImpact is Google's estimate of the campaign's weekly metrics without (Base) and
// with (Potential) the recommendation applied. Either side is nil when Google gave none.
type RecommendationImpact struct {
	Base      *RecommendationMetrics
	Potential *RecommendationMetrics
}

// RecommendationRow is one recommendation. Type is Google's RecommendationType as sent (an open
// set). Impact is nil when Google returned no estimate.
type RecommendationRow struct {
	ResourceName string
	Type         string
	Dismissed    bool
	Impact       *RecommendationImpact
}

// Recommendations is the whole readback for one campaign. OptimizationScore (0..1) and
// OptimizationScoreWeight are nil when Google did not compute them. Currency is
// customer.currency_code, the currency of every CostMicros, "" when Google did not name one.
// Truncated reports that the campaign had more recommendations than Rows carries.
type Recommendations struct {
	CampaignID              string
	CampaignType            string
	OptimizationScore       *float64
	OptimizationScoreWeight *float64
	Currency                string
	Rows                    []RecommendationRow
	Truncated               bool
}

// gaqlRecommendationCampaignRow is the campaign row of the read.
type gaqlRecommendationCampaignRow struct {
	Campaign struct {
		ID                      string   `json:"id"`
		AdvertisingChannelType  string   `json:"advertisingChannelType"`
		OptimizationScore       *float64 `json:"optimizationScore"`
		OptimizationScoreWeight *float64 `json:"optimizationScoreWeight"`
	} `json:"campaign"`
	Customer struct {
		CurrencyCode json.RawMessage `json:"currencyCode"`
	} `json:"customer"`
}

// gaqlRecommendationMetrics is RecommendationMetrics on the wire: doubles are bare numbers,
// cost_micros (int64) a string.
type gaqlRecommendationMetrics struct {
	Impressions      *float64 `json:"impressions"`
	Clicks           *float64 `json:"clicks"`
	CostMicros       *string  `json:"costMicros"`
	Conversions      *float64 `json:"conversions"`
	ConversionsValue *float64 `json:"conversionsValue"`
}

// gaqlRecommendationRow is one row of the recommendation search.
type gaqlRecommendationRow struct {
	Recommendation struct {
		ResourceName string `json:"resourceName"`
		Type         string `json:"type"`
		Campaign     string `json:"campaign"`
		Dismissed    bool   `json:"dismissed"`
		Impact       *struct {
			BaseMetrics      *gaqlRecommendationMetrics `json:"baseMetrics"`
			PotentialMetrics *gaqlRecommendationMetrics `json:"potentialMetrics"`
		} `json:"impact"`
	} `json:"recommendation"`
}

// ValidateRecommendationResourceName reports whether name is
// customers/{this client's customer}/recommendations/{id}, with an id of printable,
// non-space characters and no slash. Recommendation ids are opaque, so nothing more is assumed.
func (c *Client) ValidateRecommendationResourceName(name string) error {
	prefix := "customers/" + c.account.CustomerID + "/recommendations/"
	id, ok := strings.CutPrefix(name, prefix)
	if !ok || id == "" || len(name) > maxRecommendationResourceNameLen ||
		strings.ContainsFunc(id, func(r rune) bool {
			return r == '/' || r == '\'' || r == '"' || r == '\\' || unicode.IsSpace(r) || !unicode.IsPrint(r)
		}) {
		return fmt.Errorf("%w: %q", ErrRecommendationResourceName, name)
	}
	return nil
}

// GetRecommendations reads ONE campaign's recommendations and optimization score.
//
// The campaign is read first, with readLiveCampaign's contract:
//
//   - a live campaign of any type -> (recommendations, nil)
//   - absent or removed           -> (nil, nil)   — the caller reports the campaign as gone
//   - anything unverifiable       -> (nil, error)
//
// Every recommendation row must name this campaign (recommendation.campaign), because the
// customer is shared across foundations; a foreign row, a repeated resource name, a resource name
// of another customer or an unusable figure fails the whole read.
func (c *Client) GetRecommendations(ctx context.Context, campaignID string) (*Recommendations, error) {
	const op = "recommendations"
	if err := c.validateAccountIDs(); err != nil {
		return nil, err
	}
	// Validated before interpolation: GAQL has no parameters.
	scope, inScope, err := campaignScopePredicate([]string{campaignID}, "get "+op)
	if err != nil {
		return nil, err
	}
	live := "('" + StatusEnabled + "', '" + StatusPaused + "')"
	campRows, err := c.gaqlSearch(ctx, "SELECT campaign.id, campaign.advertising_channel_type, campaign.optimization_score, "+
		"campaign.optimization_score_weight, customer.currency_code FROM campaign WHERE "+scope+" AND campaign.status IN "+live)
	if err != nil {
		return nil, fmt.Errorf("google-ads %s: %w", op, err)
	}
	if len(campRows) == 0 {
		return nil, nil
	}
	if len(campRows) > 1 {
		return nil, fmt.Errorf("google-ads %s: expected at most 1 campaign row, got %d; refusing to trust this response", op, len(campRows))
	}
	var camp gaqlRecommendationCampaignRow
	if err := c.decodeGuardedRow(campRows[0], 0, op, "campaign", &camp); err != nil {
		return nil, err
	}
	if err := assertCampaignInScope(camp.Campaign.ID, inScope, "get "+op+": campaign row"); err != nil {
		return nil, err
	}
	channel := strings.TrimSpace(camp.Campaign.AdvertisingChannelType)
	if channel == "" {
		return nil, fmt.Errorf("google-ads %s: the campaign row has no advertising channel type; refusing to trust this response", op)
	}
	if s := camp.Campaign.OptimizationScore; s != nil && (math.IsNaN(*s) || *s < 0 || *s > 1) {
		return nil, fmt.Errorf("google-ads %s: optimization score %v is outside 0..1; refusing to trust this response", op, *s)
	}
	if w := camp.Campaign.OptimizationScoreWeight; w != nil && !isUsableMetricDouble(*w) {
		return nil, fmt.Errorf("google-ads %s: optimization score weight %v is not a usable figure; refusing to trust this response", op, *w)
	}

	// canonicalCampaignID proved the id is digits only, and the customer id is validated, so the
	// quoted resource name cannot break out of its literal.
	campaignResource := "customers/" + c.account.CustomerID + "/campaigns/" + campaignID
	rows, err := c.gaqlSearch(ctx, fmt.Sprintf("SELECT recommendation.resource_name, recommendation.type, recommendation.campaign, "+
		"recommendation.dismissed, recommendation.impact FROM recommendation WHERE recommendation.campaign = '%s' LIMIT %d",
		campaignResource, maxRecommendationRows+1))
	if err != nil {
		return nil, fmt.Errorf("google-ads %s: %w", op, err)
	}
	out := &Recommendations{
		CampaignID:              campaignID,
		CampaignType:            channel,
		OptimizationScore:       camp.Campaign.OptimizationScore,
		OptimizationScoreWeight: camp.Campaign.OptimizationScoreWeight,
		Currency:                model.NormalizeCurrencyCode(monitorCurrencyField(camp.Customer.CurrencyCode)),
		Rows:                    make([]RecommendationRow, 0, min(len(rows), maxRecommendationRows)),
	}
	seen := make(map[string]struct{}, len(rows))
	// Every row is decoded and checked, the probe row included; only the append is capped.
	for i, raw := range rows {
		var row gaqlRecommendationRow
		if err := c.decodeGuardedRow(raw, i, op, "recommendation", &row); err != nil {
			return nil, err
		}
		describe := fmt.Sprintf("get %s: row %d", op, i)
		rec := row.Recommendation
		if err := assertCampaignInScope(c.campaignIDFromResourceName(rec.Campaign), inScope, describe); err != nil {
			return nil, err
		}
		if err := c.ValidateRecommendationResourceName(rec.ResourceName); err != nil {
			return nil, fmt.Errorf("%s: %w; refusing to trust this response", describe, err)
		}
		if _, dup := seen[rec.ResourceName]; dup {
			return nil, fmt.Errorf("%s: repeats a recommendation; refusing to trust this response", describe)
		}
		seen[rec.ResourceName] = struct{}{}
		typ := strings.TrimSpace(rec.Type)
		if len(typ) > maxRecommendationTypeLen {
			return nil, fmt.Errorf("%s: a recommendation type longer than %d bytes; refusing to trust this response", describe, maxRecommendationTypeLen)
		}
		if typ == "" {
			// proto3 JSON omits an enum's zero value.
			typ = "UNSPECIFIED"
		}
		r := RecommendationRow{ResourceName: rec.ResourceName, Type: typ, Dismissed: rec.Dismissed}
		if rec.Impact != nil {
			base, berr := recommendationMetrics(rec.Impact.BaseMetrics, describe+": base metrics")
			if berr != nil {
				return nil, berr
			}
			potential, perr := recommendationMetrics(rec.Impact.PotentialMetrics, describe+": potential metrics")
			if perr != nil {
				return nil, perr
			}
			if base != nil || potential != nil {
				r.Impact = &RecommendationImpact{Base: base, Potential: potential}
			}
		}
		if i >= maxRecommendationRows {
			out.Truncated = true
			continue
		}
		out.Rows = append(out.Rows, r)
	}
	// The query carries no ORDER BY: whether recommendation fields are sortable is not yet
	// probed, and an unsortable field would fail the whole read. So a truncated read is
	// whichever 100 Google returned first; type then resource name only orders those.
	slices.SortStableFunc(out.Rows, func(a, b RecommendationRow) int {
		return cmp.Or(cmp.Compare(a.Type, b.Type), cmp.Compare(a.ResourceName, b.ResourceName))
	})
	return out, nil
}

// recommendationMetrics converts one side of an impact estimate, nil when Google sent none or
// every field is absent. A negative or non-finite figure, or an unparseable cost, fails the read.
func recommendationMetrics(m *gaqlRecommendationMetrics, describe string) (*RecommendationMetrics, error) {
	if m == nil {
		return nil, nil
	}
	out := &RecommendationMetrics{Impressions: m.Impressions, Clicks: m.Clicks, Conversions: m.Conversions, ConversionsValue: m.ConversionsValue}
	for _, v := range []*float64{m.Impressions, m.Clicks, m.Conversions, m.ConversionsValue} {
		if v != nil && !isUsableMetricDouble(*v) {
			return nil, fmt.Errorf("%s: %v is not a usable figure; refusing to trust this response", describe, *v)
		}
	}
	if m.CostMicros != nil {
		cost, err := strconv.ParseInt(*m.CostMicros, 10, 64)
		if err != nil || cost < 0 {
			return nil, fmt.Errorf("%s: cost %q is not a usable figure; refusing to trust this response", describe, *m.CostMicros)
		}
		out.CostMicros = &cost
	}
	if out.Impressions == nil && out.Clicks == nil && out.CostMicros == nil && out.Conversions == nil && out.ConversionsValue == nil {
		return nil, nil
	}
	return out, nil
}
