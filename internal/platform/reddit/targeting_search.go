// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/textfold"
)

// ---------------------------------------------------------------------------
// Targeting search (#870): Reddit locations and interests by name, for the create form's pickers.
//
// Reddit Ads API v3 (public OpenAPI document, https://ads-api.reddit.com/api/v3/openapi.json):
//   - GET /targeting/geolocations (list_geolocations) takes the optional query parameters
//     country (ISO 3166-1 alpha-2), cities_search (city name, substring match) and postal_code,
//     and answers ListGeolocationsResponse: a required data array of components_schema_geolocation
//     {id, name, country, region, dma (integer), city, postal_code}. The documented ids are a
//     region ("US-VA") and a city ("CA:6167865"); subcountry_geo.go adds a DMA ("662") and a
//     country ("US").
//   - GET /targeting/interests (list_interests) takes no parameter and answers ListInterestsResponse:
//     a required data array of components_schema_interest {id, name, category}; the documented id
//     is "animals_v2". The list is not scoped to an ad account.
//
// Neither response documents pagination; the reads still follow pagination.next_url, as the
// interest resolution (targeting_resolution.go) does, so an answer that does page is read to its
// cap rather than silently cut. postal_code is never sent and a postal-code entry is never kept.
//
// VERIFICATION LEVEL: none of it has been exercised against a live account, which is why the
// dispatcher keeps the read behind REDDIT_TARGETING_LOOKUP_ENABLED.
// ---------------------------------------------------------------------------

const (
	// TargetingSearchLocation and TargetingSearchInterest are the kinds SearchTargeting serves.
	TargetingSearchLocation = "location"
	TargetingSearchInterest = "interest"

	// MaxTargetingQueryLen bounds the trimmed query, in characters. The design declares no length
	// on the raw query (Goa would count the padding), so this is the only bound.
	MaxTargetingQueryLen = 100
	// DefaultTargetingSearchLimit and MaxTargetingSearchLimit bound the options one search returns.
	DefaultTargetingSearchLimit = 25
	MaxTargetingSearchLimit     = 100

	// GeoKindCountry, GeoKindRegion, GeoKindDMA and GeoKindCity are a location's kind, read from
	// the shape of its id.
	GeoKindCountry = "country"
	GeoKindRegion  = "region"
	GeoKindDMA     = "dma"
	GeoKindCity    = "city"

	// maxTargetingNameRunes bounds a name or region Reddit sends; a longer one is not believed.
	maxTargetingNameRunes = 200
	// maxGeolocationItems and maxInterestItems bound the items one read holds, independently of
	// Reddit's page size; more fails the read.
	maxGeolocationItems = 50000
	maxInterestItems    = 5000
	// maxInterestIDLen bounds an interest id.
	maxInterestIDLen = 64
	// maxDMACode is the largest DMA code a three-digit id can carry.
	maxDMACode = 999
)

var (
	// ErrTargetingSearchInvalid marks a search this client refuses to send: an unknown kind, a
	// missing or unknown country for a location search, a country on an interest search, a blank,
	// over-long or control-character query, or a limit out of range.
	ErrTargetingSearchInvalid = errors.New("reddit: invalid targeting search")

	// ErrTargetingListMalformed marks a 2xx geolocation or interest list this client cannot
	// believe: a duplicated key, a missing data list, an unusable or repeated id, a name that is
	// blank, too long or holds a control character, a location outside the country asked for, a
	// geolocation next page that changes the filters, or an item bound overrun. Upstream text
	// never appears in it.
	ErrTargetingListMalformed = errors.New("reddit: targeting list could not be confirmed")

	// interestIDRe is an interest id: letters, digits and underscores, as "animals_v2".
	interestIDRe = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	// postalIDRe is the shape a postal-code geolocation id is assumed to take ("US-90210"): a
	// country, a hyphen and four or more characters, longer than any ISO 3166-2 subdivision part.
	// Such an entry is dropped, never offered.
	postalIDRe = regexp.MustCompile(`^[A-Z]{2}-[A-Z0-9 ]{4,12}$`)
)

