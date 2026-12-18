// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/utm"
)

// ---------------------------------------------------------------------------
// Responsive Search Ad copy generation and destination-URL building for GA-3
// (see adgroup_ad.go for the ad group/ad creation cascade that consumes
// these). Pure functions, no network calls — kept separate so the ad-group/ad
// mutate cascade in adgroup_ad.go can be reviewed independently of the copy
// derivation rules here.
// ---------------------------------------------------------------------------

// Responsive Search Ad content bounds (Google Ads v23 System Limits), expressed
// in Google's double-width character WEIGHT, not plain rune count: Google Ads
// Help and Advertising Policies count CJK/full-width characters as 2 toward
// headline/description limits (effective 15/45 for CJK-heavy text), the same
// doubling Microsoft documents explicitly. Google's API does not surface this,
// so text that fits by plain rune count can still be rejected upstream with
// LINE_TOO_WIDE — callerCopy refuses caller text over these weights (textWeight), and
// truncateWeighted cuts only the service's own default lines to them.
const (
	minHeadlines         = 3
	maxHeadlines         = 15
	maxHeadlineWeight    = 30
	minDescriptions      = 2
	maxDescriptions      = 4
	maxDescriptionWeight = 90
	maxErrorComponentLen = 100 // cap caller-controlled URL components in error messages
)

// adTextAsset is one headline/description entry in a responsiveSearchAd.
// consumed by the ad group/ad cascade (adgroup_ad.go), which lands in the
// next stacked PR (GA-3b) and is not yet merged into this branch.
//
// PinnedField fixes a responsive search ad line to one position (G11, #869; see ad_pins.go).
// omitempty, so an unpinned line, and every asset of the other ad types, which never set it,
// is the same bytes it was before the field existed.
//
//nolint:unused // GA-3b dependency explained above.
type adTextAsset struct {
	Text        string `json:"text"`
	PinnedField string `json:"pinnedField,omitempty"`
}

// textAssets wraps plain strings as the {"text": ...} shape RSA headlines/
// descriptions require.
//
//nolint:unused // see adTextAsset above.
func textAssets(ss []string) []adTextAsset {
	out := make([]adTextAsset, len(ss))
	for i, s := range ss {
		out[i] = adTextAsset{Text: s}
	}
	return out
}

// composeAdCopy resolves the caller-supplied headlines/descriptions (if any) into a valid
// Responsive Search Ad content set, and says in notes everything it changed (#441).
//
// Caller copy is never cut: a line over Google's display width (see googleAdsCharWeight —
// CJK/full-width runes count double) is REFUSED here, in the pure preflight before the budget
// mutate, as the Display, Demand Gen and Performance Max creatives refuse theirs. Google would
// refuse it anyway, after the campaign exists.
//
// Three changes are still made, and each is reported in notes for the result's steps:
//   - a duplicate line (Google refuses one within an ad) is dropped;
//   - lines past the count cap (15 headlines, 4 descriptions) are dropped. lfx-self-serve's
//     Add buttons have no cap, so refusing would fail a create that works today. The walk
//     stops at the cap and only counts the rows after it, reading just the first to name
//     it, so an over-long list costs one note and no work past the cap;
//   - a set below Google's minimum (3 headlines, 2 descriptions) is padded with
//     deterministic lines derived from eventName. Refusing it instead would fail every
//     Implement-tab create with one headline, which lfx-self-serve does not prevent.
//
// Blank lines are skipped without a note: an empty form row is not copy. A caller with
// no usable text and an empty eventName is a hard error — there is nothing to advertise.
func composeAdCopy(callerHeadlines, callerDescriptions []string, eventName, project string) (adPlan, error) {
	var notes []string
	headlines, err := callerCopy("headline", callerHeadlines, maxHeadlineWeight, maxHeadlines, &notes)
	if err != nil {
		return adPlan{}, err
	}
	descriptions, err := callerCopy("description", callerDescriptions, maxDescriptionWeight, maxDescriptions, &notes)
	if err != nil {
		return adPlan{}, err
	}

	headlines = padUnique("headline", headlines, defaultHeadlines(eventName), maxHeadlineWeight, minHeadlines, maxHeadlines, &notes)
	descriptions = padUnique("description", descriptions, defaultDescriptions(eventName, project), maxDescriptionWeight, minDescriptions, maxDescriptions, &notes)

	if len(headlines) < minHeadlines {
		return adPlan{}, fmt.Errorf("google-ads ad requires at least %d usable headline(s), got %d (need a non-empty eventName or caller-supplied headlines)", minHeadlines, len(headlines))
	}
	if len(descriptions) < minDescriptions {
		return adPlan{}, fmt.Errorf("google-ads ad requires at least %d usable description(s), got %d (need a non-empty eventName or at least %d caller-supplied description(s))", minDescriptions, len(descriptions), minDescriptions)
	}
	return adPlan{headlines: headlines, descriptions: descriptions, copyNotes: notes}, nil
}

