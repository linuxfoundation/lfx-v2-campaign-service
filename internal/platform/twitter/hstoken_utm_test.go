// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package twitter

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

// TestBuildTwitterUTMURL_HSTokenEncodedOnce (#734): the tweet destination, the website card's and
// the display copy carry the token as sent, not escaped again; without a token all three are byte
// for byte what they were before.
func TestBuildTwitterUTMURL_HSTokenEncodedOnce(t *testing.T) {
	type row struct{ name, token, wantTweet, wantDisplay, wantCard string }
	rows := []row{{"no token", "",
		"https://events.example/reg/?ref=Acme%20Corp&utm_campaign=oss-eu&utm_content=promoted-tweet&utm_medium=paid-social&utm_source=twitter&utm_term=oss-eu#tickets",
		"https://events.example/reg/?utm_campaign=oss-eu&utm_content=promoted-tweet&utm_medium=paid-social&utm_source=twitter&utm_term=oss-eu",
		"https://events.example/reg/?ref=Acme%20Corp&utm_campaign=oss-eu&utm_content=website-card&utm_medium=paid-social&utm_source=twitter&utm_term=oss-eu#tickets"}}
	for _, tok := range hsTokens {
		rows = append(rows, row{tok, tok,
			"https://events.example/reg/?ref=Acme%20Corp&utm_campaign=" + tok + "&utm_content=promoted-tweet&utm_medium=paid-social&utm_source=twitter&utm_term=oss-eu#tickets",
			"https://events.example/reg/?utm_campaign=" + tok + "&utm_content=promoted-tweet&utm_medium=paid-social&utm_source=twitter&utm_term=oss-eu",
			"https://events.example/reg/?ref=Acme%20Corp&utm_campaign=" + tok + "&utm_content=website-card&utm_medium=paid-social&utm_source=twitter&utm_term=oss-eu#tickets"})
	}
	for _, tc := range rows {
		in := CampaignInput{RegistrationURL: hsTokenTestRegURL, EventName: "OSS EU", EventSlug: "oss-eu", HSToken: tc.token}
		tweet, err1 := buildTwitterUTMURL(in)
		card, err2 := buildTwitterUTMURLWithContent(in, "website-card")
		if err1 != nil || err2 != nil {
			t.Fatalf("%s: %v / %v", tc.name, err1, err2)
		}
		for _, c := range []struct{ got, want string }{{tweet, tc.wantTweet}, {displayTwitterUtmURL(in), tc.wantDisplay}, {card, tc.wantCard}} {
			if c.got != c.want || strings.Contains(c.got, "%25") {
				t.Errorf("%s:\n got %s\nwant %s", tc.name, c.got, c.want)
			}
		}
	}
}
