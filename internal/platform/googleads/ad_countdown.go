// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Responsive search ad countdown to the event (G12, #916): one extra headline carrying
// Google's countdown ad customizer, built from the event's start date. Pure validation; the
// headline rides on the adPlan like any other line and is sent as its AdTextAsset text.
//
// Google's syntax, from "Customize responsive search ads"
// (https://developers.google.com/google-ads/api/docs/ads/customize-responsive-search-ads) and
// "Highlight upcoming events with countdowns" (https://support.google.com/google-ads/answer/6193743):
//
//	{COUNTDOWN(yyyy-MM-dd HH:mm:ss,daysBefore)}
//	{GLOBAL_COUNTDOWN(yyyy-MM-dd HH:mm:ss,daysBefore)}
//
// daysBefore is how many days before the date the countdown starts showing; Google's default is
// 5. A responsive search ad takes no language argument (it is detected from the ad).
// ---------------------------------------------------------------------------

const (
	// countdownMarker is where the caller's headline text takes the countdown.
	countdownMarker = "{COUNTDOWN}"
	// defaultCountdownText is the headline when the caller writes none: "Starts in 3 days".
	defaultCountdownText = "Starts in " + countdownMarker
	// countdownRenderedWeight is what the countdown counts toward the 30-character headline
	// limit. Google's help page: "The countdown customizer code could generate a string that's
	// 8 characters long. Make sure your ad copy allows for the additional characters." The
	// customizer code itself does not count: Google's own example headline, "Sale Ends in
	// {COUNTDOWN(2027-01-31 23:59:59,5)}", is 48 characters as written.
	countdownRenderedWeight = 8
	// defaultCountdownDaysBefore is Google's: "If you leave this blank, the countdown will start
	// showing 5 days before your end date."
	defaultCountdownDaysBefore = 5
	// countdownTime is the time of day the countdown runs to: the start of the event's first
	// day, Google's "Start of day".
	countdownTime = "00:00:00"
)

// HeadlineCountdown asks for one responsive search ad headline that counts down to the event.
// SEARCH ONLY. The headline is added, unpinned, to every responsive search ad the create
// builds, on top of the ad's own lines; it never replaces one.
type HeadlineCountdown struct {
	// EventStartDate is the event's first day, YYYY-MM-DD. Required, and must be after today
	// (UTC): a countdown to a date already reached never shows.
	EventStartDate string
	// Text is the headline, with countdownMarker where the countdown goes, exactly once.
	// Blank means defaultCountdownText. The text around the marker plus the countdown's 8
	// characters must fit the 30-character headline limit (CJK and full-width count double).
	Text string
	// DaysBefore is how many days before EventStartDate the countdown starts showing. 0 means
	// Google's default, 5; a negative value is refused.
	DaysBefore int
	// Global picks GLOBAL_COUNTDOWN over COUNTDOWN. Google's two pages disagree on which of the
	// two uses the searcher's timezone and which the account's, so the choice is named by the
	// customizer it sends rather than by a timezone.
	Global bool
}

