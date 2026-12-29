// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// Per-ad-group budgets and the campaign spend cap (#902): redditConfig.adGroupBudgets turns
// campaign budget optimization off (each ad group gets its own budget), and redditConfig.spendCap
// is the campaign's spend_cap. This file adds each one's deployment gate and raw-key check, and
// turns a refusal into the synchronous 400 shape ("invalid campaign config: redditConfig.<key>:
// ..."), re-checked at dispatch before any Reddit call. The rules themselves are the client's
// (reddit/adgroup_budgets.go).

// redditAdGroupBudgetKeys are the accepted adGroupBudgets keys, exact spelling.
var redditAdGroupBudgetKeys = []string{reddit.AdGroupBudgetKeyCommunities, reddit.AdGroupBudgetKeyKeywords, reddit.AdGroupBudgetKeyAdGroup}

// redditAdGroupBudgetsEnabled and redditSpendCapEnabled report whether this deployment opted in.
// Read per call, like redditAttributionWindowEnabled, so they flip without a rebuild.
func redditAdGroupBudgetsEnabled() bool {
	return os.Getenv(constants.EnvRedditAdGroupBudgetsEnabled) == "true"
}

func redditSpendCapEnabled() bool {
	return os.Getenv(constants.EnvRedditSpendCapEnabled) == "true"
}

// redditAdGroupBudgetsOffHint is what a refusal that suggests adGroupBudgets adds while this
// deployment refuses that field, so the caller is not sent to a second 400; empty while it is on.
func redditAdGroupBudgetsOffHint() string {
	if redditAdGroupBudgetsEnabled() {
		return ""
	}
	env := constants.EnvRedditAdGroupBudgetsEnabled
	return fmt.Sprintf(" (%s is disabled on this deployment; an operator can set %s to \"true\")", reddit.FieldAdGroupBudgets, env)
}

// redditFieldInvalid is the refusal for one redditConfig key: an ErrCreateConfigInvalid
// (PreflightCreate answers 400) and a domain.PreflightRefusal (a Dispatch copies it verbatim).
func redditFieldInvalid(key, format string, args ...any) error {
	return domain.WrapPreflightRefusal(fmt.Errorf("%w: redditConfig.%s: %s", domain.ErrCreateConfigInvalid, key, fmt.Sprintf(format, args...)))
}

