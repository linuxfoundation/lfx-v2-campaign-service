// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// ---------------------------------------------------------------------------
// Ad-group POSITIVE keywords: add (#891)
//
// The write is the removal's (keyword_targeting.go) in the other direction: one PATCH of the whole
// targeting object, every other member sent back exactly as read, with only `keywords` changed —
// the elements already there kept byte for byte (a null one included), the new strings appended.
// Reddit's v3 OpenAPI document caps the member at 1000 items (excluded_keywords.go records the
// source).
// ---------------------------------------------------------------------------

// MaxKeywords is Reddit's maxItems for targeting.keywords.
const MaxKeywords = 1000

// KeywordElements is the number of ELEMENTS in `keywords` as read, a null one included: a write
// keeps every element it read, so this — not the count of keywords — is what Reddit's maxItems is
// measured against.
func (t *AdGroupTargeting) KeywordElements() int {
	return len(t.keywordElems)
}

// AddAdGroupKeywords writes base's targeting back with add appended to `keywords`, via
// PATCH /ad_groups/{id} with {"data":{"targeting":{...}}}, and returns the keywords the write
// leaves. Every other targeting member, and every keyword element already there (a null one
// included), is sent exactly as base read it. base MUST be the read of this same ad group the
// caller validated, and add must hold only keywords base does not already target — the caller
// decides ALREADY_PRESENT; an empty add, an add repeating a keyword base already holds (exact
// text), or an array that would exceed MaxKeywords ELEMENTS is refused before any request.
//
// The PATCH is sent ONCE and a 429 is NOT retried, for RemoveAdGroupKeywords' reason: the write
// replaces the whole targeting from a pre-read snapshot. A 429, transport failure, 3xx or 5xx is
// UNCONFIRMED (IsOutcomeUnconfirmed); any other 4xx is a definite refusal. A 2xx echo naming
// another ad group or account, or a keyword list other than the one written, is UNCONFIRMED.
func (c *Client) AddAdGroupKeywords(ctx context.Context, adGroupID string, base *AdGroupTargeting, add []string) ([]string, error) {
	path, adGroupID, err := c.adGroupBidPath(adGroupID)
	if err != nil {
		return nil, err
	}
	if base == nil || base.members == nil || base.AdGroupID != adGroupID || base.accountID != strings.TrimSpace(c.account.AccountID) {
		return nil, fmt.Errorf("reddit: add ad group %s keywords: no targeting read of this ad group to write back: %w", adGroupID, ErrTargetingUnreadable)
	}
	if len(add) == 0 {
		return nil, fmt.Errorf("reddit: add ad group %s keywords: nothing to add", adGroupID)
	}
	present := make(map[string]bool, len(base.Keywords)+len(add))
	for _, k := range base.Keywords {
		present[k] = true
	}
	for _, k := range add {
		if present[k] {
			return nil, fmt.Errorf("reddit: add ad group %s keywords: a keyword to add is already targeted", adGroupID)
		}
		present[k] = true
	}
	// Counted in ELEMENTS, not keywords: the write keeps every element read, a null one included,
	// so the array Reddit receives is len(keywordElems)+len(add) long.
	if n := len(base.keywordElems) + len(add); n > MaxKeywords {
		return nil, fmt.Errorf("reddit: add ad group %s keywords: %d would exceed Reddit's %d", adGroupID, n, MaxKeywords)
	}

	kept := make([]json.RawMessage, 0, len(base.keywordElems)+len(add))
	kept = append(kept, base.keywordElems...)
	for _, k := range add {
		e, eerr := encodeNoEscape(k)
		if eerr != nil {
			return nil, fmt.Errorf("reddit: add ad group %s keywords: %w", adGroupID, eerr)
		}
		kept = append(kept, e)
	}
	written := append(append(make([]string, 0, len(base.Keywords)+len(add)), base.Keywords...), add...)
	member, err := encodeNoEscape(kept)
	if err != nil {
		return nil, fmt.Errorf("reddit: add ad group %s keywords: %w", adGroupID, err)
	}
	targeting := make(map[string]json.RawMessage, len(base.members)+1)
	for k, v := range base.members {
		targeting[k] = v
	}
	targeting["keywords"] = member
	encoded, err := encodeNoEscape(map[string]any{"data": map[string]any{"targeting": targeting}})
	if err != nil {
		return nil, fmt.Errorf("reddit: add ad group %s keywords: %w", adGroupID, err)
	}

	resp, err := c.requestNoThrottleRetry(ctx, http.MethodPatch, path, preEncodedBody(encoded))
	if err != nil {
		return nil, fmt.Errorf("reddit: add ad group %s keywords: %w", adGroupID, err)
	}
	if resp == nil || len(resp.Data) == 0 || string(resp.Data) == "null" {
		return written, nil
	}
	var echo adGroupTargetingWire
	if jerr := json.Unmarshal(resp.Data, &echo); jerr != nil {
		return nil, &transportError{Method: http.MethodPatch, Path: "ad group targeting", Err: fmt.Errorf("decode 2xx targeting update response for ad group %s: not an ad group object", adGroupID)}
	}
	if got := strings.TrimSpace(echo.ID); got != "" && got != adGroupID {
		return nil, &transportError{Method: http.MethodPatch, Path: "ad group targeting", Err: fmt.Errorf("targeting update for ad group %s was acknowledged for ad group %s", adGroupID, got)}
	}
	if got := strings.TrimSpace(echo.AdAccountID); got != "" && got != strings.TrimSpace(c.account.AccountID) {
		return nil, &transportError{Method: http.MethodPatch, Path: "ad group targeting", Err: fmt.Errorf("targeting update for ad group %s was acknowledged under another ad account", adGroupID)}
	}
	if t := bytes.TrimSpace(echo.Targeting); len(t) > 0 && string(t) != "null" {
		_, got, _, derr := decodeTargeting(t)
		if derr != nil || !SameKeywords(got, written) {
			return nil, &transportError{Method: http.MethodPatch, Path: "ad group targeting", Err: fmt.Errorf("targeting update for ad group %s was acknowledged with a keyword list other than the one sent", adGroupID)}
		}
	}
	return written, nil
}
