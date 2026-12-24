// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// Instant Form create (#1149): build a form on the connection's Page with
// POST /{page_id}/leadgen_forms, so a leads create can name it (metaConfig.leadFormId) without
// anyone opening Meta.
//
// SOURCES. Meta's Page leadgen_forms reference and its Lead Ads create guide: name and questions are
// required; the question types, a CUSTOM question's options, privacy_policy (link_text "70
// characters", the only length Meta documents), context_card, custom_disclaimer (a checkbox's
// is_required defaults to true), thank_you_page, follow_up_action_url, the locale enum,
// is_optimized_for_quality and block_display_for_non_targeted_viewer; the answer is {"id"}. The
// guide requires a PAGE access token of a person with the ADVERTISE task. The Page node's
// leadgen_tos_accepted says whether the Page accepted Meta's lead ads terms.
//
// NOT live-verified: no form has been created through this code.
//
// DECISIONS (#1149). The form is LIVE as soon as Meta makes it, there is no draft or validate-only
// mode, and it can be archived but never edited or deleted, so every input is checked first and the
// POST is sent once. An https privacy policy link is always required. A consent box is never
// pre-ticked, and the option is not offered. The form is always hidden from people the ad did not
// target. Every limit below but LeadFormLinkTextMax is THIS SERVICE's cap, not Meta's.

// Instant Form create limits. LeadFormLinkTextMax is Meta's; the rest are this service's own caps.
const (
	LeadFormLinkTextMax = 70 // Meta's documented limit

	LeadFormNameMax            = 256
	LeadFormURLMax             = 2000
	LeadFormQuestionsMax       = 12
	LeadFormCustomMax          = 3
	LeadFormLabelMax           = 100
	LeadFormOptionsMin         = 2
	LeadFormOptionsMax         = 15
	LeadFormOptionMax          = 100
	LeadFormTitleMax           = 60 // the intro, disclaimer and thank-you titles
	LeadFormButtonTextMax      = 30
	LeadFormIntroContentMax    = 5
	LeadFormIntroLineMax       = 300
	LeadFormDisclaimerMax      = 2000
	LeadFormConsentsMax        = 5
	LeadFormConsentMax         = 500
	LeadFormThankYouMessageMax = 300
)

// Custom question types, in the request's words. Meta has one type, CUSTOM: with options it is
// multiple choice, without them free text.
const (
	LeadFormQuestionText           = "text"
	LeadFormQuestionMultipleChoice = "multiple_choice"
)

// Intro (context_card) styles.
const (
	LeadFormIntroParagraph = "PARAGRAPH_STYLE"
	LeadFormIntroList      = "LIST_STYLE"
)

// Thank-you page buttons accepted.
const (
	LeadFormButtonViewWebsite = "VIEW_WEBSITE"
	LeadFormButtonNone        = "NONE"
)

// DefaultLeadFormLocale is the locale sent when the caller names none.
const DefaultLeadFormLocale = "EN_US"

// LeadFormPredefinedFields are the predefined question types accepted, a subset of Meta's.
var LeadFormPredefinedFields = []string{
	"EMAIL", "FULL_NAME", "FIRST_NAME", "LAST_NAME", "PHONE", "WORK_EMAIL", "WORK_PHONE_NUMBER",
	"COMPANY_NAME", "JOB_TITLE", "CITY", "STATE", "COUNTRY", "ZIP", "POST_CODE",
}

// leadFormContactFields are the predefined fields a person can be reached by; a form needs one.
var leadFormContactFields = []string{"EMAIL", "WORK_EMAIL", "PHONE", "WORK_PHONE_NUMBER"}

// LeadFormIntroStyles and LeadFormThankYouButtons are the enums the request takes.
var (
	LeadFormIntroStyles     = []string{LeadFormIntroParagraph, LeadFormIntroList}
	LeadFormThankYouButtons = []string{LeadFormButtonViewWebsite, LeadFormButtonNone}
)

// LeadFormLocales are Meta's form locales.
var LeadFormLocales = []string{
	"EN_US", "EN_GB", "DE_DE", "ES_ES", "ES_LA", "FR_FR", "IT_IT", "JA_JP", "KO_KR", "PT_BR", "PT_PT",
	"NL_NL", "PL_PL", "SV_SE", "ZH_CN", "ZH_HK", "ZH_TW", "AR_AR", "CS_CZ", "DA_DK", "EL_GR", "FI_FI",
	"HE_IL", "HI_IN", "HU_HU", "ID_ID", "NB_NO", "RO_RO", "RU_RU", "TH_TH", "TR_TR", "VI_VN",
}

