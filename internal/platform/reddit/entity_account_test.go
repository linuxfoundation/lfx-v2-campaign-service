// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// singleEntityPathRE matches the top-level single-entity paths (cs#800) under the test base URL.
var singleEntityPathRE = regexp.MustCompile(`^/api/v3/(campaigns|ad_groups|ads)/([A-Za-z0-9_]+)$`)

// withOwnershipRead answers the ownership read a single-entity write makes first
// (verifyEntityAccount) with the entity in testAccount, and passes every other request to next.
// It is for tests of a write's PATCH: they see only what they saw before the read was added.
// The read itself is covered by the tests in this file.
func withOwnershipRead(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m := singleEntityPathRE.FindStringSubmatch(r.URL.Path); r.Method == http.MethodGet && m != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": m[2], "ad_account_id": testAccount.AccountID}})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// entityAPI is a stub that answers GET on a single-entity path with getStatus/getBody and every
// other request with 200 and the entity's id, recording each request as "METHOD PATH".
type entityAPI struct {
	mu        sync.Mutex
	seen      []string
	getStatus int
	getBody   string
}

func (a *entityAPI) client(t *testing.T) *Client {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		a.mu.Lock()
		a.seen = append(a.seen, r.Method+" "+r.URL.Path)
		a.mu.Unlock()
		if r.Method == http.MethodGet {
			w.WriteHeader(a.getStatus)
			_, _ = io.WriteString(w, a.getBody)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(api.Close)
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
	}))
	t.Cleanup(tok.Close)
	return NewClient(testCreds, testAccount, WithBaseURL(api.URL+"/api/v3"), WithTokenURL(tok.URL),
		WithNowFunc(fixedRedditClock()), withRetryBaseDelay(tinyBackoff))
}

func (a *entityAPI) requests() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.seen...)
}

// The writes this package makes to one entity, each addressed at the top-level path.
var singleEntityWrites = []struct {
	name, entity, id, path string
	write                  func(c *Client) error
}{
	{"campaign status", "campaigns", "t3_camp", "/api/v3/campaigns/t3_camp", func(c *Client) error {
		return c.UpdateCampaignStatus(context.Background(), "t3_camp", StatusPaused)
	}},
	{"ad group status", "ad_groups", "t5_ag", "/api/v3/ad_groups/t5_ag", func(c *Client) error {
		return c.updateEntityStatus(context.Background(), "ad_groups", "t5_ag", StatusPaused)
	}},
	{"ad status", "ads", "t6_ad", "/api/v3/ads/t6_ad", func(c *Client) error {
		return c.updateEntityStatus(context.Background(), "ads", "t6_ad", StatusPaused)
	}},
	{"campaign budget", "campaigns", "t3_camp", "/api/v3/campaigns/t3_camp", func(c *Client) error {
		return c.UpdateCampaignBudget(context.Background(), "t3_camp", 1_000_000)
	}},
	{"ad group bid", "ad_groups", "t5_ag", "/api/v3/ad_groups/t5_ag", func(c *Client) error {
		return c.UpdateAdGroupBid(context.Background(), "t5_ag", 1_000_000)
	}},
}

// cs#800: Reddit serves one entity only at the top level, so every write reads the entity at
// /{entity}/{id}, confirms it is in the connection's account, and PATCHes the same path.
func TestSingleEntityWrites_UseTheTopLevelPathAfterAnOwnershipRead(t *testing.T) {
	for _, tc := range singleEntityWrites {
		t.Run(tc.name, func(t *testing.T) {
			a := &entityAPI{getStatus: http.StatusOK, getBody: `{"data":{"id":"` + tc.id + `","ad_account_id":"t2_test"}}`}
			if err := tc.write(a.client(t)); err != nil {
				t.Fatalf("write: %v", err)
			}
			want := []string{"GET " + tc.path, "PATCH " + tc.path}
			if got := a.requests(); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
				t.Fatalf("requests = %q, want %q", got, want)
			}
		})
	}
}

