// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Lead Gen Form create (#1067, LinkedIn brief item LC12): build a form on the ad account with
// POST /rest/leadForms, so a lead generation create can attach it (linkedInConfig.leadGenForm)
// without anyone opening Campaign Manager.
//
// SOURCES. LinkedIn Marketing API, li-lms-2026-11, consulted 2026-12-23:
//
//   - "Lead Syncing", Creating Lead Forms: the sample POST body (owner.sponsoredAccount,
//     hiddenFields, creationLocale, name, state DRAFT, content.questions / description / headline /
//     postSubmissionInfo / legalInfo) and "A successful response returns a 201 Created HTTP status
//     code and the ID of the form in the x-restli-id response header." Custom text questions: "The
//     response lengths must be between 1 and 300 characters." Multiple choice: "a minimum of 2
//     options. They can have up to 15 options." Permissions: rw_ads "Can manage and read ad forms".
//   - "Lead Syncing Schema": questions "At least one question should be present"; legalDisclaimer
//     "must be 1 to 2,000 characters"; hiddenFields "a maximum of 20"; the PredefinedField and
//     PostSubmissionCallToActionLabel enums; postSubmissionInfo needs both message and callToAction.
//   - LinkedIn Help, "Lead Gen Form specifications" (a423364): offer headline "up to 60
//     characters", offer details "up to 160", privacy policy text "up to 2,000", "up to five
//     disclosure checkboxes" of "up to 500 characters", "up to 12" questions with "up to three
//     Custom questions" of "a maximum of 100 characters", thank-you message "up to 300", landing
//     page "up to 2,000 characters". "Lead Gen Form hidden fields" (a421421): field name "250".
//
// DECISIONS (#1067). The form is created as DRAFT, as the docs' sample does: a form becomes
// published with the campaign that uses it, and the create's form check (checkLeadForm) accepts a
// DRAFT. The privacy policy link is required and https only, though the schema calls it
// optional: LinkedIn's help says it is required for approval. Limits LinkedIn documents nowhere
// (the form name, an option's text, a hidden field's value) carry this service's own caps, named
// as such. The thank-you label DOWNLOAD_NOW is left out: the schema spells it DOWNLOAD_NoW, so the
// accepted spelling is unknown until probed. NOT live-probed: the PR records the probe owed.

// Lead form create limits, from the sources above unless marked as this service's.
const (
	LeadFormNameMax           = 256 // this service's cap; LinkedIn documents none
	LeadFormHeadlineMax       = 60
	LeadFormDescriptionMax    = 160
	LeadFormURLMax            = 2000
	LeadFormDisclaimerMax     = 2000
	LeadFormConsentsMax       = 5
	LeadFormConsentMax        = 500
	LeadFormQuestionsMax      = 12
	LeadFormCustomMax         = 3
	LeadFormQuestionMax       = 100 // the custom question limit, applied to every prompt
	LeadFormOptionsMin        = 2
	LeadFormOptionsMax        = 15
	LeadFormOptionMax         = 100 // this service's cap; LinkedIn documents none
	LeadFormResponseLengthMax = 300
	LeadFormHiddenFieldsMax   = 20
	LeadFormHiddenNameMax     = 250
	LeadFormHiddenValueMax    = 2000 // this service's cap; LinkedIn documents none
	LeadFormThankYouMax       = 300
)

// Custom question types, in the request's words.
const (
	LeadFormQuestionText           = "text"
	LeadFormQuestionMultipleChoice = "multiple_choice"
)

// DefaultLeadFormLocale is the creationLocale sent when the caller names none. An English form
// "can be used with any campaign, regardless of the campaign's target language".
const DefaultLeadFormLocale = "en_US"

// DefaultLeadFormThankYouCallToAction is the thank-you button sent when the caller names none,
// LinkedIn's own default.
const DefaultLeadFormThankYouCallToAction = "VISIT_COMPANY_WEBSITE"

// LeadFormPredefinedFields are LinkedIn's PredefinedField values ("Lead Syncing Schema").
var LeadFormPredefinedFields = []string{
	"FIRST_NAME", "LAST_NAME", "PHONE_NUMBER", "EMAIL", "CITY", "STATE", "COUNTRY", "ZIP_CODE",
	"JOB_TITLE", "JOB_FUNCTION", "SENIORITY", "COMPANY_NAME", "COMPANY_SIZE", "INDUSTRY", "DEGREE",
	"FIELD_OF_STUDY", "SCHOOL", "START_DATE", "GRADUATION_DATE", "GENDER", "WORK_EMAIL",
	"LINKEDIN_PROFILE_LINK", "WORK_PHONE_NUMBER",
}

