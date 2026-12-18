// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Targeting entity names by URN (#887): the audience read returns LinkedIn's pivot
// values as URNs, and the industry and country ones have no fixed list a UI can name them from.
// LinkedIn names them through the same adTargetingEntities resource the typeahead (#585) reads,
// with its URN finder (Ad Targeting › Find Entities by URNs):
//
//	GET /rest/adTargetingEntities?q=urns&urns=List(urn%3Ali%3Aindustry%3A4,urn%3Ali%3Ageo%3A103644278)&queryVersion=QUERY_USES_URNS
//
// Each element carries {urn, facetUrn, name}. locale is left to LinkedIn's documented default
// (language en, country US), as the typeahead leaves it. The answer is LinkedIn's own taxonomy,
// the same for every token and every ad account.

// MaxTargetingNameURNsPerRequest bounds the URNs one q=urns request names. LinkedIn documents no
// limit; this keeps the request URL short (50 encoded geo URNs are about 1.6 KB) and is well above
// the industries and countries one audience read usually returns.
const MaxTargetingNameURNsPerRequest = 50

// maxTargetingNameRunes bounds a returned name, in characters. A local bound: LinkedIn's longest
// industry and location names are well under it.
const maxTargetingNameRunes = 200

// nameableURNRE is the URN shape ResolveTargetingEntityNames looks up: an industry or a geo URN
// with a canonical positive id. These are the two audience dimensions with no fixed list (job
// function and seniority are short fixed lists a UI names itself; company size is not a URN).
var nameableURNRE = regexp.MustCompile(`^urn:li:(industry|geo):[1-9][0-9]{0,18}$`)

// IsNameableTargetingURN reports whether ResolveTargetingEntityNames would look urn up.
func IsNameableTargetingURN(urn string) bool { return nameableURNRE.MatchString(urn) }

// ResolveTargetingEntityNames names industry and geo URNs through LinkedIn's adTargetingEntities
// URN finder, MaxTargetingNameURNsPerRequest per request, and returns the names found by URN.
//
// A URN that is not nameable (IsNameableTargetingURN) is not sent. A URN LinkedIn does not answer
// for is simply absent from the map: the caller shows the value as it was. An element is kept only
// when its urn is one that was asked for and its name, trimmed, is non-empty valid UTF-8 of at most
// maxTargetingNameRunes characters with no control character; anything else is dropped, so an
// unexpected answer can only leave a value unnamed, never misname it.
//
// Each request is sent ONCE (withSendOnce): the names decorate a read that has already succeeded,
// so a 429 comes back as the error rather than spending the read's budget, and the shared LF
// token's quota, on a retry. The first failure ends the lookup and returns the error with no names.
func (c *Client) ResolveTargetingEntityNames(ctx context.Context, urns []string) (map[string]string, error) {
	want := make([]string, 0, len(urns))
	asked := make(map[string]struct{}, len(urns))
	for _, u := range urns {
		if !nameableURNRE.MatchString(u) {
			continue
		}
		if _, dup := asked[u]; dup {
			continue
		}
		asked[u] = struct{}{}
		want = append(want, u)
	}
	names := make(map[string]string, len(want))
	for start := 0; start < len(want); start += MaxTargetingNameURNsPerRequest {
		batch := want[start:min(start+MaxTargetingNameURNsPerRequest, len(want))]
		encoded := make([]string, len(batch))
		for i, u := range batch {
			encoded[i] = restliEncode(u)
		}
		resp, err := c.doRequest(withSendOnce(ctx), http.MethodGet, "adTargetingEntities", nil, map[string]string{
			"q":            "urns",
			"urns":         "List(" + strings.Join(encoded, ",") + ")",
			"queryVersion": "QUERY_USES_URNS",
		}, nil)
		if err != nil {
			return nil, fmt.Errorf("resolve linkedin targeting entity names: %w", err)
		}
		if resp.Elements == nil {
			return nil, errors.New("resolve linkedin targeting entity names: a 2xx response with no elements field")
		}
		for _, el := range *resp.Elements {
			urn := strings.TrimSpace(el.URN)
			if _, ok := asked[urn]; !ok {
				continue
			}
			if _, done := names[urn]; done {
				continue
			}
			if name, ok := usableTargetingName(el.Name); ok {
				names[urn] = name
			}
		}
	}
	return names, nil
}

// usableTargetingName trims name and reports whether it may be published: non-empty, valid UTF-8,
// at most maxTargetingNameRunes characters, free of control characters and free of U+FFFD.
// encoding/json replaces invalid UTF-8 bytes and a lone surrogate escape (\uD800) with U+FFFD
// without an error, so a name carrying one was damaged on the wire and is not shown or cached; no
// LinkedIn industry or place name contains the replacement character itself.
func usableTargetingName(name string) (string, bool) {
	n := strings.TrimSpace(name)
	if n == "" || !utf8.ValidString(n) || utf8.RuneCountInString(n) > maxTargetingNameRunes {
		return "", false
	}
	if strings.ContainsRune(n, utf8.RuneError) {
		return "", false
	}
	if strings.IndexFunc(n, unicode.IsControl) >= 0 {
		return "", false
	}
	return n, true
}
