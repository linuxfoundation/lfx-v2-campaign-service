// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"fmt"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// Click tracking: the per-channel utm_medium on every final URL this client tags (#476),
// and why no campaign sets the account tracking template's utmcampaign parameter (#828).
// ---------------------------------------------------------------------------

// The Google Ads account carries an ACCOUNT-level tracking template that every campaign
// inherits and that this client cannot change:
//
//	{lpurl}?campaignid=…&utm_term={keyword}&utm_campaign={_utmcampaign}&utm_source=google&utm_medium=ppc&utm_id={campaignid}&hsa_…
//
// Google appends the template's parameters after the final URL's own query, so on a click
// every utm_* key the final URL carries comes FIRST. buildTaggedFinalURL puts utm_source,
// utm_medium, utm_campaign, utm_term and utm_content on every final URL, and HubSpot reads
// the first value of a repeated key, so those are what attribute.
//
// utm_campaign: #476 set a campaign custom parameter `utmcampaign` (the campaign name) so the
// template's `utm_campaign={_utmcampaign}` was not empty. Since #736 every final URL carries
// its own utm_campaign — the HubSpot token, else the event slug or name, and the preflight
// refuses a create whose event name is blank — so the parameter only made each click carry a
// second, different utm_campaign. No campaign create sends it any more (#828). The template's
// key still appears, empty, after the final URL's value: the key is the account's, not ours.
//
// utm_source and utm_medium: the final URL owns them. utm_source is `google` on both sides.
// utm_medium is the channel's (below) on the final URL and `ppc` in the template; the final
// URL's comes first, so HubSpot keeps the channel's. Dropping them from the final URL is the
// only way this client could make each appear once, and it would hand attribution to the
// template's generic `ppc` and lose source and medium entirely on any click the template does
// not reach (a campaign-level template, or a change to the account's). Removing them from the
// account template is an account change, not a code one.

// The utm_medium each channel's final URLs carry, matching what the team's own
// campaigns use: `paid-search` on Search, `display` on Demand Gen, Display and Video.
// Performance Max keeps `cpc` because one campaign spans search and display inventory,
// so neither of the other two names would be true of its clicks.
const (
	utmMediumSearch  = "paid-search"
	utmMediumDisplay = "display"
	utmMediumCPC     = "cpc"
)

// utmMediumFor maps a campaign kind to the utm_medium its final URLs carry. An unknown
// kind gets `cpc`, the value every channel carried before #476, rather than a guess.
func utmMediumFor(kind string) string {
	switch kind {
	case campaignKindSearch:
		return utmMediumSearch
	case campaignKindDemandGen, campaignKindDisplay, campaignKindVideo:
		return utmMediumDisplay
	case campaignKindPerformanceMax:
		return utmMediumCPC
	default:
		return utmMediumCPC
	}
}

// ---------------------------------------------------------------------------
// Caller-set campaign tracking (G34): a campaign-level tracking template, final URL suffix
// and custom parameters, set on the campaign at create.
// ---------------------------------------------------------------------------

// URLTracking is googleAdsConfig's campaign tracking (G34). The zero value sets nothing, so a
// create without it sends the payload it sent before G34.
//
// It sits beside the automatic UTMs above, never in place of them: every final URL still
// carries buildTaggedFinalURL's utm_* keys in its own query. A campaign-level template replaces
// the account template for this campaign's clicks, and Google appends the final URL suffix to
// the landing page URL after the final URL's own query, so a template or suffix naming one of
// lfxUTMKeys would send a second, different value of a key LFX already sets. Both are refused.
type URLTracking struct {
	TrackingURLTemplate string
	FinalURLSuffix      string
	CustomParameters    []CustomParameter
}

// CustomParameter is one campaign custom parameter, used in a template as {_Key}.
type CustomParameter struct {
	Key   string
	Value string
}

// Limits on URLTracking. The custom parameter limits are Google's ("up to 8 custom parameters",
// a name of "up to 16 alphanumeric characters", Google Ads help answer 6325879). A value is
// capped at 200 bytes of UTF-8, the Google Ads API's limit, which is tighter than the help
// page's "up to 250 characters" (PR #960 review). Google states no length for a template or
// suffix; 2048, the longest URL Google Ads takes in a URL field, is this service's ceiling for
// both.
const (
	MaxTrackingURLLength       = 2048
	MaxCustomParameters        = 8
	MaxCustomParameterKeyLen   = 16
	MaxCustomParameterValueLen = 200
)

// lfxUTMKeys are the utm_* keys buildTaggedFinalURL sets on every final URL.
var lfxUTMKeys = []string{"utm_source", "utm_medium", "utm_campaign", "utm_term", "utm_content"}