// LeadFormThankYouCallToActions are the PostSubmissionCallToActionLabel values accepted. The
// schema's DOWNLOAD_NoW is left out until a probe shows its spelling.
var LeadFormThankYouCallToActions = []string{"VISIT_COMPANY_WEBSITE", "LEARN_MORE", "VIEW_NOW", "TRY_NOW"}

// ErrLeadFormDraftInvalid marks a lead form create this client refuses before any request.
var ErrLeadFormDraftInvalid = errors.New("linkedin: lead form not accepted")

// LeadFormQuestion is one question of a form to create: a PredefinedField, or a custom question
// of Type text or multiple_choice. MaxResponseLength (text only) and ResponseRequired are optional.
type LeadFormQuestion struct {
	PredefinedField   string
	Question          string
	Type              string
	Options           []string
	MaxResponseLength *int
	ResponseRequired  *bool
}

// LeadFormConsent is one consent checkbox.
type LeadFormConsent struct {
	Text     string
	Required bool
}

// LeadFormHiddenField is one hidden tracking field.
type LeadFormHiddenField struct {
	Name  string
	Value string
}

// LeadFormThankYou is the post-submission message and button.
type LeadFormThankYou struct {
	Message        string
	LandingPageURL string
	CallToAction   string
}

// LeadFormDraft is a form to create. Optional text is empty when absent.
type LeadFormDraft struct {
	Name             string
	Locale           string
	Headline         string
	Description      string
	PrivacyPolicyURL string
	LegalDisclaimer  string
	Consents         []LeadFormConsent
	Questions        []LeadFormQuestion
	HiddenFields     []LeadFormHiddenField
	ThankYou         *LeadFormThankYou
}

// CreatedLeadForm is the form LinkedIn created.
type CreatedLeadForm struct {
	ID    string
	Name  string
	State string
}

// URN is the creative's leadgenCallToAction destination for the form.
func (f CreatedLeadForm) URN() string { return adFormURNPrefix + f.ID }

// leadFormDraftState is the state a form is created in.
const leadFormDraftState = "DRAFT"

var leadFormLocaleRe = regexp.MustCompile(`^([a-z]{2})_([A-Z]{2})$`)

func leadFormInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrLeadFormDraftInvalid}, args...)...)
}

// leadFormText trims raw and checks it is between minLen and maxLen characters with no control
// characters. minLen 0 lets an absent optional field (raw == "") through as "", but an optional
// field that is present yet blank is refused, never dropped. No refusal quotes the value.
func leadFormText(raw, field string, minLen, maxLen int) (string, error) {
	if minLen == 0 && raw != "" {
		minLen = 1
	}
	s := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(s)
	if n < minLen || n > maxLen {
		if minLen == 0 {
			return "", leadFormInvalid("%s must be at most %d characters", field, maxLen)
		}
		return "", leadFormInvalid("%s must be %d to %d characters after trimming", field, minLen, maxLen)
	}
	if strings.IndexFunc(s, unicode.IsControl) >= 0 {
		return "", leadFormInvalid("%s must not contain control characters", field)
	}
	return s, nil
}

// leadFormURL checks a form link: an https URL of at most LeadFormURLMax characters, through the
// landing page rules every LinkedIn destination takes.
func leadFormURL(raw, field string) (string, error) {
	s := strings.TrimSpace(raw)
	if utf8.RuneCountInString(s) > LeadFormURLMax {
		return "", leadFormInvalid("%s must be at most %d characters", field, LeadFormURLMax)
	}
	if err := validateLandingURL(s, field); err != nil {
		return "", leadFormInvalid("%s", err.Error())
	}
	if u, _ := url.Parse(s); !strings.EqualFold(u.Scheme, "https") {
		return "", leadFormInvalid("%s must use https", field)
	}
	return s, nil
}

