// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// ---------------------------------------------------------------------------
// Campaign identity by label (#786).
//
// Before #786 a convention-named campaign carried a 9th name segment, the brief id's first 12 hex
// characters plus the channel and slot, and that suffix did four jobs: account uniqueness, retry
// safety, name-keyed identity (the pre-write check and adoptExisting) and slot separation. LF Ads
// asked for names of exactly 8 segments, so the campaign's own name is now the caller's convention
// name unchanged and the identity moves to a Google Ads label, `lfx:<brief-id>:<channel>:<slot>`,
// attached right after the campaign is created.
//
// Whenever a campaign of the composed name exists, the label decides what it is:
//
//   - it carries THIS brief, channel and slot's label: our earlier attempt. The create reports it
//     as campaign_name_taken, and adoptExisting adopts it, exactly as a suffixed name did.
//   - it carries no LFX label or another one: someone else's campaign. The create is refused
//     before any write, naming the campaign, because Google would refuse the name anyway
//     (DUPLICATE_CAMPAIGN_NAME) and a refusal with a reason beats an orphaned budget.
//
// Two compatibility rules:
//
//   - The pre-#786 suffixed name (legacyCampaignName) is looked up first, so a retry of a row
//     created before #786 still finds its campaign, which carries no label.
//   - The label step can fail after the campaign exists. The create then returns the campaign as
//     a partial (campaign_created_setup_incomplete), and a later create of the same brief and slot
//     recognises the unlabelled campaign as its own when the account holds this slot's label
//     attached to NO campaign (removed ones included) and the campaign carries no LFX label. That
//     is evidence of a created campaign, not merely of an attempt, because the label is created
//     only AFTER this slot's campaign create has succeeded (labelCreatedCampaign), never before
//     the budget: an attempt that failed before or at the campaign step leaves no label behind.
//     The check then attaches the label, so the next answer is the ordinary labelled one. The one
//     residual: that campaign removed, and a hand-built campaign of the identical name created
//     in its place, before the retry. If the label could not even be created, nothing marks the
//     campaign as ours and the retry refuses it, naming it, for an operator to decide.
//
// REMOVED campaigns never match (FindCampaignByName drops them). Whether Google still counts a
// removed campaign's name toward DUPLICATE_CAMPAIGN_NAME has not been probed, so the campaign-step
// refusal says that it may (duplicateCampaignNameHint) rather than assume an earlier attempt.
// ---------------------------------------------------------------------------

// identityLabelPrefix starts every label this service puts on a campaign. A campaign carrying a
// label with this prefix belongs to some LFX brief and slot.
const identityLabelPrefix = "lfx:"

// maxLabelNameRunes is Google's limit on Label.name (1 to 80 characters).
const maxLabelNameRunes = 80

// campaignIdentity is what a create knows about the campaign its own earlier attempt would have
// left: the label that names this brief, channel and slot, and the name that attempt composed
// before #786. Both are empty on a create with no identity label, which keeps the pre-#786 rule
// (the name alone is the identity).
type campaignIdentity struct {
	label      string
	legacyName string
}

// identityFor validates in.IdentityLabel and pairs it with the pre-#786 campaign name. It only
// applies to a campaign kind with a convention name: without a NameBase the legacy names keep
// their suffix and need no label.
func identityFor(kind string, in CampaignInput) (campaignIdentity, error) {
	if in.IdentityLabel == "" || !isCampaignKind(kind) || !HasNameBase(in.NameBase) {
		return campaignIdentity{}, nil
	}
	if err := validateIdentityLabel(in.IdentityLabel); err != nil {
		return campaignIdentity{}, err
	}
	return campaignIdentity{label: in.IdentityLabel, legacyName: legacyCampaignName(kind, in)}, nil
}

// validateIdentityLabel refuses a label Google would refuse or this service could not recognise
// as its own. The dispatcher composes it, so a refusal here is a defect, raised before any request.
func validateIdentityLabel(label string) error {
	if !strings.HasPrefix(label, identityLabelPrefix) || len(label) == len(identityLabelPrefix) {
		return fmt.Errorf("google-ads: identity label %q must start with %q and name a brief", label, identityLabelPrefix)
	}
	if n := utf8.RuneCountInString(label); n > maxLabelNameRunes {
		return fmt.Errorf("google-ads: identity label %q is %d characters, over Google's %d-character label name limit", label, n, maxLabelNameRunes)
	}
	if _, err := gaqlNameLiteral("label", label); err != nil {
		return err
	}
	return nil
}

