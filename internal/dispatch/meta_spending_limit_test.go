// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
)

// The read goes to the account a create would use: the project's own, else the LF system one.
func TestMeta_ReadSpendingLimitReadsTheCreatesAccount(t *testing.T) {
	sys := activeMetaConn(goodMetaCreds)
	sys.AccountID = "act_999"
	for account, repo := range map[string]connReader{
		"act_777": fakeConnReader{conn: activeMetaConn(goodMetaCreds)},
		"act_999": &scopedConnReader{rows: map[string]*model.Connection{model.SystemProjectID: sys}},
	} {
		t.Run(account, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/"+account {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"`+account+`","currency":"USD","spend_cap":"500000","amount_spent":"100000"}`)
			}))
			defer srv.Close()
			d := NewMetaDispatcher(repo, identityEncryptor{}, meta.WithBaseURL(srv.URL))
			res, called, err := d.ReadMetaSpendingLimit(context.Background(), "cncf", model.ProviderMetaAds)
			if err != nil || !called {
				t.Fatalf("ReadMetaSpendingLimit: called=%v err=%v", called, err)
			}
			if res.AccountID != account || res.Currency != "USD" || res.Spent != 1000 ||
				res.Limit == nil || *res.Limit != 5000 || res.Remaining == nil || *res.Remaining != 4000 {
				t.Fatalf("res = %+v", res)
			}
		})
	}
}

// A local refusal sends nothing and reports called=false.
func TestMeta_ReadSpendingLimitLocalRefusals(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected Meta request %s", r.URL.Path)
	}))
	defer srv.Close()
	noAccount := activeMetaConn(goodMetaCreds)
	noAccount.AccountID = ""
	badAccount := activeMetaConn(goodMetaCreds)
	badAccount.AccountID = "act_7/7"
	for name, repo := range map[string]connReader{
		"no connection":        fakeConnReader{err: domain.ErrNotFound},
		"no ad account":        fakeConnReader{conn: noAccount},
		"malformed ad account": fakeConnReader{conn: badAccount},
	} {
		d := NewMetaDispatcher(repo, identityEncryptor{}, meta.WithBaseURL(srv.URL))
		if res, called, err := d.ReadMetaSpendingLimit(context.Background(), "cncf", model.ProviderMetaAds); err == nil || called || res != nil {
			t.Errorf("%s: = %+v, called=%v, err=%v; want a local refusal", name, res, called, err)
		}
	}
}
