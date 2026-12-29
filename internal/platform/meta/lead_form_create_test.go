// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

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
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

const (
	leadFormUserToken = "EAAuserCANARYtokenAAAAAAAAAA"
	leadFormPageTok   = "EAApageCANARYtokenBBBBBBBBBB"
	leadFormPageID    = "987654321"
)

func validLeadForm() LeadFormSpec {
	return LeadFormSpec{
		Name:             " KubeCon NA CFP interest ",
		PrivacyPolicyURL: "https://www.linuxfoundation.org/legal/privacy-policy",
		Questions:        []LeadFormQuestion{{PredefinedField: "FIRST_NAME"}, {PredefinedField: "EMAIL"}},
	}
}

// Every rule is a refusal, never a trim to fit or a dropped input, and names no caller value.
func TestNormalizeLeadFormSpec_Refusals(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a", n) }
	choice := func(opts ...string) LeadFormQuestion {
		return LeadFormQuestion{Type: LeadFormQuestionMultipleChoice, Label: "Q", Options: opts}
	}
	intro := func(in LeadFormIntro) func(*LeadFormSpec) { return func(f *LeadFormSpec) { f.Intro = &in } }
	disclaimer := func(in LeadFormDisclaimer) func(*LeadFormSpec) {
		return func(f *LeadFormSpec) { f.Disclaimer = &in }
	}
	thanks := func(in LeadFormThankYou) func(*LeadFormSpec) { return func(f *LeadFormSpec) { f.ThankYou = &in } }
	add := func(qs ...LeadFormQuestion) func(*LeadFormSpec) {
		return func(f *LeadFormSpec) { f.Questions = append(f.Questions, qs...) }
	}
	text := LeadFormQuestion{Type: LeadFormQuestionText, Label: "Why?"}
	const site = "https://example.org"

	for name, tc := range map[string]struct {
		mutate func(*LeadFormSpec)
		want   string
	}{
		"no name":                {func(f *LeadFormSpec) { f.Name = " " }, "name must be"},
		"name over the cap":      {func(f *LeadFormSpec) { f.Name = long(257) }, "name must be"},
		"control character":      {func(f *LeadFormSpec) { f.Name = "a\x00b" }, "control characters"},
		"unknown locale":         {func(f *LeadFormSpec) { f.Locale = "en_US" }, "locale must be"},
		"no privacy link":        {func(f *LeadFormSpec) { f.PrivacyPolicyURL = " " }, "privacy_policy_url is required"},
		"http privacy link":      {func(f *LeadFormSpec) { f.PrivacyPolicyURL = "http://example.org/p" }, "https"},
		"privacy link userinfo":  {func(f *LeadFormSpec) { f.PrivacyPolicyURL = "https://u:p@example.org" }, "credentials"},
		"privacy link no host":   {func(f *LeadFormSpec) { f.PrivacyPolicyURL = "https://:443/p" }, "valid URL"},
		"privacy link bad query": {func(f *LeadFormSpec) { f.PrivacyPolicyURL = "https://example.org/?a=%zz" }, "query"},
		"privacy link too long":  {func(f *LeadFormSpec) { f.PrivacyPolicyURL = "https://example.org/" + long(2000) }, "at most 2000"},
		"link text over 70":      {func(f *LeadFormSpec) { f.PrivacyPolicyText = long(71) }, "privacy_policy_link_text"},
		"blank link text":        {func(f *LeadFormSpec) { f.PrivacyPolicyText = " " }, "privacy_policy_link_text"},
		"follow-up http":         {func(f *LeadFormSpec) { f.FollowUpURL = "http://example.org" }, "follow_up_url"},
		"follow-up blank":        {func(f *LeadFormSpec) { f.FollowUpURL = " " }, "follow_up_url"},

		"no questions":        {func(f *LeadFormSpec) { f.Questions = nil }, "1 to 12"},
		"thirteen questions":  {add(make([]LeadFormQuestion, 11)...), "1 to 12"},
		"no contact field":    {func(f *LeadFormSpec) { f.Questions = f.Questions[:1] }, "at least one of EMAIL"},
		"four custom":         {add(text, text, text, text), "at most 3 custom"},
		"unknown predefined":  {add(LeadFormQuestion{PredefinedField: "GENDER"}), "predefined_field must be"},
		"repeated predefined": {add(LeadFormQuestion{PredefinedField: "EMAIL"}), "already asked"},
		"predefined label":    {add(LeadFormQuestion{PredefinedField: "CITY", Label: "Town"}), "label"},
		"predefined options":  {add(LeadFormQuestion{PredefinedField: "CITY", Options: []string{"a", "b"}}), "options"},
		"field and type":      {add(LeadFormQuestion{PredefinedField: "CITY", Type: "text"}), "not both"},
		"no field or type":    {add(LeadFormQuestion{Label: "Q"}), "needs a predefined_field"},
		"no label":            {add(LeadFormQuestion{Type: "text"}), "label must be"},
		"label over the cap":  {add(LeadFormQuestion{Type: "text", Label: long(101)}), "label must be"},
		"text with options":   {add(LeadFormQuestion{Type: "text", Label: "Q", Options: []string{"a", "b"}}), "options"},
		"one option":          {add(choice("a")), "2 to 15"},
		"sixteen options":     {add(choice(strings.Split(long(16), "")...)), "2 to 15"},
		"option over the cap": {add(choice("a", long(101))), "options[1]"},
		"repeated option":     {add(choice("Yes", "yes")), "repeats"},

		"intro no title":        {intro(LeadFormIntro{Content: []string{"a"}}), "intro.title"},
		"intro bad style":       {intro(LeadFormIntro{Title: "T", Style: "GRID", Content: []string{"a"}}), "intro.style"},
		"intro no content":      {intro(LeadFormIntro{Title: "T"}), "1 to 5 lines"},
		"intro six lines":       {intro(LeadFormIntro{Title: "T", Content: strings.Split("abcdef", "")}), "1 to 5 lines"},
		"intro line too long":   {intro(LeadFormIntro{Title: "T", Content: []string{long(301)}}), "intro.content[0]"},
		"intro button too long": {intro(LeadFormIntro{Title: "T", Content: []string{"a"}, ButtonText: long(31)}), "intro.button_text"},

		"disclaimer no title":      {disclaimer(LeadFormDisclaimer{Body: "B"}), "disclaimer.title"},
		"disclaimer no body":       {disclaimer(LeadFormDisclaimer{Title: "T"}), "disclaimer.body"},
		"disclaimer body too long": {disclaimer(LeadFormDisclaimer{Title: "T", Body: long(2001)}), "disclaimer.body"},
		"six consents":             {disclaimer(LeadFormDisclaimer{Title: "T", Body: "B", Consents: make([]LeadFormConsent, 6)}), "at most 5"},
		"consent too long":         {disclaimer(LeadFormDisclaimer{Title: "T", Body: "B", Consents: []LeadFormConsent{{Text: long(501)}}}), "consents[0].text"},

		"thank-you no title":         {thanks(LeadFormThankYou{ButtonType: "NONE"}), "thank_you.title"},
		"thank-you message too long": {thanks(LeadFormThankYou{Title: "T", ButtonType: "NONE", Message: long(301)}), "thank_you.message"},
		"thank-you no button type":   {thanks(LeadFormThankYou{Title: "T"}), "button_type"},
		"thank-you other button":     {thanks(LeadFormThankYou{Title: "T", ButtonType: "CALL_BUSINESS"}), "button_type"},
		"website without link":       {thanks(LeadFormThankYou{Title: "T", ButtonType: "VIEW_WEBSITE", ButtonText: "Go"}), "website_url is required"},
		"website without text":       {thanks(LeadFormThankYou{Title: "T", ButtonType: "VIEW_WEBSITE", WebsiteURL: site}), "button_text"},
		"no button with link":        {thanks(LeadFormThankYou{Title: "T", ButtonType: "NONE", WebsiteURL: site}), "used only with"},
	} {
		t.Run(name, func(t *testing.T) {
			f := validLeadForm()
			tc.mutate(&f)
			_, err := NormalizeLeadFormSpec(f)
			if !errors.Is(err, ErrLeadFormInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want ErrLeadFormInvalid containing %q", err, tc.want)
			}
		})
	}
}

