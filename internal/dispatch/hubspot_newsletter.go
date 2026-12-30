// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
)

// firstNonBlank is a when it holds more than spaces, else b.
func firstNonBlank(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

// newsletterVariantUnfinishedWarning is told when a newsletter's A/B variant exists but its own
// subject or content could not be written. The variant is created from the previous issue
// (createNewsletterABVariant), so an unfinished one can carry last issue's copy into the test.
const newsletterVariantUnfinishedWarning = "Variant B could not be finished and may still hold the previous issue's content. Check variant B in the HubSpot editor, or turn the A/B test off there, before sending."

// newsletterSlotsNotKeptWarning is told when a newsletter is written by the full rebuild (its
// previous issue has no footer to keep) and some of its [Image N] slot lines had no image of this
// issue's own: the rebuild cannot carry the previous issue's images over, so those slots are
// left out (hubspot.UnfilledImageSlots). variant names variant B's own body.
func newsletterSlotsNotKeptWarning(n int, variant bool) string {
	where := ""
	if variant {
		where = "In variant B, "
	}
	if n == 1 {
		return where + "one image slot had no image of this issue's own and was left out: the previous issue's layout could not be kept, so its image could not be carried over. Add it in the HubSpot editor if it is needed."
	}
	return where + fmt.Sprintf("%d image slots had no image of this issue's own and were left out: the previous issue's layout could not be kept, so its images could not be carried over. Add them in the HubSpot editor if they are needed.", n)
}

// newsletterNoCopyWarning is told when a newsletter is staged with no copy of its own: a body with
// no text and no [Image N] slot line (hubspot.HasNewsletterContent). The clone is left as it is.
const newsletterNoCopyWarning = "The draft still holds the previous issue's content: no newsletter copy was supplied, so nothing replaced it."

// newsletterImagesWithoutCopyWarning is told beside it when the config also named images: they
// are placed where the copy's slot lines say, and there is no copy to say it.
const newsletterImagesWithoutCopyWarning = "The issue's own images were not added: they go where the copy's [Image N] lines place them, and no copy was supplied."

// newsletterVariantWithoutCopyWarning is told when an A/B test was asked for on a newsletter staged
// without copy: no variant is created, because the event-email writer would give it the standard
// footer and write slot lines as text (#754).
const newsletterVariantWithoutCopyWarning = "The A/B test variant was not created: no newsletter copy was supplied for the issue."

// newsletterNoSlotImageWarning is told when the copy is slot lines alone and no slot has an image
// (hubspot.ErrNoNewsletterContent): nothing is written, so the previous issue's content stays.
const newsletterNoSlotImageWarning = "The draft still holds the previous issue's content: the newsletter copy has no text, and none of its image slots has an image."

// abVariantUnconfirmedWarning is told when HubSpot's answer to an A/B variant creation was
// ambiguous (hubspot.IsUnconfirmed: a timeout, a 5xx, a 2xx with no id): a variant may exist
// that this result cannot name, and it must not be sent unreviewed.
const abVariantUnconfirmedWarning = "HubSpot did not confirm whether variant B of the A/B test was created. Open the draft in the HubSpot editor before sending: if a variant B exists, finish it or turn the A/B test off."

// newsletterStandardFooterWarning tells the operator the one case a newsletter draft does NOT
// carry its brand's own footer.
const newsletterStandardFooterWarning = "The previous issue has no footer this service recognises, so the draft carries the standard Linux Foundation footer instead of the brand's own. Check the footer, the social links and the \"sent by\" line in the HubSpot editor before sending."

// The two things an operator is told when a newsletter draft may not carry its previous issue's
// recipient settings: they could not be read, or HubSpot answered the write with different ones.
const (
	newsletterSendSettingsUnreadWarning  = "The previous issue's recipient settings could not be read, so this draft uses HubSpot's defaults. Check \"Don't send to unengaged contacts\" in the draft's recipient settings before sending."
	newsletterSendSettingsNotKeptWarning = "HubSpot did not keep the previous issue's recipient settings on this draft. Check \"Don't send to unengaged contacts\" and the send frequency cap in the draft's recipient settings before sending."
)

// newsletterSendSettings reads the recipient settings of the issue being cloned, so the new issue
// is staged with them rather than with HubSpot's defaults.
//
// The send list is written as a complete `to` object, and HubSpot fills what that omits with its
// own defaults: every draft this service staged came out with "Don't send to unengaged contacts"
// ON. Each of the five brand newsletters read in the LF portal had been sent with it OFF, so the
// next issue, on the same lists, would have reached fewer subscribers than every issue before it,
// with nothing on the page to say so. Other emails keep the default: their template is some
// earlier send, not a statement about this one.
//
// Best-effort. A failed read stages the draft on the defaults and returns the warning, because
// the draft is still the right email on the right lists.
func newsletterSendSettings(ctx context.Context, client *hubspot.Client, sourceEmailID string) (hubspot.SendSettings, string) {
	settings, err := client.GetEmailSendSettings(ctx, sourceEmailID)
	if err != nil {
		slog.WarnContext(ctx, "could not read the previous newsletter issue's recipient settings; the draft uses HubSpot's defaults",
			"source_email_id", sourceEmailID, "error", err)
		return hubspot.SendSettings{}, newsletterSendSettingsUnreadWarning
	}
	return settings, ""
}

// sendSettingsKept reports whether HubSpot's answer to the send-list write contradicts a setting
// that write stated. A setting the answer does not report counts as kept: it is unknown, and a
// warning on every draft would teach operators to ignore the one that matters.
func sendSettingsKept(stated, reported hubspot.SendSettings) bool {
	differs := func(want, got *bool) bool { return want != nil && got != nil && *want != *got }
	return !differs(stated.SuppressGraymail, reported.SuppressGraymail) && !differs(stated.LimitSendFrequency, reported.LimitSendFrequency)
}

// applyNewsletterContent writes a newsletter issue's copy into its cloned draft and keeps the
// previous issue's header and footer (hubspot.ReplaceEmailBodyKeepingChrome).
//
// ok is false when the clone has no footer to keep. Nothing has been written then, the returned
// warning says the draft will carry the standard footer, and the caller applies the content by
// the full rebuild every other email gets.
//
// BEST-EFFORT otherwise, by the contract applyEmailContentWithHero states: a failed write is
// logged and reported as contentStaged=false, never as a failed dispatch, because the clone is
// already a working draft pointed at the right audience. contentStaged is true only when the
// subject AND the body both landed.
//
// hostedHeaderURL, when set, is this issue's own header image, already hosted in HubSpot: it
// replaces the previous issue's header (in place, so the brand's header layout is kept). Empty
// keeps the previous issue's header, which is the default and the common case.
//
// bodyImages are this issue's own images for the content's slots, hosted in HubSpot, by slot
// (hostBodyImages); an entry with no Src keeps the previous issue's image in that slot, and so
// does every slot past the last entry. The previous issue's images are kept in the draft either
// way (hubspot.ReplaceEmailBodyInput.BodyImages).
//
// ownKeys are the widget keys the write put in the draft (hubspot.KeptChrome.ContentKeys): the
// only modules UTM tagging may rewrite. A key prefix cannot tell them apart, because an image kept
// from a previous issue this service staged carries a staging_ key it did not write here.
func applyNewsletterContent(ctx context.Context, client *hubspot.Client, emailID string, cfg hubspotConfig, hostedHeaderURL string, bodyImages []hubspot.HeaderImage) (contentStaged bool, warnings []string, ok bool, ownKeys []string) {
	in := newsletterBodyInput(cfg, hostedHeaderURL, bodyImages)
	_, kept, err := client.ReplaceEmailBodyKeepingChrome(ctx, emailID, in)
	if errors.Is(err, hubspot.ErrNoBrandChrome) {
		slog.WarnContext(ctx, "the newsletter's cloned email has no footer to keep; its content is applied by a full rebuild with the standard footer",
			"email_id", emailID)
		return false, []string{newsletterStandardFooterWarning}, false, nil
	}

	subjectStaged := patchEmailSubject(ctx, client, emailID, cfg.Subject)
	if errors.Is(err, hubspot.ErrNoNewsletterContent) {
		slog.WarnContext(ctx, "the newsletter's copy has no text and no image for its slots; the draft keeps the previous issue's content",
			"email_id", emailID)
		return false, []string{newsletterNoSlotImageWarning}, true, nil
	}
	if err != nil {
		// The same two failures applyEmailContentWithHero tells apart: a write HubSpot accepted
		// and reverted leaves a draft nobody can describe, and is an ERROR; anything else leaves
		// the previous issue's content in place, which is wrong but coherent.
		if errors.Is(err, hubspot.ErrContentNotPersisted) {
			slog.ErrorContext(ctx, "the newsletter draft's content was accepted but not persisted; the draft is left in an inconsistent state and needs manual repair",
				"email_id", emailID, "error", err)
		} else {
			slog.WarnContext(ctx, "could not write the newsletter issue into its draft; it keeps the previous issue's content",
				"email_id", emailID, "error", err)
		}
		return false, []string{"The issue's content could not be written into the draft, which may still hold the previous issue's content. Check the draft in the HubSpot editor, or delete it there and stage again."}, true, kept.ContentKeys
	}
	keptImages, ownImages := 0, 0
	for _, img := range kept.BodyImages {
		if img.Replaced {
			ownImages++
		} else {
			keptImages++
		}
	}
	slog.InfoContext(ctx, "wrote the newsletter issue between the previous issue's header and footer",
		"email_id", emailID, "content_modules", kept.ContentModules,
		"header_sections", kept.HeaderSections, "footer_sections", kept.FooterSections,
		"header_replaced", kept.HeaderReplaced,
		"images_kept", keptImages, "images_own", ownImages, "images_dropped", kept.BodyImagesDropped)
	warnings = append(warnings, newsletterWriteWarnings(kept, false)...)
	// The body landed but the subject did not: the draft goes out under the previous issue's subject line unless the
	// operator sees it. Said here, where that is known, rather than by the caller's general check, which cannot tell a
	// failed subject from the cases this path already explains.
	if !subjectStaged && strings.TrimSpace(cfg.Subject) != "" {
		warnings = append(warnings, generatedCopyNotWrittenWarning)
	}
	return subjectStaged, warnings, true, kept.ContentKeys
}

// newsletterWriteWarnings is every warning a newsletter write's OUTCOME (hubspot.KeptChrome) calls
// for, one place for both halves of a test, so variant B is checked exactly as the issue is: B can
// keep previous-issue images the issue replaced when its own body places other slots. Field by
// field: BodyImages that are not Replaced are last issue's images still in the draft
// (keptBodyImagesWarning, B's named as B's); HeaderImage kept and not HeaderReplaced may be last
// issue's banner (the same text for both halves, since both keep the same header, so a caller
// appending B's after the issue's adds it once: appendNewWarnings). BodyImagesDropped,
// ContentModules, ContentKeys and the section counts describe the write and warrant no warning.
func newsletterWriteWarnings(kept hubspot.KeptChrome, variant bool) []string {
	var out []string
	keptImages := 0
	for _, img := range kept.BodyImages {
		if !img.Replaced {
			keptImages++
		}
	}
	if keptImages > 0 {
		out = append(out, keptBodyImagesWarning(keptImages, variant))
	}
	// The warning is about a header KEPT from the previous issue; one this issue supplied is
	// its own, whatever its file is called.
	if kept.HeaderImage != nil && !kept.HeaderReplaced && headerLooksIssueSpecific(*kept.HeaderImage) {
		out = append(out, "The header image was kept from the previous issue and looks specific to it ("+headerImageLabel(*kept.HeaderImage)+"). Replace it in the HubSpot editor if this issue needs its own, and check where it links.")
	}
	return out
}

// appendNewWarnings appends each warning not already present: the two halves of a test share
// their header, so its warning is told once.
func appendNewWarnings(warnings []string, add ...string) []string {
	for _, w := range add {
		if !slices.Contains(warnings, w) {
			warnings = append(warnings, w)
		}
	}
	return warnings
}

// newsletterVariantBody is the body variant B is written with: its own when it has content of its
// own (hubspot.HasNewsletterContent), the issue's otherwise. One rule for the kept-chrome write
// and the full rebuild, so a B body with no text and no slot line is never written on one path
// and refused on the other.
func newsletterVariantBody(cfg hubspotConfig) string {
	if hubspot.HasNewsletterContent(cfg.BodyHTMLB) {
		return cfg.BodyHTMLB
	}
	return cfg.BodyHTML
}

// newsletterBodyInput is what a newsletter issue writes between its kept header and footer.
func newsletterBodyInput(cfg hubspotConfig, hostedHeaderURL string, bodyImages []hubspot.HeaderImage) hubspot.ReplaceEmailBodyInput {
	in := hubspot.ReplaceEmailBodyInput{
		BodyHTML:    cfg.BodyHTML,
		ButtonText:  cfg.ButtonText,
		ButtonURL:   cfg.ButtonURL,
		PreviewText: cfg.PreviewText,
		BodyImages:  bodyImages,
	}
	if hostedHeaderURL = strings.TrimSpace(hostedHeaderURL); hostedHeaderURL != "" {
		in.HeaderImage = &hubspot.HeaderImage{Src: hostedHeaderURL, Alt: strings.TrimSpace(cfg.HeroImageAlt), Link: strings.TrimSpace(cfg.HeroLinkURL)}
	}
	return in
}

// createABVariantOf creates a native HubSpot A/B test variant of a draft, or returns nil (logged)
// when HubSpot refuses: the email then proceeds as a single email. When the refusal is not
// definite (hubspot.IsUnconfirmed) a variant may exist anyway, so the warning says to check the
// draft before sending (abVariantUnconfirmedWarning); a definite refusal needs none.
func createABVariantOf(ctx context.Context, client *hubspot.Client, parentID, parentName string) (*hubspot.Email, string) {
	variant, err := client.CreateABTestVariant(ctx, parentID, parentName+abVariantNameSuffix)
	if err != nil {
		if hubspot.IsUnconfirmed(err) {
			slog.WarnContext(ctx, "the HubSpot A/B test variant creation was not confirmed; a variant may exist and the operator is told to check",
				"email_id", parentID, "error", err)
			return nil, abVariantUnconfirmedWarning
		}
		slog.WarnContext(ctx, "could not create a HubSpot A/B test variant; it proceeds as a single email",
			"email_id", parentID, "error", err)
		return nil, ""
	}
	return variant, ""
}

// createNewsletterABVariant writes a newsletter issue's A/B variant, which createABVariantOf made
// from the clone BEFORE the issue's own content was written. The variant is therefore a copy of
// the previous issue, exactly what the issue's own write started from, so its [Image N] lines and
// bodyImages resolve to the same slots as the issue's. Written after the issue, it would be a copy
// of the staged issue, whose slots the issue's body had already dropped or reordered, and variant B
// could lose or swap images that variant A has.
//
// The variant gets the issue's own write (newsletterBodyInput: the same header image, slot images,
// button and kept chrome), with B's subject, and B's body and preview text where the config sets
// them, the issue's otherwise. So the two halves differ only by what the config makes them differ
// by. Never the full rebuild, which would give variant B the standard footer the issue was spared.
//
// A blank subjectB is the issue's subject: the variant starts as the previous issue, so a test
// that differs only by preview text or body would otherwise send B under last issue's subject.
//
// Best-effort, as createABTestVariantWithHero is and for the same reason: the issue is a complete
// draft by now, so a variant that could not be finished is a missed test, not a failed dispatch.
// Returns the widget keys the write put in the variant (for UTM tagging), nil when it failed;
// whether the variant was finished: its subject (when there is one) and its content both landed;
// and the warnings B's own outcome calls for (newsletterWriteWarnings), exactly as the issue's.
// An unfinished variant still exists and may hold the previous issue's content; the caller tells
// the operator (newsletterVariantUnfinishedWarning).
func createNewsletterABVariant(ctx context.Context, client *hubspot.Client, variant *hubspot.Email, parentID string, cfg hubspotConfig, hostedHeaderURL string, bodyImages []hubspot.HeaderImage) (keys []string, finished bool, warnings []string) {
	subject := firstNonBlank(cfg.SubjectB, cfg.Subject)
	subjectStaged := subject == "" || patchEmailSubject(ctx, client, variant.ID, subject)
	in := newsletterBodyInput(cfg, hostedHeaderURL, bodyImages)
	in.BodyHTML = newsletterVariantBody(cfg)
	in.PreviewText = firstNonBlank(cfg.PreviewTextB, cfg.PreviewText)
	_, kept, err := client.ReplaceEmailBodyKeepingChrome(ctx, variant.ID, in)
	if err != nil {
		slog.WarnContext(ctx, "could not write the newsletter issue's A/B variant between the kept header and footer; the variant may still hold the previous issue's content",
			"email_id", parentID, "variant_id", variant.ID, "error", err)
		return nil, false, nil
	}
	slog.InfoContext(ctx, "created a HubSpot A/B test variant of the newsletter issue under the kept header and footer",
		"email_id", parentID, "variant_id", variant.ID, "variant_state", variant.State,
		"subject_staged", subjectStaged, "own_preview_text", strings.TrimSpace(cfg.PreviewTextB) != "", "own_body", hubspot.HasNewsletterContent(cfg.BodyHTMLB))
	return kept.ContentKeys, subjectStaged, newsletterWriteWarnings(kept, true)
}

// patchEmailSubject sets a draft's subject line and reports whether it landed. A blank subject is
// not written and is not staged. Best-effort: a failed write is logged, not returned.
func patchEmailSubject(ctx context.Context, client *hubspot.Client, emailID, subject string) bool {
	if subject = strings.TrimSpace(subject); subject == "" {
		return false
	}
	if _, err := client.PatchEmailSettings(ctx, emailID, hubspot.EmailSettings{Subject: &subject}); err != nil {
		slog.WarnContext(ctx, "could not set the generated subject on the email draft; it keeps the template's subject",
			"email_id", emailID, "error", err)
		return false
	}
	return true
}

// monthName matches a month spelled out or abbreviated, standing apart from other letters. "may"
// is left out: as a word it says nothing about a date.
var monthName = regexp.MustCompile(`(?i)(^|[^a-z])(january|february|march|april|june|july|august|september|october|november|december|jan|feb|mar|apr|jun|jul|aug|sept|sep|oct|nov|dec)([^a-z]|$)`)

// fourDigitYear matches a year of this century standing apart from other digits.
var fourDigitYear = regexp.MustCompile(`(^|[^0-9])20[0-9]{2}([^0-9]|$)`)

// uploadTimestamp is the suffix HubSpot's file manager gives a pasted image, e.g.
// "undefined-Nov-17-2026-05-00-21-5285-PM". It dates the UPLOAD, not what the image shows.
var uploadTimestamp = regexp.MustCompile(`(?i)-?(jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)-[0-9]{1,2}-20[0-9]{2}-[0-9]{2}-[0-9]{2}-[0-9]{2}-[0-9]+-(am|pm)`)

// headerLooksIssueSpecific reports whether a kept header image names a month or a year in its
// alt text, its file name or its link: a monthly banner ("…_09-November2026_main.png", linking to
// that month's post) rather than the brand's logo. It decides only whether the operator is told
// to look; the image is kept either way, because a wrong guess must not drop a brand's logo.
func headerLooksIssueSpecific(img hubspot.HeaderImage) bool {
	file := img.Src
	if u, err := url.Parse(img.Src); err == nil && u.Path != "" {
		file = path.Base(u.Path)
	}
	if decoded, err := url.PathUnescape(file); err == nil {
		file = decoded
	}
	file = uploadTimestamp.ReplaceAllString(file, "")
	link := img.Link
	if u, err := url.Parse(img.Link); err == nil {
		link = u.Path
	}
	for _, s := range []string{img.Alt, file, link} {
		s = uploadTimestamp.ReplaceAllString(s, "")
		if monthName.MatchString(s) || fourDigitYear.MatchString(s) {
			return true
		}
	}
	return false
}

// headerImageLabel names the header image for the warning: its alt text, else its file name.
// Bounded and stripped of control characters, because the warning is persisted and shown.
func headerImageLabel(img hubspot.HeaderImage) string {
	label := strings.TrimSpace(img.Alt)
	if label == "" {
		if u, err := url.Parse(img.Src); err == nil && u.Path != "" {
			label = path.Base(u.Path)
			if decoded, derr := url.PathUnescape(label); derr == nil {
				label = decoded
			}
		}
	}
	label = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, label)), " ")
	const maxLabelRunes = 80
	if utf8.RuneCountInString(label) > maxLabelRunes {
		label = string([]rune(label)[:maxLabelRunes]) + "…"
	}
	if label == "" {
		return "no description"
	}
	return `"` + label + `"`
}
