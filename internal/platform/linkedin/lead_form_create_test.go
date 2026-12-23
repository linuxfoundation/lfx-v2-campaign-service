// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func validLeadFormDraft() LeadFormDraft {
	return LeadFormDraft{
		Name:             " KubeCon NA CFP interest ",
		Headline:         "Hear about the KubeCon CFP",
		PrivacyPolicyURL: "https://www.linuxfoundation.org/legal/privacy-policy",
		Questions: []LeadFormQuestion{
			{PredefinedField: "FIRST_NAME", Question: "First name"},
			{PredefinedField: "EMAIL", Question: "Email"},
		},
	}
}

func intPtr(n int) *int { return &n }

// TestNormalizeLeadFormDraft_Refusals pins that every documented limit is refused, never
// trimmed to fit or dropped.
func TestNormalizeLeadFormDraft_Refusals(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a", n) }
	questions := func(n int, custom bool) []LeadFormQuestion {
		var out []LeadFormQuestion
		for i := 0; i < n; i++ {
			if custom {
				out = append(out, LeadFormQuestion{Type: LeadFormQuestionText, Question: "Why?"})
			} else {
				out = append(out, LeadFormQuestion{PredefinedField: LeadFormPredefinedFields[i], Question: "Q"})
			}
		}
		return out
	}
	for name, mutate := range map[string]func(*LeadFormDraft){
		"no name":                func(d *LeadFormDraft) { d.Name = "  " },
		"bad locale":             func(d *LeadFormDraft) { d.Locale = "en-us" },
		"headline over 60":       func(d *LeadFormDraft) { d.Headline = long(61) },
		"description over 160":   func(d *LeadFormDraft) { d.Description = long(161) },
		"control character":      func(d *LeadFormDraft) { d.Headline = "a\x00b" },
		"no privacy link":        func(d *LeadFormDraft) { d.PrivacyPolicyURL = "" },
		"http privacy link":      func(d *LeadFormDraft) { d.PrivacyPolicyURL = "http://example.org/p" },
		"privacy link userinfo":  func(d *LeadFormDraft) { d.PrivacyPolicyURL = "https://u:p@example.org/p" },
		"privacy link over 2000": func(d *LeadFormDraft) { d.PrivacyPolicyURL = "https://example.org/" + long(2000) },
		"disclaimer over 2000":   func(d *LeadFormDraft) { d.LegalDisclaimer = long(2001) },
		"six consents":           func(d *LeadFormDraft) { d.Consents = make([]LeadFormConsent, 6) },
		"consent over 500":       func(d *LeadFormDraft) { d.Consents = []LeadFormConsent{{Text: long(501)}} },
		"no questions":           func(d *LeadFormDraft) { d.Questions = nil },
		"thirteen questions":     func(d *LeadFormDraft) { d.Questions = questions(13, false) },
		"four custom":            func(d *LeadFormDraft) { d.Questions = questions(4, true) },
		"prompt over 100":        func(d *LeadFormDraft) { d.Questions[0].Question = long(101) },
		"unknown predefined":     func(d *LeadFormDraft) { d.Questions[0].PredefinedField = "SALARY" },
		"repeated predefined":    func(d *LeadFormDraft) { d.Questions[1].PredefinedField = "FIRST_NAME" },
		"field and type":         func(d *LeadFormDraft) { d.Questions[0].Type = LeadFormQuestionText },
		"no field or type":       func(d *LeadFormDraft) { d.Questions[0].PredefinedField = "" },
		"text with options": func(d *LeadFormDraft) {
			d.Questions[0] = LeadFormQuestion{Type: "text", Question: "Q", Options: []string{"a", "b"}}
		},
		"one option": func(d *LeadFormDraft) {
			d.Questions[0] = LeadFormQuestion{Type: "multiple_choice", Question: "Q", Options: []string{"a"}}
		},
		"sixteen options": func(d *LeadFormDraft) {
			d.Questions[0] = LeadFormQuestion{Type: "multiple_choice", Question: "Q", Options: strings.Split(long(16), "")}
		},
		"repeated option": func(d *LeadFormDraft) {
			d.Questions[0] = LeadFormQuestion{Type: "multiple_choice", Question: "Q", Options: []string{"Yes", "yes"}}
		},
		"choice with length": func(d *LeadFormDraft) {
			d.Questions[0] = LeadFormQuestion{Type: "multiple_choice", Question: "Q", Options: []string{"a", "b"}, MaxResponseLength: intPtr(5)}
		},
		"response length 301":  func(d *LeadFormDraft) { d.Questions[0].MaxResponseLength = intPtr(301) },
		"response length 0":    func(d *LeadFormDraft) { d.Questions[0].MaxResponseLength = intPtr(0) },
		"21 hidden fields":     func(d *LeadFormDraft) { d.HiddenFields = make([]LeadFormHiddenField, 21) },
		"hidden name over 250": func(d *LeadFormDraft) { d.HiddenFields = []LeadFormHiddenField{{Name: long(251), Value: "v"}} },
		"hidden value empty":   func(d *LeadFormDraft) { d.HiddenFields = []LeadFormHiddenField{{Name: "n", Value: " "}} },
		"repeated hidden name": func(d *LeadFormDraft) {
			d.HiddenFields = []LeadFormHiddenField{{Name: "src", Value: "a"}, {Name: "SRC", Value: "b"}}
		},
		"thank-you over 300": func(d *LeadFormDraft) {
			d.ThankYou = &LeadFormThankYou{Message: long(301), LandingPageURL: "https://example.org"}
		},
		"thank-you no link": func(d *LeadFormDraft) { d.ThankYou = &LeadFormThankYou{Message: "Thanks"} },
		"thank-you http link": func(d *LeadFormDraft) {
			d.ThankYou = &LeadFormThankYou{Message: "Thanks", LandingPageURL: "http://example.org"}
		},
		"thank-you unknown button": func(d *LeadFormDraft) {
			d.ThankYou = &LeadFormThankYou{Message: "Thanks", LandingPageURL: "https://example.org", CallToAction: "DOWNLOAD_NoW"}
		},
		"thank-you empty message":   func(d *LeadFormDraft) { d.ThankYou = &LeadFormThankYou{LandingPageURL: "https://example.org"} },
		"name over the service cap": func(d *LeadFormDraft) { d.Name = long(257) },
		"blank description":         func(d *LeadFormDraft) { d.Description = "   " },
		"blank disclaimer":          func(d *LeadFormDraft) { d.LegalDisclaimer = " " },
	} {
		t.Run(name, func(t *testing.T) {
			d := validLeadFormDraft()
			mutate(&d)
			if _, err := NormalizeLeadFormDraft(d); !errors.Is(err, ErrLeadFormDraftInvalid) {
				t.Fatalf("NormalizeLeadFormDraft = %v, want ErrLeadFormDraftInvalid", err)
			}
		})
	}
}

