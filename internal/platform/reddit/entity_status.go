// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// ---------------------------------------------------------------------------
// One ad group's or one ad's run state (cs#900)
//
// The per-entity pause/resume levers read the entity first (GET /ad_groups/{id} or /ads/{id}, the
// top-level single-entity form, cs#800), and the caller decides from that read whether anything is
// sent. The write is then ONE configured_status PATCH to the same path. Only a status read through
// GetAdGroupStatus / GetAdStatus can be written by SetEntityStatus, so the account check of the read
// always precedes the write.
// ---------------------------------------------------------------------------

// maxEntityIDLen bounds an ad group or ad id ValidateEntityID accepts: the same bound
// ValidateCampaignID applies, since Reddit publishes no width for its ids.
const maxEntityIDLen = 64

// maxEntityNameLen bounds the name EntityStatus carries: a longer one is dropped rather than cut,
// so a reader never shows a truncated name as Reddit's (cs#911).
const maxEntityNameLen = 512

// ValidateEntityID reports whether id can name a Reddit ad group or ad: the letters, digits and
// underscores charset every single-entity path in this package interpolates, at most 64 bytes.
// Nothing is trimmed; the id is compared verbatim against the ids the create recorded.
func ValidateEntityID(id string) error {
	if id == "" || len(id) > maxEntityIDLen || !accountIDRe.MatchString(id) {
		return fmt.Errorf("reddit: validate entity id: %w", errInvalidEntityID)
	}
	return nil
}

// EntityStatus is one ad group's or ad's identity and configured status, as GET /{entity}/{id}
// reported it after the account check passed. CampaignID and AdGroupID are Reddit's values,
// trimmed; AdGroupID is empty on an ad group. ConfiguredStatus is the advertiser-set state
// (ACTIVE, PAUSED, ARCHIVED, DELETED or a value this package does not know), not effective_status.
// Name is Reddit's name for the entity, trimmed, or empty when it reported none or one longer than
// maxEntityNameLen (cs#911); only a caller that has proven the entity is the campaign's shows it.
// PostID is an ad's post_id, trimmed (cs#945), empty on an ad group, when Reddit reported none, or
// when it is not a well-formed id (letters, digits and underscores, at most maxEntityIDLen).
// clickURL is an ad's click_url, trimmed: kept unexported because it may carry the caller's
// secret-bearing query parameters, and read only by ChangeAdCreative.
type EntityStatus struct {
	ID               string
	Name             string
	CampaignID       string
	AdGroupID        string
	ConfiguredStatus string
	PostID           string

	clickURL string
	entity   string
	path     string
}

// entityStatusWire is the part of an ad group or ad the status read decodes. Strings only, so a
// decode error names a JSON kind and this struct's field, never an upstream value.
type entityStatusWire struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	AdAccountID      string `json:"ad_account_id"`
	CampaignID       string `json:"campaign_id"`
	AdGroupID        string `json:"ad_group_id"`
	ConfiguredStatus string `json:"configured_status"`
	PostID           string `json:"post_id"`
	ClickURL         string `json:"click_url"`
}

// GetAdGroupStatus reads one ad group's status via GET /ad_groups/{id}. A PURE READ, retried on
// 429 like every GET: any failure is definite. It refuses (error) a 404, a response that does not
// describe this id, a duplicated JSON key, and an ad group not reported under the connection's ad
// account (EntityAccountError, ErrEntityAccountMismatch in the chain).
func (c *Client) GetAdGroupStatus(ctx context.Context, adGroupID string) (*EntityStatus, error) {
	return c.getEntityStatus(ctx, entityAdGroups, adGroupID)
}

// GetAdStatus reads one ad's status via GET /ads/{id}, exactly as GetAdGroupStatus reads an ad
// group; AdGroupID carries the ad's ad_group_id.
func (c *Client) GetAdStatus(ctx context.Context, adID string) (*EntityStatus, error) {
	return c.getEntityStatus(ctx, entityAds, adID)
}

