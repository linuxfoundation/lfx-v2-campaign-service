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

// allCapsAcronyms are the six-letter-or-longer all-capitals words that are names, not
// shouting: LF projects and sponsors officially written in capitals. Google allows brand
// names in their own capitalisation, so a name missing from this list is a FALSE refusal —
// the cost this file exists to avoid. Add a name here (and a pass row in the table test, which
// self-serve mirrors) as soon as a brief needs it. Compared upper-case.
var allCapsAcronyms = map[string]bool{
	"AGNTCY": true,
	"CAMARA": true,
	"CHAOSS": true,
	"NVIDIA": true,
	"SPIFFE": true,
}

// minAllCapsTextLetters is how many letters an ENTIRELY upper-case line must carry before it
// is refused as written in capitals. Short all-acronym lines ("CNCF KCD NYC") stay under it.
const (
	minAllCapsTextLetters = 15
	minAllCapsTextWords   = 3
)

// asteriskWrapped matches a word or phrase wrapped in asterisks, "*flowers*". A lone asterisk
// — "5* hotel", "Free entry*" — does not match, and Google allows both.
var asteriskWrapped = regexp.MustCompile(`\*[^\s*](?:[^*]*[^\s*])?\*`)

// letterDots matches four or more single letters each followed by a period, "F.L.O.W.E.R.S".
// Three ("U.S.A.") and two ("e.g.") are ordinary abbreviations.
var letterDots = regexp.MustCompile(`(?:^|[^\p{L}.])(?:\p{L}\.){3,}\p{L}(?:\.|$|[^\p{L}])`)

// repeatablePunctuation is the punctuation and symbols refused when the same one appears
// twice in a row ("flowers!!", "??", "$$"). Absent on purpose: '-' ("--" is a dash), '+'
// ("C++", "Notepad++" are names), '/' (paths), ':' and '.' — the period is handled on its own
// because "..." is an ellipsis.
const repeatablePunctuation = "!?*@#$%&=~^|_<>,;！？"

// bulletRunes are bullet glyphs. Google refuses bullet points in ad text; the middle dot
// U+00B7 is left out because it is an ordinary separator ("Amsterdam · March 2026"). Dingbat
// arrows such as ➤ and ➢ are not listed: they sit in the emoji ranges and are refused there.
var bulletRunes = map[rune]bool{
	'•': true, '‣': true, '⁃': true, '∙': true,
	'▪': true, '▫': true, '●': true, '○': true, '◦': true,
	'►': true, '▸': true, '▹': true, '▶': true,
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
	if r, ok := firstUnsupportedRune(text); ok {
		if isEmojiRune(r) {
			return "contains an emoji, which Google refuses in ad text as an unsupported character"
		}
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

// firstUnsupportedRune returns the first emoji or single-byte katakana rune in s.
func firstUnsupportedRune(s string) (rune, bool) {
	for _, r := range s {
		if isEmojiRune(r) || (r >= 0xFF61 && r <= 0xFF9F) {
			return r, true
		}
	}
	return 0, false
}

// isEmojiRune reports whether r is an emoji or one of the code points that only ever appear
// inside one: the pictograph blocks, the dingbat and miscellaneous-symbol blocks emoji were
// drawn from, the regional indicators of a flag, the emoji variation selector and the keycap
// mark. The zero-width joiner is NOT listed: Devanagari, Malayalam and Persian text use it
// too, and an emoji sequence it joins is refused on its pictographs anyway. Ordinary typographic symbols — ©, ®,
// ™, °, €, the arrows block — are not in these ranges and pass.
func isEmojiRune(r rune) bool {
	switch {
	case r >= 0x1F000 && r <= 0x1FAFF: // pictographs, emoticons, transport, flags, supplemental
		return true
	case r >= 0x2600 && r <= 0x27BF: // miscellaneous symbols and dingbats
		return true
	case r >= 0x2B05 && r <= 0x2B07, r >= 0x2B1B && r <= 0x2B1C, r == 0x2B50, r == 0x2B55:
		return true
	case r >= 0x231A && r <= 0x231B, r >= 0x23E9 && r <= 0x23FA:
		return true
	case r == 0x3030, r == 0x303D, r == 0x3297, r == 0x3299:
		return true
	case r == 0xFE0F, r == 0x20E3:
		return true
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
// word is a maximal run of letters, so "RISC-V" is "RISC" and "V", and "CNCF's" is "CNCF"
// and "s".
func hasGimmickyCapitals(s string) bool {
	words := strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) })
	capsWords, capsLetters, lettered := 0, 0, 0
	for _, w := range words {
		n := utf8.RuneCountInString(w)
		if !hasCase(w) {
			continue
		}
		lettered++
		if isAllUpper(w) {
			if n >= minAllCapsWordLetters && !allCapsAcronyms[w] {
				return true
			}
			capsWords++
			capsLetters += n
		}
		if isAlternatingCase(w) {
			return true
		}
	}
	return lettered >= minAllCapsTextWords && capsWords == lettered && capsLetters >= minAllCapsTextLetters
}

// hasCase reports whether w has any cased letter. A word in a script without case cannot
// shout, and must not count towards an all-capitals line.
func hasCase(w string) bool {
	for _, r := range w {
		if unicode.IsUpper(r) || unicode.IsLower(r) {
			return true
		}
	}
	return false
}

// isAllUpper reports a word of two or more letters with no lower-case letter. One capital
// ("I", "A") is a word, not emphasis.
func isAllUpper(w string) bool {
	if utf8.RuneCountInString(w) < 2 {
		return false
	}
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
