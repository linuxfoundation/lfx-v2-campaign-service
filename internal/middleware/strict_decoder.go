// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package middleware

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	goahttp "goa.design/goa/v3/http"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// strictBodyRouteSuffixes are the POST routes whose JSON body is decoded strictly: an unknown key
// anywhere in the body is refused instead of dropped.
//
// linkedin-ads/audience-forecast (#985) forecasts the audience of linkedInConfig.targeting, which
// the create refuses with an unknown key (dispatch checkTargetingShape: "a misspelled exclude
// would otherwise be dropped and the campaign created without the caller's exclusions"). A
// forecast that dropped a misspelled "excldue" would count a wider audience than the caller
// meant, for targeting the create then refuses.
//
// Each route also names the top-level keys that may not be an explicit null. Typed decoding
// cannot tell a null from an omitted key, so a null location_facet would forecast the default
// locations audience, while the create refuses a null locationFacet (dispatch
// checkLocationFacetShape) and only an omitted one takes the default.
var strictBodyRouteSuffixes = []strictBodyRoute{
	// bid_pricing (#1005) and each of its keys: a null objective would price the strategy's default
	// where the create refuses a null objective (checkObjectiveShape), and a null bid_pricing would
	// answer the count without the price asked for. A dotted key names a key of that object.
	{suffix: "/linkedin-ads/audience-forecast", nonNullKeys: []string{"location_facet", "bid_pricing",
		"bid_pricing.ad_account_id", "bid_pricing.format", "bid_pricing.objective", "bid_pricing.awareness_goal",
		"bid_pricing.bidding_strategy", "bid_pricing.daily_budget"}},
	// metaConfig (#1128) is free-form, as on the create. Strict at the top level, so a geoTargets put
	// beside metaConfig is refused rather than dropped into a wider estimate.
	{suffix: "/meta-ads/audience-estimate"},
	// A lead form (#1149) is live at once and can never be edited, so a misspelled "disclamer" or
	// "requird" must not publish one without its consent text. A null anywhere is refused too: it
	// would read as omitted, and a consent's "required": null as not required.
	{suffix: "/meta-ads/lead-form-creations", noNulls: true},
	// An audience (#1207): a misspelled or null field would read as omitted and be refused for the wrong
	// reason, or make an audience other than the one asked for.
	{suffix: "/meta-ads/custom-audience-creations", noNulls: true},
	// Conversion events (#1211): a plain "email" must be refused, not dropped, so the caller learns that this
	// route takes hashes only; a null limited_data_use must not read as not asked for.
	{suffix: "/meta-ads/conversion-events", noNulls: true, maxItems: 200 * (1 + 3*5)}, // 200 events, each with 3 lists of up to 5 hashes
	// Reddit conversion events (#1213), for the same reasons.
	{suffix: "/reddit-ads/conversion-events", noNulls: true, maxItems: 200},
	// Reddit customer lists (#1214), so a plain email under another name is refused, not dropped.
	{suffix: "/reddit-ads/customer-lists", noNulls: true},
	{suffix: "/reddit-ads/customer-list-changes", noNulls: true, maxItems: 2500},
}

type strictBodyRoute struct {
	suffix      string
	nonNullKeys []string
	noNulls     bool // refuse an explicit null anywhere in the body
	// maxItems, when set, refuses a body whose lists hold more items in total than the design's limits allow, before Goa's
	// validation. Goa validates every item of a list it already found too long and copies all earlier errors for each
	// bad one, so a few MiB of bad items would hold a CPU for hours, before the caller is authenticated.
	maxItems int
}

// ConnectionRequestDecoder is goahttp.RequestDecoder, except for the strictBodyRouteSuffixes
// routes, whose bodies are decoded with DisallowUnknownFields. Goa turns a decode error into a
// decode_payload 400 carrying the error's text, which the non-echoing encoder does not rewrite,
// so a malformed body is answered with errBodyShape's fixed sentence, never encoding/json's
// message, which would quote the caller's unknown key.
func ConnectionRequestDecoder(r *http.Request) goahttp.Decoder {
	if r.Method == http.MethodPost {
		for _, route := range strictBodyRouteSuffixes {
			if strings.HasSuffix(r.URL.Path, route.suffix) {
				return strictJSONDecoder{body: r.Body, nonNullKeys: route.nonNullKeys, noNulls: route.noNulls, maxItems: route.maxItems}
			}
		}
	}
	return goahttp.RequestDecoder(r)
}

// strictJSONDecoder decodes one JSON value, refusing a repeated key, unknown keys, an explicit null
// for any of nonNullKeys (anywhere, with noNulls), and anything but whitespace after the value.
type strictJSONDecoder struct {
	body        io.Reader
	nonNullKeys []string
	noNulls     bool
	maxItems    int
}

// errBodyShape answers any body that is not one JSON object of the documented keys and types.
var errBodyShape = errors.New("request body must be one JSON object with only the documented keys, each once and of its documented type")

// errTooManyItems answers lists over the route's maxItems.
var errTooManyItems = errors.New("the lists in the request body hold more items than this route takes")

func (d strictJSONDecoder) Decode(v any) error {
	if d.body == nil {
		return io.EOF
	}
	// MaxBodyBytes bounds this read.
	raw, err := io.ReadAll(d.body)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		// Goa reads io.EOF as a missing payload, as goahttp.RequestDecoder answers an empty body.
		return io.EOF
	}
	// encoding/json keeps the last of two repeated keys (matched case-insensitively), so
	// {"location_facet":"profileLocations","location_facet":null} would hide which one counts.
	if identityjson.Check(raw) != nil || hasNullKey(raw, d.nonNullKeys) || d.noNulls && hasNull(raw) {
		return errBodyShape
	}
	if d.maxItems > 0 && hasMoreItems(raw, d.maxItems) {
		return errTooManyItems
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errBodyShape
	}
	// Nothing but whitespace may follow the value. dec.More is not an end-of-input check: it
	// reports false before a stray ] or }, so a body ending "}]" would pass it.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errBodyShape
	}
	return nil
}

// hasNull reports whether raw holds a JSON null at any depth. A malformed body is left to the decode.
func hasNull(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	for {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		if tok == nil {
			return true
		}
	}
}

// hasMoreItems reports whether the lists in raw hold more than limit items in total, at any depth. A malformed body is
// left to the decode.
func hasMoreItems(raw []byte, limit int) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var inList []bool // per open container
	items := 0
	for {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		delim, isDelim := tok.(json.Delim)
		if isDelim && (delim == ']' || delim == '}') {
			inList = inList[:len(inList)-1]
			continue
		}
		if n := len(inList); n > 0 && inList[n-1] {
			if items++; items > limit {
				return true
			}
		}
		if isDelim {
			inList = append(inList, delim == '[')
		}
	}
}

// hasNullKey reports whether raw is a JSON object that sets any of keys, matched as encoding/json
// matches a field (case-insensitively), to null. A dotted key "parent.child" names child inside the
// object parent. A body that is not an object is left to the decode.
func hasNullKey(raw []byte, keys []string) bool {
	if len(keys) == 0 {
		return false
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return false
	}
	for k, v := range obj {
		isNull := bytes.Equal(bytes.TrimSpace(v), []byte("null"))
		for _, want := range keys {
			parent, child, nested := strings.Cut(want, ".")
			if !strings.EqualFold(k, parent) {
				continue
			}
			if !nested && isNull {
				return true
			}
			if nested && !isNull && hasNullKey(v, []string{child}) {
				return true
			}
		}
	}
	return false
}