// leadFormCreateServer answers the Page read with page and the form create with post, and records both.
type leadFormCreateServer struct {
	*httptest.Server
	mu    sync.Mutex
	gets  int
	posts int
	auth  []string
	body  string
	urls  []string
}

func newLeadFormCreateServer(t *testing.T, page string, post http.HandlerFunc) *leadFormCreateServer {
	t.Helper()
	s := &leadFormCreateServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.auth = append(s.auth, r.Header.Get("Authorization"))
		s.urls = append(s.urls, r.Method+" "+r.URL.String())
		if r.Method == http.MethodPost {
			s.posts++
			s.body = string(raw)
		} else {
			s.gets++
		}
		s.mu.Unlock()
		if r.Method == http.MethodPost {
			post(w, r)
			return
		}
		_, _ = io.WriteString(w, page)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *leadFormCreateServer) counts() (gets, posts int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gets, s.posts
}

// sent is every request line so far and the last body.
func (s *leadFormCreateServer) sent() (urls []string, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.urls...), string(s.body)
}

func (s *leadFormCreateServer) client(opts ...Option) *Client {
	return NewClient(Credentials{AccessToken: leadFormUserToken}, AccountConfig{AccountID: "act_1", PageID: leadFormPageID},
		append([]Option{WithBaseURL(s.URL), withRetryBaseDelay(time.Millisecond)}, opts...)...)
}

