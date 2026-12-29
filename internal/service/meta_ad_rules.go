// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// MetaRuleManager is an OPTIONAL dispatcher capability (#1209, Meta only): the automated rules limited to
// one campaign. Every guard runs before the one write. A write that was refused, not sent or whose outcome
// is unknown is a *model.MetaRuleWriteError; any other error means nothing was written.
type MetaRuleManager interface {
	ReadMetaRules(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) ([]model.MetaRule, error)
	CreateMetaRule(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, spec meta.RuleSpec) (ruleID string, err error)
	SetMetaRuleStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, ruleID, status string) (outcome string, err error)
	DeleteMetaRule(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, ruleID string) error
}

const (
	opReadMetaRules     = "read_meta_rules"
	opCreateMetaRule    = "create_meta_rule"
	opSetMetaRuleStatus = "set_meta_rule_status"
	opDeleteMetaRule    = "delete_meta_rule"
)

// metaRuleCallTimeout bounds one rule call: its reads and at most one write.
const metaRuleCallTimeout = 30 * time.Second

// metaRuleManager resolves the platform's MetaRuleManager for one rule call on a provisioned campaign, with the
// call's time limit. Each caller records its own operation, so the instrumentation test can see the token.
func (o *Orchestrator) metaRuleManager(ctx context.Context, platform model.Provider, campaign *model.Campaign) (MetaRuleManager, context.Context, context.CancelFunc, error) {
	m, ok := o.dispatchers[platform].(MetaRuleManager)
	if !ok {
		return nil, nil, nil, fmt.Errorf("%w: %s", domain.ErrMetaRulesUnsupported, platform)
	}
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, nil, nil, ErrCampaignNotProvisioned
	}
	callCtx, cancel := context.WithTimeout(ctx, metaRuleCallTimeout)
	return m, callCtx, cancel, nil
}

// ReadMetaRules lists the campaign's automated rules.
func (o *Orchestrator) ReadMetaRules(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) ([]model.MetaRule, error) {
	m, callCtx, cancel, err := o.metaRuleManager(ctx, platform, campaign)
	if err != nil {
		return nil, err
	}
	defer cancel()
	start := time.Now()
	rules, err := m.ReadMetaRules(callCtx, projectID, platform, campaign)
	o.recordUpstream(ctx, platform, opReadMetaRules, start, err)
	return rules, err
}

// CreateMetaRule makes one rule. The write is never retried.
func (o *Orchestrator) CreateMetaRule(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, spec meta.RuleSpec) (string, error) {
	m, callCtx, cancel, err := o.metaRuleManager(ctx, platform, campaign)
	if err != nil {
		return "", err
	}
	defer cancel()
	start := time.Now()
	id, err := m.CreateMetaRule(callCtx, projectID, platform, campaign, spec)
	o.recordUpstream(ctx, platform, opCreateMetaRule, start, err)
	return id, err
}

// SetMetaRuleStatus turns one rule on or off.
func (o *Orchestrator) SetMetaRuleStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, ruleID, status string) (string, error) {
	m, callCtx, cancel, err := o.metaRuleManager(ctx, platform, campaign)
	if err != nil {
		return "", err
	}
	defer cancel()
	start := time.Now()
	outcome, err := m.SetMetaRuleStatus(callCtx, projectID, platform, campaign, ruleID, status)
	o.recordUpstream(ctx, platform, opSetMetaRuleStatus, start, err)
	return outcome, err
}

// DeleteMetaRule deletes one rule.
func (o *Orchestrator) DeleteMetaRule(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, ruleID string) error {
	m, callCtx, cancel, err := o.metaRuleManager(ctx, platform, campaign)
	if err != nil {
		return err
	}
	defer cancel()
	start := time.Now()
	err = m.DeleteMetaRule(callCtx, projectID, platform, campaign, ruleID)
	o.recordUpstream(ctx, platform, opDeleteMetaRule, start, err)
	return err
}

// metaRulesEnabled reports whether this deployment opted in to changing Meta's automated rules
// (constants.EnvMetaAdRulesEnabled is exactly "true"). Read per call.
func metaRulesEnabled() bool { return os.Getenv(constants.EnvMetaAdRulesEnabled) == "true" }