// checkRedditAdGroupBudgets applies every adGroupBudgets rule, shared by PreflightCreate and
// Dispatch. The RAW redditConfig decides presence and shape: an object whose keys are only
// "communities", "keywords" and "adGroup" (exact spelling), each a number. A present field then
// needs the deployment gate; then what CBO off cannot carry (attributionWindow, schedule, a
// targetCost or costCap bidding), the keys against the ad groups the create makes, budgetUsd as
// their total, and Reddit's $5 daily floor for each ad group. An absent field is never refused.
func checkRedditAdGroupBudgets(config json.RawMessage, cfg redditConfig, now time.Time) error {
	key := reddit.FieldAdGroupBudgets
	raw, present, err := redditConfigField(config, key)
	if err != nil || !present {
		return err
	}
	shape := fmt.Sprintf("must be an object of budgets in the ad account's currency: %q and %q for a create with both subreddits and keywords (two ad groups), else %q",
		reddit.AdGroupBudgetKeyCommunities, reddit.AdGroupBudgetKeyKeywords, reddit.AdGroupBudgetKeyAdGroup)
	var fields map[string]json.RawMessage
	if isJSONNull(raw) || json.Unmarshal(raw, &fields) != nil || len(fields) == 0 {
		return redditFieldInvalid(key, "%s", shape)
	}
	names := make([]string, 0, len(fields))
	for k := range fields {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		known := false
		for _, want := range redditAdGroupBudgetKeys {
			known = known || k == want
		}
		var amount float64
		if !known || isJSONNull(fields[k]) || json.Unmarshal(fields[k], &amount) != nil {
			return redditFieldInvalid(key, "%s; %s is not one of them or not a number", shape, quoteKey(k))
		}
	}
	if !redditAdGroupBudgetsEnabled() {
		env := constants.EnvRedditAdGroupBudgetsEnabled
		return redditFieldInvalid(key, "disabled on this deployment (%s is not \"true\"); omit %s to keep campaign budget optimization on, or ask an operator to set %s to \"true\"", env, key, env)
	}
	if cfg.AdGroupBudgets == nil {
		return redditFieldInvalid(key, "%s", shape)
	}
	bidStrategy := ""
	if cfg.Bidding != nil {
		bidStrategy = redditCampaignBidStrategies[cfg.Bidding.Strategy]
	}
	if err := reddit.CheckAdGroupBudgetsCompatible(strings.TrimSpace(cfg.AttributionWindow), len(cfg.Schedule), bidStrategy); err != nil {
		return redditFieldInvalid(key, "%s", err.Error())
	}
	// The RAW keys must be exactly the ad groups this create makes: a stray key is refused whatever
	// its value, because the decoded struct cannot tell a 0 from an absent key.
	split := reddit.SplitsAdGroups(cfg.Subreddits, cfg.Keywords)
	want := []string{reddit.AdGroupBudgetKeyAdGroup}
	if split {
		want = []string{reddit.AdGroupBudgetKeyCommunities, reddit.AdGroupBudgetKeyKeywords}
	}
	for _, k := range names {
		if !slices.Contains(want, k) {
			if split {
				return redditFieldInvalid(key, "%s is for a create with one ad group; this create targets subreddits and keywords, so it makes two: set only %q and %q",
					quoteKey(k), reddit.AdGroupBudgetKeyCommunities, reddit.AdGroupBudgetKeyKeywords)
			}
			return redditFieldInvalid(key, "%s is for a create with both subreddits and keywords, which makes two ad groups; this create makes one, so set only %q",
				quoteKey(k), reddit.AdGroupBudgetKeyAdGroup)
		}
	}
	if err := reddit.ResolveAdGroupBudgets(*cfg.AdGroupBudgets, split, cfg.BudgetUSD); err != nil {
		return redditFieldInvalid(key, "%s", err.Error())
	}
	if err := reddit.ValidateAdGroupBudgetFloorsDates(*cfg.AdGroupBudgets, cfg.BudgetType, cfg.StartDate, cfg.EndDate, now); err != nil {
		return redditFieldInvalid(key, "%s", err.Error())
	}
	return nil
}

// checkRedditSpendCap applies every spendCap rule, shared by PreflightCreate and Dispatch: on the
// raw key (exact spelling, a number, not null), then the deployment gate, then the amount
// (reddit.SpendCapMicros), then the budget it goes with (reddit.CheckSpendCapBudget): without
// adGroupBudgets it needs budgetType "daily" (#1176). It reads budgetType and adGroupBudgets from
// cfg, so it runs after their own checks. An absent field is never refused.
func checkRedditSpendCap(config json.RawMessage, cfg redditConfig) error {
	key := reddit.FieldSpendCap
	raw, present, err := redditConfigField(config, key)
	if err != nil || !present {
		return err
	}
	var amount float64
	if isJSONNull(raw) || json.Unmarshal(raw, &amount) != nil {
		return redditFieldInvalid(key, "must be a number, the campaign's spend cap in the ad account's currency; omit it for no cap")
	}
	if !redditSpendCapEnabled() {
		env := constants.EnvRedditSpendCapEnabled
		return redditFieldInvalid(key, "disabled on this deployment (%s is not \"true\"); omit %s, or ask an operator to set %s to \"true\"", env, key, env)
	}
	if _, err := reddit.SpendCapMicros(amount); err != nil {
		return redditFieldInvalid(key, "%s", err.Error())
	}
	goalType, err := reddit.ResolveBudgetGoalType(cfg.BudgetType)
	if err != nil {
		return redditFieldInvalid(reddit.FieldBudgetType, "%s", err.Error())
	}
	if err := reddit.CheckSpendCapBudget(goalType, cfg.AdGroupBudgets != nil); err != nil {
		hint := redditAdGroupBudgetsOffHint()
		if !redditDailyBudgetEnabled() {
			hint = fmt.Sprintf(" (%s is disabled on this deployment; an operator can set %s to \"true\")", reddit.FieldBudgetType, constants.EnvRedditDailyBudgetEnabled) + hint
		}
		return redditFieldInvalid(key, "%s%s", err.Error(), hint)
	}
	return nil
}
