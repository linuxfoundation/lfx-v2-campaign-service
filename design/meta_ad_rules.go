// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package design

import (
	//nolint:staticcheck // ST1001: the recommended way of using the goa DSL package is with the . import
	. "goa.design/goa/v3/dsl"
)

// Automated rules of one Meta campaign (#1209). The enums mirror meta.RuleLevels, RuleWindows,
// RuleSchedules, RuleOperators and RuleMetrics; a decoder test pins them. What Goa cannot say (the trimmed
// name, whole numbers, one "above" condition) is meta.NormalizeRuleSpec's.
var (
	metaRuleLevels    = []any{"campaign", "ad_set", "ad"}
	metaRuleWindows   = []any{"today", "last_3_days", "last_7_days", "last_14_days", "last_30_days", "lifetime"}
	metaRuleSchedules = []any{"half_hourly", "hourly", "daily"}
	metaRuleOperators = []any{"greater_than", "less_than"}
	metaRuleMetrics   = []any{"spend", "impressions", "reach", "frequency", "clicks", "results", "cost_per_result", "cost_per_click", "cost_per_1000_impressions"}
)

// MetaRuleConditionInput is one condition of the rule to create.
var MetaRuleConditionInput = Type("meta-rule-condition-input", func() {
	Attribute("metric", String, "What to compare. A cost or spend is in whole units of the ad account's currency.", func() {
		Enum(metaRuleMetrics...)
		Example("spend")
	})
	Attribute("operator", String, "How to compare it with `value`", func() {
		Enum(metaRuleOperators...)
		Example("greater_than")
	})
	Attribute("value", Float64, "The number to compare with, above 0. A whole number for impressions, reach, clicks and results.", func() {
		// The smallest published value, as for a budget: Minimum(0) would admit a 0 that is always refused.
		Minimum(0.000001)
		Maximum(999_999_999_999_999)
		Example(500)
	})
	Required("metric", "operator", "value")
})

// MetaRuleCondition is one condition of a listed rule.
var MetaRuleCondition = Type("meta-rule-condition", func() {
	Attribute("metric", String, "The metric, in create-meta-rule's words, or Meta's own name for one it does not offer", func() { Example("spend") })
	Attribute("operator", String, "greater_than or less_than, or Meta's own name for another comparison", func() { Example("greater_than") })
	Attribute("value", String, "The number as text. An amount is in whole units of the ad account's currency, unless `minor_units` is true.", func() { Example("500.00") })
	Attribute("minor_units", Boolean, "True when `value` is an amount in the currency's smallest unit, because this service has no scale for the currency", func() { Example(false) })
	Required("metric", "operator", "value", "minor_units")
})

// MetaRule is one automated rule limited to the campaign.
var MetaRule = Type("meta-rule", func() {
	Attribute("id", String, "The rule's Meta id", func() { Example("120211601088930006") })
	Attribute("name", String, "The rule's name", func() { Example("Stop at 500") })
	Attribute("status", String, "Meta's status: ENABLED, DISABLED or HAS_ISSUES", func() { Example("ENABLED") })
	Attribute("action", String, "What the rule does, in Meta's words. PAUSE for every rule made here.", func() { Example("PAUSE") })
	Attribute("level", String, "What it acts on: campaign, ad_set or ad. Absent when Meta does not say.", func() { Example("campaign") })
	Attribute("window", String, "The days its conditions look at, in create-meta-rule's words or Meta's own. Absent when Meta does not say.", func() { Example("lifetime") })
	Attribute("schedule", String, "How often Meta checks it: half_hourly, hourly, daily, or Meta's own word. Absent for a rule that runs on an event.", func() { Example("half_hourly") })
	Attribute("conditions", ArrayOf(MetaRuleCondition), "Every condition must hold")
	Attribute("more_in_meta", Boolean, "True when the rule holds something not shown here, such as a condition that is not a number or a custom schedule: read it in Meta Ads Manager", func() { Example(false) })
	Required("id", "name", "status", "action", "conditions", "more_in_meta")
})

// MetaRules is the campaign's automated rules.
var MetaRules = Type("meta-rules", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("platform_campaign_id", String, "The Meta campaign id the rules are limited to", func() { Example("120210000000000777") })
	Attribute("rules", ArrayOf(MetaRule), "The rules limited to this campaign, in Meta's order. Empty when there is none.")
	Required("campaign_id", "platform_campaign_id", "rules")
})

// MetaRuleChange is the outcome of a rule write.
var MetaRuleChange = Type("meta-rule-change", func() {
	Attribute("campaign_id", String, "Campaign UUID", func() { Example("6f9619ff-8b86-d011-b42d-00c04fc964ff") })
	Attribute("rule_id", String, "The rule's Meta id", func() { Example("120211601088930006") })
	Attribute("outcome", String, "CREATED, APPLIED (the status changed), ALREADY_IN_STATE (nothing was sent) or DELETED, each as Meta confirmed it", func() {
		Enum("CREATED", "APPLIED", "ALREADY_IN_STATE", "DELETED")
		Example("CREATED")
	})
	Required("campaign_id", "rule_id", "outcome")
})