// TargetingSearchKinds returns the kinds SearchTargeting serves, in a fixed order.
func TargetingSearchKinds() []string {
	return []string{TargetingSearchLocation, TargetingSearchInterest}
}

// TargetingSearch is one normalized search: the kind, the uppercased country (location only), the
// trimmed query ("" for none) and the limit.
type TargetingSearch struct {
	Kind    string
	Country string
	Query   string
	Limit   int
}

// NormalizeTargetingSearch checks and normalizes a search. The service layer and the dispatcher
// share it, so they cannot disagree on what reaches Reddit. country, query and limit are nil when
// absent; a nil limit is DefaultTargetingSearchLimit, and an explicit one must be in range (0
// included: it is refused, never read as the default). The query's length is counted after
// trimming.
func NormalizeTargetingSearch(kind string, country, query *string, limit *int) (TargetingSearch, error) {
	out := TargetingSearch{Kind: kind, Limit: DefaultTargetingSearchLimit}
	if limit != nil {
		out.Limit = *limit
	}
	switch kind {
	case TargetingSearchLocation:
		if country == nil {
			return TargetingSearch{}, fmt.Errorf("%w: a location search needs a country", ErrTargetingSearchInvalid)
		}
		c := strings.ToUpper(strings.TrimSpace(*country))
		if !geoCodeRE.MatchString(c) || !iso3166Alpha2[c] {
			return TargetingSearch{}, fmt.Errorf("%w: country is not an ISO 3166-1 alpha-2 code", ErrTargetingSearchInvalid)
		}
		out.Country = c
	case TargetingSearchInterest:
		if country != nil {
			return TargetingSearch{}, fmt.Errorf("%w: an interest search takes no country", ErrTargetingSearchInvalid)
		}
	default:
		return TargetingSearch{}, fmt.Errorf("%w: unknown type", ErrTargetingSearchInvalid)
	}
	if query != nil {
		// Encoding and control characters are checked on the value as sent, so a trailing "\n"
		// that TrimSpace would remove is still refused (as the design's pattern refuses it over
		// HTTP); blankness and length are judged after trimming.
		q := strings.TrimSpace(*query)
		switch {
		case !utf8.ValidString(*query):
			return TargetingSearch{}, fmt.Errorf("%w: query is not valid UTF-8", ErrTargetingSearchInvalid)
		case strings.IndexFunc(*query, unicode.IsControl) >= 0:
			return TargetingSearch{}, fmt.Errorf("%w: query holds a control character", ErrTargetingSearchInvalid)
		case q == "":
			return TargetingSearch{}, fmt.Errorf("%w: query is blank", ErrTargetingSearchInvalid)
		case utf8.RuneCountInString(q) > MaxTargetingQueryLen:
			return TargetingSearch{}, fmt.Errorf("%w: query is longer than %d characters", ErrTargetingSearchInvalid, MaxTargetingQueryLen)
		}
		out.Query = q
	}
	if out.Limit < 1 || out.Limit > MaxTargetingSearchLimit {
		return TargetingSearch{}, fmt.Errorf("%w: limit must be 1-%d", ErrTargetingSearchInvalid, MaxTargetingSearchLimit)
	}
	return out, nil
}

// NameMatches reports whether name contains the trimmed query, ignoring case. Case is folded with
// textfold.Key, not strings.ToLower: lowering keeps 'σ' and 'ς' apart, so "ΡΌΔΟΣ" would miss
// "Ρόδος". An empty query matches every name.
func NameMatches(name, query string) bool {
	if query == "" {
		return true
	}
	return strings.Contains(textfold.Key(name), textfold.Key(query))
}

// Geolocation is one targetable location. ID is exactly what the create takes; Kind is read from
// its shape (GeoKindCountry, GeoKindRegion, GeoKindDMA or GeoKindCity). Region and DMA are Reddit's
// own fields, empty and nil when it sent none.
type Geolocation struct {
	ID      string
	Name    string
	Kind    string
	Country string
	Region  string
	DMA     *int64
}