// An entity in another account, or one whose account Reddit does not report, is never written,
// and the refusal is definite (nothing was sent). A failed ownership read is definite too, even a
// 5xx, which on the PATCH itself would be unconfirmed.
func TestSingleEntityWrites_RefuseAnEntityNotInTheConnectionsAccount(t *testing.T) {
	for _, owner := range []struct {
		name, body string
		code       int
		mismatch   bool
	}{
		{"another account", `{"data":{"id":"%s","ad_account_id":"t2_other"}}`, http.StatusOK, true},
		{"no account reported", `{"data":{"id":"%s"}}`, http.StatusOK, true},
		{"another entity", `{"data":{"id":"t9_x","ad_account_id":"t2_test"}}`, http.StatusOK, false},
		{"read 404", `{}`, http.StatusNotFound, false},
		{"read 502", `{}`, http.StatusBadGateway, false},
		// A duplicated key resolves last-wins in encoding/json, so ambiguous ownership evidence
		// must be refused before it is decoded (identityjson over the raw body).
		{"duplicated ad_account_id", `{"data":{"id":"%s","ad_account_id":"t2_other","ad_account_id":"t2_test"}}`, http.StatusOK, false},
		{"duplicated data envelope", `{"data":{"id":"%s","ad_account_id":"t2_other"},"data":{"id":"%s","ad_account_id":"t2_test"}}`, http.StatusOK, false},
	} {
		for _, tc := range singleEntityWrites {
			t.Run(owner.name+"/"+tc.name, func(t *testing.T) {
				a := &entityAPI{getStatus: owner.code, getBody: strings.ReplaceAll(owner.body, "%s", tc.id)}
				err := tc.write(a.client(t))
				if err == nil {
					t.Fatal("want a refusal")
				}
				if IsOutcomeUnconfirmed(err) {
					t.Errorf("nothing was sent, so the refusal must be definite: %v", err)
				}
				if errors.Is(err, ErrEntityAccountMismatch) != owner.mismatch {
					t.Errorf("errors.Is(ErrEntityAccountMismatch) = %v, want %v: %v", !owner.mismatch, owner.mismatch, err)
				}
				for _, r := range a.requests() {
					if strings.HasPrefix(r, "PATCH ") {
						t.Fatalf("a write was sent: %q", a.requests())
					}
				}
			})
		}
	}
}

// Every single-entity read is top-level and refuses an entity not reported under the connection's
// account — another account, or none at all.
func TestSingleEntityReads_UseTheTopLevelPathAndCheckTheAccount(t *testing.T) {
	campaign := `"id":"t3_camp","name":"n","configured_status":"PAUSED","is_campaign_budget_optimization":true,"goal_type":"LIFETIME_SPEND","goal_value":1`
	adGroup := `"id":"t5_ag","campaign_id":"t3_c","bid_strategy":"MANUAL_BIDDING","bid_type":"CPC","bid_value":1,"targeting":{"keywords":["k"]}`
	for _, tc := range []struct {
		name, path, fields string
		read               func(c *Client) error
	}{
		{"settings", "/api/v3/campaigns/t3_camp", campaign, func(c *Client) error {
			_, err := c.GetCampaignSettings(context.Background(), "t3_camp")
			return err
		}},
		{"budget", "/api/v3/campaigns/t3_camp", campaign, func(c *Client) error {
			_, err := c.GetCampaignBudget(context.Background(), "t3_camp")
			return err
		}},
		{"adoption", "/api/v3/campaigns/t3_camp", campaign, func(c *Client) error {
			_, err := c.GetCampaign(context.Background(), "t3_camp")
			return err
		}},
		{"bid", "/api/v3/ad_groups/t5_ag", adGroup, func(c *Client) error {
			_, err := c.GetAdGroupBid(context.Background(), "t5_ag")
			return err
		}},
		{"targeting", "/api/v3/ad_groups/t5_ag", adGroup, func(c *Client) error {
			_, err := c.GetAdGroupTargeting(context.Background(), "t5_ag")
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ok := &entityAPI{getStatus: http.StatusOK, getBody: `{"data":{` + tc.fields + `,"ad_account_id":"t2_test"}}`}
			if err := tc.read(ok.client(t)); err != nil {
				t.Fatalf("read of an entity in the connection's account: %v", err)
			}
			if got := ok.requests(); len(got) != 1 || got[0] != "GET "+tc.path {
				t.Fatalf("requests = %q, want one GET %s", got, tc.path)
			}
			dup := &entityAPI{getStatus: http.StatusOK, getBody: `{"data":{` + tc.fields + `,"ad_account_id":"t2_other","ad_account_id":"t2_test"}}`}
			if err := tc.read(dup.client(t)); err == nil {
				t.Errorf("a duplicated ad_account_id must be refused, not resolved last-wins")
			}
			for _, owner := range []struct{ name, field, reported string }{
				{"another account", `,"ad_account_id":"t2_other"`, "t2_other"},
				{"no account reported", ``, ""},
			} {
				a := &entityAPI{getStatus: http.StatusOK, getBody: `{"data":{` + tc.fields + owner.field + `}}`}
				err := tc.read(a.client(t))
				var ea *EntityAccountError
				if !errors.As(err, &ea) || ea.Reported != owner.reported || ea.Expected != "t2_test" {
					t.Errorf("%s: want an EntityAccountError reporting %q, got %v", owner.name, owner.reported, err)
				}
			}
		})
	}
}

