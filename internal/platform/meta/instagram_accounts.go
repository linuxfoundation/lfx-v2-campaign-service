// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Bounds of the Instagram account walk (#1130): 100 per page, at most 5 pages. An ad account with
// more fails the read (ErrInstagramAccountListTooLarge) rather than silently truncating it, as the
// pixel walk does.
const (
	instagramAccountListFields   = "id,username"
	instagramAccountListPageSize = 100
	instagramAccountListMaxPages = 5
	maxInstagramUsernameBytes    = 1024
)

// ErrInstagramAccountListTooLarge reports an ad account with more Instagram accounts than the read
// walks. It does not clear on retry.
var ErrInstagramAccountListTooLarge = errors.New("meta: the ad account has more Instagram accounts than the read lists")

// InstagramAccount is one Instagram account (IGUser) of an ad account. ID is what
// metaConfig.instagramUserId takes.
type InstagramAccount struct {
	ID       string
	Username string
}

// ListInstagramAccounts lists every Instagram account Meta reports for accountID (act_<digits>), all
// or nothing: `GET /act_<id>/instagram_accounts?fields=id,username&limit=100`, following the opaque
// `after` cursor (never Meta's token-bearing paging.next URL) for at most
// instagramAccountListMaxPages pages. Every page passes identityjson on its raw bytes; every row must
// carry a numeric id and a username, and appear once. A missing data field, a next page without a
// cursor, a repeated cursor, or more accounts than the bound fails the read. Errors never echo an
// upstream value.
//
// Meta's reference says the edge returns IGUser nodes, the kind instagram_user_id names:
// https://developers.facebook.com/docs/marketing-api/reference/ad-account/instagram_accounts/
// NOT live-verified: that a creative accepts every listed id, and whether an account connected only
// to the Page is listed.
func (c *Client) ListInstagramAccounts(ctx context.Context, accountID string) ([]InstagramAccount, error) {
	if err := ValidateAccountID(accountID); err != nil {
		return nil, fmt.Errorf("list meta instagram accounts: %w", err)
	}
	out := []InstagramAccount{}
	ids := map[string]struct{}{}
	cursors := map[string]struct{}{}
	after := ""
	for page := 0; page < instagramAccountListMaxPages; page++ {
		path := "/" + accountID + "/instagram_accounts?fields=" + instagramAccountListFields + "&limit=" + strconv.Itoa(instagramAccountListPageSize)
		if after != "" {
			path += "&after=" + url.QueryEscape(after)
		}
		raw, err := c.getChecked(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list meta instagram accounts: %w", err)
		}
		p, err := decodePage(raw, path)
		if err != nil {
			return nil, fmt.Errorf("list meta instagram accounts: %w", err)
		}
		for i, rowRaw := range *p.Data {
			a, rerr := decodeInstagramAccount(rowRaw)
			if rerr != nil {
				return nil, &transportError{Method: http.MethodGet, Path: path, Err: fmt.Errorf("page %d row %d: %w", page, i, rerr)}
			}
			if _, dup := ids[a.ID]; dup {
				return nil, &transportError{Method: http.MethodGet, Path: path, Err: fmt.Errorf("page %d row %d: the same Instagram account is listed twice", page, i)}
			}
			// The bound is on rows too: a page may be larger than the requested limit.
			if len(out) == instagramAccountListPageSize*instagramAccountListMaxPages {
				return nil, fmt.Errorf("list meta instagram accounts: more than %d accounts: %w", instagramAccountListPageSize*instagramAccountListMaxPages, ErrInstagramAccountListTooLarge)
			}
			ids[a.ID] = struct{}{}
			out = append(out, a)
		}
		next, done, cerr := nextCursor(p, cursors)
		if cerr != nil {
			return nil, fmt.Errorf("list meta instagram accounts: %w", cerr)
		}
		if done {
			return out, nil
		}
		after = next
	}
	return nil, fmt.Errorf("list meta instagram accounts: more than %d pages of %d: %w", instagramAccountListMaxPages, instagramAccountListPageSize, ErrInstagramAccountListTooLarge)
}

// decodeInstagramAccount validates one listed account. Errors never echo an upstream value.
func decodeInstagramAccount(raw json.RawMessage) (InstagramAccount, error) {
	var w struct {
		ID       *graphID `json:"id"`
		Username *string  `json:"username"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return InstagramAccount{}, errors.New("row is not an Instagram account object of the expected shape")
	}
	if w.ID == nil || !numericIDRE.MatchString(string(*w.ID)) || len(*w.ID) > maxMetaIDDigits {
		return InstagramAccount{}, errors.New("row has no canonical Instagram account id")
	}
	if w.Username == nil || strings.TrimSpace(*w.Username) == "" {
		return InstagramAccount{}, errors.New("row has no username")
	}
	if len(*w.Username) > maxInstagramUsernameBytes {
		return InstagramAccount{}, fmt.Errorf("username exceeds %d bytes", maxInstagramUsernameBytes)
	}
	return InstagramAccount{ID: string(*w.ID), Username: *w.Username}, nil
}