// reservedCustomParameterKeys are custom parameter keys a caller may not set, compared without
// case: the account template fills utm_campaign={_utmcampaign} from `utmcampaign`, which would
// give every click a second, different utm_campaign (#828).
var reservedCustomParameterKeys = []string{"utmcampaign"}

// customParameterValueForbidden are the characters a custom parameter value may not hold besides
// whitespace: substituted into a template, `&`, `=`, `?` or `#` would add query keys of its own,
// an LFX utm_ key among them.
const customParameterValueForbidden = "&=?#"

// lpurlTags are the ValueTrack tags that insert the final URL. Google requires one in every
// tracking template ("must include a ValueTrack parameter that inserts your final URL, like
// {lpurl}", Google Ads help answer 6305348).
var lpurlTags = []string{"{lpurl}", "{lpurl+2}", "{lpurl+3}", "{unescapedlpurl}", "{escapedlpurl}", "{escapedlpurl+2}", "{escapedlpurl+3}"}

// unescapedLPURLTag inserts the final URL unescaped. Every LFX final URL already carries a query
// of utm_* keys, so wherever the tag sits in a template's parameter value or a custom parameter
// value, the inserted `?` and `&` add a second copy of each LFX utm_ key to the click URL. It is
// refused anywhere in a template or custom parameter value, compared without case.
const unescapedLPURLTag = "{unescapedlpurl}"

// ignoreTag is the ValueTrack tag that marks the part of a final URL Google should ignore. Like
// the final-URL tags, Google rejects it in a final URL suffix, and that rejection would come on
// the campaign mutate, after the budget exists.
const ignoreTag = "{ignore}"

// trackingFields is the tracking half of a campaign create payload, embedded ANONYMOUSLY into
// all five channel payloads, like biddingFields. omitempty keeps a create without tracking
// byte-identical to the one sent before G34.
type trackingFields struct {
	TrackingURLTemplate string            `json:"trackingUrlTemplate,omitempty"`
	FinalURLSuffix      string            `json:"finalUrlSuffix,omitempty"`
	URLCustomParameters []customParameter `json:"urlCustomParameters,omitempty"`
}

// customParameter is one Campaign.urlCustomParameters element on the wire.
type customParameter struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// set reports whether the create sends any tracking field.
func (f trackingFields) set() bool {
	return f.TrackingURLTemplate != "" || f.FinalURLSuffix != "" || len(f.URLCustomParameters) > 0
}