// maxSearchAdPathWeight bounds each responsive search ad display path (path1, path2).
// Verified by a validateOnly probe on 2026-11-03: 15 characters accepted, 16 refused with
// StringLengthError TOO_LONG. Measured in the same double-width weight as the headlines
// (textWeight) that callerCopy applies to RSA headlines and descriptions; the probe used ASCII,
// where weight and rune count agree.
const maxSearchAdPathWeight = 15

// validateSearchAdPaths resolves one responsive search ad's display paths (#473): the
// segments Google renders after the final URL's domain, as in example.com/kubecon. Both
// are optional. path2 without path1 is refused, as the Performance Max paths refuse it:
// Google renders path2 only after path1, so the caller's text would not show where they
// put it.
func validateSearchAdPaths(path1, path2 string) (string, string, error) {
	p1, err := validateSearchAdPath("path1", path1)
	if err != nil {
		return "", "", err
	}
	p2, err := validateSearchAdPath("path2", path2)
	if err != nil {
		return "", "", err
	}
	if p2 != "" && p1 == "" {
		return "", "", errors.New("google-ads search ad display path2 was supplied without path1; Google renders path2 only after path1, so supply path1 as well or move the text into it")
	}
	return p1, p2, nil
}

func validateSearchAdPath(label, raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", nil
	}
	if w := textWeight(p); w > maxSearchAdPathWeight {
		return "", fmt.Errorf("google-ads search ad display %s %q has a display width of %d, exceeding the %d limit (CJK and full-width characters count double)", label, capForError(p), w, maxSearchAdPathWeight)
	}
	if r, bad := displayPathRefusedRune(p); bad {
		return "", fmt.Errorf("google-ads search ad display %s %q contains %q (%s)", label, capForError(p), r, displayPathRefusalText)
	}
	return p, nil
}

// searchAdPathStep renders an ad's display paths for the step list, as the visible URL
// suffix ("/kubecon/na"). Empty when the ad has none.
func searchAdPathStep(ad adPlan) string {
	if ad.path1 == "" {
		return ""
	}
	if ad.path2 == "" {
		return "/" + ad.path1
	}
	return "/" + ad.path1 + "/" + ad.path2
}

// callerCopy trims the caller's lines, skips blanks, refuses a line over maxWeight, drops an
// exact duplicate, and stops at maxCount. Each kind of drop is ONE note, so the steps stay
// bounded however long the caller's list is.
func callerCopy(label string, candidates []string, maxWeight, maxCount int, notes *[]string) ([]string, error) {
	seen := map[string]struct{}{}
	var out []string
	dups, firstDup := 0, ""
	for i, raw := range candidates {
		if len(out) >= maxCount {
			// Past the cap nothing is sent, so the rows after it are counted, not read: only
			// the first is looked at, to name it. Blank rows are counted too, so the note says
			// rows, and the work stays bounded by the cap rather than by the list.
			rest := len(candidates) - i
			if first := strings.TrimSpace(raw); first != "" {
				*notes = append(*notes, fmt.Sprintf("did not send the %d %s row(s) after the %d Google takes, from %q on", rest, label, maxCount, capForError(first)))
			} else {
				*notes = append(*notes, fmt.Sprintf("did not send the %d %s row(s) after the %d Google takes", rest, label, maxCount))
			}
			break
		}
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if w := textWeight(s); w > maxWeight {
			return nil, fmt.Errorf("google-ads search ad %s %q has a display width of %d, exceeding the %d limit (CJK and full-width characters count double); shorten it", label, capForError(s), w, maxWeight)
		}
		if _, dup := seen[s]; dup {
			if dups == 0 {
				firstDup = s
			}
			dups++
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	if dups > 0 {
		*notes = append(*notes, fmt.Sprintf("dropped %d duplicate %s(s), first %q", dups, label, firstDup))
	}
	return out, nil
}

// padUnique appends entries from fallback (already-ordered candidates) to base until base
// reaches min entries or fallback is exhausted, skipping any fallback entry that duplicates
// one already present (post-truncation), and notes each line it adds. Only these
// service-written defaults are ever truncated. The result is capped at max.
func padUnique(label string, base, fallback []string, maxWeight, min, max int, notes *[]string) []string {
	seen := map[string]struct{}{}
	for _, s := range base {
		seen[s] = struct{}{}
	}
	for _, s := range fallback {
		if len(base) >= min || len(base) >= max {
			break
		}
		s = strings.TrimSpace(s)
		s = truncateWeighted(s, maxWeight)
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		base = append(base, s)
		*notes = append(*notes, fmt.Sprintf("added default %s %q (Google needs at least %d)", label, s, min))
	}
	return base
}

// truncateRunes cuts s to at most n runes (not bytes), so a multibyte
// character is never split mid-encoding.
func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n])
}

