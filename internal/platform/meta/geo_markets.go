// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// US metro areas (#1181): targeting.geoMarkets, Meta's `geo_locations.geo_markets`, each a Comscore
// Market key (Basic Targeting reference, read 2026-12-29: `{"key": "COMSCORE_MARKET:2001"}`).
//
// The geo-location metadata read the other places are proved with (checkGeoLocations) documents no
// geo market parameter. Two things stand in for it: a Comscore Market lies in the US by definition,
// so its country is known without a read, and one delivery estimate for exactly these keys, a read,
// shows whether Meta accepts them before anything is created.

// geoMarketCountry is the country every Comscore Market is in.
const geoMarketCountry = "US"

// geoMarketKeyRE is a Comscore Market key.
var geoMarketKeyRE = regexp.MustCompile(`^COMSCORE_MARKET:[1-9][0-9]{0,9}$`)

// normalizeGeoMarkets trims, upper-cases and de-duplicates the metro area keys, at most MaxGeoKeys.
func normalizeGeoMarkets(markets []string) ([]string, error) {
	var out []string
	for _, raw := range markets {
		key := strings.ToUpper(strings.TrimSpace(raw))
		if !geoMarketKeyRE.MatchString(key) {
			return nil, targetingInvalid("geoMarkets entry %s is not a Meta metro area key (like COMSCORE_MARKET:2001)", domain.CallerValue(raw))
		}
		if !slices.Contains(out, key) {
			out = append(out, key)
		}
	}
	if len(out) > MaxGeoKeys {
		return nil, targetingInvalid("geoMarkets names %d metro areas; at most %d are allowed", len(out), MaxGeoKeys)
	}
	return out, nil
}

// excludedBesideGeoMarkets refuses an excluded US place beside metro areas: Meta names no market for
// it, so whether it lies in one, and the exclusion does anything, cannot be told.
func excludedBesideGeoMarkets(t *AudienceTargeting, kind, key, cc string) error {
	if len(t.GeoMarkets) == 0 || cc != geoMarketCountry {
		return nil
	}
	return domain.PreflightRefusalf("meta targeting: excluded %s %s is in the US and cannot be combined with geoMarkets, because Meta does not say which metro area a place is in; remove one; nothing was created", kind, domain.CallerValue(key))
}

// checkGeoMarkets proves, before the first mutating call, that t's metro areas overlap no other
// targeted place and that Meta accepts their keys. countries are every country the ad set targets or
// has a smaller place in. A US one is refused: Meta refuses overlapping locations and names no market
// for a region, city or postal code, so whether they overlap cannot be told.
func (c *Client) checkGeoMarkets(ctx context.Context, t *AudienceTargeting, countries []string) error {
	if t == nil || len(t.GeoMarkets) == 0 {
		return nil
	}
	if slices.Contains(countries, geoMarketCountry) {
		return domain.PreflightRefusalf("meta targeting: geoMarkets are US metro areas and cannot be combined with the US in geoTargets or with a US region, city or postal code, because they could overlap; remove one; nothing was created")
	}
	spec, err := json.Marshal(map[string]any{"geo_locations": map[string]any{"geo_markets": geoKeyRefs(t.GeoMarkets)}})
	if err != nil {
		return fmt.Errorf("meta targeting: encode the metro areas: %w", err)
	}
	q := url.Values{"fields": {"estimate_ready"}, "optimization_goal": {"REACH"}, "targeting_spec": {string(spec)}}
	raw, err := c.getChecked(ctx, "/"+c.account.AccountID+"/delivery_estimate?"+q.Encode())
	if err != nil {
		return fmt.Errorf("meta targeting: the metro areas could not be confirmed with Meta, so nothing was created: %w", err)
	}
	var page struct {
		Data []struct {
			Ready *bool `json:"estimate_ready"`
		} `json:"data"`
	}
	// Ready or not, one answered estimate means Meta took the keys.
	if err := json.Unmarshal(raw, &page); err != nil || len(page.Data) != 1 || page.Data[0].Ready == nil {
		return fmt.Errorf("meta targeting: Meta gave no estimate for the metro areas, so nothing was created")
	}
	return nil
}
