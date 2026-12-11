// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package emailstage

import (
	"strings"
	"testing"
)

// TestSurveyNamesAndTemplatesAgree guards the pair every surface-aware caller trusts: the list a
// picker offers and the map a generator resolves against must name the same stages. A stage in one
// but not the other is either an unofferable template or an option that silently resolves to the
// default.
func TestSurveyNamesAndTemplatesAgree(t *testing.T) {
	if len(SurveyNames()) != len(SurveyTemplates) {
		t.Fatalf("SurveyNames() has %d entries, SurveyTemplates has %d", len(SurveyNames()), len(SurveyTemplates))
	}
	for _, name := range SurveyNames() {
		tpl, ok := SurveyTemplates[name]
		if !ok {
			t.Errorf("SurveyNames() offers %q with no template", name)
			continue
		}
		if tpl.StageName != name {
			t.Errorf("template %q carries StageName %q", name, tpl.StageName)
		}
		if strings.TrimSpace(tpl.ContentPrompt) == "" {
			t.Errorf("template %q has an empty ContentPrompt, so the model gets no brief", name)
		}
		if strings.TrimSpace(tpl.PrimaryCTA) == "" {
			t.Errorf("template %q has no PrimaryCTA; the service refuses an empty cta with a 503", name)
		}
	}
}

// TestSurveyAndEventStagesDoNotOverlap is the invariant the two separate maps exist for. If a name
// appeared in both, IsSurveyStage would route an event stage to the survey templates, and the pair
// CHECK's two arms would admit the same stage on both surfaces.
func TestSurveyAndEventStagesDoNotOverlap(t *testing.T) {
	for _, s := range SurveyNames() {
		if _, clash := Templates[s]; clash {
			t.Errorf("%q is both a survey stage and an event stage", s)
		}
	}
	for _, e := range Names() {
		if _, clash := SurveyTemplates[e]; clash {
			t.Errorf("%q is both an event stage and a survey stage", e)
		}
	}
}

// TestResolveSurveyFallsBackWithoutCrossingSurfaces pins the two halves of the routing rule: an
// unknown stage resolves to the survey default rather than to a zero Template, and an EVENT stage
// handed to ResolveSurvey does NOT resolve to its event template -- a caller that did that chose
// the wrong surface, and quietly serving event copy is the failure this split prevents.
func TestResolveSurveyFallsBackWithoutCrossingSurfaces(t *testing.T) {
	if got := ResolveSurvey(SurveyPromo).StageName; got != SurveyPromo {
		t.Errorf("ResolveSurvey(%q).StageName = %q", SurveyPromo, got)
	}
	if got := ResolveSurvey(ReportPromo).StageName; got != ReportPromo {
		t.Errorf("ResolveSurvey(%q).StageName = %q", ReportPromo, got)
	}
	if got := ResolveSurvey("  " + ReportPromo + "  ").StageName; got != ReportPromo {
		t.Errorf("ResolveSurvey trims surrounding space, got %q", got)
	}
	if got := ResolveSurvey("Nonsense").StageName; got != DefaultSurveyStage {
		t.Errorf("ResolveSurvey(unknown).StageName = %q, want the survey default %q", got, DefaultSurveyStage)
	}
	if got := ResolveSurvey(RegistrationPush).StageName; got != DefaultSurveyStage {
		t.Errorf("ResolveSurvey(%q) returned %q: an event stage must not resolve on the survey "+
			"surface, it must take the survey default", RegistrationPush, got)
	}
}

// TestIsSurveyStage pins the predicate generate-email-copy uses to pick a map when it is given a
// stage but never a delivery type.
func TestIsSurveyStage(t *testing.T) {
	for _, s := range SurveyNames() {
		if !IsSurveyStage(s) {
			t.Errorf("IsSurveyStage(%q) = false", s)
		}
	}
	for _, e := range append(Names(), "", "Nonsense") {
		if IsSurveyStage(e) {
			t.Errorf("IsSurveyStage(%q) = true", e)
		}
	}
}

// TestSurveyPromptsCarryTheirNonNegotiableRules pins the two rules the research team's own
// specification makes non-negotiable, and which a prompt edit could silently drop: the 100-word
// body cap and the anti-invention clause. Both templates build from one shared constant, so this
// fails if that constant stops reaching either.
func TestSurveyPromptsCarryTheirNonNegotiableRules(t *testing.T) {
	for _, name := range SurveyNames() {
		prompt := SurveyTemplates[name].ContentPrompt
		if !strings.Contains(prompt, "at most 100 words") {
			t.Errorf("%q: the 100-word body cap is missing from the prompt", name)
		}
		if !strings.Contains(prompt, "NEVER INVENT") {
			t.Errorf("%q: the anti-invention rule is missing from the prompt", name)
		}
	}
}

