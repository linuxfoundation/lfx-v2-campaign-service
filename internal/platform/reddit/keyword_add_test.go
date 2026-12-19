// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// The new keywords are appended after every element read (the null one included), every other
// member goes back exactly as read, and a re-read of what was written fingerprints the same.
func TestAddAdGroupKeywords_AppendsAndRoundTripsEveryOtherMember(t *testing.T) {
	rc, _ := budgetTestClient(t, http.StatusOK, richAdGroup(richTargeting))
	base, err := rc.GetAdGroupTargeting(context.Background(), "t5_ag")
	if err != nil {
		t.Fatalf("GetAdGroupTargeting: %v", err)
	}
	before, err := base.OtherDimensionsFingerprint()
	if err != nil {
		t.Fatal(err)
	}

	c, seen := budgetTestClient(t, http.StatusOK, `{"data":{"id":"t5_ag"}}`)
	written, err := c.AddAdGroupKeywords(context.Background(), "t5_ag", base, []string{"c<d&e"})
	if err != nil {
		t.Fatalf("AddAdGroupKeywords: %v", err)
	}
	if strings.Join(written, "|") != "a|b|c<d&e" {
		t.Errorf("written = %q", written)
	}
	reqs := seen()
	prefix := "PATCH /api/v3/ad_groups/t5_ag "
	if len(reqs) != 1 || !strings.HasPrefix(reqs[0], prefix) {
		t.Fatalf("want one PATCH of the ad group, got %v", reqs)
	}
	var sent struct {
		Data struct {
			Targeting map[string]json.RawMessage `json:"targeting"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(reqs[0], prefix)), &sent); err != nil {
		t.Fatalf("PATCH body: %v", err)
	}
	// Sent without HTML escaping, like every other member.
	if g := compactJSON(t, sent.Data.Targeting["keywords"]); g != `["a",null,"b","c<d&e"]` {
		t.Errorf("keywords sent = %s", g)
	}
	var read map[string]json.RawMessage
	if err := json.Unmarshal([]byte(richTargeting), &read); err != nil {
		t.Fatal(err)
	}
	for k, v := range read {
		if k == "keywords" {
			continue
		}
		if g, w := compactJSON(t, sent.Data.Targeting[k]), compactJSON(t, v); g != w {
			t.Errorf("member %s sent as %s, read as %s", k, g, w)
		}
	}
	if len(sent.Data.Targeting) != len(read) {
		t.Errorf("sent %d members, read %d", len(sent.Data.Targeting), len(read))
	}

	raw, _ := json.Marshal(sent.Data.Targeting)
	ac, _ := budgetTestClient(t, http.StatusOK, richAdGroup(string(raw)))
	after, err := ac.GetAdGroupTargeting(context.Background(), "t5_ag")
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if got, _ := after.OtherDimensionsFingerprint(); got != before {
		t.Errorf("other-dimension fingerprint changed across read → write → read")
	}
	if !SameKeywords(after.Keywords, written) {
		t.Errorf("re-read keywords %q, want %q", after.Keywords, written)
	}
}

// The client's own guards refuse before any request: nothing to add, a keyword already targeted,
// over Reddit's 1000 elements (a null one counts), and a base that is not a read of this ad group.
func TestAddAdGroupKeywords_RefusesBeforeAnyRequest(t *testing.T) {
	many := make([]string, MaxKeywords)
	for i := range many {
		many[i] = fmt.Sprintf("%q", fmt.Sprintf("k%d", i))
	}
	body := func(keywords string) string {
		return `{"data":{"id":"t5_ag","ad_account_id":"t2_test","campaign_id":"t3_c","targeting":{"keywords":` + keywords + `}}}`
	}
	for _, tc := range []struct {
		name, body string
		add        []string
	}{
		{"nothing to add", targetingAdGroup, nil},
		{"already targeted", targetingAdGroup, []string{"b"}},
		{"over reddit's 1000", body(`[` + strings.Join(many, ",") + `]`), []string{"new"}},
		{"null elements count toward reddit's 1000", body(`[` + strings.Join(many[:MaxKeywords-1], ",") + `,null]`), []string{"new"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, seen := budgetTestClient(t, http.StatusOK, tc.body)
			base, err := c.GetAdGroupTargeting(context.Background(), "t5_ag")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.AddAdGroupKeywords(context.Background(), "t5_ag", base, tc.add); err == nil {
				t.Fatal("want a refusal")
			}
			if n := len(seen()); n != 1 {
				t.Fatalf("want only the read, got %d requests", n)
			}
		})
	}
	t.Run("a base read of another ad group", func(t *testing.T) {
		c, seen := budgetTestClient(t, http.StatusOK, targetingAdGroup)
		base, _ := c.GetAdGroupTargeting(context.Background(), "t5_ag")
		if _, err := c.AddAdGroupKeywords(context.Background(), "t5_other", base, []string{"x"}); err == nil || len(seen()) != 1 {
			t.Fatalf("want a refusal with no write, got %v", err)
		}
	})
}

// A 429 is UNCONFIRMED and not retried; another 4xx is Reddit's definite refusal; a 2xx echo with
// another keyword list is UNCONFIRMED.
func TestAddAdGroupKeywords_Classification(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body        string
		unconfirmed bool
		refusal     bool
	}{
		{"429", http.StatusTooManyRequests, `{}`, true, false},
		{"500", http.StatusInternalServerError, `{}`, true, false},
		{"400", http.StatusBadRequest, `{"error":"bad"}`, false, true},
		{"2xx echo with another keyword list", http.StatusOK, `{"data":{"id":"t5_ag","targeting":{"keywords":["a"]}}}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc, _ := budgetTestClient(t, http.StatusOK, targetingAdGroup)
			base, err := rc.GetAdGroupTargeting(context.Background(), "t5_ag")
			if err != nil {
				t.Fatal(err)
			}
			c, seen := budgetTestClient(t, tc.status, tc.body)
			_, err = c.AddAdGroupKeywords(context.Background(), "t5_ag", base, []string{"c"})
			if err == nil {
				t.Fatal("want an error")
			}
			if IsOutcomeUnconfirmed(err) != tc.unconfirmed || IsPlatformRefusal(err) != tc.refusal {
				t.Fatalf("unconfirmed=%v refusal=%v, want %v/%v: %v", IsOutcomeUnconfirmed(err), IsPlatformRefusal(err), tc.unconfirmed, tc.refusal, err)
			}
			if n := len(seen()); n != 1 {
				t.Fatalf("the PATCH must be sent once, got %d requests", n)
			}
		})
	}
}
