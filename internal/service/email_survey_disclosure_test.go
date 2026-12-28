// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service/emailstage"
)

// disclosureTestRich and disclosureTestButton build the sections the tests hand to
// ensureSurveyDisclosure.
func disclosureTestRich(html string) *briefs.EmailCopySection {
	return &briefs.EmailCopySection{Type: "rich_text", HTML: &html}
}

func disclosureTestButton() *briefs.EmailCopySection {
	return &briefs.EmailCopySection{Type: "button", Text: strPtr("Take the Survey"), URL: strPtr("https://survey.example.org/s")}
}

// disclosureTestParaphrase is the shape of the first live generation: the model's own wording under
// a heading of its own, with the Privacy Policy link and the "shared with all participants" promise
// gone.
const disclosureTestParaphrase = `<h3>Privacy &amp; Data Use</h3><p>We do not collect personally identifiable information. Responses are aggregated and anonymised. Questions? Write to research@linuxfoundation.org.</p>`

// disclosureTestHTML returns the HTML of section i, failing the test when it is not a rich_text
// section that has any.
func disclosureTestHTML(t *testing.T, copy *briefs.EmailCopy, i int) string {
	t.Helper()
	if i < 0 || i >= len(copy.Sections) {
		t.Fatalf("section %d does not exist; the copy has %d", i, len(copy.Sections))
	}
	s := copy.Sections[i]
	if s.Type != "rich_text" || s.HTML == nil {
		t.Fatalf("section %d is %q with no html, want rich_text", i, s.Type)
	}
	return *s.HTML
}

// TestEnsureSurveyDisclosure_ReplacesAParaphraseAndKeepsTheRestInOrder: the model's own privacy
// section is removed, the approved block ends the email, and every other section -- the body, the
// button, an incentive paragraph -- survives in the order the model gave it.
func TestEnsureSurveyDisclosure_ReplacesAParaphraseAndKeepsTheRestInOrder(t *testing.T) {
	copy := &briefs.EmailCopy{Subject: "s", Preheader: "p", Sections: []*briefs.EmailCopySection{
		disclosureTestRich(`<p>Do you run Kubernetes in production?</p>`),
		disclosureTestButton(),
		disclosureTestRich(`<p>Complete the survey for a chance to win a $100 gift card.</p>`),
		disclosureTestRich(disclosureTestParaphrase),
	}}

	removed := ensureSurveyDisclosure(copy)

	if removed != 1 {
		t.Errorf("removed = %d, want 1 (the paraphrase)", removed)
	}
	if len(copy.Sections) != 4 {
		t.Fatalf("sections = %d, want 4: body, button, incentive, disclosure", len(copy.Sections))
	}
	if got := disclosureTestHTML(t, copy, 0); !strings.Contains(got, "Do you run Kubernetes in production?") {
		t.Errorf("the body must stay first, got %s", got)
	}
	if copy.Sections[1].Type != "button" || copy.Sections[1].URL == nil || *copy.Sections[1].URL != "https://survey.example.org/s" {
		t.Errorf("the button must stay second and unchanged, got %+v", copy.Sections[1])
	}
	if got := disclosureTestHTML(t, copy, 2); !strings.Contains(got, "$100 gift card") {
		t.Errorf("the incentive must survive, got %s", got)
	}
	last := disclosureTestHTML(t, copy, 3)
	for _, want := range []string{
		"PRIVACY", "VISIBILITY", "QUESTIONS",
		"You will not be asked for any personally identifiable information.",
		"shared with all survey participants",
		"Zenodo",
		"research@linuxfoundation.org",
	} {
		if !strings.Contains(last, want) {
			t.Errorf("the closing section is missing %q: %s", want, last)
		}
	}
	for _, gone := range []string{"Privacy &amp; Data Use", "anonymised", "Questions? Write to"} {
		if strings.Contains(last, gone) {
			t.Errorf("the model's own wording %q must not survive: %s", gone, last)
		}
	}
}

// TestEnsureSurveyDisclosure_KeepsThePrivacyPolicyLink: the one anchor the block carries is the
// Privacy Policy address, and the body sanitizer keeps only http(s) links -- the styled block must
// still link it, with the https address intact. The typographic apostrophe must also survive
// styling, so the wording is the team's and not an escaped approximation of it.
func TestEnsureSurveyDisclosure_KeepsThePrivacyPolicyLink(t *testing.T) {
	copy := &briefs.EmailCopy{Sections: []*briefs.EmailCopySection{disclosureTestRich(`<p>Body</p>`)}}
	ensureSurveyDisclosure(copy)

	last := disclosureTestHTML(t, copy, len(copy.Sections)-1)
	if !strings.Contains(last, `href="https://linuxfoundation.org/privacy"`) {
		t.Errorf("the Privacy Policy link must survive styling: %s", last)
	}
	if !strings.Contains(last, "Linux Foundation’s Privacy Policy") {
		t.Errorf("the apostrophe in \"Linux Foundation’s\" must survive styling: %s", last)
	}
	if strings.Contains(last, "<script") || strings.Contains(last, "javascript:") {
		t.Errorf("the styled block must carry no script: %s", last)
	}
	// 8000 is MaxLength on the email-copy-section html attribute (see parseEmailCopyResponse).
	if n := utf8.RuneCountInString(last); n > 8000 {
		t.Errorf("the styled block is %d runes, over the 8000-rune per-section bound the API enforces", n)
	}
}

