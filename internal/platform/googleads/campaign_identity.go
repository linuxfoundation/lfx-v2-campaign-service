// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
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
//     created before #786 still finds its campaign. A campaign holding that name counts as ours
//     only when it carries no LFX label (a genuine pre-#786 campaign) or this slot's: the name is
//     caller text now, so another brief can compose it, and its campaign carries its own label.
//   - The label step can fail after the campaign exists. The create then returns the campaign as
//     a partial (campaign_created_setup_incomplete): the row keeps the campaign id and answers
//     "reconciliation required", so no retry re-dispatches it, and once the row is reconciled the
//     label is not needed (it only lets a CREATE recognise its own earlier attempt). Nothing here
//     claims an unlabelled campaign by inference: a later create meeting it is refused, naming the
//     campaign and the label an operator can attach if it is this brief's.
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
	// cleanName is set only with clean names OFF (no label) on a convention-named create: the
	// campaignName alone, which a create made while the flag was on may have named a campaign.
	// findOwnCampaign refuses a create whose clean name is held, by name alone, with no label call.
	cleanName string
}

// identityFor validates in.IdentityLabel and pairs it with the pre-#786 campaign name. It only
// applies to a campaign kind with a convention name: without a NameBase the legacy names keep
// their suffix and need no label.
func identityFor(kind string, in CampaignInput) (campaignIdentity, error) {
	if !isCampaignKind(kind) || !HasNameBase(in.NameBase) {
		return campaignIdentity{}, nil
	}
	if in.IdentityLabel == "" {
		// Clean names off (GOOGLE_ADS_CLEAN_CAMPAIGN_NAMES_ENABLED): the campaign keeps its suffix,
		// but a campaign of the bare campaignName may be one created while the flag was on.
		return campaignIdentity{cleanName: strings.Join(nameBaseParts(in.NameBase), " | ")}, nil
	}
	if err := validateIdentityLabel(in.IdentityLabel); err != nil {
		return campaignIdentity{}, err
	}
	parts := nameBaseParts(in.NameBase)
	if last := parts[len(parts)-1]; legacySuffixShape.MatchString(last) || briefIDSuffixShape.MatchString(last) {
		return campaignIdentity{}, domain.PreflightRefusalf("google-ads campaign creation not attempted: campaignName's last segment %q has the shape of a brief-id name suffix, so the campaign name could equal another brief's older campaign name; nothing was created — drop or reword that segment", last)
	}
	return campaignIdentity{label: in.IdentityLabel, legacyName: legacyCampaignName(kind, in)}, nil
}

// legacySuffixShape matches a pre-#786 name suffix segment: a brief id's first 12 hex characters,
// then an optional `-<channel>` and `-<slot>`. A convention name ending in such a segment is
// refused (identityFor), so a clean name never equals any brief's legacy `<base> | <suffix>` name,
// and the legacy-name lookup in findOwnCampaign can only meet a campaign this service named that
// way before #786, or one hand-named so, exactly as before #786.
var legacySuffixShape = regexp.MustCompile(`(?i)^[0-9a-f]{12}(-[a-z][a-z-]*)?(-[0-9]+)?$`)