const metaRuleShared = "Only a rule limited to this campaign can be addressed (409 otherwise): the ad account is shared, and any other rule can be another foundation's. " +
	"The campaign must record its ad account and that account must be the connection's (409). Any platform but Meta is 400. " +
	"The three writes are refused with 400 unless the deployment sets META_AD_RULES_ENABLED to exactly \"true\" (off by default: no rule has been written against a live ad account). " +
	"A write is sent once and never retried; one whose outcome is unknown is a 503 saying so, and list-meta-rules shows what happened. " +
	"No Meta connection is 404, an unusable one is 409, and a problem with the LF system connection or this service is 500."

// metaRuleMethods declares the four rule methods inside the briefs service.
func metaRuleMethods() {
	ids := func() {
		bearerToken()
		projectIDAttr()
		briefIDAttr()
		campaignIDAttr()
	}
	// Interpolated into the Graph path, so the Pattern is the transport's half of meta.ValidateRuleID.
	ruleID := func() {
		Attribute("rule_id", String, "The Meta rule id: digits, no leading zero, at most 32.", func() {
			Pattern(`^[1-9][0-9]*$`)
			MaxLength(32)
			Example("120211601088930006")
		})
	}
	const base = "/projects/{project_id}/briefs/{brief_id}/campaigns/{campaign_id}/meta-rules"

	Method("list-meta-rules", func() {
		Description("List Meta's automated rules limited to one Meta campaign, live (#1209): what each checks, how often, and whether it is on. A pure read, with no feature flag. " +
			"Rules made in Meta Ads Manager are listed too. A rule that also names another campaign, or none, is left out. " +
			"Upstream: GET /act_{id}/adrules_library (bounded cursor paging, all or nothing) and, when a rule holds an amount, the account's currency. " + metaRuleShared)
		Payload(func() {
			ids()
			Required("project_id", "brief_id", "campaign_id")
		})
		Result(MetaRules)
		commonBriefErrors()
		HTTP(func() {
			GET(base)
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("create-meta-rule", func() {
		Description("Create one automated rule that PAUSES this Meta campaign, its ad sets or its ads when every condition holds (#1209). Meta checks it on the schedule, from the next check on, without LFX. " +
			"The rule never turns anything back on, and never changes a budget or a bid. It is limited to this campaign, and starts ENABLED. " +
			"At least one condition must be greater_than: with only less_than, a campaign that has not delivered yet would be paused at once. " +
			"A name this campaign already uses is 409, as is an eleventh rule. " +
			"LFX is not told when Meta pauses something: the campaign's status in LFX stays as it was, and resuming the campaign in LFX also resumes the ad sets and ads LFX made that a rule paused. " +
			"Nothing on the campaign row changes, so there is no If-Match. A definite refusal by Meta is a 400 naming only its status and codes. " + metaRuleShared)
		Payload(func() {
			ids()
			Attribute("name", String, "The rule's name in Meta: 1-200 characters after trimming (this service's cap)", func() {
				MinLength(1)
				Example("Stop at 500")
			})
			Attribute("level", String, "What to pause, and what the conditions are measured on: the campaign, each ad set, or each ad", func() {
				Enum(metaRuleLevels...)
				Example("campaign")
			})
			Attribute("window", String, "The days the conditions look at. The day windows include today.", func() {
				Enum(metaRuleWindows...)
				Example("lifetime")
			})
			Attribute("schedule", String, "How often Meta checks: every half hour, every hour, or daily at midnight in the ad account's time zone", func() {
				Enum(metaRuleSchedules...)
				Example("half_hourly")
			})
			Attribute("conditions", ArrayOf(MetaRuleConditionInput), "1-5 conditions, all of which must hold. A metric and operator can be used once.", func() {
				MinLength(1)
				MaxLength(5)
			})
			Required("project_id", "brief_id", "campaign_id", "name", "level", "window", "schedule", "conditions")
		})
		Result(MetaRuleChange)
		commonBriefErrors()
		HTTP(func() {
			POST(base)
			Header("bearer_token:Authorization")
			Response(StatusCreated)
			briefErrorResponses()
		})
	})

	Method("set-meta-rule-status", func() {
		Description("Turn one automated rule of this Meta campaign on or off (#1209). The rule is READ first; one already in the requested status is ALREADY_IN_STATE and nothing is sent. " +
			"Only a rule that pauses can be turned ON (409): one made in Meta Ads Manager could raise a budget. Any can be turned off. " + metaRuleShared)
		Payload(func() {
			ids()
			ruleID()
			Attribute("status", String, "ENABLED or DISABLED", func() {
				Enum("ENABLED", "DISABLED")
				Example("DISABLED")
			})
			Required("project_id", "brief_id", "campaign_id", "rule_id", "status")
		})
		Result(MetaRuleChange)
		commonBriefErrors()
		HTTP(func() {
			POST(base + "/{rule_id}/status")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})

	Method("delete-meta-rule", func() {
		Description("Delete one automated rule of this Meta campaign, for good (#1209). The rule is READ first. What it already paused stays paused. " + metaRuleShared)
		Payload(func() {
			ids()
			ruleID()
			Required("project_id", "brief_id", "campaign_id", "rule_id")
		})
		Result(MetaRuleChange)
		commonBriefErrors()
		HTTP(func() {
			DELETE(base + "/{rule_id}")
			Header("bearer_token:Authorization")
			Response(StatusOK)
			briefErrorResponses()
		})
	})
}