// googleAdsCharWeight returns how much r counts toward an RSA headline/
// description limit. Google Ads treats full-width and CJK characters as
// weight 2 (Google Ads Help / Advertising Policies); everything else is
// weight 1. The ranges cover Hangul Jamo, the CJK Unified Ideographs block
// and its extensions/compatibility forms, Hangul Syllables, and the
// Halfwidth/Fullwidth Forms block.
func googleAdsCharWeight(r rune) int {
	switch {
	case r >= 0x1100 && r <= 0x11FF, // Hangul Jamo
		r >= 0x2E80 && r <= 0xA4CF,   // CJK Radicals Supplement .. Yi Radicals
		r >= 0xAC00 && r <= 0xD7A3,   // Hangul Syllables
		r >= 0xF900 && r <= 0xFAFF,   // CJK Compatibility Ideographs
		r >= 0xFE30 && r <= 0xFE4F,   // CJK Compatibility Forms
		r >= 0xFF00 && r <= 0xFF60,   // Fullwidth Forms
		r >= 0xFFE0 && r <= 0xFFE6,   // Fullwidth Signs
		r >= 0x20000 && r <= 0x3FFFD: // CJK Unified Ideographs Extension B-G
		return 2
	}
	return 1
}

// truncateWeighted cuts s to at most maxWeight of Google Ads' double-width
// character weight (googleAdsCharWeight), never splitting a multibyte rune
// mid-encoding and never leaving a result whose weight exceeds maxWeight —
// unlike a plain rune-count truncation, which lets a run of CJK/full-width
// characters through at double their effective cost and risks an upstream
// LINE_TOO_WIDE rejection.
func truncateWeighted(s string, maxWeight int) string {
	weight := 0
	for i, r := range s {
		w := googleAdsCharWeight(r)
		if weight+w > maxWeight {
			return s[:i]
		}
		weight += w
	}
	return s
}

// defaultHeadlines derives deterministic placeholder headlines from the event
// name so a caller that supplies none still gets a valid, non-generic-sounding
// ad. eventName is sanitized to remove control characters and normalize
// whitespace before use. Order matters: padUnique consumes these in order until
// the minimum is reached.
func defaultHeadlines(eventName string) []string {
	eventName = sanitizeNamePart(eventName)
	if eventName == "" {
		return nil
	}
	return []string{
		eventName,
		"Register for " + eventName,
		"Join " + eventName + " Today",
		"Save Your Spot Now",
		"Learn More & Register",
	}
}

// defaultDescriptions mirrors defaultHeadlines for the description slots.
// Both eventName and project are sanitized to remove control characters and
// normalize whitespace before use.
func defaultDescriptions(eventName, project string) []string {
	eventName = sanitizeNamePart(eventName)
	project = sanitizeNamePart(project)
	if eventName == "" {
		return nil
	}
	var out []string
	if project != "" {
		out = append(out, fmt.Sprintf("%s is happening soon, hosted by %s. Reserve your spot today.", eventName, project))
	}
	out = append(out,
		fmt.Sprintf("Don't miss %s. Register now to secure your place.", eventName),
		"Connect with the community. Registration is open now.",
	)
	return out
}

