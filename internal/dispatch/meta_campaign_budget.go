// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// The budget on the Meta campaign instead of its ad sets (#1205): metaConfig.campaignBudget.

// checkMetaCampaignBudget refuses campaignBudget true while META_CAMPAIGN_BUDGET_ENABLED is not exactly
// "true", and otherwise what meta.CheckCampaignBudget refuses. PreflightCreate decodes the three options
// on their own, Dispatch reads them from the config.
func checkMetaCampaignBudget(cfg metaConfig, schedule *meta.AdSchedule, frequencyCap *meta.FrequencyCap, spendCap *float64) error {
	if !cfg.CampaignBudget {
		return nil
	}
	if os.Getenv(constants.EnvMetaCampaignBudgetEnabled) != "true" {
		return metaCreativeOptionDisabled(meta.FieldCampaignBudget, constants.EnvMetaCampaignBudgetEnabled)
	}
	return meta.CheckCampaignBudget(meta.CampaignInput{
		CampaignBudget: true, Budget: cfg.Budget, AdSchedule: schedule, FrequencyCap: frequencyCap, SpendCap: spendCap,
	})
}

// metaBudgetOnCampaign reports a campaign this service created with the budget on the campaign. It reads
// the create's result, which a later config edit cannot change.
func metaBudgetOnCampaign(campaign *model.Campaign) bool {
	var result struct{ CampaignBudget bool }
	return campaign != nil && json.Unmarshal(campaign.Result, &result) == nil && result.CampaignBudget
}

// writeMetaCampaignHeldBudget is WriteBudget for a campaign that holds its own budget. The guards are
// WriteBudget's, on the campaign: it must be in the account that created it, hold one readable budget,
// and be paced as the request says. Nothing is written until all of them pass.
func (d *MetaDispatcher) writeMetaCampaignHeldBudget(ctx context.Context, client *meta.Client, campaign *model.Campaign, account string, budget model.BudgetChange) error {
	id := campaign.PlatformCampaignID
	if budget.AdSetID != "" {
		return fmt.Errorf("write meta campaign budget: campaign %s: %w", id, domain.ErrMetaBudgetOnCampaign)
	}
	current, err := client.GetCampaignBudget(ctx, id)
	if err != nil {
		return fmt.Errorf("write meta campaign budget: read current budget: %w", err)
	}
	if current.AccountID != account {
		return fmt.Errorf("write meta campaign budget: campaign %s is reported under ad account %q, not the account %s it was created under: %w",
			id, current.AccountID, account, domain.ErrCampaignAccountMismatch)
	}
	upstream, _, reason := metaHeldBudget(*current)
	if reason != "" {
		return fmt.Errorf("write meta campaign budget: campaign %s %s: %w", id, reason, domain.ErrBudgetUnwritable)
	}
	if upstream != budget.Type {
		return fmt.Errorf("write meta campaign budget: campaign %s is paced as %q upstream but the request asks for %q; this endpoint changes a budget's amount, never its pacing model: %w",
			id, upstream, budget.Type, domain.ErrBudgetUnwritable)
	}
	minor, offset, err := metaBudgetMinor(ctx, client, budget.Amount)
	if err != nil {
		return err
	}
	lifetime := upstream == model.BudgetLifetime
	switch current.BidStrategy {
	case "":
		return fmt.Errorf("write meta campaign budget: campaign %s reports no bid strategy, so the budget cannot be checked against it: %w", id, domain.ErrBudgetUnwritable)
	case meta.BidStrategyCostCap, meta.BidStrategyBidCap:
		for _, adSetID := range model.MetaRecordedAdSetIDs(campaign.Result) {
			if err := checkMetaBudgetAgainstBid(ctx, client, adSetID, current.BidStrategy, minor, offset, lifetime); err != nil {
				return err
			}
		}
	}
	if err := client.UpdateCampaignBudget(ctx, id, minor, lifetime); err != nil {
		werr := fmt.Errorf("write meta campaign budget for campaign %s: %w", id, err)
		if meta.IsOutcomeUnconfirmed(err) {
			return &unconfirmedBudgetWriteError{err: werr}
		}
		return werr
	}
	return nil
}

// readMetaHeldBid reads the budget and bid strategy for a bid change. It is nil when the campaign no longer
// holds a budget: it was moved to ad set budgets in Ads Manager, so the ad set reports the strategy.
func readMetaHeldBid(ctx context.Context, client *meta.Client, id, account string) (*meta.CampaignBudgetState, error) {
	held, err := client.GetCampaignBudget(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("write meta campaign bid: read campaign budget: %w", err)
	}
	if held.AccountID != account {
		return nil, fmt.Errorf("write meta campaign bid: campaign %s is reported under ad account %q, not the account %s it was created under: %w",
			id, held.AccountID, account, domain.ErrCampaignAccountMismatch)
	}
	if held.DailyMinor == nil && held.LifetimeMinor == nil && !held.AmountUnparseable {
		return nil, nil
	}
	if _, _, reason := metaHeldBudget(*held); reason != "" {
		return nil, fmt.Errorf("write meta campaign bid: campaign %s %s: %w", id, reason, domain.ErrBidUnwritable)
	}
	return held, nil
}

// metaHeldBudget is the one budget a campaign holds, in minor units, or why there is not exactly one.
func metaHeldBudget(b meta.CampaignBudgetState) (typ model.BudgetType, minor int64, reason string) {
	switch {
	case b.AmountUnparseable:
		return "", 0, "reported a budget amount this service could not read"
	case b.DailyMinor != nil && b.LifetimeMinor != nil:
		return "", 0, "reports both a daily and a lifetime budget"
	case b.DailyMinor != nil:
		return model.BudgetDaily, *b.DailyMinor, ""
	case b.LifetimeMinor != nil:
		return model.BudgetLifetime, *b.LifetimeMinor, ""
	}
	return "", 0, "holds no budget of its own any more"
}
