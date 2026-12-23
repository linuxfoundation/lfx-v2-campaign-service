// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// adGroupAddServer answers the three create mutates, each from its own status and body, and the
// final URL read with rows, recording every mutate path and body in order.
type adGroupAddServer struct {
	mu      sync.Mutex
	calls   []string
	bodies  []string
	answers map[string]struct {
		status int
		body   string
	}
	rows []string
}

func newAdGroupAddServer(t *testing.T) (*adGroupAddServer, *Client) {
	t.Helper()
	f := &adGroupAddServer{answers: map[string]struct {
		status int
		body   string
	}{
		"adGroups:mutate":        {0, `{"results":[{"resourceName":"customers/1234567890/adGroups/77"}]}`},
		"adGroupAds:mutate":      {0, `{"results":[{"resourceName":"customers/1234567890/adGroupAds/77~701"},{"resourceName":"customers/1234567890/adGroupAds/77~702"}]}`},
		"adGroupCriteria:mutate": {0, `{"results":[{"resourceName":"customers/1234567890/adGroupCriteria/77~901"}]}`},
	}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if writeAccountsToken(w, r) {
			return
		}
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		for path, a := range f.answers {
			if strings.HasSuffix(r.URL.Path, "/"+path) {
				f.mu.Lock()
				f.calls, f.bodies = append(f.calls, path), append(f.bodies, string(body))
				f.mu.Unlock()
				if a.status != 0 {
					w.WriteHeader(a.status)
				}
				_, _ = io.WriteString(w, a.body)
				return
			}
		}
		_, _ = io.WriteString(w, `{"results":[`+strings.Join(f.rows, ",")+`]}`)
	}))
	t.Cleanup(srv.Close)
	return f, newAccountsTestClient(t, srv)
}

func (f *adGroupAddServer) answer(path string, status int, body string) {
	f.answers[path] = struct {
		status int
		body   string
	}{status, body}
}

func (f *adGroupAddServer) sent() ([]string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...), append([]string(nil), f.bodies...)
}

func testAdGroupAddition() SearchAdGroupAddition {
	return SearchAdGroupAddition{
		Name:     "Topics",
		CPCBid:   1.5,
		Keywords: []Keyword{{Text: "cloud native training", MatchType: MatchTypePhrase}},
		Ads: []AdSpec{
			{Headlines: []string{"Learn Kubernetes", "Hands-on labs", "Register today"}, Descriptions: []string{"Two days of labs.", "Seats are limited."}},
			{Headlines: []string{"Cloud native skills", "Expert trainers", "Join us"}, Descriptions: []string{"Learn from maintainers.", "Book a seat."}},
		},
	}
}

func TestPlanSearchAdGroupAddition(t *testing.T) {
	p, err := PlanSearchAdGroupAddition(testAdGroupAddition())
	if err != nil || p.Name() != "Topics" || p.AdCount() != 2 || p.KeywordCount() != 1 || p.plan.cpcBidMicros != 1_500_000 {
		t.Fatalf("got %+v, %v", p, err)
	}
	refused := map[string]func(*SearchAdGroupAddition){
		"no name":                    func(a *SearchAdGroupAddition) { a.Name = "  " },
		"long name":                  func(a *SearchAdGroupAddition) { a.Name = strings.Repeat("x", maxAdGroupNameRunes+1) },
		"bad bid":                    func(a *SearchAdGroupAddition) { a.CPCBid = -1 },
		"no keywords":                func(a *SearchAdGroupAddition) { a.Keywords = nil },
		"bad keyword":                func(a *SearchAdGroupAddition) { a.Keywords = []Keyword{{Text: "x", MatchType: "FUZZY"}} },
		"no ads":                     func(a *SearchAdGroupAddition) { a.Ads = nil },
		"four ads":                   func(a *SearchAdGroupAddition) { a.Ads = make([]AdSpec, 4) },
		"bad headline":               func(a *SearchAdGroupAddition) { a.Ads[0].Headlines = []string{strings.Repeat("h", 31)} },
		"bad path":                   func(a *SearchAdGroupAddition) { a.Ads[0].Path1 = strings.Repeat("p", 16) },
		"two headlines (no padding)": func(a *SearchAdGroupAddition) { a.Ads[0].Headlines = []string{"One", "Two"} },
		"one description":            func(a *SearchAdGroupAddition) { a.Ads[1].Descriptions = []string{"Only one."} },
		"repeated keyword": func(a *SearchAdGroupAddition) {
			a.Keywords = []Keyword{{Text: "Cloud Native", MatchType: MatchTypePhrase}, {Text: " cloud native", MatchType: MatchTypePhrase}}
		},
	}
	for name, mutate := range refused {
		a := testAdGroupAddition()
		a.Ads = append([]AdSpec(nil), a.Ads...)
		mutate(&a)
		if _, err := PlanSearchAdGroupAddition(a); err == nil {
			t.Errorf("%s: want the plan refused", name)
		}
	}
}

