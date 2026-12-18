// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

// Google enforces its editorial policy on responsive display ad text at adGroupAds:mutate,
// and on Display that is the LAST mutate of the cascade: the budget, the campaign, the ad
// group, its targeting and the image assets already exist when Google reads the copy. A
// refusal there leaves a campaign with an ad group and no ad, and refuseIfCampaignExists
// then blocks the retry (#833). So the rules Google DOCUMENTS for ad text are checked here,
// before anything is sent.
//
// The rules are deliberately the documented ones and no more. Each names the policy page it
// comes from, and anything Google lists as allowed — "5* hotel", a trailing "*" for terms,
// a common abbreviation such as "ASAP" — passes. A rule that refused copy Google would have
// approved would cost the operator a campaign for nothing; a rule that misses something
// Google refuses costs no more than today, and the mutate's policy refusal is now named
// (policy_finding.go).
//
// Sources (Google Ads Advertising Policies Help):
//   - Editorial: https://support.google.com/adspolicy/answer/6021546
//   - Punctuation and symbols: https://support.google.com/adspolicy/answer/14847994
//     "Punctuation or symbols repeated consecutively, like "flowers!!""; "Non-standard
//     symbols or characters like bullet points or asterisks, like "*flowers*""; "Excessive
//     or gimmicky use of numbers, symbols, or punctuation, like "F.L.O.W.E.R.S.""; "Invalid
//     or unsupported characters": "Emoji", "Single-byte katakana".
//   - Capitalization: https://support.google.com/adspolicy/answer/14848295
//     not allowed "FLOWERS", "FlOwErS"; allowed "common abbreviations such as ASAP".
//   - Style and spelling: https://support.google.com/adspolicy/answer/14848297
//     "Ads that use bullet points or numbered lists".
//   - Exclamation mark in a headline: Google's editorial rule for ad headlines ("exclamation
//     mark in the ad's headline", quoted in the policy-violation description the API returns
//     for it). The current consolidated Punctuation page does not repeat it by name, so it is
//     the rule a validateOnly probe should confirm first; descriptions may still carry one.

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// DisplayCopyField names the responsive display ad text field a piece of copy is for. The
// rules differ by field: the exclamation-mark rule is a HEADLINE rule, and the business name
// is a brand name, which Google lets keep its own capitalisation and punctuation.
type DisplayCopyField string

// The four text fields of a responsive display ad. The values are the words an operator-facing
// refusal uses, so they are also what self-serve shows.
const (
	DisplayCopyHeadline     DisplayCopyField = "headline"
	DisplayCopyLongHeadline DisplayCopyField = "long headline"
	DisplayCopyDescription  DisplayCopyField = "description"
	DisplayCopyBusinessName DisplayCopyField = "business name"
)

// minAllCapsWordLetters is the shortest all-capitals word refused as gimmicky. Google's
// example is "FLOWERS" and its allowed example the abbreviation "ASAP"; acronyms of five
// letters or fewer — CNCF, LFX, OSPO, SPDX, FINOS, ONAP — are the common shape in this
// service's copy, so only a six-letter or longer run is read as shouting.
const minAllCapsWordLetters = 6

// allCapsAcronyms are all-capitals words that are names, not shouting: LF projects and
// sponsors officially written in capitals. Six letters or more, they would be refused on their
// own; five, they would make an acronym-only line ("FINOS ONAP CNCF SPDX") read as shouting. Google allows brand
// names in their own capitalisation, so a name missing from this list is a FALSE refusal —
// the cost this file exists to avoid. Add a name here (and a pass row in the table test, which
// self-serve mirrors) as soon as a brief needs it. Matched exactly, in capitals.
var allCapsAcronyms = map[string]bool{
	"AGNTCY": true,
	"CAMARA": true,
	"CHAOSS": true,
	"ELISA":  true,
	"FINOS":  true,
	"NVIDIA": true,
	"OPNFV":  true,
	"SPIFFE": true,
	"SPIRE":  true,
}

// minAllCapsTextLetters is how many letters an ENTIRELY upper-case line must carry before it
// is refused as written in capitals. Short all-acronym lines ("CNCF KCD NYC") stay under it.
//
// minAllCapsLineWordLetters is the shortest word that marks such a line as shouting rather than
// a run of acronyms: at least one word of five letters or more ("EVENT").
const (
	minAllCapsTextLetters     = 15
	minAllCapsTextWords       = 3
	minAllCapsLineWordLetters = 5
)