// legacyCampaignName is the campaign name the same input composed before #786: the convention name
// followed by the brief-id suffix.
func legacyCampaignName(kind string, in CampaignInput) string {
	legacy := in
	legacy.IdentityLabel = ""
	return ComposeName(kind, legacy)
}

// campaignNameHeldError refuses a create whose clean name is held by a campaign that is not this
// brief and slot's own. It is raised before any write, after read-only lookups, and its text is
// service-authored except for a campaign id read and validated from the account, so it is
// operator-safe (domain.PreflightRefusal).
func campaignNameHeldError(channel, campaignID string) error {
	return domain.PreflightRefusalf("google-ads %s campaign creation not attempted: the campaign name is already used by campaign %s, which is not this brief's campaign for this channel and slot (it carries no LFX identity label, or another brief's or slot's); nothing was created — change the targeting so the name differs, or remove or rename campaign %s in Google Ads", channel, campaignID, campaignID)
}

// FindOwnCampaign returns the id and name of the campaign this create's earlier attempt left in
// the account, ("", "", nil) when there is none and the composed name is free, and an error
// otherwise. With no identity label (no convention name) it is FindCampaignByName on the composed
// name, as before #786. With one, see the section comment: the pre-#786 name first, then the clean
// name, which counts as this attempt's only when it carries this slot's label (or the fail-safe
// recognises it and labels it). A clean name held by any other campaign is a refusal, never an
// absence.
//
// The dispatcher's adoptExisting path calls it; refuseIfCampaignExists calls it on every create.
func (c *Client) FindOwnCampaign(ctx context.Context, kind string, in CampaignInput) (id, name string, err error) {
	identity, err := identityFor(kind, in)
	if err != nil {
		return "", "", err
	}
	return c.findOwnCampaign(ctx, channelForKind(kind), ComposeName(kind, in), identity)
}

func (c *Client) findOwnCampaign(ctx context.Context, channel, campaignName string, identity campaignIdentity) (string, string, error) {
	if identity.label == "" {
		id, err := c.FindCampaignByName(ctx, campaignName)
		return id, campaignName, err
	}
	if identity.legacyName != "" && identity.legacyName != campaignName {
		id, err := c.FindCampaignByName(ctx, identity.legacyName)
		if err != nil {
			return "", "", err
		}
		if id != "" {
			return id, identity.legacyName, nil
		}
	}
	id, err := c.FindCampaignByName(ctx, campaignName)
	if err != nil || id == "" {
		return "", "", err
	}
	labels, err := c.campaignLabelNames(ctx, id)
	if err != nil {
		return "", "", err
	}
	hasLFX := false
	for _, l := range labels {
		if l == identity.label {
			return id, campaignName, nil
		}
		if strings.HasPrefix(l, identityLabelPrefix) {
			hasLFX = true
		}
	}
	if !hasLFX {
		// The fail-safe for a label step that failed after the campaign was created.
		labelResource, err := c.findIdentityLabel(ctx, identity.label)
		if err != nil {
			return "", "", err
		}
		if labelResource != "" {
			attached, err := c.labelHasCampaigns(ctx, labelResource)
			if err != nil {
				return "", "", err
			}
			if !attached {
				if err := c.attachCampaignLabel(ctx, c.customerPath("campaigns/"+id), labelResource); err != nil {
					return "", "", fmt.Errorf("google-ads %s campaign %s holds the name and looks like this brief and slot's earlier attempt (unlabelled, and label %q is on no campaign), but the label could not be attached, so nothing was created — retry to attach it: %w", channel, id, identity.label, err)
				}
				return id, campaignName, nil
			}
		}
	}
	return "", "", campaignNameHeldError(channel, id)
}

// channelForKind is the channel word the create path's messages use for a campaign kind.
func channelForKind(kind string) string {
	switch kind {
	case CampaignKindDemandGen:
		return "demand gen"
	case CampaignKindPerformanceMax:
		return "performance max"
	case CampaignKindVideo:
		return "video"
	case CampaignKindDisplay:
		return "display"
	}
	return "search"
}

