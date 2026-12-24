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
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
)

// The read goes to the connection's ad account and maps every row.
func TestMeta_ListCustomConversionsReadsTheConnectionsAccount(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if r.URL.Path != "/act_777/customconversions" {
			t.Errorf("unexpected request %s", r.URL.RequestURI())
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"111","name":"Registration","custom_event_type":"LEAD","pixel":{"id":"4242"},"last_fired_time":"2026-12-01T09:30:00+0000","is_archived":false,"is_unavailable":true},{"id":"222"}]}`)
	}))
	defer srv.Close()
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{}, meta.WithBaseURL(srv.URL))
	res, called, err := d.ListMetaCustomConversions(context.Background(), "cncf", model.ProviderMetaAds)
	if err != nil || !called {
		t.Fatalf("ListMetaCustomConversions: called=%v err=%v", called, err)
	}
	if res.AccountID != "act_777" {
		t.Fatalf("res = %+v", res)
	}
	fired := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	want := []model.MetaCustomConversion{
		{ID: "111", Name: "Registration", EventType: new("LEAD"), PixelID: new("4242"), LastFiredTime: &fired, Archived: new(false), Unavailable: new(true)},
		{ID: "222"},
	}
	if !reflect.DeepEqual(res.CustomConversions, want) {
		t.Fatalf("rows = %+v, want %+v", res.CustomConversions, want)
	}
	if atomic.LoadInt32(&hits) != 1 {
		t.Fatalf("%d requests, want 1", hits)
	}
}

// A project with no Meta connection of its own reads the LF system account, as its create would.
func TestMeta_ListCustomConversionsFollowsTheCreatesSystemFallback(t *testing.T) {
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
	res, called, err := d.ListMetaCustomConversions(context.Background(), "cncf", model.ProviderMetaAds)
	if err != nil || !called || res.AccountID != "act_999" || res.CustomConversions == nil {
		t.Fatalf("= %+v, called=%v, err=%v; want the system account's (empty) list", res, called, err)
	}
	if got, _ := path.Load().(string); got != "/act_999/customconversions" {
		t.Fatalf("read %q, want /act_999/customconversions", got)
	}
}

// Local refusals send nothing and report called=false.
func TestMeta_ListCustomConversionsLocalRefusals(t *testing.T) {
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
			res, called, err := d.ListMetaCustomConversions(context.Background(), "cncf", model.ProviderMetaAds)
			if err == nil || called || res != nil {
				t.Fatalf("= %+v, called=%v, err=%v; want a local refusal", res, called, err)
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}
