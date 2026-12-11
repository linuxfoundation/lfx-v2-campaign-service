// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"html"
	"regexp"
	"strings"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service/emailstage"
)

// A survey participation email closes with the research team's PRIVACY / VISIBILITY / QUESTIONS
// block (emailstage.SurveyDisclosureHTML). The prompt asks the model to reproduce it exactly, but a
// prompt is an instruction, not a guarantee, and this is text respondents are promised about their
// data: the first live generation paraphrased it under a heading of its own ("Privacy & Data Use"),
// dropped the Privacy Policy link and the "shared with all survey participants" promise, and read
// as the team's wording while not being it. So it is written here, in code, on the model's answer --
// the same split enforceSourceLinks makes for a newsletter's links.

// surveyDisclosureMarkers are lower-cased phrases from the approved block that only a disclosure
// carries, one or more from EACH of its three parts, so a model that splits the block into separate
// PRIVACY, VISIBILITY and QUESTIONS sections has every one of them recognised: PRIVACY's
// no-personal-information sentence and its Privacy Policy, VISIBILITY's report-sharing promise and
// the Zenodo dataset, and QUESTIONS' research address. A rich_text section holding any of them is
// the model's own version of (part of) the block, or a copy of it, and is replaced.
var surveyDisclosureMarkers = []string{
	"personally identifiable",
	"privacy policy",
	"shared with all survey participants",
	"zenodo",
	"research@linuxfoundation.org",
}

// surveyDisclosureHeadings are the block's own headings, plus the ones a model has invented for it
// ("Privacy & Data Use"). A section that LEADS with one of them as a heading of its own is a
// disclosure section even when its body paraphrases every marker away.
//
// A whole heading, never a first word: "Questions about Kubernetes adoption? Share your experience."
// and a heading "Visibility into open source adoption" are survey copy, not the disclosure.
var surveyDisclosureHeadings = map[string]bool{
	"privacy":              true,
	"visibility":           true,
	"questions":            true,
	"data use":             true,
	"privacy & data use":   true,
	"privacy and data use": true,
}

// leadingBlockPattern captures the first block element of a section -- a heading, a paragraph or a
// div -- so its whole text can be compared with surveyDisclosureHeadings. A model sets the
// disclosure's headings as h3 (the approved block's own) or as a bold paragraph of their own.
var leadingBlockPattern = regexp.MustCompile(`(?is)^\s*<(h[1-6]|p|div)\b[^>]*>(.*?)</(?:h[1-6]|p|div)\s*>`)

// leadsWithDisclosureHeading reports whether markup opens with a block whose ENTIRE readable text
// is a disclosure heading (a trailing colon allowed), as "<h3>VISIBILITY</h3>" or
// "<p><strong>Privacy:</strong></p>" do and "<p>Questions about your stack?</p>" does not.
func leadsWithDisclosureHeading(markup string) bool {
	m := leadingBlockPattern.FindStringSubmatch(markup)
	if m == nil {
		return false
	}
	return surveyDisclosureHeadings[strings.TrimSuffix(surveyReadableText(m[2]), ":")]
}

// surveyReadableText is markup as a reader sees it (htmlTagPattern is email_reference.go's): tags become spaces (so a word split by inline
// markup, as in "personally <b>identifiable</b>", reads whole and block boundaries still separate
// words), entities are decoded ("&amp;", "&#64;"), whitespace is collapsed, and the result is
// lower-cased. The markers and headings are matched against this, never against raw markup.
func surveyReadableText(markup string) string {
	text := html.UnescapeString(htmlTagPattern.ReplaceAllString(markup, " "))
	return strings.ToLower(strings.Join(strings.Fields(text), " "))
}

// isSurveyDisclosureHTML reports whether a rich_text block's markup reads as a disclosure. It is
// the one place the markers are applied, so the two generation paths -- the email-copy endpoint and
// the wizard -- cannot disagree about what counts as the model's own version of the block.
func isSurveyDisclosureHTML(markup string) bool {
	text := surveyReadableText(markup)
	for _, marker := range surveyDisclosureMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return leadsWithDisclosureHeading(markup)
}

