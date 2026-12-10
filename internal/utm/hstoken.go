// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package utm

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
)

// The HubSpot UTM token (hsToken) a paid ad's destination carries as utm_campaign arrives in
// HubSpot's already percent-encoded form, e.g. `52245355-Open%20Source%20Summit%20Europe%202027`.
// HubSpot matches a click on utm_campaign decoded ONCE, so the token must reach the landing page
// encoded exactly once. Passing it through url.Values.Encode or url.QueryEscape escapes its own
// `%` a second time (`%20` is sent as `%2520`) and the click matches no HubSpot campaign (#734).

// HSTokenQueryValue is the HubSpot token as it is written into a query: trimmed, with its bytes
// kept as they are wherever a query value may hold them (RFC 3986 unreserved bytes, `+`, and a
// well-formed %XX escape), so an already-encoded token reaches HubSpot unchanged. Any other byte
// (a space, `&`, `#`, `=`, a bare `%`, non-ASCII) is percent-escaped, so a raw token cannot end
// or split the parameter. "" when the token is blank.
func HSTokenQueryValue(token string) string {
	token = strings.TrimSpace(token)
	var b strings.Builder
	for i := 0; i < len(token); i++ {
		ch := token[i]
		switch {
		case isUnreserved(ch) || ch == '+':
			b.WriteByte(ch)
		case ch == '%' && i+2 < len(token) && isHex(token[i+1]) && isHex(token[i+2]):
			b.WriteString(token[i : i+3])
			i += 2
		default:
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}

// EncodeQuery is q.Encode() with the HubSpot token as utm_campaign. With no token (blank after
// trimming) it is exactly q.Encode(), so a URL built without one is unchanged. With one, every
// utm_campaign value in q is replaced by a single HSTokenQueryValue(hsToken), written as it is
// rather than escaped a second time. Keys stay sorted as Encode sorts them, so a token with
// nothing to escape (`hs1`) gives the same bytes as before.
func EncodeQuery(q url.Values, hsToken string) string {
	tok := HSTokenQueryValue(hsToken)
	if tok == "" {
		return q.Encode()
	}
	keys := make([]string, 0, len(q)+1)
	for k := range q {
		if k != "utm_campaign" {
			keys = append(keys, k)
		}
	}
	keys = append(keys, "utm_campaign")
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		vs := q[k]
		if k == "utm_campaign" {
			vs = []string{""}
		}
		for _, v := range vs {
			if b.Len() > 0 {
				b.WriteByte('&')
			}
			b.WriteString(url.QueryEscape(k))
			b.WriteByte('=')
			if k == "utm_campaign" {
				b.WriteString(tok)
			} else {
				b.WriteString(url.QueryEscape(v))
			}
		}
	}
	return b.String()
}

// isUnreserved reports whether c is an RFC 3986 §2.3 unreserved character.
func isUnreserved(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
		c == '-' || c == '.' || c == '_' || c == '~'
}

// isHex reports whether c is an ASCII hex digit.
func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}
