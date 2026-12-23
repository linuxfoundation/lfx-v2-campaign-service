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
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func validConversionDraft() ConversionRuleDraft {
	return ConversionRuleDraft{Name: " KubeCon NA registration page ", Type: "KEY_PAGE_VIEW", ValueType: "NO_VALUE"}
}

// TestNormalizeConversionRuleDraft_Refusals pins that every documented value outside LinkedIn's
// lists, and every value / value_type mismatch, is refused rather than dropped or defaulted.
func TestNormalizeConversionRuleDraft_Refusals(t *testing.T) {
	val := &ConversionValue{Amount: "25.00", CurrencyCode: "USD"}
	rule := func(mt, mv string) [][]ConversionURLRule {
		return [][]ConversionURLRule{{{MatchType: mt, MatchValue: mv}}}
	}
	for name, mutate := range map[string]func(*ConversionRuleDraft){
		"no name":                func(d *ConversionRuleDraft) { d.Name = " " },
		"name over the cap":      func(d *ConversionRuleDraft) { d.Name = strings.Repeat("a", 257) },
		"name control character": func(d *ConversionRuleDraft) { d.Name = "a\nb" },
		"unknown type":           func(d *ConversionRuleDraft) { d.Type = "REGISTRATION" },
		"lowercase type":         func(d *ConversionRuleDraft) { d.Type = "lead" },
		"unknown attribution":    func(d *ConversionRuleDraft) { d.AttributionType = "FIRST_TOUCH" },
		"blank attribution":      func(d *ConversionRuleDraft) { d.AttributionType = " " },
		"post-click 14 days":     func(d *ConversionRuleDraft) { d.PostClickWindowDays = 14 },
		"post-click negative":    func(d *ConversionRuleDraft) { d.PostClickWindowDays = -7 },
		"view-through 90 days":   func(d *ConversionRuleDraft) { d.ViewThroughWindowDays = 90 },
		"no value type":          func(d *ConversionRuleDraft) { d.ValueType = "" },
		"unknown value type":     func(d *ConversionRuleDraft) { d.ValueType = "STATIC" },
		"value with NO_VALUE":    func(d *ConversionRuleDraft) { d.Value = val },
		"FIXED without a value":  func(d *ConversionRuleDraft) { d.ValueType = "FIXED" },
		"zero amount": func(d *ConversionRuleDraft) {
			d.ValueType, d.Value = "FIXED", &ConversionValue{Amount: "0.00", CurrencyCode: "USD"}
		},
		"negative amount": func(d *ConversionRuleDraft) {
			d.ValueType, d.Value = "FIXED", &ConversionValue{Amount: "-5", CurrencyCode: "USD"}
		},
		"amount not a number": func(d *ConversionRuleDraft) {
			d.ValueType, d.Value = "FIXED", &ConversionValue{Amount: "25 USD", CurrencyCode: "USD"}
		},
		"unknown currency": func(d *ConversionRuleDraft) {
			d.ValueType, d.Value = "DYNAMIC", &ConversionValue{Amount: "5", CurrencyCode: "ZZZ"}
		},
		"lowercase currency": func(d *ConversionRuleDraft) {
			d.ValueType, d.Value = "DYNAMIC", &ConversionValue{Amount: "5", CurrencyCode: "usd"}
		},
		"empty url rules":         func(d *ConversionRuleDraft) { d.URLRules = [][]ConversionURLRule{} },
		"empty url group":         func(d *ConversionRuleDraft) { d.URLRules = [][]ConversionURLRule{{}} },
		"eleven url groups":       func(d *ConversionRuleDraft) { d.URLRules = make([][]ConversionURLRule, 11) },
		"unknown match type":      func(d *ConversionRuleDraft) { d.URLRules = rule("REGEX", "example.org") },
		"blank match value":       func(d *ConversionRuleDraft) { d.URLRules = rule("EXACT", "  ") },
		"match value with scheme": func(d *ConversionRuleDraft) { d.URLRules = rule("STARTS_WITH", "https://example.org/register") },
		"match value over cap":    func(d *ConversionRuleDraft) { d.URLRules = rule("CONTAINS", strings.Repeat("a", 501)) },
	} {
		t.Run(name, func(t *testing.T) {
			d := validConversionDraft()
			mutate(&d)
			if _, err := NormalizeConversionRuleDraft(d); !errors.Is(err, ErrConversionRuleInvalid) {
				t.Fatalf("NormalizeConversionRuleDraft = %v, want ErrConversionRuleInvalid", err)
			}
		})
	}
}

