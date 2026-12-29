// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
)

// The audience is made in the connection's ad account and, for a Page audience, about the connection's Page.
func TestMetaDispatcher_CreateMetaCustomAudience(t *testing.T) {
	var mu sync.Mutex
	var path, body string
	// take returns the last request and forgets it.
	take := func() (string, string) {
		mu.Lock()
		defer mu.Unlock()
		p, b := path, body
		path, body = "", ""
		return p, b
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		path, body = r.Method+" "+r.URL.Path, string(raw)
		mu.Unlock()
		_, _ = io.WriteString(w, `{"id":"23851"}`)
	}))
	defer srv.Close()
	pageKind := meta.CustomAudienceSpec{Name: "P", Kind: meta.AudienceKindPage, Event: "page_engaged", RetentionDays: 30}
	website := meta.CustomAudienceSpec{Name: "W", Kind: meta.AudienceKindWebsite, PixelID: "55", URLContains: []string{"a.org"}, RetentionDays: 30}
	d := NewMetaDispatcher(fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, identityEncryptor{}, meta.WithBaseURL(srv.URL))
	res, called, err := d.CreateMetaCustomAudience(context.Background(), "cncf", model.ProviderMetaAds, pageKind)
	if err != nil || !called || *res != (model.MetaCustomAudienceCreated{AccountID: "act_777", ID: "23851", Name: "P"}) {
		t.Fatalf("created %+v, %v, %v", res, called, err)
	}
	if p, b := take(); p != "POST /act_777/customaudiences" || !strings.Contains(b, `\"id\":\"987654321\",\"type\":\"page\"`) {
		t.Errorf("sent %s %s", p, b)
	}

	noPage := activeMetaConn(goodMetaCreds)
	noPage.ProviderConfig = map[string]string{"page_id": "../me"}
	noAccount := activeMetaConn(goodMetaCreds)
	noAccount.AccountID = ""
	for name, tc := range map[string]struct {
		conn fakeConnReader
		spec meta.CustomAudienceSpec
		want error // nil is a create
	}{
		"invalid":                        {fakeConnReader{err: errors.New("must not be read")}, meta.CustomAudienceSpec{}, meta.ErrAudienceInvalid},
		"no connection":                  {fakeConnReader{err: domain.ErrNotFound}, website, domain.ErrNotFound},
		"no ad account":                  {fakeConnReader{conn: noAccount}, website, domain.ErrAccountNotSelected},
		"a Page audience without a Page": {fakeConnReader{conn: noPage}, pageKind, domain.ErrProviderConfigInvalid},
		"a site audience without a Page": {fakeConnReader{conn: noPage}, website, nil},
	} {
		_, called, err := NewMetaDispatcher(tc.conn, identityEncryptor{}, meta.WithBaseURL(srv.URL)).CreateMetaCustomAudience(context.Background(), "cncf", model.ProviderMetaAds, tc.spec)
		p, _ := take()
		if !errors.Is(err, tc.want) || called != (tc.want == nil) || (p != "") != called {
			t.Errorf("%s: called %v, sent %q, err %v", name, called, p, err)
		}
	}
}
