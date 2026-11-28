// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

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
func (c *Client) FillCreativeCounts(ctx context.Context, accountID string, rows []AccountCampaignRow) {
	if ValidateAccountID(accountID) != nil {
		return
	}
	var need []int
	for i, r := range rows {
		if r.Status == StatusActive && !r.FetchFailed && ValidateCampaignID(r.CampaignID) == nil {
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
		counts, used, err := c.countCreativesByCampaign(ctx, accountID, ids, monitorCreativeMaxCalls-calls)
		calls += used
		if err != nil {
			slog.WarnContext(ctx, "linkedin monitor: creative counts were not read; these ACTIVE campaigns get no \"No ad creatives\" check",
				"account_id", accountID, "campaigns", len(ids), "error", err)
			continue
		}
		for j, i := range chunk {
			n := counts[ids[j]]
			rows[i].CreativeCount = &n
		}
	}
}

// countCreativesByCampaign walks the creatives finder for campaignIDs (each a validated campaign
// id) and returns how many distinct creatives each holds, a campaign with none absent from the
// map, and the calls it spent. It spends at most budget calls.
//
// Only a complete, trusted enumeration counts, because a campaign is reported as having no
// creatives by its ABSENCE: every page must pass identityjson and carry its metadata block, every
// element must carry a usable creative id and name one of the campaigns asked for, and the cursor
// must end within the budget without repeating. Anything else is an error, which leaves every
// campaign in the chunk unknown.
func (c *Client) countCreativesByCampaign(ctx context.Context, accountID string, campaignIDs []string, budget int) (map[string]int, int, error) {
	const campaignPrefix = "urn:li:sponsoredCampaign:"
	asked := make(map[string]struct{}, len(campaignIDs))
	urns := make([]string, len(campaignIDs))
	for i, id := range campaignIDs {
		asked[id] = struct{}{}
		urns[i] = restliEncode(campaignPrefix + id)
	}
	path := "adAccounts/" + accountID + "/creatives"
	counts := make(map[string]int)
	creativeCampaign := make(map[string]string)
	seenTokens := make(map[string]struct{})
	pageToken := ""
	calls := 0
	for {
		if calls >= budget {
			return nil, calls, fmt.Errorf("count creatives: the listing did not end within the %d calls left of the %d one monitor read allows", budget, monitorCreativeMaxCalls)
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
			return nil, calls, fmt.Errorf("count creatives: %w", err)
		}
		if err := identityjson.Check(page); err != nil {
			return nil, calls, fmt.Errorf("count creatives: the response could not be trusted: %w", err)
		}
		var resp struct {
			// The id fields are responseElement's, so creativeURN reads the id from whichever
			// form the finder returned it in, as queryCreativeURNs does.
			Elements *[]struct {
				responseElement
				Campaign string `json:"campaign"`
			} `json:"elements"`
			Metadata *linkedInMetadata `json:"metadata"`
		}
		if err := json.Unmarshal(page, &resp); err != nil {
			return nil, calls, fmt.Errorf("count creatives: response is not a creatives page of the expected shape")
		}
		if resp.Elements == nil {
			return nil, calls, fmt.Errorf("count creatives: response has no elements field")
		}
		for _, el := range *resp.Elements {
			creative := creativeURN(el.responseElement)
			if creative == "" {
				return nil, calls, fmt.Errorf("count creatives: an element has no usable creative id")
			}
			campaignID, ok := strings.CutPrefix(strings.TrimSpace(el.Campaign), campaignPrefix)
			if _, wanted := asked[campaignID]; !ok || !wanted {
				return nil, calls, fmt.Errorf("count creatives: creative %s names no campaign this read asked for", creative)
			}
			if prev, dup := creativeCampaign[creative]; dup {
				if prev != campaignID {
					return nil, calls, fmt.Errorf("count creatives: creative %s is listed under two campaigns", creative)
				}
				continue
			}
			creativeCampaign[creative] = campaignID
			counts[campaignID]++
		}
		if resp.Metadata == nil {
			return nil, calls, fmt.Errorf("count creatives: response has no metadata; cannot confirm every creative was enumerated")
		}
		next := resp.Metadata.NextPageToken
		if next == "" {
			return counts, calls, nil
		}
		if _, dup := seenTokens[next]; dup {
			return nil, calls, fmt.Errorf("count creatives: the listing did not terminate (repeated page cursor)")
		}
		seenTokens[next] = struct{}{}
		pageToken = next
	}
}