// TestEnsureSurveyDisclosure_AppendsWhenTheModelWroteNone: a model that left the block out, or that
// NEVER INVENT talked into dropping it, still produces an email that carries it.
func TestEnsureSurveyDisclosure_AppendsWhenTheModelWroteNone(t *testing.T) {
	copy := &briefs.EmailCopy{Sections: []*briefs.EmailCopySection{
		disclosureTestRich(`<p>Body</p>`),
		disclosureTestButton(),
	}}

	if removed := ensureSurveyDisclosure(copy); removed != 0 {
		t.Errorf("removed = %d, want 0: there was nothing to replace", removed)
	}
	if len(copy.Sections) != 3 {
		t.Fatalf("sections = %d, want 3", len(copy.Sections))
	}
	if got := disclosureTestHTML(t, copy, 2); !strings.Contains(got, "research@linuxfoundation.org") {
		t.Errorf("the block must be appended last: %s", got)
	}
}

// TestEnsureSurveyDisclosure_MovesAnEarlyOrDuplicatedBlockToTheEnd: a model that put its disclosure
// before the button, or wrote it twice (once paraphrased, once copied), ends with exactly one
// approved block, last.
func TestEnsureSurveyDisclosure_MovesAnEarlyOrDuplicatedBlockToTheEnd(t *testing.T) {
	copy := &briefs.EmailCopy{Sections: []*briefs.EmailCopySection{
		disclosureTestRich(disclosureTestParaphrase),
		disclosureTestRich(`<p>Body</p>`),
		disclosureTestRich(emailstage.SurveyDisclosureHTML),
		disclosureTestButton(),
	}}

	removed := ensureSurveyDisclosure(copy)

	if removed != 2 {
		t.Errorf("removed = %d, want 2 (the paraphrase and the copied block)", removed)
	}
	if len(copy.Sections) != 3 {
		t.Fatalf("sections = %d, want body, button, disclosure", len(copy.Sections))
	}
	if copy.Sections[1].Type != "button" {
		t.Errorf("section 1 = %q, want the button", copy.Sections[1].Type)
	}
	count := 0
	for _, s := range copy.Sections {
		if isSurveyDisclosureSection(s) {
			count++
		}
	}
	if count != 1 {
		t.Errorf("%d disclosure sections remain, want exactly one", count)
	}
	if !isSurveyDisclosureSection(copy.Sections[len(copy.Sections)-1]) {
		t.Error("the one disclosure section must be last")
	}
}

// TestEnsureSurveyDisclosure_IsIdempotent: running it on its own output changes nothing, so a copy
// that passes through more than one path (the wizard's variants, a regeneration) is not altered
// twice.
func TestEnsureSurveyDisclosure_IsIdempotent(t *testing.T) {
	copy := &briefs.EmailCopy{Sections: []*briefs.EmailCopySection{
		disclosureTestRich(`<p>Body</p>`),
		disclosureTestButton(),
		disclosureTestRich(disclosureTestParaphrase),
	}}
	ensureSurveyDisclosure(copy)
	first, err := json.Marshal(copy)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	if removed := ensureSurveyDisclosure(copy); removed != 1 {
		t.Errorf("second run removed %d, want 1 (it replaces the block it wrote)", removed)
	}
	second, err := json.Marshal(copy)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(first) != string(second) {
		t.Errorf("a second run changed the copy:\nfirst:  %s\nsecond: %s", first, second)
	}
}

// TestEnsureSurveyDisclosure_NilAndEmpty: a nil copy is a no-op and an empty one gets the block, so
// the caller needs no guard of its own.
func TestEnsureSurveyDisclosure_NilAndEmpty(t *testing.T) {
	if removed := ensureSurveyDisclosure(nil); removed != 0 {
		t.Errorf("nil copy: removed = %d, want 0", removed)
	}
	empty := &briefs.EmailCopy{}
	if removed := ensureSurveyDisclosure(empty); removed != 0 || len(empty.Sections) != 1 {
		t.Errorf("empty copy: removed = %d, sections = %d, want 0 and 1", removed, len(empty.Sections))
	}
}

// leadingBlockCollapsed is leadingBlockText with whitespace collapsed, so a test can assert the
// words that were read without depending on the spaces written at tag boundaries.
func leadingBlockCollapsed(markup string) (string, bool) {
	text, ok := leadingBlockText(markup)
	return strings.Join(strings.Fields(text), " "), ok
}