// validateURLTracking refuses tracking the create cannot send and returns the payload fields:
//   - a template must start with a final-URL tag or https:// and contain a final-URL tag, may not
//     hold unescapedLPURLTag, and an https:// template must name a host and may not carry
//     userinfo (user[:pass]@);
//   - a suffix is key=value pairs joined by &, with no leading ? or & and no #, and holds no
//     final-URL tag (lpurlTags) or ignoreTag, which Google rejects in a suffix;
//   - neither may hold invalid UTF-8 or whitespace, run past MaxTrackingURLLength, or name one of
//     lfxUTMKeys (checkTrackingKeys: keys are percent-decoded first, and a key holding a {tag} is
//     refused);
//   - at most MaxCustomParameters custom parameters, each with a unique alphanumeric key of 1 to
//     MaxCustomParameterKeyLen characters that is not one of reservedCustomParameterKeys, and a
//     value of 1 to MaxCustomParameterValueLen bytes of valid UTF-8 without whitespace,
//     customParameterValueForbidden or unescapedLPURLTag, and, when the template's authority uses
//     its {_key} tag, without customParameterAuthorityForbidden (#962: @, /, \, { or }).
//
// Caller text is not echoed in the errors, only which rule it broke.
func validateURLTracking(t URLTracking) (trackingFields, error) {
	var f trackingFields
	if tpl := t.TrackingURLTemplate; tpl != "" {
		if err := checkTrackingText("trackingUrlTemplate", tpl); err != nil {
			return f, err
		}
		lower := strings.ToLower(tpl)
		// https only: a plain-http redirect would carry every click's metadata in clear text.
		if !hasAnyPrefix(lower, lpurlTags) && !strings.HasPrefix(lower, "https://") {
			return f, fmt.Errorf("google-ads: trackingUrlTemplate must start with {lpurl} or https://")
		}
		if !containsAny(lower, lpurlTags) {
			return f, fmt.Errorf("google-ads: trackingUrlTemplate must contain {lpurl} (or another tag that inserts the final URL)")
		}
		if strings.Contains(lower, unescapedLPURLTag) {
			return f, fmt.Errorf("google-ads: trackingUrlTemplate must not use {unescapedlpurl}; the unescaped final URL repeats the LFX utm_ keys")
		}
		if hasUserinfo(lower) {
			return f, fmt.Errorf("google-ads: trackingUrlTemplate must not carry a username or password before the host")
		}
		if hasEmptyHost(lower) {
			return f, fmt.Errorf("google-ads: trackingUrlTemplate must name a redirect host after https://")
		}
		// Every ?- or &-separated part after the leading final-URL tag or https:// base, so
		// `{lpurl}&utm_source=x` is caught as well as `?utm_source=x`.
		if err := checkTrackingKeys("trackingUrlTemplate", tpl, true); err != nil {
			return f, err
		}
		f.TrackingURLTemplate = tpl
	}
	if suffix := t.FinalURLSuffix; suffix != "" {
		if err := checkTrackingText("finalUrlSuffix", suffix); err != nil {
			return f, err
		}
		if strings.HasPrefix(suffix, "?") || strings.HasPrefix(suffix, "&") || strings.Contains(suffix, "#") {
			return f, fmt.Errorf("google-ads: finalUrlSuffix must be key=value pairs joined by & with no leading ? or & and no #")
		}
		if lower := strings.ToLower(suffix); containsAny(lower, lpurlTags) || strings.Contains(lower, ignoreTag) {
			return f, fmt.Errorf("google-ads: finalUrlSuffix must not use {lpurl}, another final-URL tag or {ignore}")
		}
		for _, pair := range strings.Split(suffix, "&") {
			if key, _, ok := strings.Cut(pair, "="); !ok || key == "" {
				return f, fmt.Errorf("google-ads: finalUrlSuffix must be key=value pairs joined by &")
			}
		}
		if err := checkTrackingKeys("finalUrlSuffix", suffix, false); err != nil {
			return f, err
		}
		f.FinalURLSuffix = suffix
	}
	if len(t.CustomParameters) > MaxCustomParameters {
		return f, fmt.Errorf("google-ads: at most %d urlCustomParameters", MaxCustomParameters)
	}
	seen := make(map[string]struct{}, len(t.CustomParameters))
	for i, p := range t.CustomParameters {
		if !isCustomParameterKey(p.Key) {
			return f, fmt.Errorf("google-ads: urlCustomParameters[%d] key must be 1 to %d letters or digits", i, MaxCustomParameterKeyLen)
		}
		for _, r := range reservedCustomParameterKeys {
			if strings.EqualFold(p.Key, r) {
				return f, fmt.Errorf("google-ads: urlCustomParameters[%d] key %s is reserved; the account template fills utm_campaign from it", i, r)
			}
		}
		if _, dup := seen[p.Key]; dup {
			return f, fmt.Errorf("google-ads: urlCustomParameters[%d] key repeats an earlier key", i)
		}
		seen[p.Key] = struct{}{}
		if !utf8.ValidString(p.Value) {
			return f, fmt.Errorf("google-ads: urlCustomParameters[%d] value must be valid UTF-8", i)
		}
		// Google counts the value limit in bytes, so a multi-byte character uses more than one.
		if p.Value == "" || len(p.Value) > MaxCustomParameterValueLen ||
			strings.IndexFunc(p.Value, unicode.IsSpace) >= 0 || strings.ContainsAny(p.Value, customParameterValueForbidden) {
			return f, fmt.Errorf("google-ads: urlCustomParameters[%d] value must be 1 to %d bytes (UTF-8) with no spaces, &, =, ? or #", i, MaxCustomParameterValueLen)
		}
		if strings.Contains(strings.ToLower(p.Value), unescapedLPURLTag) {
			return f, fmt.Errorf("google-ads: urlCustomParameters[%d] value must not use {unescapedlpurl}; the unescaped final URL repeats the LFX utm_ keys", i)
		}
		if inAuthority(t.TrackingURLTemplate, p.Key) && strings.ContainsAny(p.Value, customParameterAuthorityForbidden) {
			return f, fmt.Errorf("google-ads: urlCustomParameters[%d] value must not hold @, /, \\ or a {tag}; trackingUrlTemplate uses it in the URL authority", i)
		}
		f.URLCustomParameters = append(f.URLCustomParameters, customParameter(p))
	}
	return f, nil
}

// customParameterAuthorityForbidden is what a custom parameter value substituted into an https://
// template's authority may not hold (#962): `@` would turn the text before it into userinfo, a
// credential riding in every click URL that hasUserinfo cannot see in the unexpanded template, and
// `/` or `\` would end the host early so the rest of the value moves the redirect elsewhere. `{`
// and `}` are refused too: a {tag} in the value (`{_other}`, `{lpurl}`, a ValueTrack tag) would
// expand at click time into text this check never sees, those characters included.
const customParameterAuthorityForbidden = "@/\\{}"

