// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"
)

// FieldDisplayURL is the redditConfig key of the authored post's display URL (#856).
const FieldDisplayURL = "displayUrl"

// MaxDisplayURLRunes caps a display URL. Reddit documents no maximum; this bound keeps an
// oversized value out of the stored config and the request, and is well past any URL a person
// would want shown on an ad.
const MaxDisplayURLRunes = 2048

// DisplayURLDestinations returns the destinations a display URL must match (#856): every carousel
// card's own destination when the post is a carousel, otherwise the registration URL. The
// dispatcher's check and CreateCampaign's both build the list here, so they cannot drift apart.
func DisplayURLDestinations(registrationURL string, cardDestinations []string) []string {
	if len(cardDestinations) > 0 {
		return append([]string(nil), cardDestinations...)
	}
	return []string{registrationURL}
}

// ValidateDisplayURL checks a display URL (#856) against the destinations the authored post
// links to: the registration URL, or each carousel card's own destination. Reddit's post schema
// (components_schema_post, content[].display_url) says it "shows instead of the destination URL"
// and "must match the destination URL domain", so the display URL must be an absolute http(s) URL
// with a host and no credentials, and its host must equal every destination's host, a leading
// "www." ignored on either side. An empty display URL is not checked here: it means none is sent.
// The URL is never echoed: every refusal is a service-authored sentence.
func ValidateDisplayURL(display string, destinations []string) error {
	display = strings.TrimSpace(display)
	if display == "" {
		return nil
	}
	host, err := displayURLHost(display)
	if err != nil {
		return err
	}
	for _, d := range destinations {
		u, perr := url.Parse(strings.TrimSpace(d))
		if perr != nil || u.Hostname() == "" {
			// The destination's own check refuses it; nothing to match against here.
			continue
		}
		if bareHost(u.Hostname()) != host {
			return fmt.Errorf("%s must be on the destination URL's domain (Reddit shows it in place of the destination and refuses a different domain)", FieldDisplayURL)
		}
	}
	return nil
}

// displayURLHost parses a display URL and returns its host, lower case without a leading "www.".
func displayURLHost(raw string) (string, error) {
	if n := utf8.RuneCountInString(raw); n > MaxDisplayURLRunes {
		return "", fmt.Errorf("%s is %d characters (max %d)", FieldDisplayURL, n, MaxDisplayURLRunes)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("%s is not a valid URL", FieldDisplayURL)
	}
	if !u.IsAbs() || u.Hostname() == "" {
		return "", fmt.Errorf("%s must be absolute (include scheme and host)", FieldDisplayURL)
	}
	if u.User != nil {
		return "", fmt.Errorf("%s must not contain embedded credentials (userinfo)", FieldDisplayURL)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return "", fmt.Errorf("%s must use an http or https scheme", FieldDisplayURL)
	}
	return bareHost(u.Hostname()), nil
}

// bareHost lower-cases a host and drops one leading "www.".
func bareHost(h string) string {
	return strings.TrimPrefix(strings.ToLower(h), "www.")
}