// ErrLeadFormInvalid marks an Instant Form this client refuses before any request.
var ErrLeadFormInvalid = errors.New("meta: instant form not accepted")

// LeadFormQuestion is one question: a PredefinedField, whose wording is Meta's, or a custom question
// of Type text or multiple_choice with a Label.
type LeadFormQuestion struct {
	PredefinedField string
	Type            string
	Label           string
	Options         []string
}

// LeadFormIntro is the optional screen before the questions (Meta's context_card).
type LeadFormIntro struct {
	Title      string
	Style      string
	Content    []string
	ButtonText string
}

// LeadFormConsent is one consent checkbox. It is always shown unticked.
type LeadFormConsent struct {
	Text     string
	Required bool
}

// LeadFormDisclaimer is the optional custom disclaimer and its consent checkboxes.
type LeadFormDisclaimer struct {
	Title    string
	Body     string
	Consents []LeadFormConsent
}

// LeadFormThankYou is the optional screen after submitting.
type LeadFormThankYou struct {
	Title      string
	Message    string
	ButtonType string
	ButtonText string
	WebsiteURL string
}

// LeadFormSpec is an Instant Form to create. Optional text is empty when absent. It names no Page:
// the Page is always the connection's.
type LeadFormSpec struct {
	Name                string
	Locale              string
	PrivacyPolicyURL    string
	PrivacyPolicyText   string
	Questions           []LeadFormQuestion
	Intro               *LeadFormIntro
	Disclaimer          *LeadFormDisclaimer
	ThankYou            *LeadFormThankYou
	FollowUpURL         string
	OptimizedForQuality bool
}

// CreatedLeadForm is the form Meta created. ID is what metaConfig.leadFormId takes.
type CreatedLeadForm struct {
	ID   string
	Name string
}

func leadFormInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrLeadFormInvalid}, args...)...)
}

// leadFormText trims raw and checks it is between minLen and maxLen characters with no control
// characters. minLen 0 lets an absent optional field (raw == "") through as "", but one that is
// present yet blank is refused, never dropped. No refusal quotes the value.
func leadFormText(raw, field string, minLen, maxLen int) (string, error) {
	if minLen == 0 && raw != "" {
		minLen = 1
	}
	s := strings.TrimSpace(raw)
	if n := utf8.RuneCountInString(s); n < minLen || n > maxLen {
		return "", leadFormInvalid("%s must be %d to %d characters after trimming", field, minLen, maxLen)
	}
	if strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return "", leadFormInvalid("%s must not contain control characters", field)
	}
	return s, nil
}

// leadFormURL checks a link: absolute https with a host, no credentials, a query that parses, and at
// most LeadFormURLMax characters. No refusal quotes the value.
func leadFormURL(raw, field string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", leadFormInvalid("%s is required", field)
	}
	if utf8.RuneCountInString(s) > LeadFormURLMax {
		return "", leadFormInvalid("%s must be at most %d characters", field, LeadFormURLMax)
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" || strings.IndexFunc(s, unicode.IsSpace) >= 0 {
		return "", leadFormInvalid("%s must be a valid URL", field)
	}
	if u.Scheme != "https" {
		return "", leadFormInvalid("%s must use https", field)
	}
	if u.User != nil {
		return "", leadFormInvalid("%s must not contain credentials", field)
	}
	if _, err := url.ParseQuery(u.RawQuery); err != nil {
		return "", leadFormInvalid("%s has a malformed query string", field)
	}
	return s, nil
}