// capForError truncates s to maxErrorComponentLen characters for safe inclusion in
// persisted error messages, adding "…" if truncated.
//
// The cut lands on a RUNE boundary, not a byte one. Callers include fields this client
// validates by DISPLAY WIDTH rather than byte length — business names, headlines,
// descriptions — so multibyte text is expected there, and a byte-slice at a fixed offset
// would write a half rune into a message that persists unencrypted as a Steps entry.
func capForError(s string) string {
	if len(s) <= maxErrorComponentLen {
		return s
	}
	cut := maxErrorComponentLen
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// The utm_content each kind of destination carries (#736), the shape the team's hand-built
// Google event campaigns use: `events-<slug>-conv` on the ad itself, and a prefix naming the
// extension on a sitelink, promotion or price row, so a click on one reads apart from a click
// on the ad in the session data.
const (
	utmContentAd        = "ad"
	utmContentSitelink  = "sitelink"
	utmContentPromotion = "promotion"
	utmContentPrice     = "price"
)

// finalURLTags are the values buildTaggedFinalURL tags a destination with, beyond
// utm_source=google.
type finalURLTags struct {
	// medium is utm_medium, from utmMediumFor(kind).
	medium string
	// campaign is the slug-based utm_campaign: the event slug, else the event name, else the
	// input's fallback. Used only when hsToken is blank.
	campaign string
	// hsToken is the HubSpot UTM token. When set it is utm_campaign, written as sent.
	hsToken string
	// term is utm_term, the campaign name through utm.CampaignNameTerm. Blank sends none.
	term string
	// content is utm_content. Blank sends none.
	content string
}

// finalURLTags returns the tags for one kind of destination on this campaign. kind is one of
// the utmContent* constants.
func (in CampaignInput) finalURLTags(medium, kind string) finalURLTags {
	campaign := sanitizeNamePart(in.EventSlug)
	if campaign == "" {
		campaign = sanitizeNamePart(in.EventName)
	}
	if campaign == "" {
		campaign = sanitizeNamePart(in.utmCampaignFallback())
	}
	return finalURLTags{
		medium:   medium,
		campaign: campaign,
		hsToken:  in.HSToken,
		term:     in.utmTerm,
		content:  utmContentFor(kind, in.EventSlug, in.EventName, in.Project),
	}
}

// utmContentFor is the utm_content for one kind of destination: `events-<slug>-conv` on the
// ad, `<kind>-<slug>` on an extension. The slug is the event slug, else the event name made
// URL-safe. With neither it is the project, the value every final URL carried before #736.
func utmContentFor(kind, eventSlug, eventName, project string) string {
	slug := utm.Slug(eventSlug)
	if slug == "" {
		slug = utm.Slug(eventName)
	}
	if slug == "" {
		return sanitizeNamePart(project)
	}
	if kind == utmContentAd {
		return "events-" + slug + "-conv"
	}
	return kind + "-" + slug
}

// buildAdFinalURL builds the ad's destination URL from the brief's registration URL, tagged
// for attribution by buildTaggedFinalURL.
func buildAdFinalURL(registrationURL string, tags finalURLTags) (string, error) {
	return buildTaggedFinalURL("registration URL", registrationURL, tags)
}

// buildTaggedFinalURL tags a destination URL with UTM parameters for attribution. noun names
// the URL in its error messages. Sitelinks and extensions are ad destinations too (a click on
// one is an ad click and must attribute like the ad's), so they use this builder verbatim and
// only the wording of a validation failure differs. Keeping one implementation is what stops
// their URLs from drifting into a second, laxer set of checks.
//
// utm_source is set to google and utm_medium to tags.medium unconditionally, overwriting any
// values already in the URL: a click from a Google ad must never be attributed to an earlier
// channel's source or medium. utm_campaign is the HubSpot token when there is one, replacing
// any value in the URL (as the Microsoft client does); without one the URL's own non-empty
// utm_campaign is kept, else the slug-based tags.campaign is set. utm_term and utm_content are
// set only when the URL has none. The token is written as sent through utm.EncodeQuery: q.Encode would
// escape its own `%` a second time and HubSpot would match no campaign (#734).
func buildTaggedFinalURL(noun, raw string, tags finalURLTags) (string, error) {
	u, err := validateServableURL(noun, raw)
	if err != nil {
		return "", err
	}

	q := u.Query()
	q.Set("utm_source", "google")
	q.Set("utm_medium", tags.medium)
	// An EMPTY utm_campaign in the caller's URL counts as absent: no campaign sets the
	// account template's utmcampaign parameter (#828), so the final URL's utm_campaign is the
	// only one a click carries a value for, and it must not stay blank.
	if tags.campaign != "" && q.Get("utm_campaign") == "" {
		q.Set("utm_campaign", tags.campaign)
	}
	if tags.term != "" {
		setIfAbsent(q, "utm_term", tags.term)
	}
	if tags.content != "" {
		setIfAbsent(q, "utm_content", tags.content)
	}
	u.RawQuery = utm.EncodeQuery(q, tags.hsToken)
	return u.String(), nil
}

// validateServableURL is the half of buildTaggedFinalURL that decides whether a
// caller-supplied URL is one this client is willing to send at all, split out so
// a URL that must NOT be UTM-tagged still passes exactly the same checks.
//
// The lead form's privacy-policy URL is the case that needs it: it is a link
// Google renders inside the form, not an ad destination, so tagging it with this
// campaign's utm_* parameters would attribute a privacy-policy read as an ad
// click and could break a URL whose query the policy host parses itself. What it
// must still be is servable and secret-free, and that is this function. Keeping
// one implementation is what stops a second, laxer set of URL checks appearing.
//
// Returns the PARSED url so the tagging caller does not parse twice.
func validateServableURL(noun, raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("%s is empty", noun)
	}
	u, err := url.Parse(raw)
	if err != nil {
		// Do NOT echo the raw URL or wrap err (both may carry secrets in
		// userinfo/query/fragment) — this message and its wrapped url.Error
		// can both be logged or persisted in a result step/snapshot.
		return nil, fmt.Errorf("%s %q is not a valid URL", noun, redactURLForError(raw))
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%s %q must be http(s), got scheme %q", noun, redactURLForError(raw), capForError(u.Scheme))
	}
	if u.Hostname() == "" {
		return nil, fmt.Errorf("%s %q has no host", noun, redactURLForError(raw))
	}
	// Reject embedded userinfo (user[:password]@host): an ad destination never
	// needs URL credentials, and forwarding them downstream would leak a
	// basic-auth secret. Mirrors the twitter/reddit/meta clients' validators.
	if u.User != nil {
		return nil, fmt.Errorf("%s %q must not contain embedded credentials (userinfo)", noun, redactURLForError(raw))
	}
	// Validate the query before anything merges into it: a malformed
	// percent-escape in RawQuery is silently dropped by u.Query(), which would
	// alter the destination the ad actually points to.
	if _, err := url.ParseQuery(u.RawQuery); err != nil {
		return nil, fmt.Errorf("%s %q has a malformed query string", noun, redactURLForError(raw))
	}
	return u, nil
}