// TestCreateLeadForm_WireBody pins the documented POST body for a full form, the defaults, the
// id from x-restli-id, and that optional parts left out are not sent.
func TestCreateLeadForm_WireBody(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if r.Method != http.MethodPost || r.URL.Path != "/leadForms" {
			t.Errorf("request = %s %s, want POST /leadForms", r.Method, r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		select {
		case bodyCh <- raw:
		default:
		}
		w.Header().Set("x-restli-id", "6755260984438374400")
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))
	d := validLeadFormDraft()
	req := true
	d.Questions = append(d.Questions,
		LeadFormQuestion{Type: LeadFormQuestionText, Question: "Talk topic?", MaxResponseLength: intPtr(200), ResponseRequired: &req},
		LeadFormQuestion{Type: LeadFormQuestionMultipleChoice, Question: "Attending?", Options: []string{"Yes", "No"}})
	d.Consents = []LeadFormConsent{{Text: "Email me about KubeCon", Required: false}}
	d.HiddenFields = []LeadFormHiddenField{{Name: "utm_campaign", Value: "{{CAMPAIGN_NAME}}"}}
	d.ThankYou = &LeadFormThankYou{Message: "Thanks!", LandingPageURL: "https://events.linuxfoundation.org/kubecon"}
	got, err := c.CreateLeadForm(context.Background(), d)
	if err != nil {
		t.Fatalf("CreateLeadForm: %v", err)
	}
	if got.ID != "6755260984438374400" || got.URN() != "urn:li:adForm:6755260984438374400" || got.State != "DRAFT" || got.Name != "KubeCon NA CFP interest" {
		t.Errorf("created = %+v", got)
	}
	want := `{"content":{"headline":{"localized":{"en_US":"Hear about the KubeCon CFP"}},` +
		`"legalInfo":{"consents":[{"checkRequired":false,"consent":{"localized":{"en_US":"Email me about KubeCon"}},"id":1}],"privacyPolicyUrl":"https://www.linuxfoundation.org/legal/privacy-policy"},` +
		`"postSubmissionInfo":{"callToAction":{"callToActionLabel":"VISIT_COMPANY_WEBSITE","callToActionTarget":{"landingPageUrl":"https://events.linuxfoundation.org/kubecon"}},"message":{"localized":{"en_US":"Thanks!"}}},` +
		`"questions":[{"name":"FIRST_NAME","predefinedField":"FIRST_NAME","question":{"localized":{"en_US":"First name"}},"questionDetails":{"textQuestionDetails":{}}},` +
		`{"name":"EMAIL","predefinedField":"EMAIL","question":{"localized":{"en_US":"Email"}},"questionDetails":{"textQuestionDetails":{}}},` +
		`{"name":"customQuestion1","question":{"localized":{"en_US":"Talk topic?"}},"questionDetails":{"textQuestionDetails":{"maxResponseLength":200}},"responseRequired":true},` +
		`{"name":"customQuestion2","question":{"localized":{"en_US":"Attending?"}},"questionDetails":{"multipleChoiceQuestionDetails":{"options":[{"id":1,"text":{"localized":{"en_US":"Yes"}}},{"id":2,"text":{"localized":{"en_US":"No"}}}]}}}]},` +
		`"creationLocale":{"country":"US","language":"en"},"hiddenFields":[{"name":"utm_campaign","value":"{{CAMPAIGN_NAME}}"}],` +
		`"name":"KubeCon NA CFP interest","owner":{"sponsoredAccount":"urn:li:sponsoredAccount:123456789"},"state":"DRAFT"}`
	var raw []byte
	select {
	case raw = <-bodyCh:
	case <-time.After(5 * time.Second):
		t.Fatal("the POST body never arrived")
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	if b, _ := json.Marshal(body); string(b) != want {
		t.Errorf("body =\n%s\nwant\n%s", b, want)
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Errorf("calls = %d, want 1", n)
	}
}

// TestCreateLeadForm_Outcomes pins send-once and the unconfirmed classification: a 429 or 5xx is
// not retried and may have created the form, as may a 2xx with no id; a 400 created nothing; a
// refused draft sends nothing.
func TestCreateLeadForm_Outcomes(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		id          string
		invalid     bool
		wantCalls   int32
		unconfirmed bool
	}{
		{"429 is not retried", http.StatusTooManyRequests, "", false, 1, true},
		{"500", http.StatusInternalServerError, "", false, 1, true},
		{"201 without an id", http.StatusCreated, "", false, 1, true},
		{"201 with a non-numeric id", http.StatusCreated, "abc", false, 1, true},
		{"400 is definite", http.StatusBadRequest, "", false, 1, false},
		{"invalid draft sends nothing", http.StatusCreated, "1", true, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&calls, 1)
				if tc.id != "" {
					w.Header().Set("x-restli-id", tc.id)
				}
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()), withRetryBaseDelay(0))
			d := validLeadFormDraft()
			if tc.invalid {
				d.PrivacyPolicyURL = ""
			}
			_, err := c.CreateLeadForm(context.Background(), d)
			if err == nil {
				t.Fatal("CreateLeadForm succeeded, want an error")
			}
			if got := IsOutcomeUnconfirmed(err); got != tc.unconfirmed {
				t.Errorf("IsOutcomeUnconfirmed(%v) = %v, want %v", err, got, tc.unconfirmed)
			}
			if tc.invalid && !errors.Is(err, ErrLeadFormDraftInvalid) {
				t.Errorf("err = %v, want ErrLeadFormDraftInvalid", err)
			}
			if n := atomic.LoadInt32(&calls); n != tc.wantCalls {
				t.Errorf("calls = %d, want %d", n, tc.wantCalls)
			}
		})
	}
}