func TestAddSearchAdGroup(t *testing.T) {
	plan, err := PlanSearchAdGroupAddition(testAdGroupAddition())
	if err != nil {
		t.Fatal(err)
	}
	const finalURL = "https://events.example.org/kubecon/?utm_source=google"

	t.Run("one group PAUSED, its ads ENABLED, its keywords, in that order", func(t *testing.T) {
		f, c := newAdGroupAddServer(t)
		group, steps, err := c.AddSearchAdGroup(context.Background(), "555", finalURL, plan)
		if err != nil {
			t.Fatalf("AddSearchAdGroup: %v", err)
		}
		if group.ID != "77" || group.Name != "Topics" || strings.Join(group.AdIDs, ",") != "701,702" || strings.Join(group.KeywordCriteriaIDs, ",") != "901" {
			t.Fatalf("group = %+v", group)
		}
		calls, bodies := f.sent()
		if strings.Join(calls, " ") != "adGroups:mutate adGroupAds:mutate adGroupCriteria:mutate" {
			t.Fatalf("calls = %v", calls)
		}
		if !strings.Contains(bodies[0], `"status":"PAUSED"`) || !strings.Contains(bodies[0], `"campaign":"customers/1234567890/campaigns/555"`) ||
			!strings.Contains(bodies[0], `"name":"Topics"`) || !strings.Contains(bodies[0], `"cpcBidMicros":1500000`) {
			t.Errorf("ad group create = %s", bodies[0])
		}
		if strings.Count(bodies[1], `"status":"ENABLED"`) != 2 || strings.Contains(bodies[1], `"status":"PAUSED"`) || !strings.Contains(bodies[1], `"finalUrls":["`+finalURL+`"]`) {
			t.Errorf("ad create = %s", bodies[1])
		}
		if len(steps) == 0 {
			t.Error("want the create's steps")
		}
	})

	t.Run("a definite refusal of the group creates nothing", func(t *testing.T) {
		f, c := newAdGroupAddServer(t)
		f.answer("adGroups:mutate", http.StatusBadRequest, `{"error":{"code":400,"status":"INVALID_ARGUMENT"}}`)
		_, _, err := c.AddSearchAdGroup(context.Background(), "555", finalURL, plan)
		if !errors.Is(err, ErrAdGroupAddRefused) || IsOutcomeUnconfirmed(err) {
			t.Fatalf("err = %v", err)
		}
		if calls, _ := f.sent(); len(calls) != 1 {
			t.Fatalf("calls = %v", calls)
		}
	})

	t.Run("a context done before the group mutate is not sent, and not unconfirmed", func(t *testing.T) {
		f, c := newAdGroupAddServer(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, _, err := c.AddSearchAdGroup(ctx, "555", finalURL, plan)
		if !errors.Is(err, ErrAdGroupAddNotSent) || IsOutcomeUnconfirmed(err) {
			t.Fatalf("err = %v", err)
		}
		if calls, _ := f.sent(); len(calls) != 0 {
			t.Fatalf("calls = %v", calls)
		}
	})

	t.Run("a 403 on the group is not called a refusal of it", func(t *testing.T) {
		f, c := newAdGroupAddServer(t)
		f.answer("adGroups:mutate", http.StatusForbidden, `{"error":{"code":403,"status":"PERMISSION_DENIED"}}`)
		_, _, err := c.AddSearchAdGroup(context.Background(), "555", finalURL, plan)
		if errors.Is(err, ErrAdGroupAddRefused) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("an ambiguous group create is unconfirmed with no id", func(t *testing.T) {
		f, c := newAdGroupAddServer(t)
		f.answer("adGroups:mutate", http.StatusBadGateway, `{}`)
		group, _, err := c.AddSearchAdGroup(context.Background(), "555", finalURL, plan)
		var inc *AdGroupAddIncompleteError
		if !errors.As(err, &inc) || !IsOutcomeUnconfirmed(err) || group.ID != "" || errors.Is(err, ErrAdGroupAddRefused) {
			t.Fatalf("group %+v, err %v", group, err)
		}
	})

	t.Run("a refused ad create leaves the group, reported incomplete", func(t *testing.T) {
		f, c := newAdGroupAddServer(t)
		f.answer("adGroupAds:mutate", http.StatusBadRequest, `{"error":{"code":400}}`)
		group, _, err := c.AddSearchAdGroup(context.Background(), "555", finalURL, plan)
		var inc *AdGroupAddIncompleteError
		if !errors.As(err, &inc) || group.ID != "77" || len(group.AdIDs) != 0 || errors.Is(err, ErrAdGroupAddRefused) {
			t.Fatalf("group %+v, err %v", group, err)
		}
		if calls, _ := f.sent(); len(calls) != 2 {
			t.Fatalf("calls = %v (no keywords after a failed ad create)", calls)
		}
	})

	t.Run("refused before any request", func(t *testing.T) {
		f, c := newAdGroupAddServer(t)
		for name, call := range map[string]func() error{
			"campaign id": func() error { _, _, e := c.AddSearchAdGroup(context.Background(), "x", finalURL, plan); return e },
			"final url":   func() error { _, _, e := c.AddSearchAdGroup(context.Background(), "555", "ftp://x", plan); return e },
			"empty plan": func() error {
				_, _, e := c.AddSearchAdGroup(context.Background(), "555", finalURL, SearchAdGroupPlan{})
				return e
			},
		} {
			if call() == nil {
				t.Errorf("%s: want refused", name)
			}
		}
		if calls, _ := f.sent(); len(calls) != 0 {
			t.Fatalf("calls = %v", calls)
		}
	})
}

func TestListCampaignSearchAdFinalURLs(t *testing.T) {
	row := func(campaign string, urls ...string) string {
		return `{"campaign":{"id":"` + campaign + `"},"adGroupAd":{"ad":{"finalUrls":["` + strings.Join(urls, `","`) + `"]}}}`
	}
	f, c := newAdGroupAddServer(t)
	f.rows = []string{row("555", "https://a.example/x"), row("555", "https://a.example/x", "https://b.example/")}
	got, err := c.ListCampaignSearchAdFinalURLs(context.Background(), "555")
	if err != nil || strings.Join(got, " ") != "https://a.example/x https://b.example/" {
		t.Fatalf("got %v, %v", got, err)
	}
	f.rows = []string{row("556", "https://a.example/x")}
	if _, err := c.ListCampaignSearchAdFinalURLs(context.Background(), "555"); err == nil {
		t.Fatal("want a row for another campaign refused")
	}
}

func TestPlanSearchAdGroupAddition_RefusalNamesTheRuleNotACampaignCreate(t *testing.T) {
	a := testAdGroupAddition()
	a.Ads = make([]AdSpec, 4)
	_, err := PlanSearchAdGroupAddition(a)
	if err == nil || strings.Contains(err.Error(), "campaign creation") || !strings.Contains(err.Error(), "limit 3") {
		t.Fatalf("err = %v", err)
	}
}
