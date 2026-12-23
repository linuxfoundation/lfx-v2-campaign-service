// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

// Performance Max URL exclusions (C11 part 1, #1085). Google keeps final-URL expansion off a
// page through a NEGATIVE WEBPAGE campaign criterion ("Negative WEBPAGE criteria can be used to
// exclude specific URLs from final URL expansion",
// https://developers.google.com/google-ads/api/performance-max/create-campaign-criteria). The
// criteria ride the Step 4 campaignCriteria:mutate with the other campaign criteria, so they
// commit or fail with them, before the asset group exists.
//
// The shape is Google's documented WebpageInfo: criterionName (required on create) and one URL
// condition. A URL condition takes CONTAINS (Google's default) or EQUALS, and EQUALS needs a full
// http(s) URL, as Google's AI Max webpage rules say. Not yet probed on Performance Max: the
// validateOnly probe is listed on #1085, and the whole field stays behind
// GOOGLE_ADS_PMAX_URL_EXCLUSIONS_ENABLED (the dispatcher's gate) until it passes.

// maxPerformanceMaxURLExclusions is this client's cap on URL exclusions in one create. It is our
// bound, not Google's: it keeps the Step 4 batch small, and a create needing more is a list to
// manage after create, not at it.
const maxPerformanceMaxURLExclusions = 100

// maxURLExclusionLength bounds one entry. Google documents no length for a webpage condition
// argument; 2048 is the common URL ceiling, so a longer entry is a mistake rather than a page.
const maxURLExclusionLength = 2048

// URL exclusion match types, as a caller sends them (lower case) and as Google's
// WebpageConditionOperator spells them.
const (
	urlExclusionMatchContains = "contains"
	urlExclusionMatchEquals   = "equals"

	webpageOperandURL       = "URL"
	webpageOperatorContains = "CONTAINS"
	webpageOperatorEquals   = "EQUALS"
)

// URLExclusion is one page Performance Max must not expand to (C11, #1085). URL is a path or
// substring for Match "contains", or a full http(s) URL for Match "equals". Match is optional
// and defaults to "contains", Google's default operator.
type URLExclusion struct {
	URL   string
	Match string
}

// webpageConditionInfo is Google's WebpageConditionInfo.
type webpageConditionInfo struct {
	Operand  string `json:"operand"`
	Operator string `json:"operator"`
	Argument string `json:"argument"`
}

// webpageInfo is Google's WebpageInfo, sent on a negative campaign criterion as a URL
// exclusion. criterionName is required on create.
type webpageInfo struct {
	CriterionName string                 `json:"criterionName"`
	Conditions    []webpageConditionInfo `json:"conditions"`
}

// validatePerformanceMaxURLExclusions resolves in.PerformanceMaxURLExclusions into the webpage
// criteria Step 4 sends. It refuses, never drops: the list on any channel but Performance Max,
// the list while final-URL expansion is off (an exclusion only narrows expansion, so with it off
// the list would do nothing the caller could see), and any malformed entry. Exact repeats (same
// match and URL after trimming) collapse to one. Nothing is sent for an empty list.
func validatePerformanceMaxURLExclusions(kind string, in CampaignInput) ([]webpageInfo, error) {
	list := in.PerformanceMaxURLExclusions
	if len(list) == 0 {
		return nil, nil
	}
	if kind != campaignKindPerformanceMax {
		return nil, fmt.Errorf("google-ads: PerformanceMaxURLExclusions is not supported on %s (URL exclusions narrow Performance Max final-URL expansion); omit it", kind)
	}
	if !in.PerformanceMaxFinalURLExpansion {
		return nil, fmt.Errorf("google-ads: PerformanceMaxURLExclusions needs PerformanceMaxFinalURLExpansion on (a URL exclusion only keeps final-URL expansion off a page, and expansion is off on this create); set performanceMaxFinalUrlExpansion to true, or omit the exclusions")
	}
	if len(list) > maxPerformanceMaxURLExclusions {
		return nil, fmt.Errorf("google-ads: at most %d Performance Max URL exclusions are supported at create, got %d", maxPerformanceMaxURLExclusions, len(list))
	}
	seen := make(map[webpageConditionInfo]struct{}, len(list))
	out := make([]webpageInfo, 0, len(list))
	for i, e := range list {
		cond, err := urlExclusionCondition(i, e)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[cond]; dup {
			continue
		}
		seen[cond] = struct{}{}
		out = append(out, webpageInfo{
			CriterionName: fmt.Sprintf("LFX URL exclusion %d", len(out)+1),
			Conditions:    []webpageConditionInfo{cond},
		})
	}
	return out, nil
}