// NormalizeLeadFormSpec checks a form and returns the trimmed copy with defaults filled in, or an
// ErrLeadFormInvalid naming the first problem. Nothing is dropped: every input is used as given or
// refused.
func NormalizeLeadFormSpec(in LeadFormSpec) (LeadFormSpec, error) {
	out := LeadFormSpec{OptimizedForQuality: in.OptimizedForQuality}
	var err error
	if out.Name, err = leadFormText(in.Name, "name", 1, LeadFormNameMax); err != nil {
		return LeadFormSpec{}, err
	}
	if out.Locale = strings.TrimSpace(in.Locale); out.Locale == "" {
		out.Locale = DefaultLeadFormLocale
	}
	if !slices.Contains(LeadFormLocales, out.Locale) {
		return LeadFormSpec{}, leadFormInvalid("locale must be one of %s", strings.Join(LeadFormLocales, ", "))
	}
	if out.PrivacyPolicyURL, err = leadFormURL(in.PrivacyPolicyURL, "privacy_policy_url"); err != nil {
		return LeadFormSpec{}, err
	}
	if out.PrivacyPolicyText, err = leadFormText(in.PrivacyPolicyText, "privacy_policy_link_text", 0, LeadFormLinkTextMax); err != nil {
		return LeadFormSpec{}, err
	}
	if out.Questions, err = normalizeLeadFormQuestions(in.Questions); err != nil {
		return LeadFormSpec{}, err
	}
	if in.Intro != nil {
		if out.Intro, err = normalizeLeadFormIntro(*in.Intro); err != nil {
			return LeadFormSpec{}, err
		}
	}
	if in.Disclaimer != nil {
		if out.Disclaimer, err = normalizeLeadFormDisclaimer(*in.Disclaimer); err != nil {
			return LeadFormSpec{}, err
		}
	}
	if in.ThankYou != nil {
		if out.ThankYou, err = normalizeLeadFormThankYou(*in.ThankYou); err != nil {
			return LeadFormSpec{}, err
		}
	}
	if in.FollowUpURL != "" {
		if out.FollowUpURL, err = leadFormURL(in.FollowUpURL, "follow_up_url"); err != nil {
			return LeadFormSpec{}, err
		}
	}
	return out, nil
}

func normalizeLeadFormQuestions(in []LeadFormQuestion) ([]LeadFormQuestion, error) {
	if len(in) == 0 || len(in) > LeadFormQuestionsMax {
		return nil, leadFormInvalid("questions must hold 1 to %d questions", LeadFormQuestionsMax)
	}
	out := make([]LeadFormQuestion, 0, len(in))
	seen := map[string]bool{}
	custom, contact := 0, false
	for i, q := range in {
		field := fmt.Sprintf("questions[%d]", i)
		pf, qt := strings.TrimSpace(q.PredefinedField), strings.TrimSpace(q.Type)
		if pf != "" && qt != "" {
			return nil, leadFormInvalid("%s takes predefined_field or type, not both", field)
		}
		if len(q.Options) > 0 && qt != LeadFormQuestionMultipleChoice {
			return nil, leadFormInvalid("%s.options is used only with type %s", field, LeadFormQuestionMultipleChoice)
		}
		if pf != "" {
			if !slices.Contains(LeadFormPredefinedFields, pf) {
				return nil, leadFormInvalid("%s.predefined_field must be one of %s", field, strings.Join(LeadFormPredefinedFields, ", "))
			}
			if seen[pf] {
				return nil, leadFormInvalid("%s.predefined_field %s is already asked", field, pf)
			}
			if q.Label != "" {
				return nil, leadFormInvalid("%s.label is used only with a custom question; Meta words a predefined field", field)
			}
			seen[pf] = true
			contact = contact || slices.Contains(leadFormContactFields, pf)
			out = append(out, LeadFormQuestion{PredefinedField: pf})
			continue
		}
		if qt != LeadFormQuestionText && qt != LeadFormQuestionMultipleChoice {
			return nil, leadFormInvalid("%s needs a predefined_field, or type %s or %s", field, LeadFormQuestionText, LeadFormQuestionMultipleChoice)
		}
		label, err := leadFormText(q.Label, field+".label", 1, LeadFormLabelMax)
		if err != nil {
			return nil, err
		}
		nq := LeadFormQuestion{Type: qt, Label: label}
		if qt == LeadFormQuestionMultipleChoice {
			if nq.Options, err = normalizeLeadFormOptions(field, q.Options); err != nil {
				return nil, err
			}
		}
		custom++
		out = append(out, nq)
	}
	if custom > LeadFormCustomMax {
		return nil, leadFormInvalid("questions may hold at most %d custom questions", LeadFormCustomMax)
	}
	if !contact {
		return nil, leadFormInvalid("questions must ask for at least one of %s", strings.Join(leadFormContactFields, ", "))
	}
	return out, nil
}