func metaRulesDisabled() error {
	return &briefs.BadRequestError{Code: "400", Message: "changing Meta's automated rules is disabled on this deployment (" +
		constants.EnvMetaAdRulesEnabled + " is not \"true\"); use Meta Ads Manager, or ask an operator to enable it"}
}

// metaRuleCampaign answers a write while the flag is off (400), then reads the campaign row. The
// (project, brief, campaign) triple is the ownership guard.
func (s *BriefService) metaRuleCampaign(ctx context.Context, write bool, projectID, briefID, campaignID string) (*Orchestrator, *model.Campaign, error) {
	if write && !metaRulesEnabled() {
		return nil, nil, metaRulesDisabled()
	}
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, nil, err
	}
	c, err := campaignRepo.GetCampaign(ctx, projectID, briefID, campaignID)
	if err != nil {
		return nil, nil, mapBriefErr(err)
	}
	return orch, c, nil
}

// ListMetaRules reads the campaign's automated rules live. A pure read.
func (s *BriefService) ListMetaRules(ctx context.Context, p *briefs.ListMetaRulesPayload) (*briefs.MetaRules, error) {
	orch, c, err := s.metaRuleCampaign(ctx, false, p.ProjectID, p.BriefID, p.CampaignID)
	if err != nil {
		return nil, err
	}
	rules, err := orch.ReadMetaRules(ctx, p.ProjectID, c.Platform, c)
	if err != nil {
		return nil, s.classifyMetaRuleError(ctx, opReadMetaRules, p.ProjectID, p.BriefID, p.CampaignID, c.Platform, err)
	}
	out := &briefs.MetaRules{CampaignID: p.CampaignID, PlatformCampaignID: c.PlatformCampaignID, Rules: make([]*briefs.MetaRule, 0, len(rules))}
	for _, r := range rules {
		row := &briefs.MetaRule{ID: r.ID, Name: r.Name, Status: r.Status, Action: r.Action, Level: optionalString(r.Level),
			Window: optionalString(r.Window), Schedule: optionalString(r.Schedule), MoreInMeta: r.MoreInMeta,
			Conditions: make([]*briefs.MetaRuleCondition, 0, len(r.Conditions))}
		for _, cond := range r.Conditions {
			row.Conditions = append(row.Conditions, &briefs.MetaRuleCondition{Metric: cond.Metric, Operator: cond.Operator, Value: cond.Value, MinorUnits: cond.Minor})
		}
		out.Rules = append(out.Rules, row)
	}
	return out, nil
}

// CreateMetaRule makes one automated rule that pauses the campaign, its ad sets or its ads (#1209). It
// changes nothing on the campaign or its row, so it takes no If-Match and holds no write lock.
func (s *BriefService) CreateMetaRule(ctx context.Context, p *briefs.CreateMetaRulePayload) (*briefs.MetaRuleChange, error) {
	if !metaRulesEnabled() {
		return nil, metaRulesDisabled()
	}
	spec := meta.RuleSpec{Name: p.Name, Level: p.Level, Window: p.Window, Schedule: p.Schedule}
	for _, c := range p.Conditions {
		if c == nil {
			return nil, &briefs.BadRequestError{Code: "400", Message: "conditions must not hold null"}
		}
		spec.Conditions = append(spec.Conditions, meta.RuleCondition{Metric: c.Metric, Operator: c.Operator, Value: c.Value})
	}
	if _, err := meta.NormalizeRuleSpec(spec); err != nil {
		return nil, metaRuleInvalid(err)
	}
	orch, c, err := s.metaRuleCampaign(ctx, true, p.ProjectID, p.BriefID, p.CampaignID)
	if err != nil {
		return nil, err
	}
	if !model.CampaignStatusToggleable(c.Status) {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not in a state where a rule can be added (it is still provisioning or needs reconciliation); resolve its status first"}
	}
	finish, err := s.beginMetaRuleWrite(ctx, opCreateMetaRule, p.ProjectID, p.CampaignID, "", c.Platform)
	if err != nil {
		return nil, err
	}
	id, err := orch.CreateMetaRule(ctx, p.ProjectID, c.Platform, c, spec)
	finish(metaRuleOutcome(err), id)
	if err != nil {
		return nil, s.classifyMetaRuleError(ctx, opCreateMetaRule, p.ProjectID, p.BriefID, p.CampaignID, c.Platform, err)
	}
	return s.metaRuleChanged(ctx, p.ProjectID, p.CampaignID, id, model.MetaRuleCreated), nil
}