// TestLeadingBlockText pins how a section's first block is bounded: a heading or paragraph ends at
// its close or where the next block starts, and a leading div is read through nested blocks to its
// matching </div> (#759).
func TestLeadingBlockText(t *testing.T) {
	cases := []struct {
		name   string
		markup string
		want   string
		ok     bool
	}{
		{"closed heading", `<h3>Privacy</h3><p>We keep your answers safe.</p>`, "Privacy", true},
		{"closed paragraph", `<p>Questions?</p><p>Write to us.</p>`, "Questions?", true},
		{"closed div of bare text", `<div>Privacy</div><p>Body</p>`, "Privacy", true},
		{"inline markup inside a heading", `<h3><strong>Privacy</strong>:</h3>`, "Privacy :", true},
		{"inline markup inside a paragraph", `<p><strong>Privacy</strong>:</p>`, "Privacy :", true},

		// Issue #759: a leading div is read through nested blocks, not ended where the next block starts.
		{"div with bare text then a nested paragraph", `<div>Questions<p>about Kubernetes adoption?</p></div>`, "Questions about Kubernetes adoption?", true},
		{"div whose first child is a heading", `<div><h3>Privacy</h3></div>`, "Privacy", true},
		{"div whose first child is a paragraph heading", `<div><p>Privacy:</p></div>`, "Privacy:", true},
		{"div wrapping two paragraphs", `<div><p>Questions</p><p>about how your team runs Kubernetes.</p></div>`, "Questions about how your team runs Kubernetes.", true},
		{"div wrapping survey copy that opens with Questions", `<div>Questions<p>about Kubernetes adoption? Share your experience.</p></div>`, "Questions about Kubernetes adoption? Share your experience.", true},

		// Nested divs: depth tracking waits for the matching close of the leading div.
		{"nested divs", `<div><div>Privacy</div></div>`, "Privacy", true},
		{"nested divs with a heading", `<div><div><h3>Visibility</h3></div></div>`, "Visibility", true},
		{"sibling after a nested div stays inside the leading div", `<div><div>Privacy</div><p>and data use</p></div>`, "Privacy and data use", true},
		{"content after the leading div is not read", `<div><h3>Privacy</h3></div><p>Questions about Kubernetes adoption?</p>`, "Privacy", true},
		{"three-deep nested divs", `<div><div><div>Questions</div></div></div>`, "Questions", true},

		// Unclosed p and h1-h6 still end where the next block begins.
		{"unclosed paragraph before another paragraph", `<p><strong>Privacy</strong><p>We keep your answers safe.</p>`, "Privacy", true},
		{"unclosed paragraph before a heading", `<p>Privacy<h3>Visibility</h3>`, "Privacy", true},
		{"unclosed paragraph before a div", `<p>Questions<div>about Kubernetes</div>`, "Questions", true},
		{"unclosed h1", `<h1>Privacy<p>We keep your answers safe.</p>`, "Privacy", true},
		{"unclosed h2", `<h2>Visibility<p>We will publish what we learn.</p>`, "Visibility", true},
		{"unclosed h3", `<h3>Questions<p>Write to us any time.</p>`, "Questions", true},
		{"unclosed h4", `<h4>VISIBILITY.<p>Body</p>`, "VISIBILITY.", true},
		{"unclosed h5", `<h5>Privacy<h6>Visibility</h6>`, "Privacy", true},
		{"unclosed h6", `<h6>Questions<p>Body</p>`, "Questions", true},
		{"unclosed heading does not swallow the following paragraph", `<h3>Privacy &amp; Data Use<p>Results are anonymised.</p>`, "Privacy & Data Use", true},

		// Unclosed leading div: no matching close, so the rest of the markup is the div's text.
		{"unclosed leading div", `<div>Privacy`, "Privacy", true},
		{"unclosed leading div with a nested paragraph", `<div>Questions<p>about Kubernetes adoption?</p>`, "Questions about Kubernetes adoption?", true},
		{"unclosed outer div still reads nested closed content", `<div><div>Privacy</div>`, "Privacy", true},

		// A self-closing leading div has no content of its own.
		{"self-closing leading div", `<div/>`, "", true},
		{"self-closing leading div before a heading", `<div/><h3>Privacy</h3>`, "", true},

		// Attributes, case and surrounding whitespace do not change the bound.
		{"div with attributes", `<div class="note">Questions<p>about Kubernetes adoption?</p></div>`, "Questions about Kubernetes adoption?", true},
		{"upper-case tags", `<DIV><H3>Privacy</H3></DIV>`, "Privacy", true},
		{"leading whitespace before the block", "  \n<div><h3>Privacy</h3></div>", "Privacy", true},

		// Not a leading block: ok is false.
		{"empty markup", ``, "", false},
		{"whitespace only", "  \n\t", "", false},
		{"leading text", `Privacy<p>We keep your answers safe.</p>`, "", false},
		{"inline element first", `<strong>Privacy</strong><p>Body</p>`, "", false},
		{"list first", `<ul><li>Privacy</li></ul>`, "", false},
	}
	for _, c := range cases {
		got, ok := leadingBlockCollapsed(c.markup)
		if ok != c.ok || got != c.want {
			t.Errorf("%s: leadingBlockText(%q) = %q, %v; want %q, %v", c.name, c.markup, got, ok, c.want, c.ok)
		}
	}
}

