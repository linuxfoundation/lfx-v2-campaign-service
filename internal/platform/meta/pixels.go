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

// Bounds of the pixel walk (#834): 100 per page, at most 5 pages. An ad account with more pixels
// fails the read (ErrPixelListTooLarge) rather than silently truncating it, as the custom-audience
// and lead form walks do.
const (
	pixelListFields   = "id,name,last_fired_time"
	pixelListPageSize = 100
	pixelListMaxPages = 5
	maxPixelNameBytes = 1024
)

// ErrPixelListTooLarge reports an ad account with more pixels than the read walks. It does not
// clear on retry.
var ErrPixelListTooLarge = errors.New("meta: the ad account has more pixels than the read lists")

// Pixel is one Meta pixel (AdsPixel) an ad account can use, as the metaConfig.pixelId picker
// lists it (#834). ID is what metaConfig.pixelId takes. LastFiredTime is nil when Meta reported
// none (a pixel that never fired).
type Pixel struct {
	ID            string
	Name          string
	LastFiredTime *time.Time
}

// ListPixels lists every pixel of accountID (act_<digits>), all or nothing:
// `GET /act_<id>/adspixels?fields=id,name,last_fired_time&limit=100` (Ad Account adspixels edge;
// AdsPixel fields id, name and last_fired_time, a datetime), following the opaque `after` cursor
// (never Meta's token-bearing paging.next URL) for at most pixelListMaxPages pages. Every page
// passes identityjson on its raw bytes; every row must carry a numeric id and appear once, and a
// last_fired_time must parse. A missing data field, a next page without a cursor, a repeated
// cursor, or more pixels than the bound fails the read. Errors never echo an upstream value.
//
// Unlike the custom-audience walk it cannot check each row's ad account: the edge also lists
// pixels shared to the account by a business, whose owner is not the account.
func (c *Client) ListPixels(ctx context.Context, accountID string) ([]Pixel, error) {
	if err := ValidateAccountID(accountID); err != nil {
		return nil, fmt.Errorf("list meta pixels: %w", err)
	}
	out := []Pixel{}
	ids := map[string]struct{}{}
	cursors := map[string]struct{}{}
	after := ""
	for page := 0; page < pixelListMaxPages; page++ {
		path := "/" + accountID + "/adspixels?fields=" + pixelListFields + "&limit=" + strconv.Itoa(pixelListPageSize)
		if after != "" {
			path += "&after=" + url.QueryEscape(after)
		}
		raw, err := c.getChecked(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("list meta pixels: %w", err)
		}
		p, err := decodePage(raw, path)
		if err != nil {
			return nil, fmt.Errorf("list meta pixels: %w", err)
		}
		for i, rowRaw := range *p.Data {
			px, rerr := decodePixel(rowRaw)
			if rerr != nil {
				return nil, &transportError{Method: http.MethodGet, Path: path, Err: fmt.Errorf("page %d row %d: %w", page, i, rerr)}
			}
			if _, dup := ids[px.ID]; dup {
				return nil, &transportError{Method: http.MethodGet, Path: path, Err: fmt.Errorf("page %d row %d: the same pixel is listed twice", page, i)}
			}
			// The bound is on ROWS, not only pages: a page larger than the requested limit must not
			// carry the listing past what the read publishes.
			if len(out) == pixelListPageSize*pixelListMaxPages {
				return nil, fmt.Errorf("list meta pixels: more than %d pixels: %w", pixelListPageSize*pixelListMaxPages, ErrPixelListTooLarge)
			}
			ids[px.ID] = struct{}{}
			out = append(out, px)
		}
		next, done, cerr := nextCursor(p, cursors)
		if cerr != nil {
			return nil, fmt.Errorf("list meta pixels: %w", cerr)
		}
		if done {
			return out, nil
		}
		after = next
	}
	return nil, fmt.Errorf("list meta pixels: more than %d pages of %d: %w", pixelListMaxPages, pixelListPageSize, ErrPixelListTooLarge)
}

// decodePixel validates one listed pixel. Errors never echo an upstream value.
func decodePixel(raw json.RawMessage) (Pixel, error) {
	var w struct {
		ID            *graphID `json:"id"`
		Name          *string  `json:"name"`
		LastFiredTime *string  `json:"last_fired_time"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return Pixel{}, errors.New("row is not a pixel object of the expected shape")
	}
	if w.ID == nil || !numericIDRE.MatchString(string(*w.ID)) || len(*w.ID) > maxMetaIDDigits {
		return Pixel{}, errors.New("row has no canonical pixel id")
	}
	px := Pixel{ID: string(*w.ID)}
	if w.Name != nil {
		px.Name = *w.Name
	}
	if len(px.Name) > maxPixelNameBytes {
		return Pixel{}, fmt.Errorf("name exceeds %d bytes", maxPixelNameBytes)
	}
	if w.LastFiredTime != nil && *w.LastFiredTime != "" {
		t, err := parseGraphDateTime(*w.LastFiredTime)
		if err != nil {
			return Pixel{}, errors.New("last_fired_time is not a Graph datetime")
		}
		px.LastFiredTime = &t
	}
	return px, nil
}

// parseGraphDateTime reads a Graph API datetime in one of metaTimestampLayouts (Meta's own
// colon-less offset, 2026-12-01T09:30:00+0000, or RFC 3339). The result is in UTC.
func parseGraphDateTime(s string) (time.Time, error) {
	var err error
	for _, layout := range metaTimestampLayouts {
		var t time.Time
		if t, err = time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, err
}