// SetMetaRuleStatus turns one of the campaign's rules on or off.
func (s *BriefService) SetMetaRuleStatus(ctx context.Context, p *briefs.SetMetaRuleStatusPayload) (*briefs.MetaRuleChange, error) {
	orch, c, err := s.metaRuleCampaign(ctx, true, p.ProjectID, p.BriefID, p.CampaignID)
	if err != nil {
		return nil, err
	}
	finish, err := s.beginMetaRuleWrite(ctx, opSetMetaRuleStatus, p.ProjectID, p.CampaignID, p.RuleID, c.Platform)
	if err != nil {
		return nil, err
	}
	outcome, err := orch.SetMetaRuleStatus(ctx, p.ProjectID, c.Platform, c, p.RuleID, p.Status)
	finish(metaRuleOutcome(err), "")
	if err != nil {
		return nil, s.classifyMetaRuleError(ctx, opSetMetaRuleStatus, p.ProjectID, p.BriefID, p.CampaignID, c.Platform, err)
	}
	slog.InfoContext(ctx, "meta automated rule status requested", "campaign_id", p.CampaignID, "rule_id", p.RuleID, "status", p.Status)
	return s.metaRuleChanged(ctx, p.ProjectID, p.CampaignID, p.RuleID, outcome), nil
}

// DeleteMetaRule deletes one of the campaign's rules.
func (s *BriefService) DeleteMetaRule(ctx context.Context, p *briefs.DeleteMetaRulePayload) (*briefs.MetaRuleChange, error) {
	orch, c, err := s.metaRuleCampaign(ctx, true, p.ProjectID, p.BriefID, p.CampaignID)
	if err != nil {
		return nil, err
	}
	finish, err := s.beginMetaRuleWrite(ctx, opDeleteMetaRule, p.ProjectID, p.CampaignID, p.RuleID, c.Platform)
	if err != nil {
		return nil, err
	}
	err = orch.DeleteMetaRule(ctx, p.ProjectID, c.Platform, c, p.RuleID)
	finish(metaRuleOutcome(err), "")
	if err != nil {
		return nil, s.classifyMetaRuleError(ctx, opDeleteMetaRule, p.ProjectID, p.BriefID, p.CampaignID, c.Platform, err)
	}
	return s.metaRuleChanged(ctx, p.ProjectID, p.CampaignID, p.RuleID, model.MetaRuleDeleted), nil
}

// beginMetaRuleWrite records who asked for a rule write (platform_action_log). Unrecorded, it is a 503 and nothing is
// sent to Meta.
func (s *BriefService) beginMetaRuleWrite(ctx context.Context, op, projectID, campaignID, ruleID string, platform model.Provider) (func(model.PlatformActionOutcome, string), error) {
	finish, err := beginPlatformAction(ctx, s.platformActionRepo(), model.PlatformAction{ProjectID: projectID, CampaignID: campaignID,
		Platform: platform, Action: op, TargetID: ruleID})
	if err != nil {
		return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "who asked for this change could not be recorded, so it was not made; nothing was changed on Meta. Try again"}
	}
	return finish, nil
}

// metaRuleOutcome is the outcome recorded for a rule write that ended with err.
func metaRuleOutcome(err error) model.PlatformActionOutcome {
	var we *model.MetaRuleWriteError
	switch {
	case err == nil:
		return model.PlatformActionDone
	case errors.As(err, &we) && we.OutcomeUnknown:
		return model.PlatformActionUnconfirmed
	}
	return model.PlatformActionFailed
}

func (s *BriefService) metaRuleChanged(ctx context.Context, projectID, campaignID, ruleID, outcome string) *briefs.MetaRuleChange {
	slog.InfoContext(ctx, "meta automated rule changed", "project_id", projectID, "campaign_id", campaignID, "rule_id", ruleID, "outcome", outcome)
	return &briefs.MetaRuleChange{CampaignID: campaignID, RuleID: ruleID, Outcome: outcome}
}