// urlExclusionCondition checks entry i and returns its Google condition. An error names the entry
// by its index alone, never its text: a caller's URL can carry a token in its path or query.
func urlExclusionCondition(i int, e URLExclusion) (webpageConditionInfo, error) {
	raw := strings.TrimSpace(e.URL)
	if raw == "" {
		return webpageConditionInfo{}, fmt.Errorf("google-ads: Performance Max URL exclusion %d has an empty url", i)
	}
	if len(raw) > maxURLExclusionLength {
		return webpageConditionInfo{}, fmt.Errorf("google-ads: Performance Max URL exclusion %d is %d characters long, more than %d", i, len(raw), maxURLExclusionLength)
	}
	if strings.IndexFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return webpageConditionInfo{}, fmt.Errorf("google-ads: Performance Max URL exclusion %d contains whitespace or a control character; a URL cannot", i)
	}
	// Credentials never go onward, whatever the match: see urlExclusionHasUserinfo.
	if urlExclusionHasUserinfo(raw) {
		return webpageConditionInfo{}, fmt.Errorf("google-ads: Performance Max URL exclusion %d carries credentials (user info before the host); remove them", i)
	}
	match := strings.ToLower(strings.TrimSpace(e.Match))
	switch match {
	case "", urlExclusionMatchContains:
		return webpageConditionInfo{Operand: webpageOperandURL, Operator: webpageOperatorContains, Argument: raw}, nil
	case urlExclusionMatchEquals:
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return webpageConditionInfo{}, fmt.Errorf("google-ads: Performance Max URL exclusion %d uses match \"equals\", which needs a full http:// or https:// URL; give the full URL, or use match \"contains\" for a path", i)
		}
		return webpageConditionInfo{Operand: webpageOperandURL, Operator: webpageOperatorEquals, Argument: raw}, nil
	default:
		return webpageConditionInfo{}, fmt.Errorf("google-ads: Performance Max URL exclusion %d has match %q; it must be \"contains\" or \"equals\" (or omitted, for \"contains\")", i, capForError(e.Match))
	}
}

// urlSchemePrefix matches a scheme at the very start of a value ("https://"), and only there, so
// a "://" nested in a query ("?next=https://…") is never taken for the value's own.
var urlSchemePrefix = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`)

// urlExclusionHasUserinfo reports whether raw names user info before its host. It reads the text
// rather than trusting url.Parse, which sets no User for a scheme-less "user:pass@host/x" and
// fails outright on a bad escape. With a leading scheme or "//", the authority runs to the first
// '/', '?' or '#', and any '@' in it is user info. Without either, the value is a path or a
// substring, so only the "user:pass@host" shape counts: an '@' with a ':' before it, ahead of the
// first '/', '?' or '#'. A plain substring such as "careers@2x" or "/@team" is not user info.
func urlExclusionHasUserinfo(raw string) bool {
	authority := func(s string) string {
		if j := strings.IndexAny(s, "/?#"); j >= 0 {
			return s[:j]
		}
		return s
	}
	if m := urlSchemePrefix.FindStringIndex(raw); m != nil {
		return strings.Contains(authority(raw[m[1]:]), "@")
	}
	if rest, ok := strings.CutPrefix(raw, "//"); ok {
		return strings.Contains(authority(rest), "@")
	}
	auth := authority(raw)
	at := strings.Index(auth, "@")
	return at > 0 && strings.Contains(auth[:at], ":")
}
