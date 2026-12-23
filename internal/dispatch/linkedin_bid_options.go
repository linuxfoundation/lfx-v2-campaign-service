// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// More bidding at create (#1014): linkedInConfig.manualCostType "CPM" (a manual bid charged per
// 1,000 impressions), linkedInConfig.costCapUsd (cost cap bidding, CAP_COST_AND_*) and
// linkedInConfig.leadOptimization "qualified_leads" (MAX_QUALIFIED_LEAD). All three are refused
// while LINKEDIN_ADS_BID_OPTIONS_ENABLED is off, and each is refused before any job exists where
// LinkedIn or this service does not offer it. The client checks the same rules, and LinkedIn's
// allowable combinations, again before any POST (linkedin.withCostCap, withManualCostType,
// checkBiddingCombination).
//
// DECISION (#1014): MAX_QUALIFIED_LEAD is always refused. LinkedIn optimises it for leads its
// qualification setup marks as qualified, and li-lms-2026-11 documents no field or call that shows
// whether an ad account has that setup; this service will not guess, nor create a lead gen
// campaign that may never deliver, so the field is refused with that reason.

const (
	fieldManualCostType          = "manualCostType"
	fieldCostCapUSD              = "costCapUsd"
	fieldLeadOptimization        = "leadOptimization"
	linkedinLeadOptimizationQual = "qualified_leads"
)

// linkedinBidOptionsEnabled reports whether this deployment opted in (#1014). Read per call.
func linkedinBidOptionsEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsBidOptionsEnabled) == "true"
}

// bidOptions is what linkedinBidOptions accepted: the zero value sends nothing new.
type bidOptions struct {
	manualCostType string
	costCap        float64
}

func bidOptionRefused(format string, args ...any) error {
	return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig."+format, append([]any{domain.ErrCreateConfigInvalid}, args...)...))
}

// linkedinBidOptions checks the bidding options against the gate, the resolved bidding plan, the
// objective and the format. PreflightCreate and Dispatch both run it before any upstream call.
func linkedinBidOptions(cfg linkedinConfig, plan bidPlan) (bidOptions, error) {
	if cfg.ManualCostType == "" && cfg.CostCapUSD == nil && cfg.LeadOptimization == "" {
		return bidOptions{}, nil
	}
	if !linkedinBidOptionsEnabled() {
		env := constants.EnvLinkedInAdsBidOptionsEnabled
		return bidOptions{}, bidOptionRefused("%s, %s and %s are disabled on this deployment (%s is not \"true\"); omit them, or ask an operator to set %s to \"true\"",
			fieldManualCostType, fieldCostCapUSD, fieldLeadOptimization, env, env)
	}
	if cfg.LeadOptimization != "" {
		if cfg.LeadOptimization != linkedinLeadOptimizationQual {
			return bidOptions{}, bidOptionRefused("%s must be %q", fieldLeadOptimization, linkedinLeadOptimizationQual)
		}
		return bidOptions{}, bidOptionRefused("%s %q (MAX_QUALIFIED_LEAD) is not offered: it needs qualified-lead setup on the ad account, which this service cannot confirm before the create; omit it to optimise for leads (MAX_LEAD)",
			fieldLeadOptimization, linkedinLeadOptimizationQual)
	}
	format, ferr := linkedin.NormalizeFormat(cfg.Format)
	var out bidOptions
	if cfg.ManualCostType != "" {
		switch {
		case cfg.ManualCostType != linkedin.ManualCostTypeCPM:
			return bidOptions{}, bidOptionRefused("%s must be %q", fieldManualCostType, linkedin.ManualCostTypeCPM)
		case !plan.manual():
			return bidOptions{}, bidOptionRefused("%s %q applies to manual bidding only; send strategy \"manual\" with bidAmount, or remove %s", fieldManualCostType, linkedin.ManualCostTypeCPM, fieldManualCostType)
		case cfg.Objective != "" && cfg.Objective != linkedinObjectiveTraffic && cfg.Objective != linkedinObjectiveConversions:
			return bidOptions{}, bidOptionRefused("%s %q is offered for website visits (objective \"traffic\") and website conversions (objective \"conversions\" or omitted) only", fieldManualCostType, linkedin.ManualCostTypeCPM)
		case ferr == nil && (format == linkedin.FormatText || format == linkedin.FormatDocument):
			return bidOptions{}, bidOptionRefused("%s %q is not offered for a %s create", fieldManualCostType, linkedin.ManualCostTypeCPM, format)
		}
		out.manualCostType = cfg.ManualCostType
	}
	if cfg.CostCapUSD != nil {
		capUSD := *cfg.CostCapUSD
		switch {
		case plan.manual():
			return bidOptions{}, bidOptionRefused("%s applies to automatic bidding only; remove the manual bid or %s", fieldCostCapUSD, fieldCostCapUSD)
		case plan.targetCost > 0:
			return bidOptions{}, bidOptionRefused("%s and bidding.targetAmount are both the campaign's unitCost; send one of them", fieldCostCapUSD)
		case cfg.Objective == linkedinObjectiveConversions || cfg.Objective == linkedinObjectiveLeadGeneration:
			return bidOptions{}, bidOptionRefused("%s is not offered for objective %q: LinkedIn allows no cost cap there; cost cap is offered for website visits, image, video or carousel engagement, brand awareness with goal \"impressions\", and video views", fieldCostCapUSD, cfg.Objective)
		case ferr == nil && format == linkedin.FormatDocument:
			return bidOptions{}, bidOptionRefused("%s is not offered for a document create", fieldCostCapUSD)
		case cfg.Objective == linkedinObjectiveBrandAwareness && cfg.AwarenessGoal != linkedin.AwarenessGoalImpressions:
			return bidOptions{}, bidOptionRefused("%s under brand awareness maximises impressions (CAP_COST_AND_MAXIMIZE_IMPRESSIONS), so it needs %s %q", fieldCostCapUSD, linkedin.FieldAwarenessGoal, linkedin.AwarenessGoalImpressions)
		}
		if _, verr := linkedin.ValidateCostCap(capUSD); verr != nil {
			reason, ok := linkedin.BidAmountReason(verr)
			if !ok {
				reason = "the cost cap is not accepted"
			}
			return bidOptions{}, bidOptionRefused("%s: %s", fieldCostCapUSD, reason)
		}
		out.costCap = capUSD
	}
	return out, nil
}

// checkBidOptionsShape refuses, before the strict decode, a manualCostType or leadOptimization that
// is not a non-empty string and a costCapUsd that is not a number, explicit null included: each
// would otherwise decode as omitted and the campaign be created without what the caller asked for.
func checkBidOptionsShape(config json.RawMessage) error {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(config, &envelope) != nil {
		return nil
	}
	var platformCfg map[string]json.RawMessage
	if json.Unmarshal(envelope["linkedInConfig"], &platformCfg) != nil {
		return nil
	}
	for k, raw := range platformCfg {
		switch {
		case strings.EqualFold(k, fieldManualCostType), strings.EqualFold(k, fieldLeadOptimization):
			var s string
			if json.Unmarshal(raw, &s) != nil || s == "" {
				return bidOptionRefused("%s must be a non-empty string; omit it for the default", k)
			}
		case strings.EqualFold(k, fieldCostCapUSD):
			var f float64
			if isJSONNull(raw) || json.Unmarshal(raw, &f) != nil {
				return bidOptionRefused("%s must be a number (USD); omit it for no cost cap", k)
			}
		}
	}
	return nil
}
