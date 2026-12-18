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
// Single-entity paths and the account check that replaces path scoping (cs#800)
//
// Reddit Ads API v3 serves ONE campaign, ad group or ad only at the top level:
// GET/PATCH /campaigns/{id}, /ad_groups/{id} and /ads/{id}. Only collection create and list are
// account-scoped (/ad_accounts/{account}/campaigns and so on). Reference:
// https://ads-api.reddit.com/docs/v3/api/get-campaign, /update-campaign, /update-ad-group.
// Every single-entity read and write here used /ad_accounts/{account}/{entity}/{id}, which
// answered 404 in prod (cs#800).
//
// The account id no longer scopes these calls, so it is checked instead, and the check fails
// CLOSED: a read is refused unless the entity reports ad_account_id equal to the connection's
// account (an absent ad_account_id is refused too), and a write first makes that read and
// sends nothing unless it passes. A wrong id therefore cannot read or change an entity in
// another account.
// ---------------------------------------------------------------------------

// errInvalidEntityID marks a campaign, ad group or ad id the status toggle refuses before any
// request: it could not address a Reddit resource path.
var errInvalidEntityID = errors.New("entity id must be non-empty and contain only letters, digits, and underscores")

// Entity collections a single-entity path can name.
const (
	entityCampaigns = "campaigns"
	entityAdGroups  = "ad_groups"
	entityAds       = "ads"
)

// ErrEntityAccountMismatch marks an entity that Reddit does not report under the connection's
// ad account — reported under another one, or with no ad_account_id at all. Read the detail
// with errors.As on *EntityAccountError.
var ErrEntityAccountMismatch = errors.New("reddit: the entity is not reported under the connection's ad account")

// EntityAccountError is the refusal of an entity that is not confirmed to be in the
// connection's ad account. Reported is the ad_account_id Reddit returned, "" when it returned
// none.
type EntityAccountError struct {
	Entity   string
	ID       string
	Reported string
	Expected string
}

func (e *EntityAccountError) Error() string {
	if e.Reported == "" {
		return fmt.Sprintf("reddit: %s %s: the response does not report an ad_account_id, so it cannot be confirmed to be in the connection's ad account %s", e.Entity, e.ID, e.Expected)
	}
	return fmt.Sprintf("reddit: %s %s is reported under ad account %s, not the connection's ad account %s", e.Entity, e.ID, e.Reported, e.Expected)
}

func (e *EntityAccountError) Unwrap() error { return ErrEntityAccountMismatch }

// entityPath validates the connection's account id (still needed for the account check) and
// the entity id, and returns the entity's top-level path: /{entity}/{id}. invalidID is the
// sentinel a bad entity id is reported with.
func (c *Client) entityPath(what, entity, id string, invalidID error) (string, string, error) {
	accountID := strings.TrimSpace(c.account.AccountID)
	id = strings.TrimSpace(id)
	if accountID == "" || !accountIDRe.MatchString(accountID) {
		return "", "", fmt.Errorf("reddit: %s: %w", what, ErrInvalidAccountID)
	}
	if id == "" || !accountIDRe.MatchString(id) {
		return "", "", fmt.Errorf("reddit: %s: %w", what, invalidID)
	}
	return "/" + entity + "/" + id, id, nil
}

// checkEntityAccount refuses an entity whose reported ad_account_id is not exactly the
// connection's account. An absent value is refused: with no account segment in the path,
// nothing else establishes which account the entity is in.
func (c *Client) checkEntityAccount(entity, id, reported string) error {
	expected := strings.TrimSpace(c.account.AccountID)
	reported = strings.TrimSpace(reported)
	if reported == "" || reported != expected {
		return &EntityAccountError{Entity: singularEntity(entity), ID: id, Reported: reported, Expected: expected}
	}
	return nil
}

func singularEntity(entity string) string {
	switch entity {
	case entityCampaigns:
		return "campaign"
	case entityAdGroups:
		return "ad group"
	case entityAds:
		return "ad"
	}
	return entity
}

// preWriteReadError is a failure of the ownership read a write makes before it sends anything.
// The write was NOT sent, so the outcome is definite whatever the read's own failure was (a
// transport failure or 5xx on the GET would otherwise classify as unconfirmed);
// IsOutcomeUnconfirmed checks for this type before it looks at the wrapped error.
type preWriteReadError struct{ err error }

func (e *preWriteReadError) Error() string {
	return "the write was not sent: " + e.err.Error()
}
func (e *preWriteReadError) Unwrap() error { return e.err }

// entityAccountWire is the part of an entity the ownership read decodes. Strings only, so a
// decode error names a JSON kind and this struct's field, never an upstream value.
type entityAccountWire struct {
	ID          string `json:"id"`
	AdAccountID string `json:"ad_account_id"`
}

// verifyEntityAccount is the ownership read every single-entity write makes first:
// GET /{entity}/{id}, which must answer 2xx describing this exact id under the connection's ad
// account. Any other outcome is returned as a preWriteReadError — a definite failure, nothing
// written — with the read's own error (an *apiError for a 404, say) still in the chain.
func (c *Client) verifyEntityAccount(ctx context.Context, path, entity, id string) error {
	resp, err := c.request(ctx, http.MethodGet, path, nil)
	if err != nil {
		return &preWriteReadError{err: fmt.Errorf("reddit: confirm %s %s is in the connection's ad account: %w", singularEntity(entity), id, err)}
	}
	if resp == nil || len(resp.Data) == 0 || string(resp.Data) == "null" {
		return &preWriteReadError{err: fmt.Errorf("reddit: confirm %s %s is in the connection's ad account: the response carried no %s", singularEntity(entity), id, singularEntity(entity))}
	}
	// The RAW body, as the settings and adoption reads check it: a duplicated key (two
	// ad_account_id values, or a second "data" envelope) would otherwise resolve last-wins and
	// let ambiguous ownership evidence authorize the write.
	if err := identityjson.Check(resp.raw); err != nil {
		return &preWriteReadError{err: fmt.Errorf("reddit: confirm %s %s is in the connection's ad account: %w", singularEntity(entity), id, err)}
	}
	var wire entityAccountWire
	if err := json.Unmarshal(resp.Data, &wire); err != nil {
		return &preWriteReadError{err: fmt.Errorf("reddit: confirm %s %s is in the connection's ad account: the response is not a %s object", singularEntity(entity), id, singularEntity(entity))}
	}
	if got := strings.TrimSpace(wire.ID); got != id {
		return &preWriteReadError{err: fmt.Errorf("reddit: confirm %s %s is in the connection's ad account: the response does not describe the requested %s", singularEntity(entity), id, singularEntity(entity))}
	}
	if err := c.checkEntityAccount(entity, id, wire.AdAccountID); err != nil {
		return &preWriteReadError{err: err}
	}
	return nil
}
