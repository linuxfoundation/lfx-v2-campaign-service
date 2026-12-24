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
	"time"
)

// Bounds of the custom conversion walk (#1138): 100 per page, at most 5 pages, as the pixel walk.
// Meta documents a maximum of 100 custom conversions per ad account but does not say whether
// archived ones count, so the read allows for more. Past the bound it fails
// (ErrCustomConversionListTooLarge) rather than silently truncating.
const (
	customConversionListFields   = "id,name,custom_event_type,pixel{id},last_fired_time,is_archived,is_unavailable"
	customConversionListPageSize = 100
	customConversionListMaxPages = 5
	maxCustomConversionNameBytes = 1024
)

// ErrCustomConversionListTooLarge reports an ad account with more custom conversions than the read
// walks. It does not clear on retry.
var ErrCustomConversionListTooLarge = errors.New("meta: the ad account has more custom conversions than the read lists")

// CustomConversion is one custom conversion of an ad account. A nil field is one Meta did not
// report: a nil Archived or Unavailable is unknown, not false.
type CustomConversion struct {
	ID   string
	Name string // empty when Meta sent none
	// EventType is custom_event_type (PURCHASE, LEAD, OTHER, ...), also when this service does not
	// know the event. Nil too when the value is not an enum-shaped token (statusTokenRE).
	EventType     *string
	PixelID       *string
	LastFiredTime *time.Time
	Archived      *bool
	Unavailable   *bool
}

// ListCustomConversions lists every custom conversion of accountID (act_<digits>), all or nothing:
// `GET /act_<id>/customconversions?fields=...&limit=100`, following the opaque `after` cursor (never
// Meta's token-bearing paging.next URL) for at most customConversionListMaxPages pages. Archived and
// unavailable conversions are listed with their state. Every page passes identityjson on its raw
// bytes; every row must carry a numeric id and appear once, a pixel must carry a numeric id, and a
// last_fired_time must parse. A missing data field, a next page without a cursor, a repeated cursor,
// or more rows than the bound fails the read. Errors never echo an upstream value.
//
// Edge and fields, not verified on a live account:
// https://developers.facebook.com/docs/marketing-api/reference/ad-account/customconversions/
// https://developers.facebook.com/docs/marketing-api/reference/custom-conversion/
func (c *Client) ListCustomConversions(ctx context.Context, accountID string) ([]CustomConversion, error) {
	if err := ValidateAccountID(accountID); err != nil {
		return nil, fmt.Errorf("list meta custom conversions: %w", err)
	}
	out := []CustomConversion{}
	ids := map[string]struct{}{}
	cursors := map[string]struct{}{}
	after := ""
	for page := 0; page < customConversionListMaxPages; page++ {
		path := "/" + accountID + "/customconversions?fields=" + url.QueryEscape(customConversionListFields) + "&limit=" + strconv.Itoa(customConversionListPageSize)
		if after != "" {
			path += "&after=" + url.QueryEscape(after)
		}
		raw, err := c.getChecked(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list meta custom conversions: %w", err)
		}
		p, err := decodePage(raw, path)
		if err != nil {
			return nil, fmt.Errorf("list meta custom conversions: %w", err)
		}
		for i, rowRaw := range *p.Data {
			cc, rerr := decodeCustomConversion(rowRaw)
			if rerr != nil {
				return nil, &transportError{Method: http.MethodGet, Path: path, Err: fmt.Errorf("page %d row %d: %w", page, i, rerr)}
			}
			if _, dup := ids[cc.ID]; dup {
				return nil, &transportError{Method: http.MethodGet, Path: path, Err: fmt.Errorf("page %d row %d: the same custom conversion is listed twice", page, i)}
			}
			// The bound is on rows too: a page may be larger than the requested limit.
			if len(out) == customConversionListPageSize*customConversionListMaxPages {
				return nil, fmt.Errorf("list meta custom conversions: more than %d custom conversions: %w", customConversionListPageSize*customConversionListMaxPages, ErrCustomConversionListTooLarge)
			}
			ids[cc.ID] = struct{}{}
			out = append(out, cc)
		}
		next, done, cerr := nextCursor(p, cursors)
		if cerr != nil {
			return nil, fmt.Errorf("list meta custom conversions: %w", cerr)
		}
		if done {
			return out, nil
		}
		after = next
	}
	return nil, fmt.Errorf("list meta custom conversions: more than %d pages of %d: %w", customConversionListMaxPages, customConversionListPageSize, ErrCustomConversionListTooLarge)
}

// decodeCustomConversion validates one listed custom conversion. Errors never echo an upstream value.
func decodeCustomConversion(raw json.RawMessage) (CustomConversion, error) {
	var w struct {
		ID              *graphID `json:"id"`
		Name            *string  `json:"name"`
		CustomEventType *string  `json:"custom_event_type"`
		Pixel           *struct {
			ID *graphID `json:"id"`
		} `json:"pixel"`
		LastFiredTime *string `json:"last_fired_time"`
		IsArchived    *bool   `json:"is_archived"`
		IsUnavailable *bool   `json:"is_unavailable"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return CustomConversion{}, errors.New("row is not a custom conversion object of the expected shape")
	}
	if w.ID == nil || !numericIDRE.MatchString(string(*w.ID)) || len(*w.ID) > maxMetaIDDigits {
		return CustomConversion{}, errors.New("row has no canonical custom conversion id")
	}
	cc := CustomConversion{ID: string(*w.ID), Archived: w.IsArchived, Unavailable: w.IsUnavailable}
	if w.Name != nil {
		cc.Name = *w.Name
	}
	if len(cc.Name) > maxCustomConversionNameBytes {
		return CustomConversion{}, fmt.Errorf("name exceeds %d bytes", maxCustomConversionNameBytes)
	}
	if w.CustomEventType != nil && statusTokenRE.MatchString(*w.CustomEventType) {
		cc.EventType = w.CustomEventType
	}
	if w.Pixel != nil {
		if w.Pixel.ID == nil || !numericIDRE.MatchString(string(*w.Pixel.ID)) || len(*w.Pixel.ID) > maxMetaIDDigits {
			return CustomConversion{}, errors.New("pixel has no canonical id")
		}
		id := string(*w.Pixel.ID)
		cc.PixelID = &id
	}
	if w.LastFiredTime != nil && *w.LastFiredTime != "" {
		t, ok := parseMetaTimestamp(*w.LastFiredTime)
		if !ok {
			return CustomConversion{}, errors.New("last_fired_time is not a Graph datetime")
		}
		t = t.UTC()
		cc.LastFiredTime = &t
	}
	return cc, nil
}