// TestHasDisclosure pins which stages close with the approved disclosure: the three that ask for a
// response, and not the report promo, which collects nothing. An event stage, an empty stage and an
// unknown one carry none either -- the function must not be a "survey surface" check in disguise.
func TestHasDisclosure(t *testing.T) {
	for _, stage := range []string{SurveyPromo, SurveyReminder, SurveyClosing, "  " + SurveyReminder + " "} {
		if !HasDisclosure(stage) {
			t.Errorf("HasDisclosure(%q) = false, want true", stage)
		}
	}
	for _, stage := range []string{ReportPromo, RegistrationPush, NewsletterIssue, "", "Nonsense"} {
		if HasDisclosure(stage) {
			t.Errorf("HasDisclosure(%q) = true, want false", stage)
		}
	}
}

// TestSurveyDisclosureCarriesTheApprovedWording guards the promises the block makes to a
// respondent. Each phrase below is one the research team's copy docs carry word for word and a
// paraphrase dropped or reworded in the first live generation: the no-personal-information
// sentence, the Privacy Policy link, the "shared with all survey participants" promise, and the
// address for questions. Editing the constant has to be a deliberate act that updates this test.
func TestSurveyDisclosureCarriesTheApprovedWording(t *testing.T) {
	for _, want := range []string{
		"<h3>PRIVACY</h3>",
		"You will not be asked for any personally identifiable information.",
		"Reviews are attributed to your role, company size, and industry.",
		`<a href="https://linuxfoundation.org/privacy">https://linuxfoundation.org/privacy</a>`,
		"<h3>VISIBILITY</h3>",
		"will be shared with all survey participants and will be published on the Linux Foundation website",
		"publicly available on the Linux Foundation’s Zenodo account",
		"<h3>QUESTIONS</h3>",
		"please email us at research@linuxfoundation.org",
	} {
		if !strings.Contains(SurveyDisclosureHTML, want) {
			t.Errorf("SurveyDisclosureHTML is missing %q", want)
		}
	}
	if strings.Contains(SurveyDisclosureHTML, "Privacy & Data Use") {
		t.Error("the model's invented heading must not be part of the approved block")
	}
}

// TestSurveyParticipationPromptsAskForTheApprovedDisclosureVerbatim: the three participation
// prompts embed the block itself, so the model is shown the exact text rather than told to
// describe one, and the NEVER INVENT rule is told it does not apply to it. The report promo
// carries no such block and must not be told to write one. The old instruction ("a short PRIVACY
// note ... in your own words") is what produced the paraphrase, so it must stay gone.
func TestSurveyParticipationPromptsAskForTheApprovedDisclosureVerbatim(t *testing.T) {
	for _, name := range SurveyNames() {
		prompt := SurveyTemplates[name].ContentPrompt
		if !HasDisclosure(name) {
			if strings.Contains(prompt, SurveyDisclosureHTML) || strings.Contains(prompt, "EXCEPTION TO THE RULE ABOVE") {
				t.Errorf("%q has no disclosure but its prompt carries one", name)
			}
			continue
		}
		if !strings.Contains(prompt, SurveyDisclosureHTML) {
			t.Errorf("%q: the prompt does not embed the approved disclosure block verbatim", name)
		}
		if !strings.Contains(prompt, "reproduced EXACTLY") || !strings.Contains(prompt, "Do not paraphrase") {
			t.Errorf("%q: the prompt does not forbid rewording the disclosure", name)
		}
		if !strings.Contains(prompt, "EXCEPTION TO THE RULE ABOVE") {
			t.Errorf("%q: nothing tells NEVER INVENT that the disclosure is standing text, so the rule may delete it", name)
		}
		if strings.Contains(prompt, "own words") {
			t.Errorf("%q: the prompt still asks for the disclosure in the model's own words", name)
		}
		// The exception only works if it comes after the rule it modifies.
		if strings.Index(prompt, "EXCEPTION TO THE RULE ABOVE") < strings.Index(prompt, "NEVER INVENT") {
			t.Errorf("%q: the exception precedes the rule it is an exception to", name)
		}
	}
}