// resolveHeadlineCountdown validates c and builds the headline that carries the customizer.
// nil returns "" and no error: no countdown asked for. today is the caller's clock; only its
// UTC date is read.
func resolveHeadlineCountdown(c *HeadlineCountdown, today time.Time) (string, error) {
	if c == nil {
		return "", nil
	}
	date := strings.TrimSpace(c.EventStartDate)
	if date == "" {
		return "", fmt.Errorf("google-ads: the countdown headline needs the event start date (YYYY-MM-DD) to count down to")
	}
	if !campaignDateRE.MatchString(date) {
		return "", fmt.Errorf("google-ads: the countdown event start date %q is not in YYYY-MM-DD format", capForError(date))
	}
	start, err := time.Parse(campaignDateOnlyLayout, date)
	if err != nil {
		return "", fmt.Errorf("google-ads: the countdown event start date %q is not a valid calendar date", date)
	}
	y, m, d := today.UTC().Date()
	if !start.After(time.Date(y, m, d, 0, 0, 0, 0, time.UTC)) {
		return "", fmt.Errorf("google-ads: the countdown event start date %q is not after today (%04d-%02d-%02d UTC); a countdown to a date already reached never shows, so turn the countdown off", date, y, m, d)
	}
	days := c.DaysBefore
	if days < 0 {
		return "", fmt.Errorf("google-ads: the countdown daysBefore is %d; it is how many days before the event the countdown starts showing, so it must be positive (or 0 for Google's default of %d)", days, defaultCountdownDaysBefore)
	}
	if days == 0 {
		days = defaultCountdownDaysBefore
	}

	text := strings.TrimSpace(c.Text)
	if text == "" {
		text = defaultCountdownText
	}
	if n := strings.Count(text, countdownMarker); n != 1 {
		return "", fmt.Errorf("google-ads: the countdown headline %q must contain %s exactly once, where the countdown goes (it has %d)", capForError(text), countdownMarker, n)
	}
	rest := strings.Replace(text, countdownMarker, "", 1)
	// Any other brace would reach Google as part of a customizer tag (Google parses {...} in ad
	// text as one), so the only one the caller may write is the marker.
	if strings.ContainsAny(rest, "{}") {
		return "", fmt.Errorf("google-ads: the countdown headline %q has a { or } outside %s; Google reads braces as an ad customizer, so remove them", capForError(text), countdownMarker)
	}
	if w := textWeight(rest) + countdownRenderedWeight; w > maxHeadlineWeight {
		return "", fmt.Errorf("google-ads: the countdown headline %q is %d characters with the countdown counted as Google counts it (%d), over the %d-character headline limit (CJK and full-width characters count double); shorten the text around %s",
			capForError(text), w, countdownRenderedWeight, maxHeadlineWeight, countdownMarker)
	}

	fn := "COUNTDOWN"
	if c.Global {
		fn = "GLOBAL_COUNTDOWN"
	}
	tag := fmt.Sprintf("{%s(%s %s,%d)}", fn, date, countdownTime, days)
	return strings.Replace(text, countdownMarker, tag, 1), nil
}

// applyHeadlineCountdown adds the resolved countdown headline to one composed ad, after its pins
// are resolved, so it is never pinned and never counts toward filling a pinned position. That is
// Google's rule: "add at least three headlines without a countdown" so the ad keeps serving once
// the date passes and the countdown line drops out. composeAdCopy already gives every ad three
// such headlines. An ad whose pins fill every headline position is refused: Google serves only
// pinned lines in a pinned position, so the unpinned countdown could never show. "" leaves the ad
// unchanged.
func applyHeadlineCountdown(ad *adPlan, headline string) error {
	if headline == "" {
		return nil
	}
	// Google serves only pinned lines in a pinned position, so with every headline position pinned an
	// unpinned line never shows: the countdown would be sent and never seen.
	if pinsCoverEveryHeadlinePosition(ad.headlinePins) {
		return fmt.Errorf("google-ads: the ad pins a headline to each of %s, so an unpinned countdown headline would never show; unpin a position or turn the countdown off", strings.Join(headlinePinFields, ", "))
	}
	if len(ad.headlines) >= maxHeadlines {
		return fmt.Errorf("google-ads: the ad already has %d headlines, Google's limit, so the countdown headline does not fit; remove a headline or turn the countdown off", len(ad.headlines))
	}
	ad.headlines = append(ad.headlines, headline)
	if ad.headlinePins != nil {
		ad.headlinePins = append(ad.headlinePins, "")
	}
	ad.copyNotes = append(ad.copyNotes, fmt.Sprintf("added countdown headline %q", headline))
	return nil
}

// pinsCoverEveryHeadlinePosition reports whether pins, parallel to an ad's headlines, name each of
// HEADLINE_1..3 at least once.
func pinsCoverEveryHeadlinePosition(pins []string) bool {
	for _, f := range headlinePinFields {
		if !slices.Contains(pins, f) {
			return false
		}
	}
	return true
}