func metaRuleInvalid(err error) error {
	msg := err.Error()
	// The refusal's text is this service's own; what an outer layer added before it is not shown.
	if i := strings.Index(msg, meta.ErrRuleInvalid.Error()+": "); i >= 0 {
		msg = msg[i+len(meta.ErrRuleInvalid.Error())+2:]
	}
	return &briefs.BadRequestError{Code: "400", Message: "the rule is not valid: " + msg}
}

// classifyMetaRuleError maps a rule call's failure: its own sentinels and write outcome first, then the
// ad set levers' connection and ownership arms (classifyMetaAdSetError).
func (s *BriefService) classifyMetaRuleError(ctx context.Context, op, projectID, briefID, campaignID string, platform model.Provider, err error) error {
	bad := func(m string) error { return &briefs.BadRequestError{Code: "400", Message: m} }
	conflict := func(m string) error { return &briefs.ConflictError{Code: "409", Message: m} }
	unavailable := func(m string) error { return &briefs.ConnServiceUnavailableError{Code: "503", Message: m} }
	const nothing = "; nothing was changed on Meta"
	var we *model.MetaRuleWriteError
	switch {
	case errors.Is(err, domain.ErrMetaRulesUnsupported):
		return bad("automated rules are supported for Meta campaigns only")
	case errors.Is(err, meta.ErrRuleInvalid):
		return metaRuleInvalid(err)
	case errors.Is(err, domain.ErrMetaRuleInvalid):
		return bad("rule_id must be a Meta rule id: 1-32 digits without a leading zero")
	case errors.Is(err, ErrCampaignNotProvisioned):
		return conflict("campaign is not fully provisioned: it has no platform campaign id yet, so it has no rules")
	case errors.Is(err, domain.ErrMetaRuleNotOwned):
		return conflict("Meta does not report this rule as limited to this campaign in the connected ad account" + nothing)
	case errors.Is(err, domain.ErrMetaRuleDeleted):
		return conflict("the rule is already deleted on Meta" + nothing)
	case errors.Is(err, domain.ErrMetaRuleNotPausing):
		return conflict("only a rule that pauses can be turned on here; turn this one on in Meta Ads Manager" + nothing)
	case errors.Is(err, domain.ErrMetaRuleNameTaken):
		return conflict("this campaign already has a rule with that name; list-meta-rules shows it" + nothing)
	case errors.Is(err, domain.ErrMetaRuleLimit):
		return conflict(fmt.Sprintf("this campaign already has %d automated rules, the most this service adds; delete one first", meta.RulesPerCampaignMax))
	case errors.Is(err, meta.ErrAccountCurrencyUnresolvable):
		return conflict("the ad account's currency is not one this service can write an amount in; use conditions without an amount, or Meta Ads Manager" + nothing)
	case errors.Is(err, meta.ErrRuleListTooLarge):
		return conflict("the ad account has more automated rules than this service reads; use Meta Ads Manager")
	case errors.As(err, &we):
		slog.WarnContext(ctx, "meta automated rule write failed", "op", op, "project_id", projectID, "brief_id", briefID, "campaign_id", campaignID,
			"unconfirmed", we.OutcomeUnknown, "refused", we.Refused, "error", safeErrSummary(err))
		switch {
		case we.OutcomeUnknown:
			return unavailable("whether Meta applied the change to the automated rule is UNCONFIRMED; check list-meta-rules before trying again")
		case we.Conditions:
			return bad("Meta does not accept these conditions on a rule that pauses (" + we.Codes + "); use another metric" + nothing)
		case we.Refused && op == opCreateMetaRule:
			return bad("Meta refused the rule (" + we.Codes + ")" + nothing)
		case we.Refused:
			return unavailable("Meta refused the change to the automated rule (" + we.Codes + ")" + nothing)
		}
		return unavailable("the change could not be sent to Meta" + nothing)
	}
	verb := "change_rule"
	if op == opReadMetaRules {
		verb = "read_rules"
	}
	return s.classifyMetaAdSetError(ctx, verb, projectID, briefID, campaignID, platform, err)
}