func normalizeLeadFormOptions(field string, in []string) ([]string, error) {
	if len(in) < LeadFormOptionsMin || len(in) > LeadFormOptionsMax {
		return nil, leadFormInvalid("%s.options must hold %d to %d options", field, LeadFormOptionsMin, LeadFormOptionsMax)
	}
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for j, o := range in {
		text, err := leadFormText(o, fmt.Sprintf("%s.options[%d]", field, j), 1, LeadFormOptionMax)
		if err != nil {
			return nil, err
		}
		if key := strings.ToLower(text); seen[key] {
			return nil, leadFormInvalid("%s.options[%d] repeats an earlier option", field, j)
		} else {
			seen[key] = true
		}
		out = append(out, text)
	}
	return out, nil
}

func normalizeLeadFormIntro(in LeadFormIntro) (*LeadFormIntro, error) {
	out := &LeadFormIntro{Style: strings.TrimSpace(in.Style)}
	var err error
	if out.Title, err = leadFormText(in.Title, "intro.title", 1, LeadFormTitleMax); err != nil {
		return nil, err
	}
	if out.Style == "" {
		out.Style = LeadFormIntroParagraph
	}
	if !slices.Contains(LeadFormIntroStyles, out.Style) {
		return nil, leadFormInvalid("intro.style must be one of %s", strings.Join(LeadFormIntroStyles, ", "))
	}
	if len(in.Content) == 0 || len(in.Content) > LeadFormIntroContentMax {
		return nil, leadFormInvalid("intro.content must hold 1 to %d lines", LeadFormIntroContentMax)
	}
	for i, line := range in.Content {
		text, err := leadFormText(line, fmt.Sprintf("intro.content[%d]", i), 1, LeadFormIntroLineMax)
		if err != nil {
			return nil, err
		}
		out.Content = append(out.Content, text)
	}
	if out.ButtonText, err = leadFormText(in.ButtonText, "intro.button_text", 0, LeadFormButtonTextMax); err != nil {
		return nil, err
	}
	return out, nil
}

func normalizeLeadFormDisclaimer(in LeadFormDisclaimer) (*LeadFormDisclaimer, error) {
	out := &LeadFormDisclaimer{}
	var err error
	if out.Title, err = leadFormText(in.Title, "disclaimer.title", 1, LeadFormTitleMax); err != nil {
		return nil, err
	}
	if out.Body, err = leadFormText(in.Body, "disclaimer.body", 1, LeadFormDisclaimerMax); err != nil {
		return nil, err
	}
	if len(in.Consents) > LeadFormConsentsMax {
		return nil, leadFormInvalid("disclaimer.consents takes at most %d checkboxes", LeadFormConsentsMax)
	}
	for i, c := range in.Consents {
		text, err := leadFormText(c.Text, fmt.Sprintf("disclaimer.consents[%d].text", i), 1, LeadFormConsentMax)
		if err != nil {
			return nil, err
		}
		out.Consents = append(out.Consents, LeadFormConsent{Text: text, Required: c.Required})
	}
	return out, nil
}

func normalizeLeadFormThankYou(in LeadFormThankYou) (*LeadFormThankYou, error) {
	out := &LeadFormThankYou{ButtonType: strings.TrimSpace(in.ButtonType)}
	var err error
	if out.Title, err = leadFormText(in.Title, "thank_you.title", 1, LeadFormTitleMax); err != nil {
		return nil, err
	}
	if out.Message, err = leadFormText(in.Message, "thank_you.message", 0, LeadFormThankYouMessageMax); err != nil {
		return nil, err
	}
	switch out.ButtonType {
	case LeadFormButtonViewWebsite:
		if out.ButtonText, err = leadFormText(in.ButtonText, "thank_you.button_text", 1, LeadFormButtonTextMax); err != nil {
			return nil, err
		}
		if out.WebsiteURL, err = leadFormURL(in.WebsiteURL, "thank_you.website_url"); err != nil {
			return nil, err
		}
	case LeadFormButtonNone:
		if in.ButtonText != "" || in.WebsiteURL != "" {
			return nil, leadFormInvalid("thank_you.button_text and thank_you.website_url are used only with button_type %s", LeadFormButtonViewWebsite)
		}
	default:
		return nil, leadFormInvalid("thank_you.button_type must be one of %s", strings.Join(LeadFormThankYouButtons, ", "))
	}
	return out, nil
}

