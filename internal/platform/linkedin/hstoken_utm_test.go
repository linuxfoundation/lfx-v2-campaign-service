// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"strings"
	"testing"
)

// Real HubSpot tokens as self-serve sends them (prod's Plan tab): already percent-encoded. Each
// must reach the URL as sent, so utm_campaign decodes once to what HubSpot matches (#734).
var hsTokens = []string{
	"9324579-AI_dev%3A%20Open%20Source%20GenAI%20%26%20ML%20Summit%20Europe%202025",
	"52245355-Open%20Source%20Summit%20Europe%202027",
}

const hsTokenTestRegURL = "https://events.example/reg/?ref=Acme%20Corp#tickets"

// hsTokenTestBadURL does not parse (`%zz`), so the builder takes its concatenation fallback.
const hsTokenTestBadURL = "https://events.example/%zz"

// TestBuildUTMURL_HSTokenEncodedOnce (#734): the token is appended as sent, not escaped again;
// without a token (or a blank one) the URL is byte for byte what it was before.
func TestBuildUTMURL_HSTokenEncodedOnce(t *testing.T) {
	rows := []struct{ name, token, want string }{
		{"no token", "", "https://events.example/reg?ref=Acme+Corp&utm_content=variant-1&utm_medium=paid-social&utm_source=linkedin&utm_term=events_oss-eu#tickets"},
		{"blank token", "  ", "https://events.example/reg?ref=Acme+Corp&utm_campaign=++&utm_content=variant-1&utm_medium=paid-social&utm_source=linkedin&utm_term=events_oss-eu#tickets"},
	}
	for _, tok := range hsTokens {
		rows = append(rows, struct{ name, token, want string }{tok, tok, "https://events.example/reg?ref=Acme+Corp&utm_campaign=" + tok + "&utm_content=variant-1&utm_medium=paid-social&utm_source=linkedin&utm_term=events_oss-eu#tickets"})
	}
	for _, tc := range rows {
		got := buildUTMURLWithContent(hsTokenTestRegURL, tc.token, "Events | OSS EU", "variant-1")
		if got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
		if strings.Contains(got, "%25") {
			t.Errorf("%s: token escaped twice: %s", tc.name, got)
		}
		if tok := strings.TrimSpace(tc.token); tok != "" {
			// An unparseable base takes the concatenation fallback, which must not re-escape either.
			fb := buildUTMURLWithContent(hsTokenTestBadURL, tc.token, "Events | OSS EU", "variant-1")
			if !strings.Contains(fb, "utm_campaign="+tok) || strings.Contains(fb, "%25") {
				t.Errorf("%s: fallback URL %s", tc.name, fb)
			}
		}
	}
}
