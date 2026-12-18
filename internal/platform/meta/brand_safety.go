// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// The campaign spend cap and the ad set's brand-safety controls (#835, Meta brief E7).
//
// Where each goes, per Meta's docs:
//   - spend_cap is a CAMPAIGN create parameter: "integer value of subunit in your currency with a
//     minimum value of $100 USD (or approximate local equivalent)" (Ad Account campaigns edge).
//     The ad set create has no spend_cap (Ad Account adsets edge).
//   - brand_safety_content_filter_levels and excluded_publisher_list_ids are fields of the AD
//     SET's targeting spec (Placement Targeting reference): the filter levels are one value per
//     placement tier, and the block lists are Publisher Block List ids (numeric strings).

// MinSpendCapUSDMinor is Meta's published spend_cap minimum for a USD account: 100 USD, in cents.
// Other currencies have only an "approximate local equivalent", which this service cannot compute
// without FX, so for them Meta judges the amount at the campaign POST, the create's first write.
const MinSpendCapUSDMinor = 100 * 100

// Brand-safety content filter levels (Placement Targeting reference): one tier each for in-content
// placements (Facebook in-stream and Reels ads), Audience Network and feeds, from EXPANDED
// (RELAXED) through MODERATE (STANDARD) to LIMITED (STRICT).
var brandSafetyFilterLevels = map[string]string{
	"FACEBOOK_RELAXED": "FACEBOOK", "FACEBOOK_STANDARD": "FACEBOOK", "FACEBOOK_STRICT": "FACEBOOK",
	"AN_RELAXED": "AN", "AN_STANDARD": "AN", "AN_STRICT": "AN",
	"FEED_RELAXED": "FEED", "FEED_STANDARD": "FEED", "FEED_STRICT": "FEED",
}

// MaxExcludedPublisherLists bounds metaConfig.brandSafety.excludedPublisherListIds: a business can
// own at most 200 block lists (Publisher Block Lists API), so more ids than that cannot all exist.
const MaxExcludedPublisherLists = 200

// BrandSafety is metaConfig.brandSafety: the ad set's content filter levels and the Publisher
// Block Lists it excludes. Both are optional; an empty block sends nothing.
type BrandSafety struct {
	// ContentFilterLevels are brand_safety_content_filter_levels values, at most one per tier.
	ContentFilterLevels []string `json:"contentFilterLevels"`
	// ExcludedPublisherListIDs are Publisher Block List ids, the read
	// list-meta-publisher-block-lists lists.
	ExcludedPublisherListIDs []string `json:"excludedPublisherListIds"`
}