// asteriskWrapped matches a word or phrase wrapped in asterisks, "*flowers*": the opening
// asterisk starts a word and the closing one ends it. A lone asterisk — "5* hotel", "Free
// entry*" — does not match, and Google allows both; nor does a star between letters or digits
// ("3*2*1"), which is not emphasis.
var asteriskWrapped = regexp.MustCompile(`(?:^|[^\p{L}\p{N}*])\*[^\s*](?:[^*]*[^\s*])?\*(?:$|[^\p{L}\p{N}*])`)

// letterDots matches four or more single letters each followed by a period, "F.L.O.W.E.R.S".
// Three ("U.S.A.") and two ("e.g.") are ordinary abbreviations.
var letterDots = regexp.MustCompile(`(?:^|[^\p{L}.])(?:\p{L}\.){3,}\p{L}(?:\.|$|[^\p{L}])`)

// repeatablePunctuation is the punctuation and symbols refused when the same one appears
// twice in a row ("flowers!!", "??", "$$"). Absent on purpose: '-' ("--" is a dash), '+'
// ("C++", "Notepad++" are names), '/' (paths), ':' and '.' — the period is handled on its own
// because "..." is an ellipsis.
const repeatablePunctuation = "!?*@#$%&=~^|_<>,;！？"

// bulletRunes are bullet glyphs. Google refuses bullet points in ad text; the middle dot
// U+00B7 is left out because it is an ordinary separator ("Amsterdam · March 2026").
var bulletRunes = map[rune]bool{
	'•': true, '‣': true, '⁃': true, '∙': true,
	'▪': true, '▫': true, '●': true, '○': true, '◦': true,
	'►': true, '▸': true, '▹': true, '▶': true, '➤': true, '➢': true,
}

// DisplayCopyPolicyViolation reports the Google Ads editorial rule that text breaks in the
// given responsive display ad field, as a short service-authored phrase ("uses an
// exclamation mark, which Google does not allow in a headline"), or "" when it breaks none
// of the rules this service checks. text is the copy as it will be sent (trimmed).
//
// Exported, and a pure function of its two arguments, so self-serve can mirror it rule for
// rule and refuse the same copy in the form before Create. The table in
// display_copy_policy_test.go is the contract: a mirror passes when it agrees on every row.
//
// Rules, in the order they are checked:
//  1. emoji and unsupported characters (every field);
//  2. exclamation mark (headline and long headline only);
//  3. bullet glyphs and asterisk-wrapped words (not the business name);
//  4. the same punctuation or symbol repeated consecutively, or "..": two periods
//     (not the business name);
//  5. letters separated by periods, "F.L.O.W.E.R.S" (not the business name);
//  6. gimmicky capitalisation — an all-capitals word of six letters or more that is not a
//     known acronym, a whole line in capitals, or alternating case (not the business name).
func DisplayCopyPolicyViolation(field DisplayCopyField, text string) string {
	if hasEmoji(text) {
		return "contains an emoji, which Google refuses in ad text as an unsupported character"
	}
	if hasHalfWidthKatakana(text) {
		return "contains single-byte (half-width) katakana, which Google refuses in ad text as an unsupported character"
	}
	if field == DisplayCopyHeadline || field == DisplayCopyLongHeadline {
		if strings.ContainsAny(text, "!！") {
			return "uses an exclamation mark, which Google does not allow in a headline"
		}
	}
	// A brand name may keep its own punctuation and capitals (Google allows trademarks and
	// brand names used consistently on the destination), so only the character rule above
	// applies to it.
	if field == DisplayCopyBusinessName {
		return ""
	}
	if hasBullet(text) || asteriskWrapped.MatchString(text) {
		return "uses bullet points or asterisks for emphasis, which Google refuses as non-standard symbols"
	}
	if hasRepeatedPunctuation(text) {
		return "repeats the same punctuation or symbol consecutively, which Google refuses"
	}
	if letterDots.MatchString(text) {
		return "separates letters with periods, which Google refuses as gimmicky punctuation"
	}
	if hasGimmickyCapitals(text) {
		return "uses capital letters for emphasis (an all-capitals word or alternating case), which Google refuses as gimmicky capitalisation"
	}
	return ""
}

