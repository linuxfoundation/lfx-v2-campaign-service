// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// spendCapServer answers a create on an account in currency, capturing the campaign and ad set
// bodies; offset 0 on the client makes the create derive the minor-unit scale from currency.
func spendCapServer(t *testing.T, currency string, campaignCap, adsetCap *bodyCapture) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/act_777/publisher_block_lists":
			_, _ = io.WriteString(w, `{"data":[{"id":"111","name":"Gambling sites"},{"id":"222","name":"Unrelated news"}]}`)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/act_777"):
			_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"`+currency+`"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/campaigns"):
			campaignCap.set(decodeBody(t, r))
			_, _ = io.WriteString(w, `{"id":"120100000000123"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/adsets"):
			adsetCap.set(decodeBody(t, r))
			_, _ = io.WriteString(w, `{"id":"120200000000456"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/adcreatives"):
			_, _ = io.WriteString(w, `{"id":"creative_1"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/ads"):
			_, _ = io.WriteString(w, `{"id":"ad_1"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func f64p(v float64) *float64 { return &v }

// The spend cap reaches the CAMPAIGN in the account currency's minor units (cents for USD, whole
// yen for JPY), never the ad set; without one the campaign carries no spend_cap.
func TestCreateCampaign_SpendCapReachesTheCampaign(t *testing.T) {
	for _, tc := range []struct {
		name, currency string
		cap            *float64
		want           any
	}{
		{"none", "USD", nil, nil},
		{"USD minimum", "USD", f64p(100), float64(10000)},
		{"USD with cents", "USD", f64p(250.5), float64(25050)},
		{"JPY whole units", "JPY", f64p(20000), float64(20000)},
		{"EUR under 100 is left to Meta", "EUR", f64p(90), float64(9000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			campaignCap, adsetCap := newBodyCapture(), newBodyCapture()
			srv := spendCapServer(t, tc.currency, campaignCap, adsetCap)
			in := metaFieldInput()
			in.SpendCap = tc.cap
			if _, err := biddingClient(srv.URL, 0).CreateCampaign(context.Background(), in); err != nil {
				t.Fatalf("CreateCampaign: %v", err)
			}
			got, has := campaignCap.get()["spend_cap"]
			if (tc.want == nil) == has || (has && got != tc.want) {
				t.Fatalf("campaign spend_cap = %#v (present %v), want %#v", got, has, tc.want)
			}
			if _, onAdSet := adsetCap.get()["spend_cap"]; onAdSet {
				t.Fatal("spend_cap must not be sent on the ad set")
			}
		})
	}
}

// A cap that is not positive is refused before any request; one under 100 USD on a USD account,
// or finer than a minor unit, is refused after the account read and before any write.
func TestCreateCampaign_SpendCapRefusalsCreateNothing(t *testing.T) {
	for _, tc := range []struct {
		name, currency string
		cap            float64
		want           string
	}{
		{"zero", "USD", 0, "metaConfig.spendCap: must be a positive amount"},
		{"negative", "USD", -5, "metaConfig.spendCap: must be a positive amount"},
		{"under the USD minimum", "USD", 99.99, "metaConfig.spendCap: 99.99 is under Meta's minimum of 100 USD"},
		{"Meta's remove-the-cap value", "USD", 9223372036854.78, "is at or above the value Meta reads as \"no spend cap\""},
		{"above Meta's remove-the-cap value", "JPY", 922337203685479, "is at or above the value Meta reads as \"no spend cap\""},
		{"finer than a yen", "JPY", 20000.5, "metaConfig.spendCap: 20000.5 is finer than the ad account currency's smallest unit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var writes []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method != http.MethodGet {
					mu.Lock()
					writes = append(writes, r.URL.Path)
					mu.Unlock()
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"`+tc.currency+`"}`)
			}))
			defer srv.Close()
			in := metaFieldInput()
			in.SpendCap = f64p(tc.cap)
			res, err := biddingClient(srv.URL, 0).CreateCampaign(context.Background(), in)
			var refusal *domain.PreflightRefusal
			if res != nil || !errors.As(err, &refusal) || !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CreateCampaign = %+v, %v; want a config-invalid refusal containing %q", res, err, tc.want)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(writes) != 0 {
				t.Fatalf("writes = %v, want none", writes)
			}
		})
	}
}

// The brand-safety block reaches the AD SET's targeting spec, normalized; without one the
// targeting carries neither field.
func TestCreateCampaign_BrandSafetyReachesTheAdSetTargeting(t *testing.T) {
	campaignCap, adsetCap := newBodyCapture(), newBodyCapture()
	srv := spendCapServer(t, "USD", campaignCap, adsetCap)
	in := metaFieldInput()
	in.BrandSafety = &BrandSafety{
		ContentFilterLevels:      []string{" facebook_strict", "AN_RELAXED", "FACEBOOK_STRICT"},
		ExcludedPublisherListIDs: []string{"111", " 222 ", "111"},
	}
	if _, err := biddingClient(srv.URL, 0).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	targeting, _ := adsetCap.get()["targeting"].(map[string]any)
	if got, want := targeting["brand_safety_content_filter_levels"], []any{"FACEBOOK_STRICT", "AN_RELAXED"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("brand_safety_content_filter_levels = %#v, want %#v", got, want)
	}
	if got, want := targeting["excluded_publisher_list_ids"], []any{"111", "222"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("excluded_publisher_list_ids = %#v, want %#v", got, want)
	}
	if targeting["geo_locations"] == nil {
		t.Fatal("the brand-safety fields must join the targeting spec, not replace it")
	}
	camp := campaignCap.get()
	for _, k := range []string{"brand_safety_content_filter_levels", "excluded_publisher_list_ids"} {
		if _, ok := camp[k]; ok {
			t.Fatalf("%s must not be sent on the campaign", k)
		}
	}

	adsetCap2 := newBodyCapture()
	srv2 := spendCapServer(t, "USD", newBodyCapture(), adsetCap2)
	in2 := metaFieldInput()
	in2.BrandSafety = &BrandSafety{}
	if _, err := biddingClient(srv2.URL, 0).CreateCampaign(context.Background(), in2); err != nil {
		t.Fatalf("CreateCampaign (empty block): %v", err)
	}
	targeting2, _ := adsetCap2.get()["targeting"].(map[string]any)
	for _, k := range []string{"brand_safety_content_filter_levels", "excluded_publisher_list_ids"} {
		if _, ok := targeting2[k]; ok {
			t.Fatalf("an empty block must send no %s", k)
		}
	}
}

// Every malformed brand-safety block is a config-invalid refusal with no request sent.
func TestCreateCampaign_BrandSafetyRefusalsSendNothing(t *testing.T) {
	tooMany := make([]string, MaxExcludedPublisherLists+1)
	for i := range tooMany {
		tooMany[i] = strconv.Itoa(1000 + i)
	}
	for _, tc := range []struct {
		name string
		b    BrandSafety
		want string
	}{
		{"unknown level", BrandSafety{ContentFilterLevels: []string{"FEED_LOOSE"}}, `metaConfig.brandSafety.contentFilterLevels: "FEED_LOOSE" is not a Meta content filter level`},
		{"two levels in one tier", BrandSafety{ContentFilterLevels: []string{"FEED_STRICT", "FEED_RELAXED"}}, "FEED_STRICT and FEED_RELAXED set the same placement tier"},
		{"non-numeric list id", BrandSafety{ExcludedPublisherListIDs: []string{"abc"}}, `metaConfig.brandSafety.excludedPublisherListIds: "abc" is not a Publisher Block List id`},
		{"blank list id", BrandSafety{ExcludedPublisherListIDs: []string{" "}}, "is not a Publisher Block List id"},
		{"too many lists", BrandSafety{ExcludedPublisherListIDs: tooMany}, "201 lists is more than 200"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("no request may be sent, got %s %s", r.Method, r.URL.String())
			}))
			defer srv.Close()
			in := metaFieldInput()
			b := tc.b
			in.BrandSafety = &b
			res, err := biddingClient(srv.URL, 100).CreateCampaign(context.Background(), in)
			var refusal *domain.PreflightRefusal
			if res != nil || !errors.As(err, &refusal) || !errors.Is(err, domain.ErrCreateConfigInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CreateCampaign = %+v, %v; want a config-invalid refusal containing %q", res, err, tc.want)
			}
		})
	}
}

// blockListPages serves the publisher_block_lists edge one page per request and records each
// request's path+query.
func blockListPages(t *testing.T, pages ...string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n := len(seen)
		seen = append(seen, r.URL.RequestURI())
		mu.Unlock()
		if r.Method != http.MethodGet || r.URL.Path != "/act_777/publisher_block_lists" || n >= len(pages) {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.RequestURI())
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, pages[n])
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), seen...) }
}

// Two pages are walked by the opaque cursor, and the request asks for exactly id and name.
func TestListPublisherBlockLists_WalksPagesByCursor(t *testing.T) {
	srv, seen := blockListPages(t,
		`{"data":[{"id":"111","name":"Gambling sites"}],"paging":{"cursors":{"after":"CUR1"},"next":"https://graph.facebook.com/v25.0/act_777/publisher_block_lists?access_token=SECRET&after=CUR1"}}`,
		`{"data":[{"id":"222"}]}`)
	got, err := biddingClient(srv.URL, 100).ListPublisherBlockLists(context.Background(), "act_777")
	if err != nil {
		t.Fatalf("ListPublisherBlockLists: %v", err)
	}
	if want := []PublisherBlockList{{ID: "111", Name: "Gambling sites"}, {ID: "222"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("lists = %+v, want %+v", got, want)
	}
	reqs := seen()
	if len(reqs) != 2 || reqs[0] != "/act_777/publisher_block_lists?fields=id,name&limit=100" ||
		reqs[1] != "/act_777/publisher_block_lists?fields=id,name&limit=100&after=CUR1" {
		t.Fatalf("requests = %v", reqs)
	}
}

// Every malformed answer fails the whole read, and more pages than the bound is
// ErrPublisherBlockListTooLarge.
func TestListPublisherBlockLists_RefusesMalformedAnswers(t *testing.T) {
	for name, body := range map[string]string{
		"no data field":         `{}`,
		"non-numeric id":        `{"data":[{"id":"LIST9"}]}`,
		"duplicate id":          `{"data":[{"id":"1"},{"id":"1"}]}`,
		"name too long":         `{"data":[{"id":"1","name":"` + strings.Repeat("n", maxPublisherBlockListName+1) + `"}]}`,
		"next without a cursor": `{"data":[{"id":"1"}],"paging":{"next":"https://x"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := blockListPages(t, body)
			got, err := biddingClient(srv.URL, 100).ListPublisherBlockLists(context.Background(), "act_777")
			if err == nil || strings.Contains(err.Error(), "LIST9") {
				t.Fatalf("got %+v, %v; want an error that does not echo the upstream value", got, err)
			}
		})
	}
	pages := make([]string, publisherBlockListMaxPages)
	for i := range pages {
		pages[i] = `{"data":[{"id":"` + string(rune('1'+i)) + `"}],"paging":{"cursors":{"after":"C` + string(rune('1'+i)) + `"},"next":"https://x"}}`
	}
	srv, _ := blockListPages(t, pages...)
	if _, err := biddingClient(srv.URL, 100).ListPublisherBlockLists(context.Background(), "act_777"); !errors.Is(err, ErrPublisherBlockListTooLarge) {
		t.Fatalf("err = %v, want ErrPublisherBlockListTooLarge", err)
	}
}

// An excluded block list id that is not a Publisher Block List of the connected ad account is
// refused after the account's lists are read and before any write, so no campaign is orphaned;
// a failed read stops the create the same way.
func TestCreateCampaign_ForeignBlockListCreatesNothing(t *testing.T) {
	for _, tc := range []struct {
		name, lists, want string
		refusal           bool
	}{
		{"not on the account", `{"data":[{"id":"111","name":"Gambling sites"}]}`, `excludedPublisherListIds "999" is not a Publisher Block List of the connected ad account act_777`, true},
		{"read fails", `{"error":{"message":"denied","code":200}}`, "publisher block lists could not be read, so nothing was created", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var writes []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method != http.MethodGet:
					mu.Lock()
					writes = append(writes, r.URL.Path)
					mu.Unlock()
					w.WriteHeader(http.StatusInternalServerError)
				case r.URL.Path == "/act_777/publisher_block_lists":
					if !tc.refusal {
						w.WriteHeader(http.StatusForbidden)
					}
					_, _ = io.WriteString(w, tc.lists)
				default:
					_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
				}
			}))
			defer srv.Close()
			in := metaFieldInput()
			in.BrandSafety = &BrandSafety{ExcludedPublisherListIDs: []string{"111", "999"}}
			res, err := biddingClient(srv.URL, 0).CreateCampaign(context.Background(), in)
			var refusal *domain.PreflightRefusal
			if res != nil || err == nil || !strings.Contains(err.Error(), tc.want) || errors.As(err, &refusal) != tc.refusal {
				t.Fatalf("CreateCampaign = %+v, %v; want an error containing %q (refusal %v)", res, err, tc.want, tc.refusal)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(writes) != 0 {
				t.Fatalf("writes = %v, want none", writes)
			}
		})
	}
}

