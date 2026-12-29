// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/conversiondata"
)

func TestNormalizeCustomerListName(t *testing.T) {
	for in, want := range map[string]string{
		" abc ": "abc", strings.Repeat("é", 100): strings.Repeat("é", 100),
		" ab ": "", "": "", strings.Repeat("n", 101): "", "canary\nx": "", "canary@example.org": "", "canary\xff": "",
	} {
		got, err := NormalizeCustomerListName(in)
		if got != want || (err == nil) != (want != "") || err != nil && (!errors.Is(err, ErrCustomerListInvalid) || strings.Contains(err.Error(), "canary")) {
			t.Errorf("%q: %q, %v", in, got, err)
		}
	}
}

// customerListHashes is n different hashes.
func customerListHashes(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%064x", i)
	}
	return out
}

func TestCheckCustomerListChange(t *testing.T) {
	one := customerListHashes(1)
	for name, tc := range map[string]struct {
		in   CustomerListChange
		want string // "" is accepted
	}{
		"add the most":        {CustomerListChange{"ca.5", CustomerListAdd, customerListHashes(CustomerListHashesMax)}, ""},
		"remove one":          {CustomerListChange{"5", CustomerListRemove, one}, ""},
		"a path":              {CustomerListChange{"canary/1", CustomerListAdd, one}, "audience_id must be"},
		"another action":      {CustomerListChange{"5", "canary", one}, "action must be ADD or REMOVE"},
		"nobody":              {CustomerListChange{"5", CustomerListAdd, nil}, "must hold 1 to 2500"},
		"too many":            {CustomerListChange{"5", CustomerListAdd, customerListHashes(CustomerListHashesMax + 1)}, "must hold 1 to 2500"},
		"a plain email":       {CustomerListChange{"5", CustomerListAdd, append(one[:1:1], "canary@example.org")}, "hashed_emails[1] must be a SHA-256 hash"},
		"the hash of nothing": {CustomerListChange{"5", CustomerListAdd, []string{conversiondata.EmptyHash}}, "hashed_emails[0] is the hash of an empty text"},
		"a repeat":            {CustomerListChange{"5", CustomerListAdd, append(one[:1:1], one[0])}, "hashed_emails[1] repeats"},
	} {
		err := CheckCustomerListChange(tc.in)
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: refused: %v", name, err)
			}
			continue
		}
		if !errors.Is(err, ErrCustomerListInvalid) || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "canary") {
			t.Errorf("%s: err = %v, want %q and no value", name, err, tc.want)
		}
	}
}

// customerListServer answers the audience read with getStatus and audience and a write with status and reply, and
// records the writes.
func customerListServer(t *testing.T, getStatus int, audience string, status int, reply string, opts ...Option) (*Client, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var writes []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v3/custom_audiences/ca.5" {
			w.WriteHeader(getStatus)
			_, _ = io.WriteString(w, audience)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		writes = append(writes, r.Method+" "+r.URL.RequestURI()+" "+string(raw))
		mu.Unlock()
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(api.Close)
	tok := httptest.NewServer(tokenHandlerReturning("tok"))
	t.Cleanup(tok.Close)
	return NewClient(testCreds, pixelAccount, append([]Option{WithBaseURL(api.URL + "/api/v3"), WithTokenURL(tok.URL), withRetryBaseDelay(tinyBackoff)}, opts...)...),
		func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), writes...) }
}

const ownCustomerList = `{"data":{"id":"ca.5","ad_account_id":"t2_acct","type":"CUSTOMER_LIST"}}`

