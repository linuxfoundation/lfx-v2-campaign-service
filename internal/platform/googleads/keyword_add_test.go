// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// The add's rules: the create path's (length, match type, case-insensitive duplicate dropped, two
// bids for one keyword refused, bid range) plus the character rule and the 20-keyword cap.
func TestValidateKeywordAdditions(t *testing.T) {
	out, err := ValidateKeywordAdditions([]Keyword{
		{Text: "  Cloud   Native ", MatchType: "phrase"},
		{Text: "cloud native", MatchType: "PHRASE"},
		{Text: "cloud native", MatchType: "EXACT", CPCBid: 1.25},
	})
	if err != nil {
		t.Fatalf("ValidateKeywordAdditions: %v", err)
	}
	if len(out) != 2 || out[0].Text != "Cloud Native" || out[0].MatchType != MatchTypePhrase || out[1].cpcBidMicros != 1_250_000 {
		t.Fatalf("out = %+v", out)
	}
	many := make([]Keyword, MaxKeywordAdditions+1)
	for i := range many {
		many[i] = Keyword{Text: fmt.Sprintf("k%d", i), MatchType: MatchTypeBroad}
	}
	for name, in := range map[string][]Keyword{
		"none":                  nil,
		"blank":                 {{Text: "   ", MatchType: MatchTypeBroad}},
		"81 characters":         {{Text: strings.Repeat("a", 81), MatchType: MatchTypeBroad}},
		"invalid character":     {{Text: "c++", MatchType: MatchTypeBroad}},
		"comma":                 {{Text: "a, b", MatchType: MatchTypeBroad}},
		"match type":            {{Text: "a", MatchType: "BROAD_MATCH"}},
		"two bids for one":      {{Text: "a", MatchType: MatchTypeExact, CPCBid: 1}, {Text: "A", MatchType: MatchTypeExact, CPCBid: 2}},
		"bid below the minimum": {{Text: "a", MatchType: MatchTypeExact, CPCBid: 0.001}},
		"21 distinct keywords":  many,
	} {
		if _, err := ValidateKeywordAdditions(in); err == nil {
			t.Errorf("%s: want a refusal", name)
		}
	}
}

// The read's query names the campaign, the ad group, positive KEYWORD criteria, and each row is
// re-checked against all of them.
func TestListAdGroupKeywords(t *testing.T) {
	row := func(campaign, adGroup, extra string) string {
		return `{"campaign":{"id":"` + campaign + `"},"adGroup":{"id":"` + adGroup + `"},"adGroupCriterion":{"criterionId":"11","type":"KEYWORD","status":"PAUSED",` +
			extra + `"keyword":{"text":"ebpf","matchType":"EXACT"}}}`
	}
	c, last := negativeKeywordServers(t, func(string) string { return `{"results":[` + row("777", "654", "") + `]}` })
	got, err := c.ListAdGroupKeywords(context.Background(), "777", "654")
	if err != nil || len(got) != 1 || got[0] != (AdGroupKeyword{CriterionID: "11", Text: "ebpf", MatchType: MatchTypeExact, Status: "PAUSED"}) {
		t.Fatalf("ListAdGroupKeywords = %+v, %v", got, err)
	}
	_, body := last()
	for _, w := range []string{"campaign.id = 777", "ad_group.id = 654", "ad_group_criterion.type = 'KEYWORD'", "ad_group_criterion.negative = FALSE"} {
		if !strings.Contains(body, w) {
			t.Errorf("query missing %q: %s", w, body)
		}
	}
	for name, r := range map[string]string{
		"another campaign": row("778", "654", ""),
		"another ad group": row("777", "655", ""),
		"a negative":       row("777", "654", `"negative":true,`),
	} {
		c, _ := negativeKeywordServers(t, func(string) string { return `{"results":[` + r + `]}` })
		if _, err := c.ListAdGroupKeywords(context.Background(), "777", "654"); err == nil {
			t.Errorf("%s: want the read refused", name)
		}
	}
	if _, err := c.ListAdGroupKeywords(context.Background(), "777", "0654"); err == nil {
		t.Error("a non-canonical ad group id must be refused before it is interpolated")
	}
}

// One create per call; the acknowledgement must name this ad group; Google's refusal is plain,
// a 5xx or an unusable acknowledgement UNCONFIRMED, a boundary refusal NotAttempted.
func TestAddAdGroupKeyword(t *testing.T) {
	c, last := negativeKeywordServers(t, func(string) string {
		return `{"results":[{"resourceName":"customers/1234567890/adGroupCriteria/654~21"}]}`
	})
	id, err := c.AddAdGroupKeyword(context.Background(), "654", Keyword{Text: "ebpf", MatchType: MatchTypeExact, CPCBid: 0.5})
	if err != nil || id != "21" {
		t.Fatalf("AddAdGroupKeyword = %q, %v", id, err)
	}
	path, body := last()
	if !strings.HasSuffix(path, "adGroupCriteria:mutate") || strings.Count(body, `"create"`) != 1 || !strings.Contains(body, `"cpcBidMicros":500000`) ||
		!strings.Contains(body, `"status":"ENABLED"`) || strings.Contains(body, "negative") || strings.Contains(body, "partialFailure") {
		t.Fatalf("request = %s %s", path, body)
	}

	other, _ := negativeKeywordServers(t, func(string) string {
		return `{"results":[{"resourceName":"customers/1234567890/adGroupCriteria/655~21"}]}`
	})
	if _, err := other.AddAdGroupKeyword(context.Background(), "654", Keyword{Text: "ebpf", MatchType: MatchTypeExact}); !IsOutcomeUnconfirmed(err) {
		t.Errorf("an acknowledgement naming another ad group must be UNCONFIRMED, got %v", err)
	}
	// A repeated key lets Unmarshal keep the last value, which could name this ad group.
	for _, body := range []string{
		`{"results":[{"resourceName":"customers/1234567890/adGroupCriteria/655~21","resourceName":"customers/1234567890/adGroupCriteria/654~21"}]}`,
		`{"results":[{"resourceName":"customers/1234567890/adGroupCriteria/655~21"}],"Results":[{"resourceName":"customers/1234567890/adGroupCriteria/654~21"}]}`,
	} {
		dup, _ := negativeKeywordServers(t, func(string) string { return body })
		if _, err := dup.AddAdGroupKeyword(context.Background(), "654", Keyword{Text: "ebpf", MatchType: MatchTypeExact}); !IsOutcomeUnconfirmed(err) {
			t.Errorf("an acknowledgement repeating a key must be UNCONFIRMED, got %v (%s)", err, body)
		}
	}

	var na interface{ NotAttempted() bool }
	if _, err := c.AddAdGroupKeyword(context.Background(), "654", Keyword{Text: "ebpf!", MatchType: MatchTypeExact}); !errors.As(err, &na) || !na.NotAttempted() {
		t.Errorf("an invalid keyword must be refused NotAttempted, got %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.AddAdGroupKeyword(ctx, "654", Keyword{Text: "ebpf", MatchType: MatchTypeExact}); !errors.As(err, &na) || !na.NotAttempted() {
		t.Errorf("a done context must be NotAttempted, got %v", err)
	}
}