// A create that reuses a campaign by name sends no campaign POST, so a requested spend cap must
// already be the reused campaign's spend_cap; a different cap, no cap or a failed read is refused
// before any write, and a matching cap proceeds.
func TestCreateCampaign_ReusedCampaignSpendCapMustMatch(t *testing.T) {
	for _, tc := range []struct {
		name, campaign, want string
		status               int
	}{
		{"matching cap proceeds", `{"id":"120100000000123","spend_cap":"150000"}`, "", http.StatusOK},
		{"matching cap as a number", `{"id":"120100000000123","spend_cap":150000}`, "", http.StatusOK},
		{"different cap", `{"id":"120100000000123","spend_cap":"99000"}`, "already exists by name with a different spend_cap", http.StatusOK},
		{"no cap", `{"id":"120100000000123"}`, "already exists by name with no spend cap", http.StatusOK},
		{"read fails", `{"error":{"message":"denied","code":200}}`, "spend_cap could not be read, so nothing was created", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var writes []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method != http.MethodGet:
					mu.Lock()
					writes = append(writes, r.URL.Path)
					mu.Unlock()
					switch {
					case strings.HasSuffix(r.URL.Path, "/adsets"):
						_, _ = io.WriteString(w, `{"id":"120200000000456"}`)
					case strings.HasSuffix(r.URL.Path, "/adcreatives"):
						_, _ = io.WriteString(w, `{"id":"creative_1"}`)
					default:
						_, _ = io.WriteString(w, `{"id":"ad_1"}`)
					}
				case r.URL.Path == "/act_777/campaigns":
					_, _ = io.WriteString(w, `{"data":[{"id":"120100000000123","status":"PAUSED","objective":"OUTCOME_TRAFFIC"}]}`)
				case r.URL.Path == "/120100000000123/adsets":
					_, _ = io.WriteString(w, `{"data":[]}`)
				case r.URL.Path == "/120100000000123" && r.URL.Query().Get("fields") == "spend_cap":
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.campaign)
				default:
					_, _ = io.WriteString(w, `{"name":"LF Core","account_status":1,"currency":"USD"}`)
				}
			}))
			defer srv.Close()
			in := metaFieldInput()
			in.SpendCap = f64p(1500)
			in.ReconcileByName = true
			res, err := biddingClient(srv.URL, 0).CreateCampaign(context.Background(), in)
			mu.Lock()
			defer mu.Unlock()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("CreateCampaign: %v", err)
				}
				for _, p := range writes {
					if strings.HasSuffix(p, "/campaigns") {
						t.Fatalf("a reused campaign must not be re-created: %v", writes)
					}
				}
				if !anyStepContains(res.Steps, "Spend cap matches") {
					t.Fatalf("steps = %v, want the spend-cap match recorded", res.Steps)
				}
				return
			}
			if res != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CreateCampaign = %+v, %v; want an error containing %q", res, err, tc.want)
			}
			if len(writes) != 0 {
				t.Fatalf("writes = %v, want none", writes)
			}
		})
	}
}