// TestIsSurveyDisclosureSection pins what counts as the model's own disclosure: a rich_text section
// carrying either phrase only a disclosure has. A button, a section with no html, a nil section and
// an ordinary body paragraph that merely mentions privacy are not.
func TestIsSurveyDisclosureSection(t *testing.T) {
	cases := []struct {
		name string
		s    *briefs.EmailCopySection
		want bool
	}{
		{"no-PII sentence", disclosureTestRich(`<p>No personally identifiable information is collected.</p>`), true},
		{"upper-case marker", disclosureTestRich(`<p>PERSONALLY IDENTIFIABLE data stays private.</p>`), true},
		{"research address", disclosureTestRich(`<p>Write to research@linuxfoundation.org</p>`), true},
		{"the approved block itself", disclosureTestRich(emailstage.SurveyDisclosureHTML), true},
		{"ordinary body", disclosureTestRich(`<p>Tell us how your team runs Kubernetes.</p>`), false},
		{"a body that mentions privacy", disclosureTestRich(`<p>Your privacy matters to us.</p>`), false},
		// A model that splits the block into its three parts: every part is recognised, not only the
		// two that carry the original markers.
		{"split VISIBILITY section", disclosureTestRich(`<h3>VISIBILITY</h3><p>A report will be shared with all survey participants.</p>`), true},
		{"VISIBILITY paraphrased under its heading", disclosureTestRich(`<h3>Visibility</h3><p>We will publish what we learn.</p>`), true},
		{"Zenodo dataset sentence alone", disclosureTestRich(`<p>The dataset will be on our Zenodo account.</p>`), true},
		{"split QUESTIONS section", disclosureTestRich(`<h3>QUESTIONS</h3><p>Write to us any time.</p>`), true},
		{"the invented heading", disclosureTestRich(`<h3>Privacy &amp; Data Use</h3><p>Results are anonymised.</p>`), true},
		// Inline markup and entities no longer hide a marker: it is read as the reader sees it.
		{"marker split by inline markup", disclosureTestRich(`<p>No personally <b>identifiable</b> data.</p>`), true},
		{"address written as entities", disclosureTestRich(`<p>Email research&#64;linuxfoundation.org</p>`), true},
		{"a heading word that only begins another word", disclosureTestRich(`<p>Questionsheet results are in.</p>`), false},
		{"questions mid-sentence", disclosureTestRich(`<p>Five quick questions about your stack.</p>`), false},
		// Survey copy that merely OPENS with a heading word is not the disclosure: only a whole heading is.
		{"prose opening with Questions", disclosureTestRich(`<p>Questions about Kubernetes adoption? Share your experience.</p>`), false},
		{"prose opening with Questions, no punctuation", disclosureTestRich(`<p>Questions cover deployment, security, and cost.</p>`), false},
		{"a heading that opens with Visibility", disclosureTestRich(`<h3>Visibility into open source adoption</h3><p>Tell us what you see.</p>`), false},
		{"prose opening with Privacy", disclosureTestRich(`<p>Privacy and security teams: this survey is for you.</p>`), false},
		{"a bold-paragraph heading", disclosureTestRich(`<p><strong>Privacy:</strong></p><p>We keep your answers safe.</p>`), true},
		// The heading's punctuation and inline markup do not hide it.
		{"a colon outside the bold", disclosureTestRich(`<p><strong>Privacy</strong>:</p><p>We keep your answers safe.</p>`), true},
		{"a question-mark heading", disclosureTestRich(`<h3>Questions?</h3><p>Write to us any time.</p>`), true},
		{"a heading with a full stop", disclosureTestRich(`<h4>VISIBILITY.</h4><p>We will publish what we learn.</p>`), true},
		// The leading block is bounded as a browser bounds it.
		{"an unclosed heading paragraph", disclosureTestRich(`<p><strong>Privacy</strong><p>We keep your answers safe.</p>`), true},
		{"a wrapper whose first child is only a heading word", disclosureTestRich(`<div><p>Questions</p><p>about how your team runs Kubernetes.</p></div>`), false},
		// A leading div is read through nested blocks to its matching close (#759).
		{"div-wrapped survey copy that opens with Questions", disclosureTestRich(`<div>Questions<p>about Kubernetes adoption?</p></div>`), false},
		{"a heading nested in a leading div", disclosureTestRich(`<div><h3>Privacy</h3></div>`), true},
		{"a paragraph heading nested in a leading div", disclosureTestRich(`<div><p>Privacy:</p></div>`), true},
		{"leading text before any block", disclosureTestRich(`Privacy<p>We keep your answers safe.</p>`), false},
		{"button", disclosureTestButton(), false},
		{"rich_text without html", &briefs.EmailCopySection{Type: "rich_text"}, false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := isSurveyDisclosureSection(c.s); got != c.want {
			t.Errorf("%s: isSurveyDisclosureSection = %v, want %v", c.name, got, c.want)
		}
	}
}

// disclosureModelServer answers every chat request with the given copy JSON and records the last
// request body, so a test can check what the model was shown as well as what came back.
func disclosureModelServer(t *testing.T, copyJSON string) (*httptest.Server, func() string) {
	t.Helper()
	var mu sync.Mutex
	var seen string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = string(raw)
		mu.Unlock()
		encoded, _ := json.Marshal(copyJSON)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":` + string(encoded) + `},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() string {
		mu.Lock()
		defer mu.Unlock()
		return seen
	}
}

// generateSurveyCopy drives GenerateEmailCopy for a survey brief at the given stage against a model
// that answers with copyJSON, returning the result and the request the model received.
func generateSurveyCopy(t *testing.T, stage, copyJSON string) (*briefs.EmailCopy, string) {
	t.Helper()
	repo := newFakeBriefRepo()
	repo.briefs[briefKey("proj-123", "brief-sv")] = &model.CampaignBrief{
		ID:           "brief-sv",
		ProjectID:    "proj-123",
		DeliveryType: model.DeliverySurvey,
		Stage:        stage,
		URL:          "https://survey.example.org/s",
		EventDetails: json.RawMessage(`{"eventName":"CNCF Annual Survey 2026","sourceText":"The survey asks how teams run Kubernetes in production."}`),
	}
	srv, request := disclosureModelServer(t, copyJSON)
	svc := newTestBriefService(repo)
	svc.SetLLMClient(newTestLLMClient(t, srv))
	result, err := svc.GenerateEmailCopy(context.Background(), &briefs.GenerateEmailCopyPayload{
		ProjectID: "proj-123", BriefID: "brief-sv", BearerToken: strPtr("token"), Stage: &stage,
	})
	if err != nil {
		t.Fatalf("GenerateEmailCopy(%q): %v", stage, err)
	}
	return result, request()
}