// Interest is one targetable interest. ID is exactly what redditConfig.interests takes.
type Interest struct {
	ID   string
	Name string
}

type geolocationElement struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Country    string `json:"country"`
	Region     string `json:"region"`
	DMA        *int64 `json:"dma"`
	PostalCode string `json:"postal_code"`
}

// geolocationKind returns the kind and country of a geolocation id as Reddit sent it, or "" when
// the id is none of the shapes a create accepts. The id is matched raw: an id that would need
// normalizing is not one to offer back verbatim.
func geolocationKind(id string) (kind, country string) {
	switch {
	case geoCodeRE.MatchString(id):
		if !iso3166Alpha2[id] {
			return "", ""
		}
		return GeoKindCountry, id
	case subCountryRegionRE.MatchString(id):
		kind = GeoKindRegion
	case subCountryCityRE.MatchString(id):
		kind = GeoKindCity
	case subCountryDMARE.MatchString(id):
		kind = GeoKindDMA
	default:
		return "", ""
	}
	country = subCountryCountry(id)
	if !iso3166Alpha2[country] {
		return "", ""
	}
	return kind, country
}

// validTargetingText reports whether s, the raw value Reddit sent (before trimming, so a control
// character in the padding is still seen), can be shown as a label: valid UTF-8, at most
// maxTargetingNameRunes characters, and no control character. Only controls are refused: a
// no-break space, a zero-width joiner or a soft hyphen is ordinary text in a place name, and
// refusing it would fail a whole country listing or the whole interest list.
func validTargetingText(s string) bool {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > maxTargetingNameRunes {
		return false
	}
	return strings.IndexFunc(s, unicode.IsControl) < 0
}

// hasVisibleRune reports whether s has at least one rune that shows: graphic, not a space, not a
// format character (Cf: a zero-width joiner, a soft hyphen, a bidi mark) and not a variation
// selector (U+FE00-U+FE0F, U+E0100-U+E01EF and the Mongolian ones: marks that only modify the
// rune before them, so a lone U+FE0F shows nothing). A name of only invisible characters would be
// an option with no label; a joiner, soft hyphen or variation selector INSIDE a visible name is
// still accepted.
func hasVisibleRune(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsGraphic(r) && !unicode.IsSpace(r) && !unicode.Is(unicode.Cf, r) &&
			!unicode.Is(unicode.Variation_Selector, r) && !unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r)
	}) >= 0
}

// geolocationNextPageCheck returns a check for each geolocation next page: it must keep exactly the
// country and cities_search of the first request and carry no postal_code, so a next_url cannot
// widen or redirect the read. A drifted page fails with fixed text; the URL and query, which carry
// the operator's text, are never quoted.
func geolocationNextPageCheck(country, citiesSearch string) func(next string) error {
	return func(next string) error {
		_, rawQuery, _ := strings.Cut(next, "?")
		q, err := url.ParseQuery(rawQuery)
		if err != nil {
			return fmt.Errorf("%w: a next page's query does not parse", ErrTargetingListMalformed)
		}
		sameOne := func(key, want string) bool {
			vals, present := q[key]
			if want == "" {
				return !present
			}
			return len(vals) == 1 && vals[0] == want
		}
		if !sameOne("country", country) || !sameOne("cities_search", citiesSearch) {
			return fmt.Errorf("%w: a next page changes the search filters", ErrTargetingListMalformed)
		}
		if _, present := q["postal_code"]; present {
			return fmt.Errorf("%w: a next page asks for postal codes", ErrTargetingListMalformed)
		}
		return nil
	}
}

// decodeTargetingPage decodes one list page into out, refusing a body identityjson rejects (a
// duplicated key resolved last-wins could hide or invent an entry) and a missing data list.
func decodeTargetingPage(resp *apiResponse, out any, page int) error {
	if resp.raw != nil && identityjson.Check(resp.raw) != nil {
		return fmt.Errorf("%w: page %d: duplicated key or malformed text", ErrTargetingListMalformed, page)
	}
	if len(resp.Data) == 0 || string(resp.Data) == "null" || json.Unmarshal(resp.Data, out) != nil {
		return fmt.Errorf("%w: page %d: no data list", ErrTargetingListMalformed, page)
	}
	return nil
}

