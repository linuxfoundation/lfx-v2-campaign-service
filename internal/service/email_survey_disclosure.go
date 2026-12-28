// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"html"
	"strings"
	"unicode"

	xhtml "golang.org/x/net/html"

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

// leadingBlockText is the text of a section's FIRST block element -- a heading, a paragraph or a div
// -- read with the HTML tokenizer rather than a pattern, so the block is bounded the way a browser
// bounds it. A heading or a paragraph ends at its own closing tag, or where the next block begins
// when the model left it unclosed (those elements cannot contain another block). A div CAN contain
// nested blocks, so a leading div is read through them to its matching closing </div>, tracked by
// depth; an unclosed leading div is read to the end of the markup. Inline markup (bold, links) is
// read through. ok is false when the section does not open with such a block (leading text, or an
// inline element first).
func leadingBlockText(markup string) (text string, ok bool) {
	z := xhtml.NewTokenizer(strings.NewReader(markup))
	lead := ""
	divDepth := 0
	var b strings.Builder
	for {
		tt := z.Next()
		switch tt {
		case xhtml.ErrorToken:
			return b.String(), lead != ""
		case xhtml.TextToken:
			if lead == "" {
				if strings.TrimSpace(string(z.Text())) != "" {
					return "", false
				}
				continue
			}
			b.Write(z.Text())
		case xhtml.StartTagToken, xhtml.SelfClosingTagToken:
			name, _ := z.TagName()
			tag := string(name)
			block := isLeadingBlockTag(tag)
			if lead == "" {
				if !block {
					return "", false
				}
				lead = tag
				if lead == "div" {
					if tt == xhtml.SelfClosingTagToken {
						return "", true
					}
					divDepth = 1
				}
				continue
			}
			if lead == "div" {
				// Nested blocks belong to the leading div; only its matching close ends it.
				if tag == "div" && tt == xhtml.StartTagToken {
					divDepth++
				}
				b.WriteByte(' ')
				continue
			}
			if block {
				// A heading or paragraph cannot contain a block: the next one ends it, which is
				// how a browser bounds an unclosed <p> or <h1>-<h6>.
				return b.String(), true
			}
			b.WriteByte(' ')
		case xhtml.EndTagToken:
			name, _ := z.TagName()
			tag := string(name)
			if lead == "div" {
				if tag == "div" {
					divDepth--
					if divDepth == 0 {
						return b.String(), true
					}
				}
				b.WriteByte(' ')
				continue
			}
			if lead != "" && tag == lead {
				return b.String(), true
			}
			b.WriteByte(' ')
		}
	}
}

// isLeadingBlockTag reports whether a tag can carry a heading of its own: h1-h6, p or div.
func isLeadingBlockTag(name string) bool {
	switch name {
	case "h1", "h2", "h3", "h4", "h5", "h6", "p", "div":
		return true
	}
	return false
}

// headingKey normalizes a heading for the surveyDisclosureHeadings lookup: lower-cased, every rune
// that is not a letter, digit or "&" read as a space, and spaces collapsed -- so "Privacy:",
// "<strong>Privacy</strong>:", "Questions?" and "VISIBILITY." all read as their heading word.
func headingKey(text string) string {
	mapped := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '&' {
			return unicode.ToLower(r)
		}
		return ' '
	}, text)
	return strings.Join(strings.Fields(mapped), " ")
}

// leadsWithDisclosureHeading reports whether markup opens with a block whose ENTIRE text is a
// disclosure heading, punctuation aside, as "<h3>VISIBILITY</h3>", "<p><strong>Privacy</strong>:</p>"
// and "<p>Questions?</p>" do and "<p>Questions about your stack?</p>" does not.
func leadsWithDisclosureHeading(markup string) bool {
	text, ok := leadingBlockText(markup)
	return ok && surveyDisclosureHeadings[headingKey(text)]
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
