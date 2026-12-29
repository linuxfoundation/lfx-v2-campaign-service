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
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
)

// The pixel is checked against the connection's ad account, and a connection without a usable account sends nothing.
func TestMetaDispatcher_SendMetaConversionEvents(t *testing.T) {
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/act_777/adspixels":
			_, _ = io.WriteString(w, `{"data":[{"id":"55","name":"p"}]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/55/events":
			posts.Add(1)
			_, _ = io.WriteString(w, `{"events_received":1}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	spec := meta.ConversionEventsSpec{PixelID: "55", Events: []meta.ConversionEvent{{Name: "Lead", ID: "1", Time: time.Now().Add(-time.Hour),
		SourceURL: "https://example.org/", ClientUserAgent: "UA", FBP: "fb.1.1.2"}}}
	noAccount := activeMetaConn(goodMetaCreds)
	noAccount.AccountID = ""
	for name, tc := range map[string]struct {
		conn fakeConnReader
		spec meta.ConversionEventsSpec
		want error // nil is a send
	}{
		"sent":          {fakeConnReader{conn: activeMetaConn(goodMetaCreds)}, spec, nil},
		"invalid":       {fakeConnReader{err: errors.New("must not be read")}, meta.ConversionEventsSpec{}, meta.ErrConversionEventsInvalid},
		"no connection": {fakeConnReader{err: domain.ErrNotFound}, spec, domain.ErrNotFound},
		"no ad account": {fakeConnReader{conn: noAccount}, spec, domain.ErrAccountNotSelected},
	} {
		posts.Store(0)
		res, called, err := NewMetaDispatcher(tc.conn, identityEncryptor{}, meta.WithBaseURL(srv.URL)).SendMetaConversionEvents(context.Background(), "cncf", model.ProviderMetaAds, tc.spec)
		if !errors.Is(err, tc.want) || called != (tc.want == nil) || (posts.Load() == 1) != called {
			t.Errorf("%s: called %v, %d POSTs, err %v", name, called, posts.Load(), err)
		}
		if tc.want == nil && (res == nil || *res != (model.MetaConversionEventsSent{AccountID: "act_777", PixelID: "55", Sent: 1, Received: 1})) {
			t.Errorf("%s: %+v", name, res)
		}
	}
}
