// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// monitorCreativeChunk is how many campaigns one creatives finder call names in its campaigns
// List(). Fifty Rest.li-encoded sponsoredCampaign URNs keep the query near 2.5 KB, well inside
// any URL limit on the path to LinkedIn.
const monitorCreativeChunk = 50

// monitorCreativeMaxCalls bounds the creatives finder calls one monitor read spends on creative
// counts, pages included. A finder page holds up to maxCreativesPageSize creatives, so the bound
// covers a few thousand creatives across the account's ACTIVE campaigns; past it the remaining
// campaigns are left unknown rather than the read growing with the account.
const monitorCreativeMaxCalls = 20

// errCreativeListingUntrusted marks a creatives listing countCreativesByCampaign refused to count
// from: a response that repeats a key, is not of the expected shape, omits its metadata, names a
// campaign it was not asked about, or never ends. errCreativeCallBudget marks a listing that did
// not end within the calls left of monitorCreativeMaxCalls. Both exist only so the log line can
// name the failure with a fixed token (creativeCountsFailureReason).
var (
	errCreativeListingUntrusted = errors.New("creatives listing could not be trusted")
	errCreativeCallBudget       = errors.New("creatives listing did not end within the call budget")
)

// creativeCountsFailureReason names why a creatives read failed, from a fixed vocabulary, for the
// log line in FillCreativeCounts. The error itself is never logged: doMonitorGET surfaces credential
// defects (ErrCredentialsExpired, ErrApplicationCredentialsInvalid, ErrTokenRequestRejected) whose
// text names the connection, and an upstream error that quotes LinkedIn's body. The three
// credential tokens are the strings the service layer's unusableConnectionReason logs for the same
// sentinels, in its order, so one grep finds a connection defect whichever read hit it.
func creativeCountsFailureReason(err error) string {
	var ae *apiError
	var te *transportError
	switch {
	case errors.Is(err, ErrTokenRequestRejected):
		return "token_request_rejected"
	case errors.Is(err, ErrApplicationCredentialsInvalid):
		return "application_credentials_invalid"
	case errors.Is(err, ErrCredentialsExpired):
		return "credentials_expired"
	case errors.Is(err, errCreativeListingUntrusted):
		return "listing_untrusted"
	case errors.Is(err, errCreativeCallBudget):
		return "call_budget_exhausted"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "request_canceled"
	case errors.As(err, &ae):
		return "upstream_status"
	case errors.As(err, &te):
		return "upstream_unreadable"
	default:
		return "unclassified"
	}
}

// creativeCountsStatus is the HTTP status LinkedIn answered a failed creatives read with, 0 when it
// did not answer. A number, so it can be logged beside the reason without any upstream text. A 401
// arrives as a credentialsExpiredError carrying LinkedIn's status, which tells a rejected request
// apart from a credential check that failed before anything was sent.
func creativeCountsStatus(err error) int {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.StatusCode
	}
	var ce *credentialsExpiredError
	if errors.As(err, &ce) {
		return ce.StatusCode
	}
	return 0
}

// untrustedListing is a countCreativesByCampaign refusal: errCreativeListingUntrusted with what was
// wrong.
func untrustedListing(what string) error {
	return fmt.Errorf("count creatives: %w: %s", errCreativeListingUntrusted, what)
}

// FillCreativeCounts sets CreativeCount on every ACTIVE row that was read trustworthily, from the
// creatives finder (GET /adAccounts/{id}/creatives?q=criteria) naming up to monitorCreativeChunk
// campaigns per call (#693). The rule engine raises the HIGH "No ad creatives" item from it; the
// legacy BFF raised the same item from a per-campaign pivot=CREATIVE analytics read, which also
// counted a campaign whose creatives had simply not delivered in the window as having none.
//
// It is best-effort, like fillSpendBeforeWindow: the monitor's own reads have already succeeded,
// so a failed or untrusted listing is logged and leaves that chunk's CreativeCount nil (unknown),
// never zero. A false "No ad creatives" on a campaign that is serving is worse than no item.
// PAUSED campaigns are not read: the rule is only about ACTIVE ones.
//
// The same elements also carry each creative's review and serving status, which it summarises
// into CreativeReview on every row it sets a non-zero CreativeCount on (#874), at no extra call.
func (c *Client) FillCreativeCounts(ctx context.Context, accountID string, rows []AccountCampaignRow) {
	if ValidateAccountID(accountID) != nil {
		return
	}
	var need []int
	for i, r := range rows {
		// A row whose element identityjson refused is skipped as a failed one is: its id and status
		// may be the last of a repeated key, so a zero count could name the wrong campaign or one
		// that is not ACTIVE. Its count stays nil (unknown).
		if r.Status == StatusActive && !r.FetchFailed && !r.identityUntrusted && ValidateCampaignID(r.CampaignID) == nil {
			need = append(need, i)
		}
	}
	calls := 0
	for start := 0; start < len(need); start += monitorCreativeChunk {
		if calls >= monitorCreativeMaxCalls || ctx.Err() != nil {
			slog.WarnContext(ctx, "linkedin monitor: creative counts were not read for every ACTIVE campaign; the rest get no \"No ad creatives\" check",
				"account_id", accountID, "campaigns_unread", len(need)-start, "calls", calls)
			return
		}
		chunk := need[start:min(start+monitorCreativeChunk, len(need))]
		ids := make([]string, len(chunk))
		for j, i := range chunk {
			ids[j] = rows[i].CampaignID
		}
		counts, reviews, used, err := c.countCreativesByCampaign(ctx, accountID, ids, monitorCreativeMaxCalls-calls)
		calls += used
		if err != nil {
			slog.WarnContext(ctx, "linkedin monitor: creative counts were not read; these ACTIVE campaigns get no \"No ad creatives\" check",
				"account_id", accountID, "campaigns", len(ids),
				"reason", creativeCountsFailureReason(err), "status", creativeCountsStatus(err))
			continue
		}
		for j, i := range chunk {
			n := counts[ids[j]]
			rows[i].CreativeCount = &n
			rows[i].CreativeReview = summarizeCreativeReview(reviews[ids[j]])
		}
	}
}