// leadFormCreateBody is the POST /{page_id}/leadgen_forms body for a normalized form. Optional parts
// the caller left out are not sent. Custom question, option and checkbox keys are positional, so the
// same form always sends the same keys.
func leadFormCreateBody(f LeadFormSpec) map[string]any {
	questions := make([]map[string]any, 0, len(f.Questions))
	custom := 0
	for _, q := range f.Questions {
		if q.PredefinedField != "" {
			questions = append(questions, map[string]any{"type": q.PredefinedField})
			continue
		}
		custom++
		el := map[string]any{"type": "CUSTOM", "key": "custom_question_" + strconv.Itoa(custom), "label": q.Label}
		if len(q.Options) > 0 {
			opts := make([]map[string]any, 0, len(q.Options))
			for j, o := range q.Options {
				opts = append(opts, map[string]any{"value": o, "key": "option_" + strconv.Itoa(j+1)})
			}
			el["options"] = opts
		}
		questions = append(questions, el)
	}
	privacy := map[string]any{"url": f.PrivacyPolicyURL}
	putNonEmpty(privacy, "link_text", f.PrivacyPolicyText)
	body := map[string]any{
		"name":                     f.Name,
		"locale":                   f.Locale,
		"questions":                questions,
		"privacy_policy":           privacy,
		"is_optimized_for_quality": f.OptimizedForQuality,
		// Always on, so the form is not openly visible to people the ad did not target.
		"block_display_for_non_targeted_viewer": true,
	}
	putNonEmpty(body, "follow_up_action_url", f.FollowUpURL)
	if in := f.Intro; in != nil {
		card := map[string]any{"title": in.Title, "style": in.Style, "content": in.Content}
		putNonEmpty(card, "button_text", in.ButtonText)
		body["context_card"] = card
	}
	if d := f.Disclaimer; d != nil {
		disclaimer := map[string]any{"title": d.Title, "body": map[string]any{"text": d.Body}}
		if len(d.Consents) > 0 {
			boxes := make([]map[string]any, 0, len(d.Consents))
			for i, c := range d.Consents {
				// Both flags are always explicit: Meta's is_required defaults to true, and no
				// consent is ever pre-ticked.
				boxes = append(boxes, map[string]any{"key": "consent_" + strconv.Itoa(i+1), "text": c.Text,
					"is_required": c.Required, "is_checked_by_default": false})
			}
			disclaimer["checkboxes"] = boxes
		}
		body["custom_disclaimer"] = disclaimer
	}
	if t := f.ThankYou; t != nil {
		page := map[string]any{"title": t.Title, "button_type": t.ButtonType}
		putNonEmpty(page, "body", t.Message)
		putNonEmpty(page, "button_text", t.ButtonText)
		putNonEmpty(page, "website_url", t.WebsiteURL)
		body["thank_you_page"] = page
	}
	return body
}

func putNonEmpty(m map[string]any, key, value string) {
	if value != "" {
		m[key] = value
	}
}

// LeadFormNotCreatedError reports a create that stopped before the form POST was sent: the read of
// the connection's Page failed, or there was no time left. Nothing was created, whatever the status
// says. Definite means Meta refused the read, so a retry cannot help until the connection is fixed.
//
// It has no Unwrap, so IsOutcomeUnconfirmed can never read the failed READ as a form that may exist,
// and its text holds only this service's words and Meta's numbers.
type LeadFormNotCreatedError struct {
	Definite bool
	msg      string
}

func (e *LeadFormNotCreatedError) Error() string { return e.msg }

// leadFormUnconfirmedError marks a sent form POST whose outcome is unknown (IsOutcomeUnconfirmed).
type leadFormUnconfirmedError struct{ err error }

func (e *leadFormUnconfirmedError) Error() string     { return e.err.Error() }
func (e *leadFormUnconfirmedError) Unwrap() error     { return e.err }
func (e *leadFormUnconfirmedError) Unconfirmed() bool { return true }