// NormalizeLeadFormDraft checks a form against LinkedIn's documented limits and returns the
// trimmed copy with defaults filled in, or an ErrLeadFormDraftInvalid naming the first problem.
// Nothing is dropped: every input is either used as given or refused.
func NormalizeLeadFormDraft(in LeadFormDraft) (LeadFormDraft, error) {
	var out LeadFormDraft
	var err error
	if out.Name, err = leadFormText(in.Name, "name", 1, LeadFormNameMax); err != nil {
		return LeadFormDraft{}, err
	}
	out.Locale = strings.TrimSpace(in.Locale)
	if out.Locale == "" {
		out.Locale = DefaultLeadFormLocale
	}
	if !leadFormLocaleRe.MatchString(out.Locale) {
		return LeadFormDraft{}, leadFormInvalid("locale must be a language and country such as %s", DefaultLeadFormLocale)
	}
	if out.Headline, err = leadFormText(in.Headline, "headline", 1, LeadFormHeadlineMax); err != nil {
		return LeadFormDraft{}, err
	}
	if out.Description, err = leadFormText(in.Description, "description", 0, LeadFormDescriptionMax); err != nil {
		return LeadFormDraft{}, err
	}
	if strings.TrimSpace(in.PrivacyPolicyURL) == "" {
		return LeadFormDraft{}, leadFormInvalid("privacy_policy_url is required")
	}
	if out.PrivacyPolicyURL, err = leadFormURL(in.PrivacyPolicyURL, "privacy_policy_url"); err != nil {
		return LeadFormDraft{}, err
	}
	if out.LegalDisclaimer, err = leadFormText(in.LegalDisclaimer, "legal_disclaimer", 0, LeadFormDisclaimerMax); err != nil {
		return LeadFormDraft{}, err
	}
	if out.Consents, err = normalizeLeadFormConsents(in.Consents); err != nil {
		return LeadFormDraft{}, err
	}
	if out.Questions, err = normalizeLeadFormQuestions(in.Questions); err != nil {
		return LeadFormDraft{}, err
	}
	if out.HiddenFields, err = normalizeLeadFormHiddenFields(in.HiddenFields); err != nil {
		return LeadFormDraft{}, err
	}
	if in.ThankYou != nil {
		if out.ThankYou, err = normalizeLeadFormThankYou(*in.ThankYou); err != nil {
			return LeadFormDraft{}, err
		}
	}
	return out, nil
}

func normalizeLeadFormConsents(in []LeadFormConsent) ([]LeadFormConsent, error) {
	if len(in) > LeadFormConsentsMax {
		return nil, leadFormInvalid("consents takes at most %d checkboxes", LeadFormConsentsMax)
	}
	out := make([]LeadFormConsent, 0, len(in))
	for i, c := range in {
		text, err := leadFormText(c.Text, fmt.Sprintf("consents[%d].text", i), 1, LeadFormConsentMax)
		if err != nil {
			return nil, err
		}
		out = append(out, LeadFormConsent{Text: text, Required: c.Required})
	}
	return out, nil
}

func normalizeLeadFormQuestions(in []LeadFormQuestion) ([]LeadFormQuestion, error) {
	if len(in) == 0 || len(in) > LeadFormQuestionsMax {
		return nil, leadFormInvalid("questions must hold 1 to %d questions", LeadFormQuestionsMax)
	}
	out := make([]LeadFormQuestion, 0, len(in))
	seen := map[string]bool{}
	custom := 0
	for i, q := range in {
		field := fmt.Sprintf("questions[%d]", i)
		prompt, err := leadFormText(q.Question, field+".question", 1, LeadFormQuestionMax)
		if err != nil {
			return nil, err
		}
		nq := LeadFormQuestion{Question: prompt, ResponseRequired: q.ResponseRequired}
		pf := strings.TrimSpace(q.PredefinedField)
		qt := strings.TrimSpace(q.Type)
		switch {
		case pf != "" && qt != "":
			return nil, leadFormInvalid("%s takes predefined_field or type, not both", field)
		case pf != "":
			if !slices.Contains(LeadFormPredefinedFields, pf) {
				return nil, leadFormInvalid("%s.predefined_field must be one of %s", field, strings.Join(LeadFormPredefinedFields, ", "))
			}
			if seen[pf] {
				return nil, leadFormInvalid("%s.predefined_field %s is already asked", field, pf)
			}
			seen[pf] = true
			if len(q.Options) > 0 {
				return nil, leadFormInvalid("%s.options is used only with type %s", field, LeadFormQuestionMultipleChoice)
			}
			nq.PredefinedField = pf
			nq.Type = LeadFormQuestionText
		case qt == LeadFormQuestionText:
			if len(q.Options) > 0 {
				return nil, leadFormInvalid("%s.options is used only with type %s", field, LeadFormQuestionMultipleChoice)
			}
			nq.Type = qt
			custom++
		case qt == LeadFormQuestionMultipleChoice:
			if q.MaxResponseLength != nil {
				return nil, leadFormInvalid("%s.max_response_length is used only with a text question", field)
			}
			opts, err := normalizeLeadFormOptions(field, q.Options)
			if err != nil {
				return nil, err
			}
			nq.Type, nq.Options = qt, opts
			custom++
		default:
			return nil, leadFormInvalid("%s needs a predefined_field, or type %s or %s", field, LeadFormQuestionText, LeadFormQuestionMultipleChoice)
		}
		if q.MaxResponseLength != nil {
			if n := *q.MaxResponseLength; n < 1 || n > LeadFormResponseLengthMax {
				return nil, leadFormInvalid("%s.max_response_length must be 1 to %d", field, LeadFormResponseLengthMax)
			}
			n := *q.MaxResponseLength
			nq.MaxResponseLength = &n
		}
		out = append(out, nq)
	}
	if custom > LeadFormCustomMax {
		return nil, leadFormInvalid("questions may hold at most %d custom questions", LeadFormCustomMax)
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
		key := strings.ToLower(text)
		if seen[key] {
			return nil, leadFormInvalid("%s.options[%d] repeats an earlier option", field, j)
		}
		seen[key] = true
		out = append(out, text)
	}
	return out, nil
}