// hasEmoji reports an emoji in s: a pictograph from the emoji planes, a symbol whose DEFAULT
// presentation is emoji (emojiPresentationBMP), or a symbol from the blocks emoji were drawn
// from that is followed by the emoji variation selector U+FE0F ("❤️"). It is deliberately not
// "any rune in the dingbat blocks": a text-presentation symbol on its own — ✓, ★, ✔, ➤ — is a
// typographic mark, not an emoji, and ©, ®, ™ stay allowed even with a stray U+FE0F after them,
// which copied brand text often carries. The keycap mark U+20E3 only ever builds an emoji.
func hasEmoji(s string) bool {
	prev := rune(-1)
	for _, r := range s {
		switch {
		case emojiPictograph(r):
			return true
		case r == 0xFE0F && emojiTextDefaultSupplementary(prev):
			return true
		case r == 0x20E3:
			return true
		case emojiPresentationBMP(r):
			return true
		case r == 0xFE0F && emojiBlock(prev):
			return true
		}
		prev = r
	}
	return false
}

// emojiPictograph reports the supplementary-plane emoji: the whole emoji blocks (pictographs,
// emoticons, transport, supplemental symbols and pictographs, extended-A), the regional
// indicators of a flag, the coloured circles and squares and the heavy equals sign 🟰, and the Emoji_Presentation=Yes
// code points in the enclosed and mahjong/card blocks. NOT the whole plane: it also holds
// copyleft 🄯, the Creative Commons signs, ornamental dingbats, alchemical and chess symbols and
// the Supplemental Arrows-C block, which are text symbols open-source copy may carry.
func emojiPictograph(r rune) bool {
	switch {
	case r >= 0x1F300 && r <= 0x1F64F, r >= 0x1F680 && r <= 0x1F6FF, r >= 0x1F900 && r <= 0x1F9FF,
		r >= 0x1FA70 && r <= 0x1FAFF, r >= 0x1F1E6 && r <= 0x1F1FF, r >= 0x1F7E0 && r <= 0x1F7EB,
		r == 0x1F7F0:
		return true
	case r == 0x1F004, r == 0x1F0CF, r == 0x1F18E, r >= 0x1F191 && r <= 0x1F19A, r == 0x1F201,
		r == 0x1F21A, r == 0x1F22F, r >= 0x1F232 && r <= 0x1F236, r >= 0x1F238 && r <= 0x1F23A,
		r >= 0x1F250 && r <= 0x1F251:
		return true
	}
	return false
}

// emojiTextDefaultSupplementary is the supplementary-plane emoji whose default presentation is
// text — 🅰 🅱 🅾 🅿 🈂 🈷 — refused only when U+FE0F follows, as emojiBlock is.
func emojiTextDefaultSupplementary(r rune) bool {
	switch r {
	case 0x1F170, 0x1F171, 0x1F17E, 0x1F17F, 0x1F202, 0x1F237:
		return true
	}
	return false
}

// emojiBlock reports the text-presentation symbols that become an emoji when U+FE0F follows
// them: the miscellaneous technical, geometric shapes, miscellaneous symbols, dingbats,
// supplemental arrows and miscellaneous symbols and arrows blocks, plus the scattered
// Emoji=Yes bases outside them — ‼ ⁉ ℹ, the arrows ↔–↙ ↩ ↪, Ⓜ, 〰 〽 ㊗ ㊙.
//
// ©, ® and ™ are deliberately NOT here: they are ordinary typographic marks in brand copy, and
// pasted brand text carries a stray U+FE0F after them often enough that refusing "Linux®️"
// would refuse a trademark Google accepts.
func emojiBlock(r rune) bool {
	switch {
	case r >= 0x2300 && r <= 0x23FF, r >= 0x25A0 && r <= 0x27BF, r >= 0x2900 && r <= 0x297F, r >= 0x2B00 && r <= 0x2BFF:
		return true
	case r == 0x203C, r == 0x2049, r == 0x2139, r >= 0x2194 && r <= 0x2199, r >= 0x21A9 && r <= 0x21AA,
		r == 0x24C2, r == 0x3030, r == 0x303D, r == 0x3297, r == 0x3299:
		return true
	}
	return false
}

// emojiPresentationBMP is Unicode's Emoji_Presentation=Yes set below U+10000 (emoji-data.txt):
// the symbols that render as an emoji with no selector at all.
func emojiPresentationBMP(r rune) bool {
	switch {
	case r >= 0x231A && r <= 0x231B, r >= 0x23E9 && r <= 0x23EC, r == 0x23F0, r == 0x23F3,
		r >= 0x25FD && r <= 0x25FE, r >= 0x2614 && r <= 0x2615, r >= 0x2648 && r <= 0x2653,
		r == 0x267F, r == 0x2693, r == 0x26A1, r >= 0x26AA && r <= 0x26AB, r >= 0x26BD && r <= 0x26BE,
		r >= 0x26C4 && r <= 0x26C5, r == 0x26CE, r == 0x26D4, r == 0x26EA, r >= 0x26F2 && r <= 0x26F3,
		r == 0x26F5, r == 0x26FA, r == 0x26FD, r == 0x2705, r >= 0x270A && r <= 0x270B, r == 0x2728,
		r == 0x274C, r == 0x274E, r >= 0x2753 && r <= 0x2755, r == 0x2757, r >= 0x2795 && r <= 0x2797,
		r == 0x27B0, r == 0x27BF, r >= 0x2B1B && r <= 0x2B1C, r == 0x2B50, r == 0x2B55:
		return true
	}
	return false
}