// disclosureModelCopy is the JSON a model returns when it paraphrases the disclosure -- the failure
// seen in the first live generation of the Open Data survey email.
const disclosureModelCopy = `{"subject":"Do you run Kubernetes in production?","preheader":"Share how your team does","sections":[` +
	`{"type":"rich_text","html":"<p>Do you run Kubernetes in production? LF Research is fielding a survey.</p>"},` +
	`{"type":"button","text":"Take the Survey","url":"https://survey.example.org/s"},` +
	`{"type":"rich_text","html":"<h3>Privacy &amp; Data Use</h3><p>We do not collect personally identifiable information. Results are anonymised.</p>"}]}`

// TestGenerateEmailCopy_SurveyStagesEndWithTheApprovedDisclosure drives the endpoint for each of the
// three participation stages: whatever the model wrote for the privacy section, the email that comes
// back ends with the research team's block, and nothing of the model's wording remains.
func TestGenerateEmailCopy_SurveyStagesEndWithTheApprovedDisclosure(t *testing.T) {
	for _, stage := range []string{emailstage.SurveyPromo, emailstage.SurveyReminder, emailstage.SurveyClosing} {
		t.Run(stage, func(t *testing.T) {
			copy, request := generateSurveyCopy(t, stage, disclosureModelCopy)

			if len(copy.Sections) != 3 {
				t.Fatalf("sections = %d, want body, button, disclosure", len(copy.Sections))
			}
			last := disclosureTestHTML(t, copy, 2)
			for _, want := range []string{"PRIVACY", "VISIBILITY", "QUESTIONS", "shared with all survey participants", `href="https://linuxfoundation.org/privacy"`, "research@linuxfoundation.org"} {
				if !strings.Contains(last, want) {
					t.Errorf("the closing section is missing %q: %s", want, last)
				}
			}
			if strings.Contains(last, "Privacy &amp; Data Use") || strings.Contains(last, "anonymised") {
				t.Errorf("the model's paraphrase must be replaced: %s", last)
			}
			if copy.Sections[1].Type != "button" {
				t.Errorf("section 1 = %q, want the button the model wrote", copy.Sections[1].Type)
			}
			// The request carried the approved block, so the model had the text to reproduce.
			if !strings.Contains(request, "You will not be asked for any personally identifiable information.") {
				t.Errorf("the prompt must show the model the approved wording; request was %s", request)
			}
		})
	}
}

// TestGenerateEmailCopy_SurveyDisclosureIsAddedWhenTheModelOmitsIt: a model that obeyed NEVER INVENT
// to the letter and dropped the block still yields an email that carries it.
func TestGenerateEmailCopy_SurveyDisclosureIsAddedWhenTheModelOmitsIt(t *testing.T) {
	const omitted = `{"subject":"Take the survey","preheader":"Five minutes","sections":[` +
		`{"type":"rich_text","html":"<p>Do you run Kubernetes in production?</p>"},` +
		`{"type":"button","text":"Take the Survey","url":"https://survey.example.org/s"}]}`

	copy, _ := generateSurveyCopy(t, emailstage.SurveyPromo, omitted)

	if len(copy.Sections) != 3 {
		t.Fatalf("sections = %d, want body, button, disclosure", len(copy.Sections))
	}
	if got := disclosureTestHTML(t, copy, 2); !strings.Contains(got, "research@linuxfoundation.org") {
		t.Errorf("the approved disclosure must be added: %s", got)
	}
}

// TestGenerateEmailCopy_ReportPromoCarriesNoDisclosure: the report promo collects nothing, so it
// gets no block -- neither in its prompt nor appended to what the model returned.
func TestGenerateEmailCopy_ReportPromoCarriesNoDisclosure(t *testing.T) {
	const report = `{"subject":"The report is out","preheader":"Read it now","sections":[` +
		`{"type":"rich_text","html":"<p>The CNCF Annual Survey report is out.</p>"},` +
		`{"type":"button","text":"Read the Report","url":"https://survey.example.org/s"}]}`

	copy, request := generateSurveyCopy(t, emailstage.ReportPromo, report)

	if len(copy.Sections) != 2 {
		t.Fatalf("sections = %d, want the 2 the model wrote", len(copy.Sections))
	}
	for i, s := range copy.Sections {
		if isSurveyDisclosureSection(s) {
			t.Errorf("section %d is a disclosure on a report promo", i)
		}
	}
	if strings.Contains(request, "You will not be asked for any personally identifiable information.") {
		t.Error("the report promo prompt must not carry the disclosure block")
	}
}

// wizardDisclosureModelJSON is a wizard variant in which the model paraphrased the disclosure under
// a heading of its own, the way the first live generation did.
const wizardDisclosureModelJSON = `{"subject":"Do you run Kubernetes in production?","preview_text":"Share how your team does",` +
	`"sections":[{"type":"rich_text","html":"<p>Do you run Kubernetes in production?</p>"},` +
	`{"type":"button","text":"Take the Survey","url":"https://survey.example.org/s"},` +
	`{"type":"rich_text","html":"<h3>Privacy &amp; Data Use</h3><p>We do not collect personally identifiable information. Results are anonymised.</p>"}]}`