func normalizeLeadFormHiddenFields(in []LeadFormHiddenField) ([]LeadFormHiddenField, error) {
	if len(in) > LeadFormHiddenFieldsMax {
		return nil, leadFormInvalid("hidden_fields takes at most %d fields", LeadFormHiddenFieldsMax)
	}
	out := make([]LeadFormHiddenField, 0, len(in))
	seen := map[string]bool{}
	for i, h := range in {
		field := fmt.Sprintf("hidden_fields[%d]", i)
		name, err := leadFormText(h.Name, field+".name", 1, LeadFormHiddenNameMax)
		if err != nil {
			return nil, err
		}
		key := strings.ToLower(name)
		if seen[key] {
			return nil, leadFormInvalid("%s.name repeats an earlier hidden field", field)
		}
		seen[key] = true
		value, err := leadFormText(h.Value, field+".value", 1, LeadFormHiddenValueMax)
		if err != nil {
			return nil, err
		}
		out = append(out, LeadFormHiddenField{Name: name, Value: value})
	}
	return out, nil
}

func normalizeLeadFormThankYou(in LeadFormThankYou) (*LeadFormThankYou, error) {
	msg, err := leadFormText(in.Message, "thank_you.message", 1, LeadFormThankYouMax)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.LandingPageURL) == "" {
		return nil, leadFormInvalid("thank_you.landing_page_url is required")
	}
	link, err := leadFormURL(in.LandingPageURL, "thank_you.landing_page_url")
	if err != nil {
		return nil, err
	}
	cta := strings.TrimSpace(in.CallToAction)
	if cta == "" {
		cta = DefaultLeadFormThankYouCallToAction
	}
	if !slices.Contains(LeadFormThankYouCallToActions, cta) {
		return nil, leadFormInvalid("thank_you.call_to_action must be one of %s", strings.Join(LeadFormThankYouCallToActions, ", "))
	}
	return &LeadFormThankYou{Message: msg, LandingPageURL: link, CallToAction: cta}, nil
}

// localized is a MultiLocaleString keyed by the form's creationLocale.
func localized(locale, text string) map[string]any {
	return map[string]any{"localized": map[string]any{locale: text}}
}

// leadFormQuestionName is the question's language-agnostic name, what a lead download shows: the
// predefined field itself, or customQuestion<n> for the n-th custom question.
func leadFormQuestionName(q LeadFormQuestion, customIndex int) string {
	if q.PredefinedField != "" {
		return q.PredefinedField
	}
	return fmt.Sprintf("customQuestion%d", customIndex)
}