// hasHalfWidthKatakana reports single-byte katakana, U+FF61–U+FF9F.
func hasHalfWidthKatakana(s string) bool {
	for _, r := range s {
		if r >= 0xFF61 && r <= 0xFF9F {
			return true
		}
	}
	return false
}

func hasBullet(s string) bool {
	for _, r := range s {
		if bulletRunes[r] {
			return true
		}
	}
	return false
}

// hasRepeatedPunctuation reports the same repeatable mark twice in a row, or a run of
// exactly two periods or of four or more — "..." alone is an ellipsis.
func hasRepeatedPunctuation(s string) bool {
	prev := rune(-1)
	dots := 0
	for _, r := range s {
		if r == '.' {
			dots++
		} else {
			if dots == 2 || dots >= 4 {
				return true
			}
			dots = 0
		}
		if r == prev && strings.ContainsRune(repeatablePunctuation, r) {
			return true
		}
		prev = r
	}
	return dots == 2 || dots >= 4
}

// hasGimmickyCapitals applies Google's capitalisation examples to s, a word at a time. A
// word is a maximal run of CASED letters, so "RISC-V" is "RISC" and "V", "CNCF's" is "CNCF"
// and "s", and "CNCFカンファレンス" is "CNCF": a letter from a script without case can neither
// shout nor lengthen an acronym into a shouted word.
func hasGimmickyCapitals(s string) bool {
	// A token that carries a digit is a code, not a word — a coupon code ("SUMMER26"), a
	// version ("K8S", "IPV6") — and Google lets coupon codes keep their capitals, so it is
	// skipped whole before the cased-letter split could cut "SUMMER" out of it.
	capsWords, capsLetters, lettered := 0, 0, 0
	var words []string
	for _, tok := range strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if strings.IndexFunc(tok, unicode.IsDigit) >= 0 {
			// Still a word of the line when it has lower case ("v2"), so a line carrying it is
			// not entirely in capitals.
			if strings.IndexFunc(tok, unicode.IsLower) >= 0 {
				lettered++
			}
			continue
		}
		words = append(words, strings.FieldsFunc(tok, func(r rune) bool { return !unicode.IsUpper(r) && !unicode.IsLower(r) })...)
	}
	longCaps := false
	for _, w := range words {
		n := utf8.RuneCountInString(w)
		// A listed name is neither shouting on its own nor part of a shouted line.
		if allCapsAcronyms[w] {
			continue
		}
		lettered++
		if isAllUpper(w) {
			if n >= minAllCapsWordLetters {
				return true
			}
			capsWords++
			capsLetters += n
			if n >= minAllCapsLineWordLetters {
				longCaps = true
			}
		}
		if isAlternatingCase(w) {
			return true
		}
	}
	// A whole line in capitals needs a word longer than an acronym: "CNCF LFX OSPO SPDX" is
	// four acronyms, "JOIN US AT A BIG EVENT" is shouting.
	return lettered >= minAllCapsTextWords && capsWords == lettered && capsLetters >= minAllCapsTextLetters && longCaps
}

// isAllUpper reports a word with no lower-case letter. A single capital ("I", "A") counts,
// so it cannot let an all-capitals line through; on its own it is far below
// minAllCapsWordLetters and is never refused.
func isAllUpper(w string) bool {
	for _, r := range w {
		if unicode.IsLower(r) {
			return false
		}
	}
	return true
}

// isAlternatingCase reports "FlOwErS": three or more lower-to-upper changes inside one word,
// with case runs averaging under three letters. Camel-case names change case too —
// "KubeConCloudNativeCon", "OpenSearchCon", "iPhoneProMax" — but in runs of three letters or
// more, so they pass.
func isAlternatingCase(w string) bool {
	changes, prevLower := 0, false
	n := 0
	for _, r := range w {
		n++
		if unicode.IsUpper(r) && prevLower {
			changes++
		}
		prevLower = unicode.IsLower(r)
	}
	return changes >= 3 && n < 3*(changes+1)
}
