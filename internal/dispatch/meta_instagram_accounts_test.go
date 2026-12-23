// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
)

// The read goes to the connection's ad account and maps every row.
func TestMeta_ListInstagramAccountsReadsTheConnectionsAccount(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if r.URL.Path != "/act_777/instagram_accounts" {
			t.Errorf("unexpected request %s", r.URL.RequestURI())
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"111","username":"cncf"},{"id":"222","username":"linuxfoundation"}]}`)
	}))
	defer srv.Close()
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{}, meta.WithBaseURL(srv.URL))
	res, called, err := d.ListMetaInstagramAccounts(context.Background(), "cncf", model.ProviderMetaAds)
	if err != nil || !called {
		t.Fatalf("ListMetaInstagramAccounts: called=%v err=%v", called, err)
	}
	if res.AccountID != "act_777" || len(res.Accounts) != 2 {
		t.Fatalf("res = %+v", res)
	}
	if p := res.Accounts[0]; p.ID != "111" || p.Username != "cncf" {
		t.Fatalf("row = %+v", p)
	}
	if p := res.Accounts[1]; p.ID != "222" || p.Username != "linuxfoundation" {
		t.Fatalf("row = %+v", p)
	}
	if atomic.LoadInt32(&hits) != 1 {
		t.Fatalf("%d requests, want 1", atomic.LoadInt32(&hits))
	}
}

// A project with no Meta connection of its own reads the LF system account, as its create would.
func TestMeta_ListInstagramAccountsFollowsTheCreatesSystemFallback(t *testing.T) {
	var path atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path.Store(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[]}`)
	}))
	defer srv.Close()
	sys := activeMetaConn(goodMetaCreds)
	sys.AccountID = "act_999"
	repo := &scopedConnReader{rows: map[string]*model.Connection{model.SystemProjectID: sys}}
	d := NewMetaDispatcher(repo, identityEncryptor{}, meta.WithBaseURL(srv.URL))
	res, called, err := d.ListMetaInstagramAccounts(context.Background(), "cncf", model.ProviderMetaAds)
	if err != nil || !called || res.AccountID != "act_999" || res.Accounts == nil {
		t.Fatalf("= %+v, called=%v, err=%v; want the system account's (empty) list", res, called, err)
	}
	if got, _ := path.Load().(string); got != "/act_999/instagram_accounts" {
		t.Fatalf("read %q, want /act_999/instagram_accounts", got)
	}
}

// Local refusals send nothing and report called=false.
func TestMeta_ListInstagramAccountsLocalRefusals(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected Meta request %s", r.URL.RequestURI())
	}))
	defer srv.Close()
	noAccount := activeMetaConn(goodMetaCreds)
	noAccount.AccountID = ""
	badAccount := activeMetaConn(goodMetaCreds)
	badAccount.AccountID = "act_7/7"
	for _, tc := range []struct {
		name string
		repo connReader
		want error
	}{
		{"no connection", fakeConnReader{err: domain.ErrNotFound}, domain.ErrNotFound},
		{"no ad account", fakeConnReader{conn: noAccount}, domain.ErrAccountNotSelected},
		{"malformed ad account", fakeConnReader{conn: badAccount}, domain.ErrConnectionNotUsable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewMetaDispatcher(tc.repo, identityEncryptor{}, meta.WithBaseURL(srv.URL))
			res, called, err := d.ListMetaInstagramAccounts(context.Background(), "cncf", model.ProviderMetaAds)
			if err == nil || called || res != nil {
				t.Fatalf("= %+v, called=%v, err=%v; want a local refusal", res, called, err)
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}