func TestCreateCustomerList(t *testing.T) {
	for name, tc := range map[string]struct {
		status      int
		reply       string
		ok          bool
		unconfirmed bool
	}{
		"made":           {200, `{"data":{"id":"ca.5","name":"KubeCon","type":"CUSTOMER_LIST","status":"PENDING"}}`, true, false},
		"no usable id":   {200, `{"data":{"id":"CANARY/"}}`, false, true},
		"no answer":      {200, ``, false, true},
		"limited":        {429, `{"error":{"message":"CANARY"}}`, false, true},
		"failed":         {500, `{"error":{"message":"CANARY"}}`, false, true},
		"refused":        {400, `{"error":{"code":400,"message":"CANARY x"}}`, false, false},
		"not authorized": {403, `{"error":{"message":"CANARY"}}`, false, false},
	} {
		c, writes := customerListServer(t, 500, "", tc.status, tc.reply)
		got, err := c.CreateCustomerList(context.Background(), " KubeCon ")
		if w := writes(); len(w) != 1 || w[0] != `POST /api/v3/ad_accounts/t2_acct/custom_audiences {"data":{"name":"KubeCon","type":"CUSTOMER_LIST"}}` {
			t.Errorf("%s: sent %v", name, w)
		}
		if tc.ok {
			if err != nil || *got != (CreatedAudience{ID: "ca.5", Name: "KubeCon", Type: "CUSTOMER_LIST", Status: "PENDING"}) {
				t.Errorf("%s: %+v, %v", name, got, err)
			}
			continue
		}
		if unconfirmed := errors.Is(err, ErrRetargetingAudienceUnconfirmed) || IsOutcomeUnconfirmed(err); err == nil || unconfirmed != tc.unconfirmed || strings.Contains(err.Error(), "CANARY") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// Only a customer list of the connection's own ad account is changed.
func TestChangeCustomerList_ChecksTheAudience(t *testing.T) {
	for name, tc := range map[string]struct {
		status            int
		audience          string
		refused, definite bool
	}{
		"another account":  {200, `{"data":{"id":"ca.5","ad_account_id":"t2_CANARY","type":"CUSTOMER_LIST"}}`, true, false},
		"no account":       {200, `{"data":{"id":"ca.5","type":"CUSTOMER_LIST"}}`, true, false},
		"another type":     {200, `{"data":{"id":"ca.5","ad_account_id":"t2_acct","type":"PIXEL_RETARGETING"}}`, true, false},
		"unknown":          {404, `{"error":{"message":"CANARY"}}`, true, false},
		"another audience": {200, `{"data":{"id":"ca.6","ad_account_id":"t2_acct","type":"CUSTOMER_LIST"}}`, false, false},
		"a repeated key":   {200, `{"data":{"id":"ca.5","ad_account_id":"t2_x","ad_account_id":"t2_acct","type":"CUSTOMER_LIST"}}`, false, false},
		"no data":          {200, `{}`, false, false},
		"read refused":     {403, `{"error":{"message":"CANARY"}}`, false, true},
		"read failed":      {500, `{"error":{"message":"CANARY"}}`, false, false},
		"read limited":     {429, `{"error":{"message":"CANARY"}}`, false, false},
	} {
		c, writes := customerListServer(t, tc.status, tc.audience, 204, "")
		err := c.ChangeCustomerList(context.Background(), CustomerListChange{"ca.5", CustomerListAdd, customerListHashes(1)})
		_, refused := domain.AsPreflightRefusal(err)
		var nc *CustomerListNotChangedError
		if err == nil || refused != tc.refused || errors.As(err, &nc) == tc.refused || nc != nil && nc.Definite != tc.definite || strings.Contains(err.Error(), "CANARY") {
			t.Errorf("%s: err = %v", name, err)
		}
		if len(writes()) != 0 || IsOutcomeUnconfirmed(err) {
			t.Errorf("%s: sent %v, err %v", name, writes(), err)
		}
	}
}

// A change is sent once whatever the answer, and Reddit's text is never in the error.
func TestChangeCustomerList_Outcomes(t *testing.T) {
	hashes := customerListHashes(2)
	for name, tc := range map[string]struct {
		action      string
		status      int
		reply       string
		unconfirmed bool
	}{
		"added":         {CustomerListAdd, 204, "", false},
		"removed":       {CustomerListRemove, 204, "", false},
		"limited":       {CustomerListAdd, 429, `{"error":{"message":"CANARY"}}`, true},
		"failed":        {CustomerListAdd, 500, `{"error":{"message":"CANARY"}}`, true},
		"refused":       {CustomerListAdd, 400, `{"error":{"code":400,"message":"CANARY x"}}`, false},
		"no permission": {CustomerListAdd, 403, `{"error":{"message":"CANARY"}}`, false},
	} {
		c, writes := customerListServer(t, 200, ownCustomerList, tc.status, tc.reply)
		err := c.ChangeCustomerList(context.Background(), CustomerListChange{"ca.5", tc.action, hashes})
		want := `PATCH /api/v3/custom_audiences/ca.5/users {"data":{"action_type":"` + tc.action + `","column_order":["EMAIL_SHA256"],"user_data":[["` + hashes[0] + `"],["` + hashes[1] + `"]]}}`
		if w := writes(); len(w) != 1 || w[0] != want {
			t.Errorf("%s: sent %v\nwant %s", name, w, want)
		}
		if tc.status == 204 {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if err == nil || IsOutcomeUnconfirmed(err) != tc.unconfirmed || strings.Contains(err.Error(), "CANARY") {
			t.Errorf("%s: err = %v", name, err)
		}
		if status, ok := domain.UpstreamStatus(err); !tc.unconfirmed && (!ok || status != tc.status) {
			t.Errorf("%s: status %d, %v", name, status, ok)
		}
	}
}

// A refused token refresh is permanent: on a create, before the audience read, and between it and the change.
func TestCustomerLists_RefusedCredential(t *testing.T) {
	change := func(c *Client) error {
		return c.ChangeCustomerList(context.Background(), CustomerListChange{"ca.5", CustomerListAdd, customerListHashes(1)})
	}
	for name, tc := range map[string]struct {
		reads bool // the first token works and expires at once
		call  func(*Client) error
		want  string
	}{
		"create":                 {false, func(c *Client) error { _, err := c.CreateCustomerList(context.Background(), "KubeCon"); return err }, "no list was created: "},
		"change":                 {false, change, "nothing was changed: "},
		"change, after the read": {true, change, "nothing was changed: "},
	} {
		var calls atomic.Int32
		tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if tc.reads && calls.Add(1) == 1 {
				_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":1}`)
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
		}))
		t.Cleanup(tok.Close)
		c, writes := customerListServer(t, 200, ownCustomerList, 204, "", WithTokenURL(tok.URL))
		err := tc.call(c)
		var nc *CustomerListNotChangedError
		if !errors.As(err, &nc) || !nc.Definite || !strings.Contains(err.Error(), tc.want+"Reddit refused the connection's stored credential") || len(writes()) != 0 {
			t.Errorf("%s: err = %v, %d writes", name, err, len(writes()))
		}
	}
}