// ListGeolocations lists the geolocations Reddit offers in country (an uppercased ISO code), with
// cities_search=citiesSearch when it is not empty. postal_code is never sent. A postal-code entry
// (one with postal_code set, or a postal-shaped id) is dropped and counted in dropped. Every other
// entry must be believable — a country, region, DMA or city id of country, a name and region with
// no control character (checked raw, before trimming), a country consistent with the id, an id
// not seen before — or the read fails with ErrTargetingListMalformed and returns nothing. Every
// next page must keep the same country and cities_search and carry no postal_code
// (geolocationNextPageCheck). A walk still paging at the cap returns what it read with truncated
// true. The query is the operator's text and never appears in an error:
// a failed cities_search read returns a citiesSearchError, whose text is fixed.
func (c *Client) ListGeolocations(ctx context.Context, country, citiesSearch string) (rows []Geolocation, truncated bool, dropped int, err error) {
	if !geoCodeRE.MatchString(country) || !iso3166Alpha2[country] {
		return nil, false, 0, fmt.Errorf("%w: country is not an ISO 3166-1 alpha-2 code", ErrTargetingSearchInvalid)
	}
	q := url.Values{}
	q.Set("country", country)
	if citiesSearch != "" {
		q.Set("cities_search", citiesSearch)
	}
	out := make([]Geolocation, 0)
	seen := map[string]struct{}{}
	werr := c.walkPagesChecked(ctx, http.MethodGet, "/targeting/geolocations?"+q.Encode(), nil, targetingLookupMaxPages, errTargetingLookupPageCap,
		geolocationNextPageCheck(country, citiesSearch),
		func(page int, resp *apiResponse) error {
			var els []geolocationElement
			if err := decodeTargetingPage(resp, &els, page); err != nil {
				return err
			}
			for _, e := range els {
				if strings.TrimSpace(e.PostalCode) != "" || postalIDRe.MatchString(e.ID) {
					dropped++
					continue
				}
				kind, idCountry := geolocationKind(e.ID)
				if kind == "" {
					return fmt.Errorf("%w: page %d: a geolocation has an unusable id", ErrTargetingListMalformed, page)
				}
				if idCountry != country {
					return fmt.Errorf("%w: page %d: a geolocation is outside the country asked for", ErrTargetingListMalformed, page)
				}
				if ec := strings.TrimSpace(e.Country); ec != "" && ec != country {
					return fmt.Errorf("%w: page %d: a geolocation names another country", ErrTargetingListMalformed, page)
				}
				if !validTargetingText(e.Name) || !validTargetingText(e.Region) {
					return fmt.Errorf("%w: page %d: a geolocation has an unusable name or region", ErrTargetingListMalformed, page)
				}
				name := strings.TrimSpace(e.Name)
				region := strings.TrimSpace(e.Region)
				if !hasVisibleRune(name) {
					return fmt.Errorf("%w: page %d: a geolocation has an unusable name or region", ErrTargetingListMalformed, page)
				}
				if e.DMA != nil && (*e.DMA < 1 || *e.DMA > maxDMACode) {
					return fmt.Errorf("%w: page %d: a geolocation has an unusable dma", ErrTargetingListMalformed, page)
				}
				// A DMA's id IS its Nielsen market code (subCountryDMARE), so a dma field that
				// names another market contradicts the row: which one would the create target?
				if kind == GeoKindDMA && e.DMA != nil && strconv.FormatInt(*e.DMA, 10) != e.ID {
					return fmt.Errorf("%w: page %d: a dma's code disagrees with its id", ErrTargetingListMalformed, page)
				}
				if _, dup := seen[e.ID]; dup {
					return fmt.Errorf("%w: page %d: the same geolocation was listed twice", ErrTargetingListMalformed, page)
				}
				if len(out) >= maxGeolocationItems {
					return fmt.Errorf("%w: more than %d geolocations", ErrTargetingListMalformed, maxGeolocationItems)
				}
				seen[e.ID] = struct{}{}
				g := Geolocation{ID: e.ID, Name: name, Kind: kind, Country: idCountry, Region: region}
				if e.DMA != nil {
					v := *e.DMA
					g.DMA = &v
				}
				out = append(out, g)
			}
			return nil
		})
	if errors.Is(werr, errTargetingLookupPageCap) {
		return out, true, dropped, nil
	}
	if werr != nil {
		if citiesSearch != "" {
			// The request path carries cities_search=<query>, and the client's transport,
			// status and 429 errors quote that path: keep the chain for errors.Is/As, but give
			// the error fixed text so the operator's query never reaches a log line.
			return nil, false, 0, &citiesSearchError{err: werr}
		}
		return nil, false, 0, fmt.Errorf("list reddit geolocations: %w", werr)
	}
	return out, false, dropped, nil
}

