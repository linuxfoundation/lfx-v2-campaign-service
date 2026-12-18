// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"strings"
	"testing"
)

// TestDisplayCopyPolicyViolation is the contract self-serve mirrors (#833): every row is a
// field, a line of copy, and whether Google's documented editorial rules refuse it. The
// "pass" rows matter as much as the refusals — each is copy Google documents as allowed, or
// the shape this service's briefs carry, and a rule that refused one would cost an operator
// a campaign Google would have run.
func TestDisplayCopyPolicyViolation(t *testing.T) {
	const (
		h  = DisplayCopyHeadline
		lh = DisplayCopyLongHeadline
		d  = DisplayCopyDescription
		bn = DisplayCopyBusinessName
	)
	cases := []struct {
		name  string
		field DisplayCopyField
		text  string
		// want is a substring of the refusal, or "" for copy that must pass.
		want string
	}{
		// Ordinary copy passes on every field.
		{"plain headline", h, "Join us at KubeCon", ""},
		{"camel-case event names", lh, "KubeCon + CloudNativeCon Europe 2026, Amsterdam", ""},
		{"short acronyms", h, "CNCF KCD NYC", ""},
		{"acronym with suffix", d, "Meet the CNCF's maintainers at the OSPO summit.", ""},
		{"common abbreviation", d, "Register ASAP: seats are limited.", ""},
		{"listed long acronym", h, "CHAOSS Community Day", ""},
		{"hyphenated acronym", d, "Hear the latest on RISC-V and SPDX.", ""},
		{"three-letter abbreviation", d, "Held in the U.S.A. this year.", ""},
		{"ellipsis", d, "And there's more...", ""},
		{"star rating asterisk", d, "Stay at a 5* hotel next to the venue.", ""},
		{"conditions asterisk", d, "Free entry for maintainers*", ""},
		{"middle dot separator", lh, "Open Source Summit · Denver · June 2026", ""},
		{"typographic symbols", d, "Linux® and Kubernetes™ talks, 20°C in May.", ""},
		{"dash", d, "Three days -- talks, workshops and more.", ""},
		{"non-cased script", h, "オープンソースサミット日本", ""},
		{"C++ is a name", d, "Talks on Rust, Go and C++.", ""},
		{"listed LF project in capitals", h, "SPIFFE and SPIRE deep dive", ""},
		{"listed sponsor in capitals", d, "Sponsored by NVIDIA.", ""},
		{"zero-width joiner in Devanagari", d, "क्\u200dष", ""},

		// 1. Emoji and unsupported characters — every field, the business name included.
		{"emoji headline", h, "Join us 🚀", "emoji"},
		{"emoji description", d, "See you there ✅", "emoji"},
		{"emoji business name", bn, "Linux Foundation 🐧", "emoji"},
		{"emoji variation selector", d, "Love open source ❤️", "emoji"},
		{"arrow emoji", d, "Register now ↗️", "emoji"},
		{"heavy equals emoji", d, "Rust 🟰 opportunity", "emoji"},
		{"information emoji", d, "ℹ️ Details inside.", "emoji"},
		{"double exclamation emoji", d, "Last call ‼️", "emoji"},
		{"plain arrow", d, "Register now ↗", ""},
		{"copyleft sign", d, "Licensed 🄯 by the community.", ""},
		{"supplemental arrow", d, "Register 🡒 today.", ""},
		{"blood type emoji with selector", d, "Plan 🅰️ for maintainers.", "emoji"},
		{"text-presentation check mark", d, "✓ Hands-on labs included.", ""},
		{"text-presentation star", d, "Rated ★ by attendees.", ""},
		{"trademark with a stray selector", bn, "Kubernetes®\uFE0F", ""},
		{"acronym beside a caseless script", h, "CNCFカンファレンス", ""},
		{"sharp sign is not an emoji", bn, "C♯ workshop", ""},
		{"registered sign with selector", d, "Linux®️ training", ""},
		{"line of listed names", h, "AGNTCY CAMARA CHAOSS", ""},
		{"line of short acronyms", h, "CNCF LFX OSPO SPDX", ""},
		{"line with a listed five-letter acronym", h, "FINOS ONAP CNCF SPDX", ""},
		{"coupon code", d, "Use SUMMER26 at checkout.", ""},
		{"lower-case version token keeps a line mixed", lh, "JOIN THE BIG EVENT v2 NOW", ""},
		{"line with an unlisted five-letter word", h, "CNCF LFX OSPO EVENT", "capital"},
		{"half-width katakana", d, "ｵｰﾌﾟﾝｿｰｽ", "katakana"},

		// 2. Exclamation mark — a HEADLINE rule.
		{"exclamation headline", h, "Register now!", "exclamation"},
		{"exclamation long headline", lh, "Join the community in Amsterdam!", "exclamation"},
		{"full-width exclamation headline", h, "Register now！", "exclamation"},
		{"one exclamation in a description", d, "Seats are going fast!", ""},
		{"exclamation in a brand name", bn, "Yahoo!", ""},

		// 3. Bullets and asterisk-wrapped emphasis.
		{"bullet", d, "Talks • Workshops • Parties", "bullet"},
		{"triangle bullet", d, "► Register today", "bullet"},
		{"dingbat arrow bullet", d, "➤ Register today", "bullet"},
		{"star between digits is not emphasis", d, "Countdown 3*2*1 to launch.", ""},
		{"asterisk emphasis", d, "Get your *free* ticket", "asterisks"},

		// 4. The same mark repeated consecutively.
		{"double exclamation in a description", d, "Seats are going fast!!", "repeats"},
		{"double question mark", d, "Ready to contribute??", "repeats"},
		{"repeated symbol", d, "Save $$ with early pricing", "repeats"},
		{"two periods", d, "Seats are limited..", "repeats"},
		{"four periods", d, "Seats are limited....", "repeats"},

		// 5. Letters separated by periods.
		{"dotted word", d, "Come to F.L.O.W.E.R.S. this June", "periods"},

		// 6. Gimmicky capitalisation.
		{"all-caps long word", h, "REGISTER today", "capital"},
		{"all-caps example", d, "Buy FLOWERS here", "capital"},
		{"alternating case", d, "Buy FlOwErS here", "capital"},
		{"all-caps line of short words", lh, "JOIN US AT THE BIG EVENT", "capital"},
		{"all-caps line with a single letter", lh, "JOIN US AT A BIG EVENT", "capital"},
		{"all-caps brand name allowed", bn, "LINUX FOUNDATION", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DisplayCopyPolicyViolation(tc.field, tc.text)
			if tc.want == "" {
				if got != "" {
					t.Errorf("%s %q refused (%s); Google allows it", tc.field, tc.text, got)
				}
				return
			}
			if !strings.Contains(got, tc.want) {
				t.Errorf("%s %q = %q, want a refusal mentioning %q", tc.field, tc.text, got, tc.want)
			}
		})
	}
}

// The refusal is a PREFLIGHT one: validateDisplayCreative runs before the budget mutate, and
// names the field with the 1-based number Google's UI and the mapped policy refusal use, so an
// operator reads "headline 2" from either side.
func TestValidateDisplayCreative_RefusesEditorialPolicyCopy(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*DisplayCreative)
		want   string
	}{
		{"second headline", func(d *DisplayCreative) { d.Headlines = []string{"Join us at KubeCon", "Register now!"} }, `headline 2 "Register now!" uses an exclamation mark`},
		{"long headline", func(d *DisplayCreative) { d.LongHeadline = "KubeCon Europe 2026!" }, `long headline "KubeCon Europe 2026!"`},
		{"description", func(d *DisplayCreative) { d.Descriptions = []string{"Talks.", "Workshops 🚀"} }, `description 2 "Workshops 🚀" contains an emoji`},
		{"business name", func(d *DisplayCreative) { d.BusinessName = "Linux Foundation 🐧" }, `business name "Linux Foundation 🐧"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := fullDisplayCreative()
			tc.mutate(&c)
			_, err := validateDisplay(t, c)
			if err == nil {
				t.Fatal("want a preflight refusal: Google refuses this copy only after the campaign exists")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}
