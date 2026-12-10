// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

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

// TestBuildRedditUTMURL_HSTokenEncodedOnce (#734): the click URL, its display copy and a carousel
// card's destination carry the token as sent, not escaped again; without a token all three are
// byte for byte what they were before.
func TestBuildRedditUTMURL_HSTokenEncodedOnce(t *testing.T) {
	type row struct{ name, token, wantClick, wantDisplay, wantCard string }
	rows := []row{{"no token", "",
		"https://events.example/reg?ref=Acme+Corp&utm_campaign=oss-eu&utm_content=variant-1&utm_medium=paid-social&utm_source=reddit&utm_term=oss-eu#tickets",
		"https://events.example/reg/?utm_campaign=oss-eu&utm_content=variant-1&utm_medium=paid-social&utm_source=reddit&utm_term=oss-eu",
		"https://events.example/card?utm_campaign=oss-eu&utm_content=card-2&utm_medium=paid-social&utm_source=reddit&utm_term=oss-eu"}}
	for _, tok := range hsTokens {
		rows = append(rows, row{tok, tok,
			"https://events.example/reg?ref=Acme+Corp&utm_campaign=" + tok + "&utm_content=variant-1&utm_medium=paid-social&utm_source=reddit&utm_term=oss-eu#tickets",
			"https://events.example/reg/?utm_campaign=" + tok + "&utm_content=variant-1&utm_medium=paid-social&utm_source=reddit&utm_term=oss-eu",
			"https://events.example/card?utm_campaign=" + tok + "&utm_content=card-2&utm_medium=paid-social&utm_source=reddit&utm_term=oss-eu"})
	}
	for _, tc := range rows {
		in := CampaignInput{RegistrationURL: hsTokenTestRegURL, EventName: "OSS EU", EventSlug: "oss-eu", HSToken: tc.token}
		card := buildRedditUTMURLFrom("https://events.example/card", carouselCardUTM(in, 1), in.HSToken)
		for _, c := range []struct{ got, want string }{{buildRedditUTMURL(in, 0), tc.wantClick}, {displayRedditUTMURL(in, 0), tc.wantDisplay}, {card, tc.wantCard}} {
			if c.got != c.want || strings.Contains(c.got, "%25") {
				t.Errorf("%s:\n got %s\nwant %s", tc.name, c.got, c.want)
			}
		}
	}
}
