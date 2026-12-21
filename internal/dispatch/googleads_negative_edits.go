// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

var _ service.GoogleNegativesEditor = (*GoogleAdsDispatcher)(nil)

// maxGoogleNegativeRemovals bounds one removal, as the add's 60 bounds one add.
const maxGoogleNegativeRemovals = 60

// maxGoogleSharedNegativeLists is the most shared negative keyword lists a campaign may hold after
// a change, the create path's bound on the lists one create attaches.
const maxGoogleSharedNegativeLists = 20

// googleAdsNegativeKeywordRemoveEnabled reports whether this deployment opted in to the negative
// keyword edits (G29). Read per call, so it flips without a rebuild.
func googleAdsNegativeKeywordRemoveEnabled() bool {
	return os.Getenv(constants.EnvGoogleAdsNegativeKeywordRemoveEnabled) == "true"
}

// googleNegativesClient runs the guards every G29 call shares, in the order of the negative
// keyword add: provisioning, provenance (FAILS CLOSED: the customer is shared by every foundation,
// so a row that cannot prove its customer cannot prove the campaign id is its own), the connection,
// then the account match. It returns the client and the campaign's Google id.
func (d *GoogleAdsDispatcher) googleNegativesClient(ctx context.Context, op, projectID string, platform model.Provider, campaign *model.Campaign) (*googleads.Client, string, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, "", fmt.Errorf("%w: google ads campaign has no platform campaign id", domain.ErrCampaignNotProvisioned)
	}
	campaignID := strings.TrimSpace(campaign.PlatformCampaignID)
	if err := googleads.ValidateCampaignID(campaignID); err != nil {
		return nil, "", fmt.Errorf("%w: the recorded platform campaign id %q is not a Google Ads campaign id", domain.ErrCampaignNotProvisioned, campaign.PlatformCampaignID)
	}
	created := googleAdsCreationCustomerID(campaign)
	if created == "" {
		return nil, "", fmt.Errorf("%s: campaign %s does not record which ad account it was created under: %w",
			op, campaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	client, err := d.resolveGoogleAdsClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, "", err
	}
	if created != client.CustomerID() {
		return nil, "", fmt.Errorf("%s: campaign %s was created under customer %s but the project's current connection resolves to customer %s: %w",
			op, campaignID, created, client.CustomerID(), domain.ErrCampaignAccountMismatch)
	}
	return client, campaignID, nil
}