// labelRow is one row of the label and campaign_label queries below.
type labelRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	Label struct {
		ResourceName string `json:"resourceName"`
		Name         string `json:"name"`
		Status       string `json:"status"`
	} `json:"label"`
}

func decodeLabelRows(rows []json.RawMessage, what string) ([]labelRow, error) {
	out := make([]labelRow, 0, len(rows))
	for _, raw := range rows {
		if !utf8.Valid(raw) || hasUnpairedSurrogateEscape(raw) || hasDuplicateKeys(raw) {
			return nil, fmt.Errorf("google-ads %s: a result row cannot be decoded intact; refusing to trust it", what)
		}
		var row labelRow
		if err := json.Unmarshal(raw, &row); err != nil {
			// A 2xx row that cannot be decoded is not a non-match; see FindCampaignByName.
			return nil, fmt.Errorf("google-ads %s: decoding result row: %w", what, err)
		}
		out = append(out, row)
	}
	return out, nil
}

// campaignLabelNames returns the names of the labels attached to campaign id. A row naming
// another campaign fails the read: the filter was not honoured, and a label it carries could be
// read as this campaign's.
func (c *Client) campaignLabelNames(ctx context.Context, campaignID string) ([]string, error) {
	if canonicalCampaignID(campaignID) == "" {
		return nil, fmt.Errorf("google-ads campaign labels: %q is not a campaign id", campaignID)
	}
	raw, err := c.gaqlSearch(ctx, "SELECT campaign.id, label.resource_name, label.name FROM campaign_label WHERE campaign.id = "+campaignID)
	if err != nil {
		return nil, fmt.Errorf("google-ads campaign labels of campaign %s: %w", campaignID, err)
	}
	rows, err := decodeLabelRows(raw, "campaign labels")
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.Campaign.ID != campaignID {
			return nil, fmt.Errorf("google-ads campaign labels: the query for campaign %s returned a row for campaign %q; refusing to trust this response", campaignID, row.Campaign.ID)
		}
		names = append(names, row.Label.Name)
	}
	return names, nil
}

// findIdentityLabel returns the resource name of the ENABLED label called name, or "" when the
// account holds none. Same fail-closed rules as FindCampaignByName: a row of another name, a
// malformed resource name or two enabled labels of the name fail the read.
func (c *Client) findIdentityLabel(ctx context.Context, name string) (string, error) {
	literal, err := gaqlNameLiteral("label", name)
	if err != nil {
		return "", err
	}
	raw, err := c.gaqlSearch(ctx, "SELECT label.resource_name, label.name, label.status FROM label WHERE label.name = "+literal)
	if err != nil {
		return "", fmt.Errorf("google-ads label lookup: %w", err)
	}
	rows, err := decodeLabelRows(raw, "label lookup")
	if err != nil {
		return "", err
	}
	var found string
	for _, row := range rows {
		if row.Label.Name != name {
			return "", fmt.Errorf("google-ads label lookup: the query for %q returned a label named %q; refusing to trust this response", name, row.Label.Name)
		}
		if err := c.validateResourceKind("labels", row.Label.ResourceName, true); err != nil {
			return "", fmt.Errorf("google-ads label lookup: %w", err)
		}
		if row.Label.Status != "ENABLED" {
			continue
		}
		if found != "" && found != row.Label.ResourceName {
			return "", fmt.Errorf("google-ads label lookup: two enabled labels are named %q (%s, %s)", name, found, row.Label.ResourceName)
		}
		found = row.Label.ResourceName
	}
	return found, nil
}

// labelHasCampaigns reports whether any campaign, removed ones included, carries labelResource.
// Removed ones count on purpose: the fail-safe may only claim a campaign for a slot whose label is
// on nothing at all.
func (c *Client) labelHasCampaigns(ctx context.Context, labelResource string) (bool, error) {
	if err := c.validateResourceKind("labels", labelResource, true); err != nil {
		return false, err
	}
	raw, err := c.gaqlSearch(ctx, "SELECT campaign.id FROM campaign_label WHERE campaign_label.label = '"+labelResource+"'")
	if err != nil {
		return false, fmt.Errorf("google-ads label %s campaigns: %w", labelResource, err)
	}
	return len(raw) > 0, nil
}

