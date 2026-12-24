// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
)

func metaLeadFormFixture() meta.LeadFormSpec {
	return meta.LeadFormSpec{Name: "CFP", PrivacyPolicyURL: "https://example.org/privacy",
		Questions: []meta.LeadFormQuestion{{PredefinedField: "EMAIL"}}}
}

// The form is made on the resolved connection's page_id.
func TestMetaDispatcher_CreateMetaLeadForm_UsesTheConnectionPage(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if r.Method == http.MethodPost {
			_, _ = io.WriteString(w, `{"id":"1111"}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"987654321","access_token":"page-token"}`)
	}))
	defer srv.Close()
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{}, meta.WithBaseURL(srv.URL))
	res, called, err := d.CreateMetaLeadForm(context.Background(), "cncf", model.ProviderMetaAds, metaLeadFormFixture())
	if err != nil || !called || *res != (model.MetaLeadFormCreated{PageID: "987654321", ID: "1111", Name: "CFP"}) {
		t.Fatalf("CreateMetaLeadForm = %+v, %v, %v", res, called, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 2 || paths[0] != "GET /987654321" || paths[1] != "POST /987654321/leadgen_forms" {
		t.Errorf("requests = %v", paths)
	}
}

// An invalid form, an unusable connection and no connection are refused with nothing sent.
func TestMetaDispatcher_CreateMetaLeadForm_RefusesLocally(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	}))
	defer srv.Close()
	badPage := activeMetaConn(goodMetaCreds)
	badPage.ProviderConfig = map[string]string{"page_id": "../me"}
	invalid := metaLeadFormFixture()
	invalid.PrivacyPolicyURL = ""
	for _, tc := range []struct {
		name string
		conn fakeConnReader
		form meta.LeadFormSpec
		want error
	}{
		{"invalid form", fakeConnReader{err: errors.New("must not be read")}, invalid, meta.ErrLeadFormInvalid},
		{"unusable page id", fakeConnReader{conn: badPage}, metaLeadFormFixture(), domain.ErrProviderConfigInvalid},
		{"no connection", fakeConnReader{err: domain.ErrNotFound}, metaLeadFormFixture(), domain.ErrNotFound},
	} {
		d := NewMetaDispatcher(tc.conn, identityEncryptor{}, meta.WithBaseURL(srv.URL))
		if _, called, err := d.CreateMetaLeadForm(context.Background(), "cncf", model.ProviderMetaAds, tc.form); called || !errors.Is(err, tc.want) {
			t.Errorf("%s: called %v, err %v; want a local %v", tc.name, called, err, tc.want)
		}
	}
}