// The targeting writes make no ownership read of their own: they rely on the base read, which
// records the account it was confirmed in. A base confirmed in another account is refused before
// any request, and a 2xx echo naming another account is UNCONFIRMED.
func TestTargetingWrites_BindTheBaseToTheConfirmedAccount(t *testing.T) {
	const read = `{"data":{"id":"t5_ag","ad_account_id":"t2_test","campaign_id":"t3_c","targeting":{"keywords":["a","b"]}}}`
	var patchBody string
	var patches int
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, read)
			return
		}
		patches++
		_, _ = io.WriteString(w, patchBody)
	}))
	t.Cleanup(api.Close)
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
	}))
	t.Cleanup(tok.Close)
	newClient := func(account string) *Client {
		acct := testAccount
		acct.AccountID = account
		return NewClient(testCreds, acct, WithBaseURL(api.URL+"/api/v3"), WithTokenURL(tok.URL), WithNowFunc(fixedRedditClock()))
	}
	own := newClient("t2_test")
	base, err := own.GetAdGroupTargeting(context.Background(), "t5_ag")
	if err != nil {
		t.Fatalf("GetAdGroupTargeting: %v", err)
	}

	other := newClient("t2_other")
	if _, err := other.RemoveAdGroupKeywords(context.Background(), "t5_ag", base, []string{"a"}); err == nil {
		t.Error("a base confirmed in another account must be refused by RemoveAdGroupKeywords")
	}
	if _, err := other.AddAdGroupExcludedKeywords(context.Background(), "t5_ag", base, []string{"x"}); err == nil {
		t.Error("a base confirmed in another account must be refused by AddAdGroupExcludedKeywords")
	}
	if patches != 0 {
		t.Fatalf("a refused base still sent %d PATCH(es)", patches)
	}

	patchBody = `{"data":{"id":"t5_ag","ad_account_id":"t2_other"}}`
	if _, err := own.RemoveAdGroupKeywords(context.Background(), "t5_ag", base, []string{"a"}); err == nil || !IsOutcomeUnconfirmed(err) {
		t.Errorf("RemoveAdGroupKeywords: an echo under another account must be UNCONFIRMED, got %v", err)
	}
	if _, err := own.AddAdGroupExcludedKeywords(context.Background(), "t5_ag", base, []string{"x"}); err == nil || !IsOutcomeUnconfirmed(err) {
		t.Errorf("AddAdGroupExcludedKeywords: an echo under another account must be UNCONFIRMED, got %v", err)
	}
}

// ACTIVATE confirms every node's account before its first PATCH: a foreign ad group (or
// campaign) after the ads must not leave the ads already activated behind a definite
// account-mismatch refusal that claims nothing changed.
func TestActivateCascade_ConfirmsEveryNodeBeforeAnyPatch(t *testing.T) {
	for _, foreign := range []string{"ad_groups/t5_ag", "campaigns/t3_camp"} {
		t.Run(foreign, func(t *testing.T) {
			var mu sync.Mutex
			var patches []string
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				m := singleEntityPathRE.FindStringSubmatch(r.URL.Path)
				if r.Method == http.MethodGet && m != nil {
					account := "t2_test"
					if m[1]+"/"+m[2] == foreign {
						account = "t2_other"
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"id": m[2], "ad_account_id": account}})
					return
				}
				mu.Lock()
				patches = append(patches, r.Method+" "+r.URL.Path)
				mu.Unlock()
				_, _ = io.WriteString(w, `{}`)
			}))
			t.Cleanup(api.Close)
			tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
			}))
			t.Cleanup(tok.Close)
			c := NewClient(testCreds, testAccount, WithBaseURL(api.URL+"/api/v3"), WithTokenURL(tok.URL), WithNowFunc(fixedRedditClock()))

			err := c.UpdateCampaignTreeStatus(context.Background(), "t3_camp", []string{"t5_ag"}, []string{"t6_ad"}, StatusActive)
			if !errors.Is(err, ErrEntityAccountMismatch) || IsOutcomeUnconfirmed(err) {
				t.Fatalf("want a definite EntityAccountError, got %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(patches) != 0 {
				t.Fatalf("a node was activated before the foreign one was refused: %q", patches)
			}
		})
	}
}