// ensureIdentityLabel returns the resource name of the label called name, creating it when the
// account has none. It runs only after this create's campaign exists (labelCreatedCampaign), which
// is what lets the fail-safe read the label's existence as a created campaign. A create that may
// have landed (ambiguous, a duplicate from a concurrent attempt, or a 2xx without a usable resource
// name) is resolved by reading the label back.
func (c *Client) ensureIdentityLabel(ctx context.Context, name string) (string, error) {
	if found, err := c.findIdentityLabel(ctx, name); err != nil || found != "" {
		return found, err
	}
	req := mutateRequest{Operations: []mutateOperation{{Create: struct {
		Name string `json:"name"`
	}{Name: name}}}}
	resp, err := c.doRequest(ctx, http.MethodPost, c.customerPath("labels:mutate"), req, false)
	if err == nil {
		rn, _, perr := firstResourceName(resp)
		if perr == nil {
			if verr := c.validateResourceKind("labels", rn, true); verr == nil {
				return rn, nil
			}
		}
	}
	// Failed, or answered without a usable resource name: the label may exist all the same.
	if err == nil {
		err = errors.New("the create answered 2xx without a usable label resource name")
	}
	found, ferr := c.findIdentityLabel(ctx, name)
	if ferr != nil {
		return "", errors.Join(fmt.Errorf("google-ads identity label %q could not be created: %w", name, err), fmt.Errorf("and reading it back failed: %w", ferr))
	}
	if found == "" {
		return "", fmt.Errorf("google-ads identity label %q could not be created (and no such label exists): %w", name, err)
	}
	return found, nil
}

// attachCampaignLabel attaches labelResource to campaignResource (campaignLabels:mutate).
func (c *Client) attachCampaignLabel(ctx context.Context, campaignResource, labelResource string) error {
	if err := c.validateCampaignResource(campaignResource); err != nil {
		return err
	}
	req := mutateRequest{Operations: []mutateOperation{{Create: struct {
		Campaign string `json:"campaign"`
		Label    string `json:"label"`
	}{Campaign: campaignResource, Label: labelResource}}}}
	resp, err := c.doRequest(ctx, http.MethodPost, c.customerPath("campaignLabels:mutate"), req, false)
	if err != nil {
		return err
	}
	rn, _, err := firstResourceName(resp)
	if err != nil {
		return fmt.Errorf("campaign label attach answered 2xx without a usable resource name (it may be attached): %w", err)
	}
	return c.validateResourceKind("campaignLabels", rn, false)
}

// labelCreatedCampaign finds or creates the identity label and attaches it to a campaign this
// attempt just created. It is the first step after the campaign, so a failure leaves nothing else
// built on it. The campaign is
// returned as a partial (campaign_created_setup_incomplete); a later create of this brief and slot
// recognises it and attaches the label (see findOwnCampaign's fail-safe).
func (c *Client) labelCreatedCampaign(ctx context.Context, channel, campaignResource, campaignID string, identity campaignIdentity) (string, error) {
	if identity.label == "" {
		return "", nil
	}
	labelResource, err := c.ensureIdentityLabel(ctx, identity.label)
	if err == nil {
		err = c.attachCampaignLabel(ctx, campaignResource, labelResource)
	}
	if err != nil {
		return "", fmt.Errorf("google-ads %s campaign %s was created (PAUSED) but its LFX identity label %q could not be attached, so nothing else was built on it: %w — a later create of this brief and slot finds the campaign by name and attaches the label; or remove the campaign in Google Ads", channel, campaignID, identity.label, err)
	}
	return fmt.Sprintf("Identity label attached: %s", identity.label), nil
}

// duplicateCampaignNameHint is the clause a channel's DUPLICATE_CAMPAIGN_NAME refusal gives for
// why the name was taken. With an identity label the pre-write check found no enabled or paused
// campaign of the name that was not this attempt's own, so the holder is either a REMOVED campaign
// (if Google counts those, which is unprobed) or one created in between.
func duplicateCampaignNameHint(identity campaignIdentity) string {
	if identity.label == "" {
		return "a prior attempt likely created it; verify in Google Ads before retrying"
	}
	return "no enabled or paused campaign held the name when it was checked just before this create, so a removed campaign may still hold it or one was created since; check Google Ads (removed campaigns included), then change the targeting or rename that campaign"
}