func goodPage() string {
	return fmt.Sprintf(`{"id":%q,"access_token":%q,"leadgen_tos_accepted":true}`, leadFormPageID, leadFormPageTok)
}

func leadFormReply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// The full and the smallest form send exactly the documented JSON; the Page read uses the
// connection's token and the POST only the Page's, in the header.
func TestCreateLeadForm_WireBody(t *testing.T) {
	full := validLeadForm()
	full.Locale = "DE_DE"
	full.PrivacyPolicyText = "Privacy policy"
	full.FollowUpURL = "https://example.org/next"
	full.OptimizedForQuality = true
	full.Questions = append(full.Questions,
		LeadFormQuestion{Type: LeadFormQuestionText, Label: "Talk topic?"},
		LeadFormQuestion{Type: LeadFormQuestionMultipleChoice, Label: "Attending?", Options: []string{"Yes", "No"}})
	full.Intro = &LeadFormIntro{Title: "CFP", Style: LeadFormIntroList, Content: []string{"One", "Two"}, ButtonText: "Continue"}
	full.Disclaimer = &LeadFormDisclaimer{Title: "Updates", Body: "Unsubscribe any time.",
		Consents: []LeadFormConsent{{Text: "Email me"}, {Text: "I agree", Required: true}}}
	full.ThankYou = &LeadFormThankYou{Title: "Thanks", Message: "Bye", ButtonType: LeadFormButtonViewWebsite, ButtonText: "See it", WebsiteURL: "https://example.org"}

	plain := validLeadForm()
	plain.ThankYou = &LeadFormThankYou{Title: "Thanks", ButtonType: LeadFormButtonNone}

	for _, tc := range []struct {
		name string
		form LeadFormSpec
		want string
	}{
		{"full", full, `{"block_display_for_non_targeted_viewer":true,` +
			`"context_card":{"button_text":"Continue","content":["One","Two"],"style":"LIST_STYLE","title":"CFP"},` +
			`"custom_disclaimer":{"body":{"text":"Unsubscribe any time."},"checkboxes":[` +
			`{"is_checked_by_default":false,"is_required":false,"key":"consent_1","text":"Email me"},` +
			`{"is_checked_by_default":false,"is_required":true,"key":"consent_2","text":"I agree"}],"title":"Updates"},` +
			`"follow_up_action_url":"https://example.org/next","is_optimized_for_quality":true,"locale":"DE_DE","name":"KubeCon NA CFP interest",` +
			`"privacy_policy":{"link_text":"Privacy policy","url":"https://www.linuxfoundation.org/legal/privacy-policy"},` +
			`"questions":[{"type":"FIRST_NAME"},{"type":"EMAIL"},{"key":"custom_question_1","label":"Talk topic?","type":"CUSTOM"},` +
			`{"key":"custom_question_2","label":"Attending?","options":[{"key":"option_1","value":"Yes"},{"key":"option_2","value":"No"}],"type":"CUSTOM"}],` +
			`"thank_you_page":{"body":"Bye","button_text":"See it","button_type":"VIEW_WEBSITE","title":"Thanks","website_url":"https://example.org"}}`},
		{"smallest", plain, `{"block_display_for_non_targeted_viewer":true,"is_optimized_for_quality":false,"locale":"EN_US","name":"KubeCon NA CFP interest",` +
			`"privacy_policy":{"url":"https://www.linuxfoundation.org/legal/privacy-policy"},"questions":[{"type":"FIRST_NAME"},{"type":"EMAIL"}],` +
			`"thank_you_page":{"button_type":"NONE","title":"Thanks"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newLeadFormCreateServer(t, goodPage(), leadFormReply(http.StatusOK, `{"id":"1234567890123456"}`))
			c := s.client()
			got, err := c.CreateLeadForm(context.Background(), tc.form)
			if err != nil {
				t.Fatalf("CreateLeadForm: %v", err)
			}
			if *got != (CreatedLeadForm{ID: "1234567890123456", Name: "KubeCon NA CFP interest"}) {
				t.Errorf("created = %+v", got)
			}
			if id, err := NormalizeLeadForm("leads", got.ID); err != nil || id != got.ID {
				t.Errorf("the id is not one metaConfig.leadFormId takes: %q, %v", id, err)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.body != tc.want {
				t.Errorf("body =\n%s\nwant\n%s", s.body, tc.want)
			}
			wantURLs := []string{"GET /987654321?fields=id,access_token,leadgen_tos_accepted", "POST /987654321/leadgen_forms"}
			if fmt.Sprint(s.urls) != fmt.Sprint(wantURLs) {
				t.Errorf("requests = %v, want %v", s.urls, wantURLs)
			}
			if fmt.Sprint(s.auth) != fmt.Sprint([]string{"Bearer " + leadFormUserToken, "Bearer " + leadFormPageTok}) {
				t.Errorf("Authorization headers = %v, want the connection's token then the Page's", s.auth)
			}
			if c.creds.AccessToken != leadFormUserToken {
				t.Error("the client kept the Page token")
			}
		})
	}
}

// A Page read that does not give this Page's token, or says the terms were not accepted, sends no POST.
func TestCreateLeadForm_PageRefusals(t *testing.T) {
	tok := fmt.Sprintf(`"access_token":%q`, leadFormPageTok)
	for _, tc := range []struct{ name, page, want string }{
		{"another page", `{"id":"111",` + tok + `}`, "different Page"},
		{"no page id", `{` + tok + `}`, "different Page"},
		{"no token", `{"id":"987654321"}`, "no Page access token"},
		{"blank token", `{"id":"987654321","access_token":" "}`, "no Page access token"},
		{"unusable token", `{"id":"987654321","access_token":"a\nb"}`, "cannot be used"},
		{"terms not accepted", `{"id":"987654321",` + tok + `,"leadgen_tos_accepted":false}`, "lead ads terms"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newLeadFormCreateServer(t, tc.page, leadFormReply(http.StatusOK, `{"id":"1"}`))
			_, err := s.client().CreateLeadForm(context.Background(), validLeadForm())
			msg, ok := domain.AsPreflightRefusal(err)
			if !ok || !strings.Contains(msg, tc.want) || IsOutcomeUnconfirmed(err) {
				t.Fatalf("err = %v, want a refusal containing %q", err, tc.want)
			}
			if _, posts := s.counts(); posts != 0 {
				t.Errorf("posts = %d, want none", posts)
			}
		})
	}
	// Terms Meta does not report are not a refusal.
	for _, page := range []string{`{"id":"987654321",` + tok + `}`, `{"id":"987654321",` + tok + `,"leadgen_tos_accepted":null}`} {
		s := newLeadFormCreateServer(t, page, leadFormReply(http.StatusOK, `{"id":"1"}`))
		if _, err := s.client().CreateLeadForm(context.Background(), validLeadForm()); err != nil {
			t.Errorf("page %s: %v", page, err)
		}
	}
}

// A failed Page read is never the "may exist" class, whatever its status, and sends no POST.
func TestCreateLeadForm_PageReadFailures(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		definite bool
		want     string
	}{
		{"expired token", 400, `{"error":{"message":"m","code":190,"error_subcode":463}}`, true, "(HTTP 400, code 190, subcode 463)"},
		{"not Meta's envelope", 403, `<html>`, false, "(HTTP 403)"},
		{"server error", 500, `{}`, false, "(HTTP 500)"},
		{"malformed 200", 200, `{"id":`, false, "no form was created"},
		{"repeated key", 200, `{"id":"987654321","access_token":"a","access_token":"b"}`, false, "no form was created"},
		{"wrong type", 200, `{"id":"987654321","access_token":123456789}`, false, "no form was created"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			posts := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts++
				}
				leadFormReply(tc.status, tc.body)(w, r)
			}))
			_, err := (&leadFormCreateServer{Server: srv}).client().CreateLeadForm(context.Background(), validLeadForm())
			srv.Close()
			var nc *LeadFormNotCreatedError
			if !errors.As(err, &nc) || nc.Definite != tc.definite || !strings.Contains(nc.Error(), tc.want) || IsOutcomeUnconfirmed(err) {
				t.Fatalf("err = %v, want a not-created error (definite %v) containing %q", err, tc.definite, tc.want)
			}
			if posts != 0 {
				t.Errorf("posts = %d, want none", posts)
			}
		})
	}
}

// Exactly one POST whatever Meta answers, and only Meta's own definite refusal is not "may exist".
func TestCreateLeadForm_Outcomes(t *testing.T) {
	hangUp := func(w http.ResponseWriter, _ *http.Request) {
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = conn.Close()
		}
	}
	for _, tc := range []struct {
		name        string
		post        http.HandlerFunc
		unconfirmed bool
	}{
		{"429", leadFormReply(429, `{"error":{"message":"slow","code":4}}`), true},
		{"400 rate limit", leadFormReply(400, `{"error":{"message":"slow","code":613}}`), true},
		{"400 Page rate limit", leadFormReply(400, `{"error":{"message":"slow","code":80001}}`), true},
		{"400 lead form rate limit", leadFormReply(400, `{"error":{"message":"slow","code":80005}}`), true},
		{"400 transient", leadFormReply(400, `{"error":{"message":"m","code":100,"is_transient":true}}`), true},
		{"400 not Meta's envelope", leadFormReply(400, `<html>`), true},
		{"500", leadFormReply(500, `{"error":{"message":"m","code":2}}`), true},
		{"302", leadFormReply(302, ``), true},
		{"connection dropped", hangUp, true},
		{"malformed 200", leadFormReply(200, `{"id":`), true},
		{"200 without an id", leadFormReply(200, `{}`), true},
		{"200 with a non-numeric id", leadFormReply(200, `{"id":"abc"}`), true},
		{"200 with two ids", leadFormReply(200, `{"id":"1","id":"2"}`), true},
		{"400 refused", leadFormReply(400, `{"error":{"message":"m","code":100,"error_subcode":33}}`), false},
		{"403 refused", leadFormReply(403, `{"error":{"message":"m","code":200}}`), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newLeadFormCreateServer(t, goodPage(), tc.post)
			_, err := s.client().CreateLeadForm(context.Background(), validLeadForm())
			if err == nil {
				t.Fatal("CreateLeadForm succeeded, want an error")
			}
			if got := IsOutcomeUnconfirmed(err); got != tc.unconfirmed {
				t.Errorf("IsOutcomeUnconfirmed(%v) = %v, want %v", err, got, tc.unconfirmed)
			}
			var ae *APIError
			if !tc.unconfirmed && !errors.As(err, &ae) {
				t.Errorf("err = %T, want Meta's *APIError", err)
			}
			if _, posts := s.counts(); posts != 1 {
				t.Errorf("posts = %d, want exactly 1", posts)
			}
		})
	}
	t.Run("timeout", func(t *testing.T) {
		release := make(chan struct{})
		s := newLeadFormCreateServer(t, goodPage(), func(http.ResponseWriter, *http.Request) { <-release })
		defer close(release)
		_, err := s.client(WithHTTPClient(&http.Client{Timeout: 300 * time.Millisecond})).CreateLeadForm(context.Background(), validLeadForm())
		if _, posts := s.counts(); !IsOutcomeUnconfirmed(err) || posts != 1 {
			t.Errorf("err = %v, posts = %d; want an unconfirmed outcome and one POST", err, posts)
		}
	})
	t.Run("invalid form sends nothing", func(t *testing.T) {
		s := newLeadFormCreateServer(t, goodPage(), leadFormReply(200, `{"id":"1"}`))
		f := validLeadForm()
		f.PrivacyPolicyURL = ""
		_, err := s.client().CreateLeadForm(context.Background(), f)
		if gets, posts := s.counts(); !errors.Is(err, ErrLeadFormInvalid) || gets+posts != 0 {
			t.Errorf("err = %v, requests = %d", err, gets+posts)
		}
	})
}

// No error text carries either token, or a part of one, however Meta or a proxy echoes it.
func TestCreateLeadForm_NoTokenInErrors(t *testing.T) {
	echo := func(format string) string {
		return strings.ReplaceAll(format, "TOKENS", leadFormPageTok+" "+leadFormUserToken+" "+leadFormPageTok[:14])
	}
	assertClean := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("want an error")
		}
		for e := err; e != nil; e = errors.Unwrap(e) {
			if text := fmt.Sprintf("%v %+v %#v", e, e, e); strings.Contains(text, "CANARY") {
				t.Errorf("a token is in %s", text)
			}
		}
	}
	bodies := map[string]struct {
		status int
		body   string
	}{
		"graph message":     {400, echo(`{"error":{"message":"bad TOKENS","type":"TOKENS","fbtrace_id":"TOKENS","code":100}}`)},
		"blame fields":      {400, echo(`{"error":{"message":"m","code":100,"error_data":{"blame_field_specs":[["TOKENS"]]}}}`)},
		"proxy page":        {502, echo(`<html>Authorization: Bearer TOKENS</html>`)},
		"undecodable 200":   {200, echo(`{"id":{"access_token":"TOKENS"}}`)},
		"token as id":       {200, echo(`{"id":"TOKENS"}`)},
		"token as a number": {200, echo(`{"id":"987654321","access_token":TOKENS}`)},
		"repeated token":    {200, echo(`{"id":"987654321","TOKENS":1,"TOKENS":2}`)},
	}
	for name, b := range bodies {
		t.Run("post/"+name, func(t *testing.T) {
			s := newLeadFormCreateServer(t, goodPage(), leadFormReply(b.status, b.body))
			_, err := s.client().CreateLeadForm(context.Background(), validLeadForm())
			if _, posts := s.counts(); posts != 1 {
				t.Fatalf("posts = %d, want 1", posts)
			}
			assertClean(t, err)
		})
		t.Run("page read/"+name, func(t *testing.T) {
			srv := httptest.NewServer(leadFormReply(b.status, b.body))
			defer srv.Close()
			_, err := (&leadFormCreateServer{Server: srv}).client().CreateLeadForm(context.Background(), validLeadForm())
			assertClean(t, err)
		})
	}
	// net/http quotes a malformed response line in its error.
	t.Run("malformed response line", func(t *testing.T) {
		s := newLeadFormCreateServer(t, goodPage(), func(w http.ResponseWriter, _ *http.Request) {
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				_, _ = io.WriteString(conn, leadFormPageTok+"\r\n\r\n")
				_ = conn.Close()
			}
		})
		_, err := s.client().CreateLeadForm(context.Background(), validLeadForm())
		assertClean(t, err)
		if !IsOutcomeUnconfirmed(err) {
			t.Errorf("err = %v, want unconfirmed", err)
		}
	})
	// The created form carries neither token.
	s := newLeadFormCreateServer(t, goodPage(), leadFormReply(200, `{"id":"1"}`))
	got, err := s.client().CreateLeadForm(context.Background(), validLeadForm())
	if b, _ := json.Marshal(got); err != nil || strings.Contains(string(b), "CANARY") {
		t.Errorf("created = %s, err = %v", b, err)
	}
}