// RefusalCodes renders the numbers of a Meta refusal, and nothing Meta wrote: "HTTP 400, code 100,
// subcode 33".
func (e *APIError) RefusalCodes() string {
	s := "HTTP " + strconv.Itoa(e.StatusCode)
	if e.Code != 0 {
		s += ", code " + strconv.Itoa(e.Code)
	}
	if e.ErrorSubcode != 0 {
		s += ", subcode " + strconv.Itoa(e.ErrorSubcode)
	}
	return s
}

// leadFormTextWithheld stands in for any text of a response to the two calls that handle a Page
// token.
const leadFormTextWithheld = "Meta's text is withheld, since it may echo a credential"

// withholdUpstreamText rebuilds an error of the Page read or the form POST without any text Meta (or
// a proxy) wrote. Redacting the token by value is not enough: a body can echo it truncated or
// re-encoded, and do() copies a Graph message verbatim. The status and Meta's numeric codes, which
// every classifier reads, are kept. An error made before a request was sent holds no response text
// and is returned as is.
func withholdUpstreamText(err error) error {
	var ae *APIError
	if errors.As(err, &ae) {
		return &APIError{StatusCode: ae.StatusCode, Method: ae.Method, Path: ae.Path, Message: leadFormTextWithheld,
			Code: ae.Code, ErrorSubcode: ae.ErrorSubcode, IsTransient: ae.IsTransient,
			EnvelopeParsed: ae.EnvelopeParsed, EnvelopeUnreadable: ae.EnvelopeUnreadable}
	}
	var te *transportError
	if errors.As(err, &te) {
		cause := errors.New("the request failed after it may have been sent, or its answer could not be read; " + leadFormTextWithheld)
		for _, known := range []error{context.DeadlineExceeded, context.Canceled} {
			if errors.Is(te.Err, known) {
				cause = known
			}
		}
		return &transportError{Method: te.Method, Path: te.Path, Err: cause}
	}
	return err
}

// leadFormPageReadTimeout bounds the Page read, so the POST after it keeps most of the caller's time.
const leadFormPageReadTimeout = 10 * time.Second

// pageTokenRE is the shape a Page token must have to be put in a header: printable ASCII, no space.
var pageTokenRE = regexp.MustCompile(`^[!-~]+$`)

// leadFormPageToken reads the Page access token of the connection's Page with the connection's own
// credential, and whether the Page accepted Meta's lead ads terms:
// GET /{page_id}?fields=id,access_token,leadgen_tos_accepted.
//
// The token is returned to CreateLeadForm for one POST and nowhere else: it is never cached, stored,
// logged or put in an error. Every failure here happens before anything is sent to create a form.
func (c *Client) leadFormPageToken(ctx context.Context, pageID string) (string, error) {
	readCtx, cancel := context.WithTimeout(ctx, leadFormPageReadTimeout)
	defer cancel()
	raw, err := c.getChecked(readCtx, "/"+pageID+"?fields=id,access_token,leadgen_tos_accepted")
	if err != nil {
		notCreated := &LeadFormNotCreatedError{msg: "the connection's Facebook Page could not be read, so no form was created"}
		var ae *APIError
		if errors.As(err, &ae) {
			notCreated.msg += " (" + ae.RefusalCodes() + ")"
			notCreated.Definite = classifyLeadFormCall(err) == AdSetWriteRejected
		}
		return "", notCreated
	}
	var page struct {
		ID          graphID `json:"id"`
		AccessToken string  `json:"access_token"`
		TOSAccepted *bool   `json:"leadgen_tos_accepted"`
	}
	// The decode error is dropped, not wrapped: this body holds the token.
	if json.Unmarshal(raw, &page) != nil {
		return "", &LeadFormNotCreatedError{msg: "Meta's answer about the connection's Facebook Page could not be read, so no form was created"}
	}
	if string(page.ID) != pageID {
		return "", domain.PreflightRefusalf("Meta answered about a different Page than this connection's, so no form was created")
	}
	if page.TOSAccepted != nil && !*page.TOSAccepted {
		return "", domain.PreflightRefusalf("the connection's Facebook Page has not accepted Meta's lead ads terms, so no form was created; a Page admin must accept them in Meta first")
	}
	token := strings.TrimSpace(page.AccessToken)
	if token == "" {
		return "", domain.PreflightRefusalf("Meta gave no Page access token for the connection's Facebook Page, so no form was created; the connection's user needs the ADVERTISE task on the Page")
	}
	if !pageTokenRE.MatchString(token) {
		return "", domain.PreflightRefusalf("Meta gave a Page access token that cannot be used, so no form was created")
	}
	return token, nil
}