// setIfAbsent sets key=value in q only when key is not already present, so a
// registration URL that already carries its own utm_* tagging is not
// overwritten.
func setIfAbsent(q url.Values, key, value string) {
	if q.Has(key) {
		return
	}
	q.Set(key, value)
}

// redactURLForError reduces a caller-supplied registration URL to
// scheme+host+path for inclusion in a validation error message, so the error
// (which may be logged or persisted in a step/snapshot) never carries
// userinfo/query/fragment that can hold secrets. The returned URL is capped at
// maxErrorComponentLen to prevent unbounded caller-controlled URL components
// from bloating persisted errors. A value that can't be parsed as an absolute
// URL is reported as an opaque placeholder rather than echoed raw.
func redactURLForError(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !u.IsAbs() || u.Hostname() == "" {
		if err == nil && u.Scheme != "" && u.Host != "" {
			redacted := u.Scheme + "://" + u.Host
			return capForError(redacted)
		}
		return "(redacted)"
	}
	redacted := (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
	return capForError(redacted)
}

// redactedCause renders a transport error WITHOUT the request URL, for wrapping the
// cause of a fetch against a caller-supplied address.
//
// net/http's Client.Do, and http.NewRequestWithContext, return a *url.Error whose
// Error() prints the full request URL — query string included, since only a password
// in userinfo is stripped. Wrapping one with %w therefore puts the caller's URL into
// the message a second time and into whatever persists it, which for this service is
// an unencrypted Steps entry. Redacting the URL in the format arguments while handing
// %w the raw cause redacts nothing at all.
//
// The chain stays reachable: Unwrap returns the original, so errors.Is/As — and the
// ambiguity classification that keys on them — behave exactly as before. Only the
// rendered text changes.
type redactedCause struct{ err error }

func (r redactedCause) Error() string {
	if r.err == nil {
		return "(redacted)"
	}
	var ue *url.Error
	if errors.As(r.err, &ue) {
		// The operation and the inner cause are what diagnose the failure; the URL is
		// the part that can hold a secret, and the caller already has it.
		return capForError(ue.Op + ": " + redactedCause{ue.Err}.Error())
	}
	return capForError(r.err.Error())
}

func (r redactedCause) Unwrap() error { return r.err }
