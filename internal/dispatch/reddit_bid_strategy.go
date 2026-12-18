// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"os"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// Campaign bid strategies (#880): redditConfig.bidding.strategy "targetCost" (Reddit TARGET_CPX)
// or "costCap" (MAXIMIZE_VOLUME), with bidding.bidAmount as the target cost or cost cap. This file
// adds the deployment gate and the rules; redditBidPlan runs it in PreflightCreate (the
// synchronous 400) and again in Dispatch before any Reddit call. The client sends the strategy on
// the campaign and every ad group and the amount as the campaign's bid_value
// (reddit.ResolveCampaignBidStrategy).

// redditCampaignBidStrategies maps the config's strategy spellings, exact like "automatic" and
// "manual", to Reddit's bid_strategy values.
var redditCampaignBidStrategies = map[string]string{
	"targetCost": reddit.BidStrategyTargetCost,
	"costCap":    reddit.BidStrategyCostCap,
}

// redditBidStrategiesEnabled reports whether this deployment opted in. Read per call, like the
// other Reddit gates, so it flips without a rebuild.
func redditBidStrategiesEnabled() bool {
	return os.Getenv(constants.EnvRedditBidStrategiesEnabled) == "true"
}

// redditCampaignBidPlan resolves a "targetCost" or "costCap" bidding object. The gate comes first,
// so a deployment that is off names the flag before any amount problem; then bidAmount is required
// and gets the generic amount rules (resolveBidding, as a manual amount: finite, above zero, at
// most 1,000,000, whole micro-units); then the objective (reddit.ResolveCampaignBidStrategy).
func redditCampaignBidPlan(key string, cfg redditConfig, strategy string) (bidPlan, error) {
	name := cfg.Bidding.Strategy
	if !redditBidStrategiesEnabled() {
		env := constants.EnvRedditBidStrategiesEnabled
		return bidPlan{}, biddingInvalid(key, "strategy %q is disabled on this deployment (%s is not \"true\"); use \"automatic\" or \"manual\", or ask an operator to set %s to \"true\"", name, env, env)
	}
	if cfg.Bidding.BidAmount == nil {
		what := "the target cost per result"
		if strategy == reddit.BidStrategyCostCap {
			what = "the most to pay per result"
		}
		return bidPlan{}, biddingInvalid(key, "strategy %q requires bidAmount, %s in the ad account's currency", name, what)
	}
	asManual := *cfg.Bidding
	asManual.Strategy = biddingStrategyManual
	amountPlan, err := resolveBidding(key, &asManual)
	if err != nil {
		return bidPlan{}, err
	}
	if _, _, err := reddit.ResolveCampaignBidStrategy(cfg.Objective, strategy, amountPlan.amount); err != nil {
		return bidPlan{}, biddingInvalid(key, "strategy %q: %s", name, err.Error())
	}
	return bidPlan{strategy: model.BiddingAutomatic, redditBidStrategy: strategy, redditBidValue: amountPlan.amount}, nil
}