// leadFormThrottleCodes are the rate-limit codes Meta documents for calls about a Page made with a
// Page or system user token (80001) and for lead forms (80005). graphRateLimitCodes does not hold
// them, since the client's other calls are ad account calls:
// https://developers.facebook.com/docs/graph-api/overview/rate-limiting/
var leadFormThrottleCodes = map[int]bool{80001: true, 80005: true}

// classifyLeadFormCall is ClassifyAdSetWrite, reading leadFormThrottleCodes as a throttle too: a
// throttled create may have made the form, and a throttled Page read is worth a retry.
func classifyLeadFormCall(err error) AdSetWriteOutcome {
	out := ClassifyAdSetWrite(err)
	var ae *APIError
	if out == AdSetWriteRejected && errors.As(err, &ae) && leadFormThrottleCodes[ae.Code] {
		return AdSetWriteUnconfirmed
	}
	return out
}

// withAccessToken is a copy of the client that authenticates with token. It shares the transport and
// is meant for one call: the copy is where a Page token lives, so it is dropped with the call.
func (c *Client) withAccessToken(token string) *Client {
	pc := *c
	pc.creds = Credentials{AccessToken: token}
	return &pc
}

// CreateLeadForm creates one Instant Form on the connection's Page and returns its id. The form is
// checked again here (NormalizeLeadFormSpec), so nothing reaches Meta that the rules refuse. Then the
// Page read (leadFormPageToken), then the POST with the Page token in the Authorization header.
//
// SENT ONCE. The POST goes through doCreate, which never repeats a request, because Meta documents
// no idempotency key and a form cannot be deleted. Errors, for the caller to classify in this order:
//
//   - ErrLeadFormInvalid, a domain.PreflightRefusal or a *LeadFormNotCreatedError: no form POST was
//     sent;
//   - IsOutcomeUnconfirmed: the form may exist (a transport failure, a 3xx, 429 or 5xx, a rate limit
//     or transient code, an error body that could not be read as Meta's, or a 2xx without a usable id);
//   - an *APIError: Meta definitely refused the form.
func (c *Client) CreateLeadForm(ctx context.Context, spec LeadFormSpec) (*CreatedLeadForm, error) {
	form, err := NormalizeLeadFormSpec(spec)
	if err != nil {
		return nil, err
	}
	pageID := c.account.PageID
	if !numericIDRE.MatchString(pageID) || len(pageID) > maxMetaIDDigits {
		return nil, errors.New("create meta lead form: the connection's page_id is not a numeric Page id")
	}
	token, err := c.leadFormPageToken(ctx, pageID)
	if err != nil {
		return nil, err
	}
	path := "/" + pageID + "/leadgen_forms"
	var body rawBody
	if err := c.withAccessToken(token).doCreate(ctx, path, leadFormCreateBody(form), &body); err != nil {
		switch classifyLeadFormCall(err) {
		case AdSetWriteUnconfirmed:
			return nil, &leadFormUnconfirmedError{err: withholdUpstreamText(err)}
		case AdSetWriteNotSent:
			return nil, &LeadFormNotCreatedError{msg: "the form could not be sent to Meta, so no form was created"}
		}
		return nil, withholdUpstreamText(err)
	}
	var created struct {
		ID graphID `json:"id"`
	}
	if identityjson.Check(body.b) != nil || json.Unmarshal(body.b, &created) != nil || !leadFormIDRE.MatchString(string(created.ID)) {
		// A 2xx with no usable id: the form may exist but cannot be named, so the outcome is
		// unconfirmed, never a failure a retry would duplicate.
		return nil, &leadFormUnconfirmedError{err: &transportError{Method: http.MethodPost, Path: path,
			Err: errors.New("the answer to the form create held no usable form id")}}
	}
	return &CreatedLeadForm{ID: string(created.ID), Name: form.Name}, nil
}

// leadFormIDRE is a usable new form id: what NormalizeLeadForm accepts, and not zero.
var leadFormIDRE = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