// wizardDisclosureContent parses wizardDisclosureModelJSON the way the wizard does.
func wizardDisclosureContent(t *testing.T) *wizardGeneratedContent {
	t.Helper()
	content, err := parseWizardContentResponse(wizardDisclosureModelJSON)
	if err != nil {
		t.Fatalf("parseWizardContentResponse: %v", err)
	}
	return content
}

// wizardSectionHTML returns the html of the raw block at i.
func wizardSectionHTML(t *testing.T, sections []any, i int) string {
	t.Helper()
	if i < 0 || i >= len(sections) {
		t.Fatalf("block %d does not exist; there are %d", i, len(sections))
	}
	obj, ok := sections[i].(map[string]any)
	if !ok {
		t.Fatalf("block %d is %T, want an object", i, sections[i])
	}
	markup, ok := obj["html"].(string)
	if !ok {
		t.Fatalf("block %d has no html: %v", i, obj)
	}
	return markup
}

// TestEnsureWizardSurveyDisclosure_RewritesBothRepresentations: the wizard carries each variant as
// raw blocks (what the operator sees and what is persisted) and as typed blocks (what the body is
// rendered from). The model's paraphrase leaves both, the approved block ends both, and the button
// stays where it was.
func TestEnsureWizardSurveyDisclosure_RewritesBothRepresentations(t *testing.T) {
	content := wizardDisclosureContent(t)

	removed := ensureWizardSurveyDisclosure(content)

	if removed != 1 {
		t.Errorf("removed = %d, want 1", removed)
	}
	if len(content.RawSections) != 3 || len(content.Sections) != 3 {
		t.Fatalf("raw = %d, typed = %d blocks, want 3 of each", len(content.RawSections), len(content.Sections))
	}
	if content.Sections[1].Type != "button" {
		t.Errorf("typed block 1 = %q, want the button", content.Sections[1].Type)
	}
	rawLast := wizardSectionHTML(t, content.RawSections, 2)
	typedLast := content.Sections[2].HTML
	if rawLast != typedLast {
		t.Errorf("the raw and typed closing blocks disagree:\nraw:   %s\ntyped: %s", rawLast, typedLast)
	}
	for _, want := range []string{"PRIVACY", "VISIBILITY", "QUESTIONS", "shared with all survey participants", `href="https://linuxfoundation.org/privacy"`, "research@linuxfoundation.org"} {
		if !strings.Contains(rawLast, want) {
			t.Errorf("the closing block is missing %q: %s", want, rawLast)
		}
	}
	for _, gone := range []string{"Privacy &amp; Data Use", "anonymised"} {
		if strings.Contains(rawLast, gone) {
			t.Errorf("the model's wording %q must not survive: %s", gone, rawLast)
		}
	}
}

// TestEnsureWizardSurveyDisclosure_AppendsIsIdempotentAndNilSafe covers the edges: a variant with
// no disclosure gets one, a second run leaves the first's output unchanged, and nil is a no-op.
func TestEnsureWizardSurveyDisclosure_AppendsIsIdempotentAndNilSafe(t *testing.T) {
	if removed := ensureWizardSurveyDisclosure(nil); removed != 0 {
		t.Errorf("nil content: removed = %d, want 0", removed)
	}

	content, err := parseWizardContentResponse(`{"subject":"s","preview_text":"p","sections":[` +
		`{"type":"rich_text","html":"<p>Body</p>"},{"type":"button","text":"Take the Survey","url":"https://survey.example.org/s"}]}`)
	if err != nil {
		t.Fatalf("parseWizardContentResponse: %v", err)
	}
	if removed := ensureWizardSurveyDisclosure(content); removed != 0 {
		t.Errorf("removed = %d, want 0: there was nothing to replace", removed)
	}
	if len(content.RawSections) != 3 || len(content.Sections) != 3 {
		t.Fatalf("raw = %d, typed = %d blocks, want 3 of each", len(content.RawSections), len(content.Sections))
	}
	first, err := json.Marshal(content.RawSections)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	if removed := ensureWizardSurveyDisclosure(content); removed != 1 {
		t.Errorf("second run removed %d, want 1 (the block it wrote)", removed)
	}
	second, err := json.Marshal(content.RawSections)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(first) != string(second) {
		t.Errorf("a second run changed the blocks:\nfirst:  %s\nsecond: %s", first, second)
	}
}