// NormalizeBrandSafety returns the targeting fields a brand-safety block sends: the filter levels
// upper-cased and de-duplicated, and the block list ids trimmed and de-duplicated, both in the
// order given. A nil block, or one with both lists empty, sends nothing (nil map). It refuses an
// unknown level, two levels of one tier, a blank or non-numeric list id, and more than
// MaxExcludedPublisherLists ids. Every refusal is a domain.PreflightRefusal wrapping
// domain.ErrCreateConfigInvalid.
func NormalizeBrandSafety(b *BrandSafety) (map[string]any, error) {
	if b == nil {
		return nil, nil
	}
	out := map[string]any{}
	if len(b.ContentFilterLevels) > 0 {
		levels := make([]string, 0, len(b.ContentFilterLevels))
		tiers := map[string]string{}
		for _, raw := range b.ContentFilterLevels {
			v := strings.ToUpper(strings.TrimSpace(raw))
			tier, ok := brandSafetyFilterLevels[v]
			if !ok {
				return nil, creativeOptionInvalid("brandSafety.contentFilterLevels", "%s is not a Meta content filter level; use FACEBOOK_, AN_ or FEED_ with RELAXED, STANDARD or STRICT", domain.CallerValue(raw))
			}
			if prev, seen := tiers[tier]; seen {
				if prev == v {
					continue
				}
				return nil, creativeOptionInvalid("brandSafety.contentFilterLevels", "%s and %s set the same placement tier; send one level per tier", prev, v)
			}
			tiers[tier] = v
			levels = append(levels, v)
		}
		out["brand_safety_content_filter_levels"] = levels
	}
	if len(b.ExcludedPublisherListIDs) > 0 {
		ids := make([]string, 0, len(b.ExcludedPublisherListIDs))
		seen := map[string]struct{}{}
		for _, raw := range b.ExcludedPublisherListIDs {
			v := strings.TrimSpace(raw)
			if !numericIDRE.MatchString(v) || len(v) > maxMetaIDDigits {
				return nil, creativeOptionInvalid("brandSafety.excludedPublisherListIds", "%s is not a Publisher Block List id (a numeric string)", domain.CallerValue(raw))
			}
			if _, dup := seen[v]; dup {
				continue
			}
			seen[v] = struct{}{}
			ids = append(ids, v)
		}
		if len(ids) > MaxExcludedPublisherLists {
			return nil, creativeOptionInvalid("brandSafety.excludedPublisherListIds", "%d lists is more than %d, the most a business can own", len(ids), MaxExcludedPublisherLists)
		}
		out["excluded_publisher_list_ids"] = ids
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// CheckSpendCap refuses a spend cap that cannot be valid whatever the account currency: not
// finite, or not above zero. Nil is no cap. The amount is in whole units of the ad ACCOUNT's
// currency, like metaConfig.budget; spendCapMinorUnits encodes it once the currency is known.
func CheckSpendCap(spendCap *float64) error {
	if spendCap == nil {
		return nil
	}
	if v := *spendCap; math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return creativeOptionInvalid("spendCap", "must be a positive amount in the ad account's currency")
	}
	return nil
}

// spendCapMinorUnits encodes a spend cap CheckSpendCap accepted into the account currency's minor
// units with the create's own offset and encoder (budgetToMinorUnits: never rounded), and refuses
// one under Meta's minimum on a USD account. Called before any write.
func spendCapMinorUnits(spendCap float64, offset int64, currency string) (int64, error) {
	minor, err := budgetToMinorUnits(spendCap, offset)
	if err != nil {
		return 0, creativeOptionInvalid("spendCap", "%s", budgetAmountText(err))
	}
	if minor >= spendCapRemoveSentinel {
		return 0, creativeOptionInvalid("spendCap", "%s is at or above the value Meta reads as \"no spend cap\" (%d minor units); send no spendCap instead", strconv.FormatFloat(spendCap, 'f', -1, 64), spendCapRemoveSentinel)
	}
	if strings.EqualFold(strings.TrimSpace(currency), "USD") && minor < MinSpendCapUSDMinor {
		return 0, creativeOptionInvalid("spendCap", "%s is under Meta's minimum of 100 USD", strconv.FormatFloat(spendCap, 'f', -1, 64))
	}
	return minor, nil
}

// checkReusedSpendCap reads the spend_cap of a campaign a create reuses by name and refuses the
// create unless it is exactly the requested cap, in minor units. The reuse path sends no campaign
// POST, so a different cap (or none) would otherwise be dropped silently while ads run under the
// old campaign's cap. Called before the first write of the create; a failed read stops it too.
func (c *Client) checkReusedSpendCap(ctx context.Context, campaignID string, want int64) error {
	raw, err := c.getChecked(ctx, "/"+campaignID+"?fields=spend_cap")
	if err != nil {
		return fmt.Errorf("meta spend cap: the existing campaign's spend_cap could not be read, so nothing was created: %w", err)
	}
	var w struct {
		SpendCap graphID `json:"spend_cap"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return fmt.Errorf("meta spend cap: the existing campaign's spend_cap was not a whole number, so nothing was created: %w", err)
	}
	got := string(w.SpendCap)
	if got != strconv.FormatInt(want, 10) {
		have := "no spend cap"
		if got != "" {
			have = "a different spend_cap"
		}
		return domain.PreflightRefusalf("meta spend cap: campaign %s already exists by name with %s; a reused campaign keeps its own cap, so spendCap cannot be applied — change the cap in Ads Manager or omit spendCap; nothing was created", campaignID, have)
	}
	return nil
}

// spendCapRemoveSentinel is the spend_cap Meta reads as "remove the spend cap" (campaign
// reference: "Set the value to 922337203685478 to remove the spend cap"). A cap that encodes to it
// or above would silently mean no cap, so it is refused.
const spendCapRemoveSentinel int64 = 922337203685478

// budgetAmountText is the encoder's own sentence for an amount refusal, with its leading "budget "
// dropped (the field name in front already says which amount), else a generic one.
func budgetAmountText(err error) string {
	if msg, ok := BudgetAmountReason(err); ok {
		return strings.TrimPrefix(msg, "budget ")
	}
	return "is not a valid amount in the ad account's currency"
}

// checkPublisherBlockLists proves, before the first mutating call, that every block list id a
// create excludes is a Publisher Block List of the connected ad account: it lists the account's
// block lists once (ListPublisherBlockLists) and refuses an id not among them. A deleted, mistyped
// or foreign id would otherwise be refused at the AD SET create, after the campaign exists. A read
// that fails stops the create the same way, with nothing created.
func (c *Client) checkPublisherBlockLists(ctx context.Context, accountID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	lists, err := c.ListPublisherBlockLists(ctx, accountID)
	if err != nil {
		return fmt.Errorf("meta brand safety: the ad account's publisher block lists could not be read, so nothing was created: %w", err)
	}
	owned := make(map[string]struct{}, len(lists))
	for _, l := range lists {
		owned[l.ID] = struct{}{}
	}
	for _, id := range ids {
		if _, ok := owned[id]; !ok {
			return domain.PreflightRefusalf("meta brand safety: excludedPublisherListIds %s is not a Publisher Block List of the connected ad account %s; nothing was created", domain.CallerValue(id), accountID)
		}
	}
	return nil
}

// Bounds of the Publisher Block List walk: 100 per page, at most 5 pages. A business owns at most
// 200 lists, so the bound is never reached by a real account; past it the read fails
// (ErrPublisherBlockListTooLarge) rather than truncating.
const (
	publisherBlockListFields   = "id,name"
	publisherBlockListPageSize = 100
	publisherBlockListMaxPages = 5
	maxPublisherBlockListName  = 1024
)

// ErrPublisherBlockListTooLarge reports an ad account with more block lists than the read walks.
var ErrPublisherBlockListTooLarge = errors.New("meta: the ad account has more publisher block lists than the read lists")

// PublisherBlockList is one Publisher Block List of an ad account, as the
// metaConfig.brandSafety.excludedPublisherListIds picker lists it (#835).
type PublisherBlockList struct {
	ID   string
	Name string
}

// ListPublisherBlockLists lists every Publisher Block List of accountID (act_<digits>), all or
// nothing: `GET /act_<id>/publisher_block_lists?fields=id,name&limit=100` (Ad Account
// publisher_block_lists edge), following the opaque `after` cursor for at most
// publisherBlockListMaxPages pages. Every page passes identityjson; every row must carry a numeric
// id and appear once. Errors never echo an upstream value.
func (c *Client) ListPublisherBlockLists(ctx context.Context, accountID string) ([]PublisherBlockList, error) {
	if err := ValidateAccountID(accountID); err != nil {
		return nil, fmt.Errorf("list meta publisher block lists: %w", err)
	}
	out := []PublisherBlockList{}
	ids := map[string]struct{}{}
	cursors := map[string]struct{}{}
	after := ""
	for page := 0; page < publisherBlockListMaxPages; page++ {
		path := "/" + accountID + "/publisher_block_lists?fields=" + publisherBlockListFields + "&limit=" + strconv.Itoa(publisherBlockListPageSize)
		if after != "" {
			path += "&after=" + url.QueryEscape(after)
		}
		raw, err := c.getChecked(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list meta publisher block lists: %w", err)
		}
		p, err := decodePage(raw, path)
		if err != nil {
			return nil, fmt.Errorf("list meta publisher block lists: %w", err)
		}
		for i, rowRaw := range *p.Data {
			l, rerr := decodePublisherBlockList(rowRaw)
			if rerr != nil {
				return nil, &transportError{Method: http.MethodGet, Path: path, Err: fmt.Errorf("page %d row %d: %w", page, i, rerr)}
			}
			if _, dup := ids[l.ID]; dup {
				return nil, &transportError{Method: http.MethodGet, Path: path, Err: fmt.Errorf("page %d row %d: the same block list is listed twice", page, i)}
			}
			if len(out) == publisherBlockListPageSize*publisherBlockListMaxPages {
				return nil, fmt.Errorf("list meta publisher block lists: more than %d lists: %w", publisherBlockListPageSize*publisherBlockListMaxPages, ErrPublisherBlockListTooLarge)
			}
			ids[l.ID] = struct{}{}
			out = append(out, l)
		}
		next, done, cerr := nextCursor(p, cursors)
		if cerr != nil {
			return nil, fmt.Errorf("list meta publisher block lists: %w", cerr)
		}
		if done {
			return out, nil
		}
		after = next
	}
	return nil, fmt.Errorf("list meta publisher block lists: more than %d pages of %d: %w", publisherBlockListMaxPages, publisherBlockListPageSize, ErrPublisherBlockListTooLarge)
}

// decodePublisherBlockList validates one listed block list. Errors never echo an upstream value.
func decodePublisherBlockList(raw json.RawMessage) (PublisherBlockList, error) {
	var w struct {
		ID   *graphID `json:"id"`
		Name *string  `json:"name"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return PublisherBlockList{}, errors.New("row is not a publisher block list object of the expected shape")
	}
	if w.ID == nil || !numericIDRE.MatchString(string(*w.ID)) || len(*w.ID) > maxMetaIDDigits {
		return PublisherBlockList{}, errors.New("row has no canonical block list id")
	}
	l := PublisherBlockList{ID: string(*w.ID)}
	if w.Name != nil {
		l.Name = *w.Name
	}
	if len(l.Name) > maxPublisherBlockListName {
		return PublisherBlockList{}, fmt.Errorf("name exceeds %d bytes", maxPublisherBlockListName)
	}
	return l, nil
}