// isSurveyDisclosureSection reports whether s is a rich_text section the model wrote as (or folded
// into) the disclosure.
func isSurveyDisclosureSection(s *briefs.EmailCopySection) bool {
	if s == nil || s.Type != "rich_text" || s.HTML == nil {
		return false
	}
	return isSurveyDisclosureHTML(*s.HTML)
}

// ensureSurveyDisclosure makes the approved disclosure the LAST section of a survey participation
// email, whatever the model wrote, and returns how many sections of the model's own it removed to
// do so.
//
// Every section that reads as a disclosure is removed and the approved block is appended once, so
// the result is the same whether the model wrote a paraphrase, copied the block exactly, wrote
// nothing, or wrote it twice -- and running it again changes nothing. The block is styled with the
// service's own design (styleEmailBodyHTML), like every other rich_text section; it is a constant
// of a few hundred runes, so it needs no length check against the per-section bound.
//
// A section is removed whole. The prompt puts the disclosure in a rich_text section of its own,
// and a model that folded the incentive or another paragraph into the same section loses it here;
// the caller logs the count so that regression is visible rather than silent. The alternative,
// editing inside a section, would have to guess where the model's disclosure ends.
//
// The caller decides WHICH emails carry a disclosure (emailstage.HasDisclosure); this function
// applies it unconditionally.
func ensureSurveyDisclosure(copy *briefs.EmailCopy) int {
	if copy == nil {
		return 0
	}
	// Capacity is the input's length, not one more: append grows it for the approved block, and an
	// arithmetic capacity is what CodeQL reads as an allocation size that may overflow.
	kept := make([]*briefs.EmailCopySection, 0, len(copy.Sections))
	removed := 0
	for _, section := range copy.Sections {
		if isSurveyDisclosureSection(section) {
			removed++
			continue
		}
		kept = append(kept, section)
	}
	html := styleEmailBodyHTML(emailstage.SurveyDisclosureHTML)
	copy.Sections = append(kept, &briefs.EmailCopySection{Type: "rich_text", HTML: &html})
	return removed
}

// ensureWizardSurveyDisclosure does for the wizard's generated variants what ensureSurveyDisclosure
// does for the email-copy endpoint: the approved block becomes the LAST block, and any block the
// model wrote as a disclosure is removed first. The wizard has its own generator
// (generateWizardVariant) and its own block shape, so the endpoint's hook never sees its output.
//
// A wizard block is sanitized, not styled: sanitizeWizardHTML is what every other rich_text block
// of the variant has been through, and it keeps the headings, paragraphs and the Privacy Policy
// anchor the block is made of. Both representations are rewritten -- RawSections, which is what the
// operator is shown and what is persisted, and Sections, which is what the body is rendered from --
// so they cannot disagree about whether the email carries the block.
//
// Returns how many of the model's own blocks it removed; the caller logs it.
func ensureWizardSurveyDisclosure(content *wizardGeneratedContent) int {
	if content == nil {
		return 0
	}
	block := sanitizeWizardHTML(emailstage.SurveyDisclosureHTML)

	rawKept := make([]any, 0, len(content.RawSections))
	removed := 0
	for _, raw := range content.RawSections {
		if obj, ok := raw.(map[string]any); ok && obj["type"] == "rich_text" {
			if markup, isString := obj["html"].(string); isString && isSurveyDisclosureHTML(markup) {
				removed++
				continue
			}
		}
		rawKept = append(rawKept, raw)
	}
	typedKept := make([]wizardSection, 0, len(content.Sections))
	for _, sec := range content.Sections {
		if sec.Type == "rich_text" && isSurveyDisclosureHTML(sec.HTML) {
			continue
		}
		typedKept = append(typedKept, sec)
	}

	content.RawSections = append(rawKept, map[string]any{"type": "rich_text", "html": block})
	content.Sections = append(typedKept, wizardSection{Type: "rich_text", HTML: block})
	return removed
}