// leadFormCreateBody is the POST /rest/leadForms body for a normalised draft on accountID. Optional
// parts the caller left out are not sent.
func leadFormCreateBody(accountID string, d LeadFormDraft) map[string]any {
	m := leadFormLocaleRe.FindStringSubmatch(d.Locale)
	loc := d.Locale
	questions := make([]map[string]any, 0, len(d.Questions))
	custom := 0
	for _, q := range d.Questions {
		if q.PredefinedField == "" {
			custom++
		}
		var details map[string]any
		if q.Type == LeadFormQuestionMultipleChoice {
			opts := make([]map[string]any, 0, len(q.Options))
			for j, o := range q.Options {
				opts = append(opts, map[string]any{"id": j + 1, "text": localized(loc, o)})
			}
			details = map[string]any{"multipleChoiceQuestionDetails": map[string]any{"options": opts}}
		} else {
			text := map[string]any{}
			if q.MaxResponseLength != nil {
				text["maxResponseLength"] = *q.MaxResponseLength
			}
			details = map[string]any{"textQuestionDetails": text}
		}
		el := map[string]any{
			"name":            leadFormQuestionName(q, custom),
			"question":        localized(loc, q.Question),
			"questionDetails": details,
		}
		if q.PredefinedField != "" {
			el["predefinedField"] = q.PredefinedField
		}
		if q.ResponseRequired != nil {
			el["responseRequired"] = *q.ResponseRequired
		}
		questions = append(questions, el)
	}
	consents := make([]map[string]any, 0, len(d.Consents))
	for i, c := range d.Consents {
		consents = append(consents, map[string]any{"id": i + 1, "consent": localized(loc, c.Text), "checkRequired": c.Required})
	}
	legal := map[string]any{"privacyPolicyUrl": d.PrivacyPolicyURL, "consents": consents}
	if d.LegalDisclaimer != "" {
		legal["legalDisclaimer"] = localized(loc, d.LegalDisclaimer)
	}
	content := map[string]any{
		"headline":  localized(loc, d.Headline),
		"questions": questions,
		"legalInfo": legal,
	}
	if d.Description != "" {
		content["description"] = localized(loc, d.Description)
	}
	if t := d.ThankYou; t != nil {
		content["postSubmissionInfo"] = map[string]any{
			"message": localized(loc, t.Message),
			"callToAction": map[string]any{
				"callToActionLabel":  t.CallToAction,
				"callToActionTarget": map[string]any{"landingPageUrl": t.LandingPageURL},
			},
		}
	}
	hidden := make([]map[string]any, 0, len(d.HiddenFields))
	for _, h := range d.HiddenFields {
		hidden = append(hidden, map[string]any{"name": h.Name, "value": h.Value})
	}
	return map[string]any{
		"owner":          map[string]any{"sponsoredAccount": accountURN(accountID)},
		"name":           d.Name,
		"creationLocale": map[string]any{"language": m[1], "country": m[2]},
		"state":          leadFormDraftState,
		"hiddenFields":   hidden,
		"content":        content,
	}
}

// CreateLeadForm creates one Lead Gen Form on the client's ad account, in DRAFT, and returns its
// id. The draft is checked again here (NormalizeLeadFormDraft), so nothing reaches LinkedIn that
// the rules refuse.
//
// SENT ONCE. A plain POST is never retried (doRequest retries only idempotent requests), because
// POST /rest/leadForms has no idempotency key. Errors are returned for the caller to classify
// with IsOutcomeUnconfirmed: a transport failure, a 3xx, 429 or 5xx, a 401 answering the POST, or
// a 2xx without a usable form id (a transportError) may have created the form; a definite 4xx
// created nothing.
func (c *Client) CreateLeadForm(ctx context.Context, draft LeadFormDraft) (*CreatedLeadForm, error) {
	if err := c.validateCredentialShape(); err != nil {
		return nil, err
	}
	accountID, err := c.resolveAccountID("")
	if err != nil {
		return nil, err
	}
	d, err := NormalizeLeadFormDraft(draft)
	if err != nil {
		return nil, err
	}
	resp, err := c.doRequest(ctx, http.MethodPost, "leadForms", leadFormCreateBody(accountID, d), nil, nil)
	if err != nil {
		return nil, err
	}
	id := strings.TrimPrefix(resp.ID.String(), adFormURNPrefix)
	if !isPositiveLong(id) {
		// A 2xx with no usable id: the form may exist but cannot be named, so the outcome is
		// unconfirmed, never a definite failure a retry would duplicate.
		return nil, &transportError{Method: http.MethodPost, Path: "leadForms", Err: fmt.Errorf("lead form create returned no usable form id")}
	}
	return &CreatedLeadForm{ID: id, Name: d.Name, State: leadFormDraftState}, nil
}