// TestWizard_SurveyVariantsEndWithTheApprovedDisclosure drives the wizard's generate step for a
// survey brief: BOTH variants (the reference one and the stage one) come back ending with the
// research team's block, in the editable blocks and in the rendered body, with no trace of the
// model's paraphrase. A report promo's variants carry no block.
func TestWizard_SurveyVariantsEndWithTheApprovedDisclosure(t *testing.T) {
	for _, tc := range []struct {
		stage     string
		wantBlock bool
	}{
		{emailstage.SurveyPromo, true},
		{emailstage.SurveyReminder, true},
		{emailstage.SurveyClosing, true},
		{emailstage.ReportPromo, false},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			h := newWizardHarness(t, nil)
			h.briefs.briefs[briefKey(wizardTestProject, wizardTestBrief)] = &model.CampaignBrief{
				ID: wizardTestBrief, ProjectID: wizardTestProject,
				DeliveryType: model.DeliverySurvey, Stage: tc.stage,
				URL:          "https://survey.example.org/s",
				EventDetails: json.RawMessage(`{"eventName":"CNCF Annual Survey 2026","sourceText":"The survey asks how teams run Kubernetes in production."}`),
			}
			srv, _ := disclosureModelServer(t, wizardDisclosureModelJSON)
			h.svc.SetLLMClient(newTestLLMClient(t, srv))

			started := h.start(t)
			if _, err := h.svc.PlanEmailWizard(context.Background(), &briefs.PlanEmailWizardPayload{
				ProjectID: wizardTestProject, BriefID: wizardTestBrief, SessionID: started.SessionID,
			}); err != nil {
				t.Fatalf("PlanEmailWizard: %v", err)
			}
			out, err := h.svc.GenerateWizardContent(context.Background(), &briefs.GenerateWizardContentPayload{
				ProjectID: wizardTestProject, BriefID: wizardTestBrief, SessionID: started.SessionID,
			})
			if err != nil {
				t.Fatalf("GenerateWizardContent: %v", err)
			}

			for name, v := range map[string]struct {
				sections []any
				body     string
			}{
				"reference variant": {out.Sections, out.BodyHTML},
				"stage variant":     {out.VariantASections, out.VariantABodyHTML},
			} {
				if len(v.sections) == 0 {
					t.Fatalf("%s: no blocks came back", name)
				}
				last := wizardSectionHTML(t, v.sections, len(v.sections)-1)
				if tc.wantBlock {
					if !strings.Contains(last, "research@linuxfoundation.org") || !strings.Contains(last, "shared with all survey participants") {
						t.Errorf("%s: the last block must be the approved disclosure: %s", name, last)
					}
					if !strings.Contains(v.body, `href="https://linuxfoundation.org/privacy"`) {
						t.Errorf("%s: the rendered body must carry the Privacy Policy link: %s", name, v.body)
					}
					if strings.Contains(v.body, "anonymised") || strings.Contains(last, "Privacy &amp; Data Use") {
						t.Errorf("%s: the model's paraphrase must be gone", name)
					}
				} else if strings.Contains(v.body, "research@linuxfoundation.org") {
					t.Errorf("%s: a report promo must not carry the disclosure block", name)
				}
			}
		})
	}
}

// TestGenerateEmailCopy_SurveyWhoseOnlyBodyWasADisclosureIsRefused: the approved block is appended
// after the model's answer, so it must not satisfy the check that the email has a message of its own.
// A model that put the whole message in one section that mentions personally identifiable
// information, or the research address, has that section removed as a disclosure; what is left is a
// button and the approved block, which is a privacy notice and no email, so the endpoint refuses it
// exactly as it refuses any other response without a body.
func TestGenerateEmailCopy_SurveyWhoseOnlyBodyWasADisclosureIsRefused(t *testing.T) {
	const onlyDisclosure = `{"subject":"Take the survey","preheader":"Five minutes","sections":[` +
		`{"type":"rich_text","html":"<p>Take our survey. We never ask for personally identifiable information.</p>"},` +
		`{"type":"button","text":"Take the Survey","url":"https://survey.example.org/s"}]}`
	stage := emailstage.SurveyPromo
	repo := newFakeBriefRepo()
	repo.briefs[briefKey("proj-123", "brief-sv")] = &model.CampaignBrief{
		ID:           "brief-sv",
		ProjectID:    "proj-123",
		DeliveryType: model.DeliverySurvey,
		Stage:        stage,
		URL:          "https://survey.example.org/s",
		EventDetails: json.RawMessage(`{"eventName":"CNCF Annual Survey 2026","sourceText":"The survey asks how teams run Kubernetes in production."}`),
	}
	srv, _ := disclosureModelServer(t, onlyDisclosure)
	svc := newTestBriefService(repo)
	svc.SetLLMClient(newTestLLMClient(t, srv))

	got, err := svc.GenerateEmailCopy(context.Background(), &briefs.GenerateEmailCopyPayload{
		ProjectID: "proj-123", BriefID: "brief-sv", BearerToken: strPtr("token"), Stage: &stage,
	})

	var unavailable *briefs.ConnServiceUnavailableError
	if !errors.As(err, &unavailable) {
		t.Fatalf("err = %v (copy %+v), want *briefs.ConnServiceUnavailableError for a response with no body of its own", err, got)
	}
}

// TestWizard_SurveyVariantWhoseOnlyBlockWasADisclosureIsRefused is the wizard's side of the test
// above: every rich_text block the model wrote read as a disclosure, so after the approved block is
// appended the variant has no message of its own, and the generate step fails rather than returning it.
func TestWizard_SurveyVariantWhoseOnlyBlockWasADisclosureIsRefused(t *testing.T) {
	const onlyDisclosure = `{"subject":"Take the survey","preview_text":"Five minutes",` +
		`"sections":[{"type":"rich_text","html":"<p>Take our survey. We never ask for personally identifiable information.</p>"},` +
		`{"type":"button","text":"Take the Survey","url":"https://survey.example.org/s"}]}`
	h := newWizardHarness(t, nil)
	h.briefs.briefs[briefKey(wizardTestProject, wizardTestBrief)] = &model.CampaignBrief{
		ID: wizardTestBrief, ProjectID: wizardTestProject,
		DeliveryType: model.DeliverySurvey, Stage: emailstage.SurveyPromo,
		URL:          "https://survey.example.org/s",
		EventDetails: json.RawMessage(`{"eventName":"CNCF Annual Survey 2026","sourceText":"The survey asks how teams run Kubernetes in production."}`),
	}
	srv, _ := disclosureModelServer(t, onlyDisclosure)
	h.svc.SetLLMClient(newTestLLMClient(t, srv))

	started := h.start(t)
	if _, err := h.svc.PlanEmailWizard(context.Background(), &briefs.PlanEmailWizardPayload{
		ProjectID: wizardTestProject, BriefID: wizardTestBrief, SessionID: started.SessionID,
	}); err != nil {
		t.Fatalf("PlanEmailWizard: %v", err)
	}
	out, err := h.svc.GenerateWizardContent(context.Background(), &briefs.GenerateWizardContentPayload{
		ProjectID: wizardTestProject, BriefID: wizardTestBrief, SessionID: started.SessionID,
	})

	var unavailable *briefs.ConnServiceUnavailableError
	if !errors.As(err, &unavailable) {
		t.Fatalf("err = %v (out %+v), want *briefs.ConnServiceUnavailableError for a variant with no body of its own", err, out)
	}
}

