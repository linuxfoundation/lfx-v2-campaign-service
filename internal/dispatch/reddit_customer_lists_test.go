// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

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

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
)

// Both writes use the connection's ad account, and invalid input or an unusable connection contacts nobody.
func TestRedditDispatcher_CustomerLists(t *testing.T) {
	var writes atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v3/custom_audiences/ca.5":
			_, _ = io.WriteString(w, `{"data":{"id":"ca.5","ad_account_id":"t2_acct","type":"CUSTOMER_LIST"}}`)
		case "POST /api/v3/ad_accounts/t2_acct/custom_audiences":
			writes.Add(1)
			_, _ = io.WriteString(w, `{"data":{"id":"ca.5","name":"KubeCon","type":"CUSTOMER_LIST","status":"PENDING"}}`)
		case "PATCH /api/v3/custom_audiences/ca.5/users":
			writes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
	}))
	defer tok.Close()
	noAccount, badAccount := activeRedditConn(goodRedditCreds), activeRedditConn(goodRedditCreds)
	noAccount.AccountID, badAccount.AccountID = "", "a/b"
	change := reddit.CustomerListChange{AudienceID: "ca.5", Action: reddit.CustomerListRemove, HashedEmails: []string{strings.Repeat("ab", 32)}}
	for name, tc := range map[string]struct {
		conn   fakeConnReader
		name   string
		change reddit.CustomerListChange
		want   error // nil is a write
	}{
		"sent":           {fakeConnReader{conn: activeRedditConn(goodRedditCreds)}, "KubeCon", change, nil},
		"invalid":        {fakeConnReader{err: errors.New("must not be read")}, "", reddit.CustomerListChange{}, reddit.ErrCustomerListInvalid},
		"no connection":  {fakeConnReader{err: domain.ErrNotFound}, "KubeCon", change, domain.ErrNotFound},
		"no ad account":  {fakeConnReader{conn: noAccount}, "KubeCon", change, domain.ErrAccountNotSelected},
		"bad ad account": {fakeConnReader{conn: badAccount}, "KubeCon", change, domain.ErrProviderConfigInvalid},
	} {
		d := NewRedditDispatcher(tc.conn, identityEncryptor{}, reddit.WithBaseURL(api.URL+"/api/v3"), reddit.WithTokenURL(tok.URL))
		writes.Store(0)
		res, called, err := d.CreateRedditCustomerList(context.Background(), "cncf", model.ProviderRedditAds, tc.name)
		if !errors.Is(err, tc.want) || called != (tc.want == nil) || (writes.Load() == 1) != called {
			t.Errorf("%s, create: called %v, %d writes, err %v", name, called, writes.Load(), err)
		}
		if tc.want == nil && (res == nil || *res != model.RedditRetargetingAudience{AccountID: "t2_acct", ID: "ca.5", Name: "KubeCon", Type: "CUSTOMER_LIST", Status: "PENDING"}) {
			t.Errorf("%s, create: %+v", name, res)
		}
		writes.Store(0)
		account, called, err := d.ChangeRedditCustomerList(context.Background(), "cncf", model.ProviderRedditAds, tc.change)
		if !errors.Is(err, tc.want) || called != (tc.want == nil) || (writes.Load() == 1) != called || (account == "t2_acct") != called {
			t.Errorf("%s, change: called %v, account %q, %d writes, err %v", name, called, account, writes.Load(), err)
		}
	}
}