func (c *Client) getEntityStatus(ctx context.Context, entity, id string) (*EntityStatus, error) {
	what := "read " + singularEntity(entity) + " status"
	path, id, err := c.entityPath(what, entity, id, errInvalidEntityID)
	if err != nil {
		return nil, err
	}
	resp, err := c.request(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, fmt.Errorf("reddit: %s %s: %w", what, id, err)
	}
	if resp == nil || len(resp.Data) == 0 || string(resp.Data) == "null" {
		return nil, fmt.Errorf("reddit: %s %s: the response carried no %s", what, id, singularEntity(entity))
	}
	// The RAW body, as every ownership read checks it: a duplicated ad_account_id or "data" key
	// would otherwise resolve last-wins and let ambiguous evidence authorize the write.
	if err := identityjson.Check(resp.raw); err != nil {
		return nil, fmt.Errorf("reddit: %s %s: %w", what, id, err)
	}
	var wire entityStatusWire
	if err := json.Unmarshal(resp.Data, &wire); err != nil {
		return nil, fmt.Errorf("reddit: %s %s: the response is not a %s object", what, id, singularEntity(entity))
	}
	if got := strings.TrimSpace(wire.ID); got != id {
		return nil, fmt.Errorf("reddit: %s %s: the response does not describe the requested %s", what, id, singularEntity(entity))
	}
	if err := c.checkEntityAccount(entity, id, wire.AdAccountID); err != nil {
		return nil, fmt.Errorf("reddit: %s %s: %w", what, id, err)
	}
	out := &EntityStatus{
		ID:               id,
		CampaignID:       strings.TrimSpace(wire.CampaignID),
		ConfiguredStatus: strings.TrimSpace(wire.ConfiguredStatus),
		entity:           entity,
		path:             path,
	}
	if name := strings.TrimSpace(wire.Name); len(name) <= maxEntityNameLen {
		out.Name = name
	}
	if entity == entityAds {
		out.AdGroupID = strings.TrimSpace(wire.AdGroupID)
		// The post id is echoed as previous_post_id and logged, so it must have the shape the new
		// post's id is held to (ChangeAdCreative); any other value is dropped, never passed on.
		if postID := strings.TrimSpace(wire.PostID); len(postID) <= maxEntityIDLen && accountIDRe.MatchString(postID) {
			out.PostID = postID
		}
		out.clickURL = strings.TrimSpace(wire.ClickURL)
	}
	return out, nil
}

// errStatusNotRead refuses a SetEntityStatus whose status was not produced by GetAdGroupStatus or
// GetAdStatus: without that read the entity's account was never checked.
var errStatusNotRead = errors.New("reddit: the entity's status must be read before it is written")

// SetEntityStatus sets the configured_status of the ad group or ad that st was read from, with ONE
// PATCH /{entity}/{id} {"data":{"configured_status": status}}. st must come from GetAdGroupStatus
// or GetAdStatus on this client (its account check is the write's), or nothing is sent. The PATCH
// converges when repeated, so a 429 is retried — through requestCounted, because ANY failure after
// a retried 429 is UNCONFIRMED (retriedUnconfirmedError), as in UpdateAdGroupBid: the 429'd attempt
// may have applied, so a later refusal cannot prove nothing changed. Classify a failure with
// IsOutcomeUnconfirmed: a transport failure, 3xx or 5xx may have applied too.
func (c *Client) SetEntityStatus(ctx context.Context, st *EntityStatus, status string) error {
	if st == nil || st.path == "" || st.entity == "" {
		return errStatusNotRead
	}
	if status != StatusActive && status != StatusPaused {
		return fmt.Errorf("reddit: status must be %q or %q, got %q", StatusActive, StatusPaused, status)
	}
	body := map[string]any{"data": map[string]any{"configured_status": status}}
	_, retries, err := c.requestCounted(ctx, http.MethodPatch, st.path, body)
	if err == nil {
		return nil
	}
	err = fmt.Errorf("reddit: update %s %s status to %s: %w", st.entity, st.ID, status, err)
	if retries > 0 && !IsOutcomeUnconfirmed(err) {
		return &retriedUnconfirmedError{what: singularEntity(st.entity) + " status", retries: retries, err: err}
	}
	return err
}

// ActivateCampaignTreeHolding is UpdateCampaignTreeStatus(ACTIVE) that leaves the ad groups in
// holdAdGroups and the ads in holdAds untouched (still PAUSED): the deliberate pauses an operator
// made through the per-entity levers (cs#900). The activate guard applies to the FULL lists, so a
// campaign whose recorded ad groups are all held is still activated (it serves nothing until one
// is resumed), as a Meta campaign whose ad set is held is. Every node that IS sent is account
// checked before the first PATCH, and the order is the cascade's: ads, ad groups, campaign last.
// The caller must have proven each held entity PAUSED before calling; nothing here reads them.
func (c *Client) ActivateCampaignTreeHolding(ctx context.Context, campaignID string, adGroupIDs, adIDs, holdAdGroups, holdAds []string) error {
	ads, adGroups := nonBlankIDs(adIDs), nonBlankIDs(adGroupIDs)
	if len(adGroups) == 0 || len(ads) == 0 {
		return fmt.Errorf("reddit: cannot activate campaign %s: its ad group and ad ids must both be known, so the tree cannot be made servable", campaignID)
	}
	return c.activateCampaignTree(ctx, campaignID, adGroups, ads, idSet(holdAdGroups), idSet(holdAds))
}

// idSet is ids, trimmed and without blanks, as a set.
func idSet(ids []string) map[string]bool {
	out := map[string]bool{}
	for _, id := range nonBlankIDs(ids) {
		out[id] = true
	}
	return out
}