// A model that writes the disclosure as three separate sections leaves none of them behind: the
// email ends with exactly one approved block, and no part of the model's own wording remains.
func TestEnsureSurveyDisclosure_RemovesABlockSplitIntoItsThreeParts(t *testing.T) {
	copy := &briefs.EmailCopy{Sections: []*briefs.EmailCopySection{
		disclosureTestRich(`<p>Do you run Kubernetes in production?</p>`),
		disclosureTestRich(`<h3>PRIVACY</h3><p>No personally identifiable information is collected.</p>`),
		disclosureTestRich(`<h3>VISIBILITY</h3><p>The report will be shared with all survey participants.</p>`),
		disclosureTestRich(`<h3>QUESTIONS</h3><p>Email us with any questions.</p>`),
	}}
	if removed := ensureSurveyDisclosure(copy); removed != 3 {
		t.Errorf("removed = %d, want all three parts of the model's block", removed)
	}
	if len(copy.Sections) != 2 {
		t.Fatalf("sections = %d, want the message and the approved block", len(copy.Sections))
	}
	if !strings.Contains(*copy.Sections[1].HTML, "Zenodo") {
		t.Errorf("last section = %q, want the approved block", *copy.Sections[1].HTML)
	}
}

// runSurveyWizard drives a survey wizard generation against a model that answers with modelJSON and
// returns its outcome.
func runSurveyWizard(t *testing.T, modelJSON string) (*briefs.WizardContent, error) {
	t.Helper()
	h := newWizardHarness(t, nil)
	h.briefs.briefs[briefKey(wizardTestProject, wizardTestBrief)] = &model.CampaignBrief{
		ID: wizardTestBrief, ProjectID: wizardTestProject,
		DeliveryType: model.DeliverySurvey, Stage: emailstage.SurveyPromo,
		URL:          "https://survey.example.org/s",
		EventDetails: json.RawMessage(`{"eventName":"CNCF Annual Survey 2026","sourceText":"The survey asks how teams run Kubernetes in production."}`),
	}
	srv, _ := disclosureModelServer(t, modelJSON)
	h.svc.SetLLMClient(newTestLLMClient(t, srv))
	started := h.start(t)
	if _, err := h.svc.PlanEmailWizard(context.Background(), &briefs.PlanEmailWizardPayload{
		ProjectID: wizardTestProject, BriefID: wizardTestBrief, SessionID: started.SessionID,
	}); err != nil {
		t.Fatalf("PlanEmailWizard: %v", err)
	}
	return h.svc.GenerateWizardContent(context.Background(), &briefs.GenerateWizardContentPayload{
		ProjectID: wizardTestProject, BriefID: wizardTestBrief, SessionID: started.SessionID,
	})
}

// A sole message over maxWizardSectionHTML is dropped by the render, so it is not a message: the
// variant would otherwise be accepted with the disclosure as its only content.
func TestWizard_SurveyVariantWhoseOnlyMessageIsOversizedIsRefused(t *testing.T) {
	huge := "<p>" + strings.Repeat("a", maxWizardSectionHTML+1) + "</p>"
	modelJSON := `{"subject":"Take the survey","preview_text":"Five minutes","sections":[` +
		`{"type":"rich_text","html":"` + huge + `"},{"type":"button","text":"Take the Survey","url":"https://survey.example.org/s"}]}`

	out, err := runSurveyWizard(t, modelJSON)
	var unavailable *briefs.ConnServiceUnavailableError
	if !errors.As(err, &unavailable) {
		t.Fatalf("err = %v (out %+v), want a refusal: the only message is dropped by the render", err, out)
	}
}

// An answer already at the section cap has no room for the disclosure: appended, the variant would
// be one over the cap and lose its last block -- the disclosure -- when the sections are cloned.
func TestWizard_SurveyVariantAtTheSectionCapIsRefused(t *testing.T) {
	sections := make([]string, 0, maxWizardSections)
	for i := 0; i < maxWizardSections; i++ {
		sections = append(sections, fmt.Sprintf(`{"type":"rich_text","html":"<p>Paragraph %d about running Kubernetes.</p>"}`, i))
	}
	modelJSON := `{"subject":"Take the survey","preview_text":"Five minutes","sections":[` + strings.Join(sections, ",") + `]}`

	out, err := runSurveyWizard(t, modelJSON)
	var unavailable *briefs.ConnServiceUnavailableError
	if !errors.As(err, &unavailable) {
		t.Fatalf("err = %v (out %+v), want a refusal: the disclosure would take the variant past %d blocks", err, out, maxWizardSections)
	}
}