// citiesSearchError is a failed cities_search read. Error is fixed text, because the wrapped
// client error quotes the request path and with it the operator's query; Unwrap keeps the chain,
// so callers still classify deadlines, statuses and malformed answers.
type citiesSearchError struct{ err error }

func (e *citiesSearchError) Error() string {
	if errors.Is(e.err, ErrTargetingListMalformed) {
		return "list reddit geolocations (cities search): " + ErrTargetingListMalformed.Error()
	}
	var ae *apiError
	if errors.As(e.err, &ae) {
		// The status is a number Reddit sent, never text or the request path.
		return fmt.Sprintf("list reddit geolocations (cities search): upstream status %d", ae.StatusCode)
	}
	if errors.Is(e.err, context.DeadlineExceeded) {
		return "list reddit geolocations (cities search): timed out"
	}
	return "list reddit geolocations (cities search): upstream read failed"
}

func (e *citiesSearchError) Unwrap() error { return e.err }

// ListInterests lists every interest Reddit offers, in Reddit's order. Every entry must be
// believable — an id of letters, digits and underscores, at most 64 characters, not seen before
// (ignoring case), and a non-blank name with no control character, checked raw before trimming —
// or the read fails with
// ErrTargetingListMalformed and returns nothing. Unlike ListGeolocations, a walk still paging at
// the cap is an error: the list is cached, and a cut list would hide interests for the whole TTL.
func (c *Client) ListInterests(ctx context.Context) ([]Interest, error) {
	out := make([]Interest, 0)
	seen := map[string]struct{}{}
	err := c.walkPagesCapped(ctx, http.MethodGet, "/targeting/interests", nil, targetingLookupMaxPages, errTargetingLookupPageCap,
		func(page int, resp *apiResponse) error {
			var els []interestElement
			if err := decodeTargetingPage(resp, &els, page); err != nil {
				return err
			}
			for _, e := range els {
				if len(e.ID) > maxInterestIDLen || !interestIDRe.MatchString(e.ID) {
					return fmt.Errorf("%w: page %d: an interest has an unusable id", ErrTargetingListMalformed, page)
				}
				key := strings.ToLower(e.ID)
				if _, dup := seen[key]; dup {
					return fmt.Errorf("%w: page %d: the same interest was listed twice", ErrTargetingListMalformed, page)
				}
				name := strings.TrimSpace(e.Name)
				if !hasVisibleRune(name) || !validTargetingText(e.Name) {
					return fmt.Errorf("%w: page %d: an interest has an unusable name", ErrTargetingListMalformed, page)
				}
				if len(out) >= maxInterestItems {
					return fmt.Errorf("%w: more than %d interests", ErrTargetingListMalformed, maxInterestItems)
				}
				seen[key] = struct{}{}
				out = append(out, Interest{ID: e.ID, Name: name})
			}
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("list reddit interests: %w", err)
	}
	return out, nil
}