// ReadGoogleNegatives implements service.GoogleNegativesEditor: the campaign's live negative
// keyword criteria and attached shared negative keyword lists. A pure read, so not gated.
func (d *GoogleAdsDispatcher) ReadGoogleNegatives(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleCampaignNegatives, error) {
	const op = "read google ads negatives"
	client, campaignID, err := d.googleNegativesClient(ctx, op, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	kws, err := client.ListCampaignNegativeKeywords(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	lists, err := client.ListCampaignSharedNegativeKeywordLists(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	out := &model.GoogleCampaignNegatives{
		CampaignID:          campaign.ID,
		PlatformCampaignID:  campaignID,
		NegativeKeywords:    make([]model.GoogleNegativeKeyword, 0, len(kws)),
		SharedNegativeLists: make([]model.GoogleSharedNegativeList, 0, len(lists)),
	}
	for _, k := range kws {
		out.NegativeKeywords = append(out.NegativeKeywords, model.GoogleNegativeKeyword{
			CriterionID: k.CriterionID, Text: k.Text, MatchType: googleAdsMatchTypeLabel(k.MatchType),
		})
	}
	for _, l := range lists {
		out.SharedNegativeLists = append(out.SharedNegativeLists, model.GoogleSharedNegativeList{
			ResourceName: l.ResourceName, ID: l.ID, Name: l.Name,
		})
	}
	return out, nil
}

// RemoveGoogleNegativeKeywords implements service.GoogleNegativesEditor (G29): it removes
// negative keyword criteria from a live campaign this service created.
//
// Guard order — every refusal before the mutate changes nothing: the gate; the batch (1..60
// distinct numeric ids); the shared guards (googleNegativesClient); then a read of the campaign's
// live negatives, and every id must be one of them, so a positive keyword, another kind of
// criterion or another campaign's criterion can never be removed through this path.
//
// One atomic mutate, so every item shares one outcome: all APPLIED, all FAILED (NOT_SENT or
// REJECTED), or UNCONFIRMED, which is returned as an error because no item has a definite answer.
func (d *GoogleAdsDispatcher) RemoveGoogleNegativeKeywords(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, criterionIDs []string) ([]model.GoogleNegativeEditOutcome, error) {
	const op = "remove google ads negative keywords"
	if !googleAdsNegativeKeywordRemoveEnabled() {
		return nil, fmt.Errorf("%w: %s: %s must be \"true\"", domain.ErrGoogleNegativesUnsupported, op, constants.EnvGoogleAdsNegativeKeywordRemoveEnabled)
	}
	if len(criterionIDs) == 0 || len(criterionIDs) > maxGoogleNegativeRemovals {
		return nil, fmt.Errorf("%w: send 1 to %d criterion ids", domain.ErrGoogleNegativesInvalid, maxGoogleNegativeRemovals)
	}
	seen := make(map[string]bool, len(criterionIDs))
	for i, id := range criterionIDs {
		if googleads.ValidateCampaignID(id) != nil {
			return nil, fmt.Errorf("%w: criterion id %d is not a Google id", domain.ErrGoogleNegativesInvalid, i)
		}
		if seen[id] {
			return nil, fmt.Errorf("%w: criterion id %s is named twice", domain.ErrGoogleNegativesInvalid, id)
		}
		seen[id] = true
	}
	client, campaignID, err := d.googleNegativesClient(ctx, op, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	existing, err := client.ListCampaignNegativeKeywords(ctx, campaignID)
	if err != nil {
		// A pure read: nothing was written, so the failure is definite.
		return nil, fmt.Errorf("%s: read existing negative keywords: %w", op, err)
	}
	held := make(map[string]bool, len(existing))
	for _, e := range existing {
		held[e.CriterionID] = true
	}
	for _, id := range criterionIDs {
		if !held[id] {
			return nil, fmt.Errorf("%w: criterion %s is not a negative keyword of this campaign", domain.ErrGoogleNegativesInvalid, id)
		}
	}
	out := make([]model.GoogleNegativeEditOutcome, len(criterionIDs))
	for i, id := range criterionIDs {
		out[i].ID = id
	}
	mErr := client.RemoveCampaignNegativeKeywords(ctx, campaignID, criterionIDs)
	if err := applyGoogleNegativeEditOutcome(out, allIndexes(len(out)), mErr, false); err != nil {
		return nil, fmt.Errorf("%s for campaign %s: %w", op, campaignID, err)
	}
	return out, nil
}

// ChangeGoogleSharedNegativeLists implements service.GoogleNegativesEditor (G29): it attaches and
// detaches shared negative keyword lists on a live campaign this service created. The service has
// already required global_marketing_ops.
//
// Guard order — every refusal before the mutate changes nothing: the gate; the request (at least
// one list, at most 20 each way, no list named twice); the shared guards; the names (the create
// path's rules: shared sets of THIS customer); a read of the lists attached to the campaign — each
// detach must be one of them, and an attach already there is ALREADY_PRESENT and not sent; the
// 20-list bound after the change; then the create path's read that every new attach is an ENABLED
// NEGATIVE_KEYWORDS set of the customer.
//
// One atomic mutate, so every sent item shares one outcome.
func (d *GoogleAdsDispatcher) ChangeGoogleSharedNegativeLists(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, attach, detach []string) ([]model.GoogleNegativeEditOutcome, error) {
	const op = "change google ads shared negative keyword lists"
	if !googleAdsNegativeKeywordRemoveEnabled() {
		return nil, fmt.Errorf("%w: %s: %s must be \"true\"", domain.ErrGoogleNegativesUnsupported, op, constants.EnvGoogleAdsNegativeKeywordRemoveEnabled)
	}
	if len(attach)+len(detach) == 0 || len(attach) > maxGoogleSharedNegativeLists || len(detach) > maxGoogleSharedNegativeLists {
		return nil, fmt.Errorf("%w: name at least one list in total, and at most %d to attach and %d to detach", domain.ErrGoogleNegativesInvalid, maxGoogleSharedNegativeLists, maxGoogleSharedNegativeLists)
	}
	named := make(map[string]bool, len(attach)+len(detach))
	for _, l := range append(append([]string{}, attach...), detach...) {
		if named[l] {
			return nil, fmt.Errorf("%w: a shared negative keyword list is named twice", domain.ErrGoogleNegativesInvalid)
		}
		named[l] = true
	}
	client, campaignID, err := d.googleNegativesClient(ctx, op, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	for _, lists := range [][]string{attach, detach} {
		valid, vErr := client.ValidateSharedNegativeKeywordListNames(lists)
		if vErr != nil {
			return nil, fmt.Errorf("%w: %w", domain.ErrGoogleNegativesInvalid, vErr)
		}
		// The names are already distinct and trimmed by the design's pattern, so a change in
		// count or spelling means a name the validator rewrote: refused rather than sent under
		// another spelling than the result reports.
		if len(valid) != len(lists) {
			return nil, fmt.Errorf("%w: a shared negative keyword list is not in canonical form", domain.ErrGoogleNegativesInvalid)
		}
		for i := range lists {
			if valid[i] != lists[i] {
				return nil, fmt.Errorf("%w: a shared negative keyword list is not in canonical form", domain.ErrGoogleNegativesInvalid)
			}
		}
	}
	attached, err := client.ListCampaignSharedNegativeKeywordLists(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("%s: read attached lists: %w", op, err)
	}
	isAttached := make(map[string]bool, len(attached))
	for _, a := range attached {
		isAttached[a.ResourceName] = true
	}
	for _, l := range detach {
		if !isAttached[l] {
			return nil, fmt.Errorf("%w: shared negative keyword list %s is not attached to this campaign", domain.ErrGoogleNegativesInvalid, l)
		}
	}

	out := make([]model.GoogleNegativeEditOutcome, 0, len(attach)+len(detach))
	var sendAttach []string
	var sentAt []int
	definite := false
	for _, l := range attach {
		o := model.GoogleNegativeEditOutcome{ID: l, Action: model.SharedNegativeListAttach}
		if isAttached[l] {
			o.Outcome = model.KeywordOutcomeAlreadyPresent
			definite = true
		} else {
			sendAttach = append(sendAttach, l)
			sentAt = append(sentAt, len(out))
		}
		out = append(out, o)
	}
	for _, l := range detach {
		sentAt = append(sentAt, len(out))
		out = append(out, model.GoogleNegativeEditOutcome{ID: l, Action: model.SharedNegativeListDetach})
	}
	if len(sentAt) == 0 {
		return out, nil
	}
	if len(attached)-len(detach)+len(sendAttach) > maxGoogleSharedNegativeLists {
		return nil, fmt.Errorf("%w: %s: campaign %s holds %d", domain.ErrGoogleSharedNegativeListLimit, op, campaignID, len(attached))
	}
	if err := client.CheckSharedNegativeKeywordLists(ctx, sendAttach); err != nil {
		if _, refused := domain.AsPreflightRefusal(err); refused {
			return nil, fmt.Errorf("%w: %w", domain.ErrGoogleNegativesInvalid, err)
		}
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	mErr := client.ChangeCampaignSharedNegativeKeywordLists(ctx, campaignID, sendAttach, detach)
	if err := applyGoogleNegativeEditOutcome(out, sentAt, mErr, definite); err != nil {
		return nil, fmt.Errorf("%s for campaign %s: %w", op, campaignID, err)
	}
	return out, nil
}

// allIndexes is 0..n-1.
func allIndexes(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// applyGoogleNegativeEditOutcome stamps one atomic mutate's outcome onto every sent item (at
// sentAt): APPLIED when mErr is nil; UNCONFIRMED when the outcome is ambiguous; otherwise FAILED
// NOT_SENT when the request never left this process, or FAILED REJECTED. It returns an error
// only when the outcome is UNCONFIRMED and no item has a definite answer (definite reports
// whether one already does), so the service answers "verify before retrying" instead of a list
// of unknowns.
func applyGoogleNegativeEditOutcome(out []model.GoogleNegativeEditOutcome, sentAt []int, mErr error, definite bool) error {
	outcome, code := model.KeywordOutcomeApplied, ""
	if mErr != nil {
		if googleads.IsOutcomeUnconfirmed(mErr) {
			if !definite {
				return &unconfirmedKeywordLeverError{err: mErr}
			}
			outcome = model.KeywordOutcomeUnconfirmed
		} else {
			outcome, code = model.KeywordOutcomeFailed, model.KeywordTargetingErrRejected
			var na interface{ NotAttempted() bool }
			if errors.As(mErr, &na) && na.NotAttempted() {
				code = model.KeywordTargetingErrNotSent
			}
		}
	}
	for _, i := range sentAt {
		out[i].Outcome, out[i].ErrorCode = outcome, code
	}
	return nil
}