// TestNormalizeConversionRuleDraft_Defaults pins LinkedIn's documented defaults and that a
// DYNAMIC rule may go without a value.
func TestNormalizeConversionRuleDraft_Defaults(t *testing.T) {
	d := validConversionDraft()
	d.ValueType = "DYNAMIC"
	got, err := NormalizeConversionRuleDraft(d)
	if err != nil {
		t.Fatalf("NormalizeConversionRuleDraft: %v", err)
	}
	if got.Name != "KubeCon NA registration page" || got.AttributionType != "LAST_TOUCH_BY_CAMPAIGN" ||
		got.PostClickWindowDays != 30 || got.ViewThroughWindowDays != 7 || got.Value != nil || got.URLRules != nil || got.Enabled != nil {
		t.Errorf("normalized = %+v", got)
	}
}

// conversionCreateServer answers the account read with currency ("" is a 500, and a three-digit
// status such as "401" is that status) and the POST with status and id, handing each POST body to
// the test on a channel.
func conversionCreateServer(t *testing.T, currency string, status int, id string) (*httptest.Server, *int32, *int32, chan []byte) {
	t.Helper()
	var gets, posts int32
	bodyCh := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/adAccounts/123456789":
			atomic.AddInt32(&gets, 1)
			if currency == "" {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if n, err := strconv.Atoi(currency); err == nil {
				w.WriteHeader(n)
				return
			}
			_, _ = io.WriteString(w, `{"id":123456789,"currency":"`+currency+`"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/conversions":
			atomic.AddInt32(&posts, 1)
			raw, _ := io.ReadAll(r.Body)
			select {
			case bodyCh <- raw:
			default:
			}
			if id != "" {
				w.Header().Set("x-restli-id", id)
			}
			w.WriteHeader(status)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &gets, &posts, bodyCh
}

// TestCreateConversionRule_WireBody pins the documented POST body for a full rule, the id from
// x-restli-id, and that the account's currency is read before a valued rule is sent.
func TestCreateConversionRule_WireBody(t *testing.T) {
	srv, gets, posts, bodyCh := conversionCreateServer(t, "USD", http.StatusCreated, "104012")
	c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))
	off := false
	d := ConversionRuleDraft{
		Name: "KubeCon NA registration", Type: "PURCHASE", AttributionType: "LAST_TOUCH_BY_CONVERSION",
		PostClickWindowDays: 7, ViewThroughWindowDays: 1, ValueType: "FIXED",
		Value: &ConversionValue{Amount: "25.00", CurrencyCode: "USD"}, Enabled: &off,
		URLRules: [][]ConversionURLRule{
			{{MatchType: "STARTS_WITH", MatchValue: "events.linuxfoundation.org/kubecon"}, {MatchType: "CONTAINS", MatchValue: "thank-you"}},
			{{MatchType: "EXACT", MatchValue: "events.linuxfoundation.org/done"}},
		},
	}
	got, err := c.CreateConversionRule(context.Background(), d)
	if err != nil {
		t.Fatalf("CreateConversionRule: %v", err)
	}
	if got.ID != "104012" || got.Name != "KubeCon NA registration" || got.Type != "PURCHASE" || got.Enabled {
		t.Errorf("created = %+v", got)
	}
	want := `{"account":"urn:li:sponsoredAccount:123456789","attributionType":"LAST_TOUCH_BY_CONVERSION","enabled":false,` +
		`"name":"KubeCon NA registration","postClickAttributionWindowSize":7,"type":"PURCHASE",` +
		`"urlMatchRuleExpression":[[{"matchType":"STARTS_WITH","matchValue":"events.linuxfoundation.org/kubecon"},{"matchType":"CONTAINS","matchValue":"thank-you"}],` +
		`[{"matchType":"EXACT","matchValue":"events.linuxfoundation.org/done"}]],` +
		`"value":{"amount":"25.00","currencyCode":"USD"},"valueType":"FIXED","viewThroughAttributionWindowSize":1}`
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
	if g, p := atomic.LoadInt32(gets), atomic.LoadInt32(posts); g != 1 || p != 1 {
		t.Errorf("gets, posts = %d, %d, want 1, 1", g, p)
	}
}

// TestCreateConversionRule_Outcomes pins send-once and the classification: a 429 or 5xx is not
// retried and may have created the rule, as may a 2xx with no usable id; a 400 created nothing;
// an invalid rule, a value in another currency and an unreadable currency send no POST; a rule
// without a value reads no currency.
func TestCreateConversionRule_Outcomes(t *testing.T) {
	fixed := func(code string) func(*ConversionRuleDraft) {
		return func(d *ConversionRuleDraft) {
			d.ValueType, d.Value = "FIXED", &ConversionValue{Amount: "10", CurrencyCode: code}
		}
	}
	for _, tc := range []struct {
		name        string
		currency    string
		status      int
		id          string
		mutate      func(*ConversionRuleDraft)
		wantGets    int32
		wantPosts   int32
		unconfirmed bool
		wantErr     error
	}{
		{"429 is not retried", "USD", http.StatusTooManyRequests, "", nil, 0, 1, true, nil},
		{"500", "USD", http.StatusInternalServerError, "", nil, 0, 1, true, nil},
		{"201 without an id", "USD", http.StatusCreated, "", nil, 0, 1, true, nil},
		{"201 with a non-numeric id", "USD", http.StatusCreated, "abc", nil, 0, 1, true, nil},
		{"400 is definite", "USD", http.StatusBadRequest, "", nil, 0, 1, false, nil},
		{"invalid rule sends nothing", "USD", http.StatusCreated, "1", func(d *ConversionRuleDraft) { d.PostClickWindowDays = 14 }, 0, 0, false, ErrConversionRuleInvalid},
		{"another currency sends no POST", "EUR", http.StatusCreated, "1", fixed("USD"), 1, 0, false, ErrConversionRuleInvalid},
		{"unreadable currency sends no POST", "", http.StatusCreated, "1", fixed("USD"), 1, 0, false, ErrConversionCurrencyUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, gets, posts, _ := conversionCreateServer(t, tc.currency, tc.status, tc.id)
			c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()), withRetryBaseDelay(0))
			d := validConversionDraft()
			if tc.mutate != nil {
				tc.mutate(&d)
			}
			_, err := c.CreateConversionRule(context.Background(), d)
			if err == nil {
				t.Fatal("CreateConversionRule succeeded, want an error")
			}
			if got := IsOutcomeUnconfirmed(err); got != tc.unconfirmed {
				t.Errorf("IsOutcomeUnconfirmed(%v) = %v, want %v", err, got, tc.unconfirmed)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Errorf("err = %v, want %v", err, tc.wantErr)
			}
			if g, p := atomic.LoadInt32(gets), atomic.LoadInt32(posts); p != tc.wantPosts || (tc.wantGets == 0 && g != 0) || (tc.wantGets > 0 && g < 1) {
				t.Errorf("gets, posts = %d, %d, want %d, %d", g, p, tc.wantGets, tc.wantPosts)
			}
		})
	}
}

// TestCreateConversionRule_CurrencyReadConnectionFailure pins that a currency read refused on the
// connection (a 401) or definitely (a 403, a token without the scope) is returned as it is, not as
// the retryable ErrConversionCurrencyUnknown, and that no POST is sent.
func TestCreateConversionRule_CurrencyReadConnectionFailure(t *testing.T) {
	for _, tc := range []struct {
		status string
		want   error
	}{
		{"401", ErrCredentialsExpired},
		{"403", nil},
	} {
		t.Run(tc.status, func(t *testing.T) {
			srv, _, posts, _ := conversionCreateServer(t, tc.status, http.StatusCreated, "1")
			c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()), withRetryBaseDelay(0))
			d := validConversionDraft()
			d.ValueType, d.Value = "FIXED", &ConversionValue{Amount: "10", CurrencyCode: "USD"}
			_, err := c.CreateConversionRule(context.Background(), d)
			if err == nil || errors.Is(err, ErrConversionCurrencyUnknown) || IsOutcomeUnconfirmed(err) {
				t.Fatalf("err = %v, want the read's own error, neither currency-unknown nor unconfirmed", err)
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
			if p := atomic.LoadInt32(posts); p != 0 {
				t.Errorf("posts = %d, want 0", p)
			}
		})
	}
}