// briefIDSuffixShape matches the last segment of a name composed WITHOUT a convention name: the
// full brief id, then an optional `-<slot>` (model.SlotNameSuffix). Refused for the same reason:
// a clean name ending so could equal another brief's `LFX | <kind> | … | <brief-id>` campaign,
// which that brief looks up by name alone.
var briefIDSuffixShape = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}(-[0-9]+)?$`)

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

// campaignNameHeldError refuses a create whose name is held by a campaign that is not this brief
// and slot's own. It is raised before any write, after read-only lookups, and its text is
// service-authored except for a campaign id read and validated from the account and the label
// this service composed, so it is operator-safe (domain.PreflightRefusal).
func campaignNameHeldError(channel, campaignID, label string) error {
	return domain.PreflightRefusalf("google-ads %s campaign creation not attempted: the campaign name is already used by campaign %s, which is not this brief's campaign for this channel and slot (it carries no LFX identity label, or another brief's or slot's); nothing was created — change the targeting so the name differs, or remove or rename campaign %s in Google Ads; if it is this brief's own campaign from an earlier attempt whose label step failed, attach the label %s to it in Google Ads and retry", channel, campaignID, campaignID, label)
}

// cleanNameHeldError refuses a create, with clean names off, whose campaignName alone is held by
// a live campaign: possibly this brief's, created while GOOGLE_ADS_CLEAN_CAMPAIGN_NAMES_ENABLED
// was on, so creating the suffixed one could run a second paid campaign beside it. Raised before
// any write; the campaign id is read and validated from the account, so it is operator-safe.
func cleanNameHeldError(channel, campaignID string) error {
	return domain.PreflightRefusalf("google-ads %s campaign creation not attempted: campaign %s already carries this campaignName without a brief-id suffix, and may be this brief's campaign from when clean campaign names were enabled (GOOGLE_ADS_CLEAN_CAMPAIGN_NAMES_ENABLED); nothing was created, so no second campaign runs beside it — check campaign %s in Google Ads, then remove or rename it, change the targeting so the name differs, or re-enable clean campaign names", channel, campaignID, campaignID)
}

// FindOwnCampaign returns the id and name of the campaign this create's earlier attempt left in
// the account, ("", "", nil) when there is none and the composed name is free, and an error
// otherwise. With no identity label (no convention name) it is FindCampaignByName on the composed
// name, as before #786. With one, see the section comment: the pre-#786 name first, then the clean
// name, each counting as this attempt's only when its labels say so. A name held by any other
// campaign is a refusal, never an absence. It only reads.
//
// The dispatcher's adoptExisting path calls it; refuseIfCampaignExists calls findOwnCampaign on
// every create, after the preflight has validated the identity.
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
		if err != nil || id != "" || identity.cleanName == "" || identity.cleanName == campaignName {
			return id, campaignName, err
		}
		// Clean names off: a live campaign holding the bare campaignName may be this slot's, created
		// while the flag was on. Its label cannot be read here (the label calls are unprobed), so it
		// is refused rather than adopted or duplicated by a second paid campaign.
		cleanID, err := c.FindCampaignByName(ctx, identity.cleanName)
		if err != nil {
			return "", "", err
		}
		if cleanID != "" {
			return "", "", cleanNameHeldError(channel, cleanID)
		}
		return "", campaignName, nil
	}
	if identity.legacyName != "" && identity.legacyName != campaignName {
		id, err := c.FindCampaignByName(ctx, identity.legacyName)
		if err != nil {
			return "", "", err
		}
		if id != "" {
			// A pre-#786 campaign carries no label; one carrying another LFX label is another
			// brief's, whose caller text happened to compose this row's old name.
			ours, hasLFX, err := c.campaignIdentityLabels(ctx, id, identity.label)
			if err != nil {
				return "", "", err
			}
			if ours || !hasLFX {
				return id, identity.legacyName, nil
			}
			return "", "", campaignNameHeldError(channel, id, identity.label)
		}
	}
	id, err := c.FindCampaignByName(ctx, campaignName)
	if err != nil || id == "" {
		return "", "", err
	}
	ours, _, err := c.campaignIdentityLabels(ctx, id, identity.label)
	if err != nil {
		return "", "", err
	}
	if ours {
		return id, campaignName, nil
	}
	return "", "", campaignNameHeldError(channel, id, identity.label)
}

// campaignIdentityLabels reads campaign id's labels and reports whether one is label and whether
// any is an LFX identity label.
func (c *Client) campaignIdentityLabels(ctx context.Context, campaignID, label string) (ours, hasLFX bool, err error) {
	labels, err := c.campaignLabelNames(ctx, campaignID)
	if err != nil {
		return false, false, err
	}
	for _, l := range labels {
		if l == label {
			ours = true
		}
		if strings.HasPrefix(l, identityLabelPrefix) {
			hasLFX = true
		}
	}
	return ours, hasLFX, nil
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
		// A row with no label name or resource name cannot say which label it is, so it cannot
		// support "this campaign carries no LFX label" either.
		if row.Label.Name == "" || row.Label.ResourceName == "" {
			return nil, fmt.Errorf("google-ads campaign labels: a label row for campaign %s carries no label name or resource name; refusing to read its labels as complete", campaignID)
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

// ensureIdentityLabel returns the resource name of the label called name, creating it when the
// account has none. It runs only after this create's campaign exists (labelCreatedCampaign), so an
// attempt that failed earlier leaves no label behind. A create that may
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
	// The exact CampaignLabel name for THIS pair, customers/{c}/campaignLabels/{campaign}~{label}:
	// a response naming another campaign or label does not confirm the attach that was asked for.
	if want := c.customerPath("campaignLabels/" + resourceID(campaignResource) + "~" + resourceID(labelResource)); rn != want {
		return fmt.Errorf("campaign label attach answered %q, not %q; the attach of this label to this campaign is unconfirmed", rn, want)
	}
	return nil
}

// labelCreatedCampaign finds or creates the identity label and attaches it to a campaign this
// attempt just created. It is the first step after the campaign, so a failure leaves nothing else
// built on it, and the campaign is returned as a partial (campaign_created_setup_incomplete): the
// row keeps its id for reconciliation, which needs no label.
func (c *Client) labelCreatedCampaign(ctx context.Context, channel, campaignResource, campaignID string, identity campaignIdentity) (string, error) {
	if identity.label == "" {
		return "", nil
	}
	labelResource, err := c.ensureIdentityLabel(ctx, identity.label)
	if err == nil {
		err = c.attachCampaignLabel(ctx, campaignResource, labelResource)
	}
	if err != nil {
		return "", fmt.Errorf("google-ads %s campaign %s was created (PAUSED) but its LFX identity label %q could not be attached, so nothing else was built on it: %w — the campaign is kept on this row for reconciliation; a later create of this name refuses it as unlabelled unless the label is attached to it in Google Ads, or the campaign is removed", channel, campaignID, identity.label, err)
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
	return "no enabled or paused campaign held the name when it was checked just before this create, so a removed campaign may still hold it or one was created since (another channel or slot of this event sent the same name at the same moment); the budget this attempt created or reused is unattached and accrues no spend — remove it in Google Ads, check campaigns of this name (removed ones included), then change the targeting so the name differs"
}
