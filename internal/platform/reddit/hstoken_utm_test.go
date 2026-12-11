// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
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
		in.CarouselCards = make([]CarouselCard, 2)
		for i := range in.CarouselCards {
			in.CarouselCards[i] = CarouselCard{
				ImageURLSource: func(context.Context) (string, error) { return lateThumb, nil },
				Headline:       "Card",
				DestinationURL: "https://events.example/card",
			}
		}
		cards, err := resolveCarouselCards(context.Background(), in)
		if err != nil || len(cards) != 2 {
			t.Fatalf("%s: resolveCarouselCards = %d card(s), %v", tc.name, len(cards), err)
		}
		card := cards[1].DestinationURL
		for _, c := range []struct{ got, want string }{{buildRedditUTMURL(in, 0), tc.wantClick}, {displayRedditUTMURL(in, 0), tc.wantDisplay}, {card, tc.wantCard}} {
			if c.got != c.want || strings.Contains(c.got, "%25") {
				t.Errorf("%s:\n got %s\nwant %s", tc.name, c.got, c.want)
			}
		}
		if tc.token != "" {
			// An unparseable base takes the concatenation fallback, which must not re-escape either.
			got := buildRedditUTMURLFrom(hsTokenTestBadURL, redditUTMParams(in, 0), in.HSToken)
			if !strings.Contains(got, "utm_campaign="+tc.token) || strings.Contains(got, "%25") {
				t.Errorf("%s: fallback URL %s", tc.name, got)
			}
		}
	}
}
