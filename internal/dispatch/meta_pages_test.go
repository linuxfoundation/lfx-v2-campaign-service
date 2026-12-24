// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
)

// The read goes to the connection's ad account, maps every row and marks only the connection's Page.
func TestMeta_ListPagesReadsTheConnectionsAccount(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if r.URL.Path != "/act_777/promote_pages" {
			t.Errorf("unexpected request %s", r.URL.RequestURI())
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"111","name":"CNCF","is_published":true},{"id":"987654321","name":"LF","is_published":false},{"id":"333"}]}`)
	}))
	defer srv.Close()
	conn := activeMetaConn(goodMetaCreds)
	conn.ProviderConfig = map[string]string{"page_id": " 987654321 "}
	d := NewMetaDispatcher(fakeConnReader{conn: conn}, identityEncryptor{}, meta.WithBaseURL(srv.URL))
	res, called, err := d.ListMetaPages(context.Background(), "cncf", model.ProviderMetaAds)
	if err != nil || !called {
		t.Fatalf("ListMetaPages: called=%v err=%v", called, err)
	}
	yes, no := true, false
	want := &model.MetaPages{AccountID: "act_777", PageID: "987654321", Pages: []model.MetaPage{
		{ID: "111", Name: "CNCF", IsPublished: &yes},
		{ID: "987654321", Name: "LF", IsPublished: &no, Connected: true},
		{ID: "333"},
	}}
	if !reflect.DeepEqual(res, want) {
		t.Fatalf("res = %+v, want %+v", res, want)
	}
	if atomic.LoadInt32(&hits) != 1 {
		t.Fatalf("%d requests, want 1", atomic.LoadInt32(&hits))
	}
}

// A connected Page Meta did not list is still returned as PageID, and a connection without one is not
// an error: the Pages are listed with none connected.
func TestMeta_ListPagesWithNoConnectedRow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"111","name":"CNCF"}]}`)
	}))
	defer srv.Close()
	for _, tc := range []struct {
		name   string
		config map[string]string
		want   string
	}{
		{"the connected Page is not listed", map[string]string{"page_id": "987654321"}, "987654321"},
		{"blank page_id", map[string]string{"page_id": " "}, ""},
		{"no page_id", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := activeMetaConn(goodMetaCreds)
			conn.ProviderConfig = tc.config
			d := NewMetaDispatcher(fakeConnReader{conn: conn}, identityEncryptor{}, meta.WithBaseURL(srv.URL))
			res, called, err := d.ListMetaPages(context.Background(), "cncf", model.ProviderMetaAds)
			if err != nil || !called {
				t.Fatalf("ListMetaPages: called=%v err=%v", called, err)
			}
			if res.PageID != tc.want || len(res.Pages) != 1 || res.Pages[0].Connected {
				t.Fatalf("res = %+v, want page_id %q and one row, not connected", res, tc.want)
			}
		})
	}
}

// A project with no Meta connection of its own reads the LF system account, as its create would.
func TestMeta_ListPagesFollowsTheCreatesSystemFallback(t *testing.T) {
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
	res, called, err := d.ListMetaPages(context.Background(), "cncf", model.ProviderMetaAds)
	if err != nil || !called || res.AccountID != "act_999" || res.Pages == nil {
		t.Fatalf("= %+v, called=%v, err=%v; want the system account's (empty) list", res, called, err)
	}
	if got, _ := path.Load().(string); got != "/act_999/promote_pages" {
		t.Fatalf("read %q, want /act_999/promote_pages", got)
	}
}

// Local refusals send nothing and report called=false.
func TestMeta_ListPagesLocalRefusals(t *testing.T) {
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
			res, called, err := d.ListMetaPages(context.Background(), "cncf", model.ProviderMetaAds)
			if err == nil || called || res != nil {
				t.Fatalf("= %+v, called=%v, err=%v; want a local refusal", res, called, err)
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}
