// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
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

// surveyDisclosureMarkers are the lower-cased phrases that only a disclosure section carries: the
// no-personal-information sentence and the research team's address. A rich_text section holding
// either is the model's own version of the block (or a copy of the approved one) and is replaced.
var surveyDisclosureMarkers = []string{
	"personally identifiable",
	"research@linuxfoundation.org",
}

// isSurveyDisclosureHTML reports whether a rich_text block's markup reads as a disclosure. It is
// the one place the markers are applied, so the two generation paths -- the email-copy endpoint and
// the wizard -- cannot disagree about what counts as the model's own version of the block.
func isSurveyDisclosureHTML(markup string) bool {
	text := strings.ToLower(markup)
	for _, marker := range surveyDisclosureMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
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
	kept := make([]*briefs.EmailCopySection, 0, len(copy.Sections)+1)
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

	rawKept := make([]any, 0, len(content.RawSections)+1)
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
	typedKept := make([]wizardSection, 0, len(content.Sections)+1)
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