// inAuthority reports whether an https:// template uses the custom parameter key's tag ({_key},
// compared without case) in its authority, where Google substitutes the value before the click.
func inAuthority(template, key string) bool {
	authority, ok := httpsAuthority(strings.ToLower(template))
	return ok && strings.Contains(authority, "{_"+strings.ToLower(key)+"}")
}

// checkTrackingText refuses a template or suffix that is not valid UTF-8, is too long or holds
// whitespace, which Google says breaks the URL. Invalid UTF-8 is refused because json.Marshal
// would replace each bad byte with U+FFFD, so Google would receive text other than what passed
// these checks.
func checkTrackingText(field, s string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("google-ads: %s must be valid UTF-8", field)
	}
	if utf8.RuneCountInString(s) > MaxTrackingURLLength {
		return fmt.Errorf("google-ads: %s is longer than %d characters", field, MaxTrackingURLLength)
	}
	if strings.IndexFunc(s, unicode.IsSpace) >= 0 {
		return fmt.Errorf("google-ads: %s must not contain spaces", field)
	}
	return nil
}

// checkTrackingKeys refuses a template or suffix whose ?- or &-separated parts set one of
// lfxUTMKeys, compared without case. hasBase skips the first part, a template's leading
// final-URL tag or https:// URL, which is not a key.
//
// Each key is percent-decoded before the comparison, because the landing page decodes it:
// `utm%5Fsource` or `%75tm_source` is utm_source by the time analytics reads it. A key that
// does not decode is refused rather than compared undecoded. A key holding a `{` or `}` is
// refused too: Google substitutes ValueTrack tags and custom parameters ({_name}) before the
// click, so `{_k}` or `utm_{_k}` would become whatever the parameter says, utm_source included,
// which no check here can see. Tags stay allowed in VALUES, where a custom parameter value
// cannot add a key (it may not hold &, =, ? or #), except unescapedLPURLTag, which
// validateURLTracking refuses anywhere.
func checkTrackingKeys(field, s string, hasBase bool) error {
	for i, pair := range strings.FieldsFunc(s, func(r rune) bool { return r == '?' || r == '&' }) {
		if i == 0 && hasBase {
			continue
		}
		raw, _, _ := strings.Cut(pair, "=")
		if strings.ContainsAny(raw, "{}") {
			return fmt.Errorf("google-ads: %s must not use a {tag} in a parameter name", field)
		}
		key, err := url.QueryUnescape(raw)
		if err != nil {
			return fmt.Errorf("google-ads: %s has a malformed percent-escape in a parameter name", field)
		}
		key = strings.ToLower(key)
		for _, k := range lfxUTMKeys {
			if key == k {
				return fmt.Errorf("google-ads: %s must not set %s; LFX sets it on every final URL", field, k)
			}
		}
	}
	return nil
}

// httpsAuthority returns an https:// template's authority, the part between https:// and the
// first /, ? or #, and false for a template that starts with a final-URL tag, which has no
// authority of its own.
func httpsAuthority(lower string) (string, bool) {
	rest, ok := strings.CutPrefix(lower, "https://")
	if !ok {
		return "", false
	}
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		rest = rest[:end]
	}
	return rest, true
}

// hasUserinfo reports whether an https:// template (lower-cased) carries userinfo
// (user[:pass]@) in its authority. Google requests the template on every click, so a
// credential there would ride in each click URL.
func hasUserinfo(lower string) bool {
	authority, ok := httpsAuthority(lower)
	return ok && strings.Contains(authority, "@")
}

// hasEmptyHost reports whether an https:// template (lower-cased) names no redirect host:
// `https://?url={lpurl}`, `https:///r?url={lpurl}` or `https://:443/r?…`. A host holding a
// ValueTrack or custom-parameter tag (`https://{_host}/r?…`) is not empty and stays allowed.
func hasEmptyHost(lower string) bool {
	authority, ok := httpsAuthority(lower)
	if !ok {
		return false
	}
	host, _, _ := strings.Cut(authority, ":")
	return host == ""
}

func isCustomParameterKey(k string) bool {
	if k == "" || len(k) > MaxCustomParameterKeyLen {
		return false
	}
	for _, r := range k {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// trackingStep is the step line for a campaign created with caller tracking, "" for none.
func trackingStep(f trackingFields) string {
	if !f.set() {
		return ""
	}
	var parts []string
	if f.TrackingURLTemplate != "" {
		parts = append(parts, "tracking template")
	}
	if f.FinalURLSuffix != "" {
		parts = append(parts, "final URL suffix")
	}
	if n := len(f.URLCustomParameters); n > 0 {
		parts = append(parts, fmt.Sprintf("%d custom parameter(s)", n))
	}
	return "Campaign tracking set: " + strings.Join(parts, ", ")
}