// countCreativesByCampaign walks the creatives finder for campaignIDs (each a validated campaign
// id) and returns how many distinct creatives each holds, a campaign with none absent from the
// map, each campaign's creatives' review and serving status read from the same elements (#874;
// see creativeStatus), and the calls it spent. It spends at most budget calls.
//
// Only a complete, trusted enumeration counts, because a campaign is reported as having no
// creatives by its ABSENCE: every page must pass identityjson and carry its metadata block, every
// element must carry a usable creative id and name one of the campaigns asked for, and the cursor
// must end within the budget without repeating. Anything else is an error, which leaves every
// campaign in the chunk unknown.
func (c *Client) countCreativesByCampaign(ctx context.Context, accountID string, campaignIDs []string, budget int) (map[string]int, map[string][]model.LinkedInCreativeStatus, int, error) {
	const campaignPrefix = "urn:li:sponsoredCampaign:"
	asked := make(map[string]struct{}, len(campaignIDs))
	urns := make([]string, len(campaignIDs))
	for i, id := range campaignIDs {
		asked[id] = struct{}{}
		urns[i] = restliEncode(campaignPrefix + id)
	}
	path := "adAccounts/" + accountID + "/creatives"
	counts := make(map[string]int)
	reviews := make(map[string][]model.LinkedInCreativeStatus)
	creativeCampaign := make(map[string]string)
	seenTokens := make(map[string]struct{})
	pageToken := ""
	calls := 0
	for {
		if calls >= budget {
			return nil, nil, calls, fmt.Errorf("count creatives: %w: %d calls were left of the %d one monitor read allows", errCreativeCallBudget, budget, monitorCreativeMaxCalls)
		}
		// The same finder and parameters as queryCreativeURNs, with several campaigns in the
		// List(): "campaigns" is in preEncodedParams, so the encoded URNs and the commas between
		// them reach LinkedIn verbatim.
		params := map[string]string{
			"q":         "criteria",
			"campaigns": "List(" + strings.Join(urns, ",") + ")",
			"pageSize":  strconv.Itoa(maxCreativesPageSize),
		}
		if pageToken != "" {
			params["pageToken"] = pageToken
		}
		calls++
		var page json.RawMessage
		if err := c.doMonitorGET(ctx, path, params, &page); err != nil {
			return nil, nil, calls, fmt.Errorf("count creatives: %w", err)
		}
		if err := identityjson.Check(page); err != nil {
			return nil, nil, calls, fmt.Errorf("%w: %w", untrustedListing("the response repeats a key"), err)
		}
		var resp struct {
			// The id fields are responseElement's, so creativeURN reads the id from whichever
			// form the finder returned it in, as queryCreativeURNs does.
			Elements *[]struct {
				responseElement
				creativeReviewFields
				Campaign string `json:"campaign"`
			} `json:"elements"`
			Metadata *linkedInMetadata `json:"metadata"`
		}
		if err := json.Unmarshal(page, &resp); err != nil {
			return nil, nil, calls, untrustedListing("response is not a creatives page of the expected shape")
		}
		if resp.Elements == nil {
			return nil, nil, calls, untrustedListing("response has no elements field")
		}
		for _, el := range *resp.Elements {
			creative := creativeURN(el.responseElement)
			if creative == "" {
				return nil, nil, calls, untrustedListing("an element has no usable creative id")
			}
			campaignID, ok := strings.CutPrefix(strings.TrimSpace(el.Campaign), campaignPrefix)
			if _, wanted := asked[campaignID]; !ok || !wanted {
				return nil, nil, calls, untrustedListing("creative " + creative + " names no campaign this read asked for")
			}
			if prev, dup := creativeCampaign[creative]; dup {
				if prev != campaignID {
					return nil, nil, calls, untrustedListing("creative " + creative + " is listed under two campaigns")
				}
				continue
			}
			creativeCampaign[creative] = campaignID
			counts[campaignID]++
			reviews[campaignID] = append(reviews[campaignID],
				creativeStatus(strings.TrimPrefix(creative, "urn:li:sponsoredCreative:"), el.creativeReviewFields))
		}
		if resp.Metadata == nil {
			return nil, nil, calls, untrustedListing("response has no metadata; cannot confirm every creative was enumerated")
		}
		next := resp.Metadata.NextPageToken
		if next == "" {
			return counts, reviews, calls, nil
		}
		if _, dup := seenTokens[next]; dup {
			return nil, nil, calls, untrustedListing("the listing did not terminate (repeated page cursor)")
		}
		seenTokens[next] = struct{}{}
		pageToken = next
	}
}
