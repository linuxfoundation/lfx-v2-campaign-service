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
	"sync/atomic"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
)

// The pixel is checked against the connection's ad account, and a connection without a usable account sends nothing.
func TestRedditDispatcher_SendRedditConversionEvents(t *testing.T) {
	var posts atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v3/ad_accounts/t2_acct/pixels":
			_, _ = io.WriteString(w, `{"data":[{"id":"t2_5","name":"p"}],"pagination":{"next_url":null}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v3/pixels/t2_5/conversion_events":
			posts.Add(1)
			_, _ = io.WriteString(w, `{"data":{"message":"Successfully processed 1 conversion events."}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "expires_in": 3600})
	}))
	defer tok.Close()
	spec := reddit.ConversionEventsSpec{PixelID: "t2_5", Events: []reddit.ConversionEvent{{TrackingType: "LEAD", ID: "1", Time: time.Now().Add(-time.Hour),
		SourceURL: "https://example.org/", ClickID: "31"}}}
	noAccount, badAccount := activeRedditConn(goodRedditCreds), activeRedditConn(goodRedditCreds)
	noAccount.AccountID, badAccount.AccountID = "", "a/b"
	for name, tc := range map[string]struct {
		conn fakeConnReader
		spec reddit.ConversionEventsSpec
		want error // nil is a send
	}{
		"sent":           {fakeConnReader{conn: activeRedditConn(goodRedditCreds)}, spec, nil},
		"invalid":        {fakeConnReader{err: errors.New("must not be read")}, reddit.ConversionEventsSpec{}, reddit.ErrConversionEventsInvalid},
		"no connection":  {fakeConnReader{err: domain.ErrNotFound}, spec, domain.ErrNotFound},
		"no ad account":  {fakeConnReader{conn: noAccount}, spec, domain.ErrAccountNotSelected},
		"bad ad account": {fakeConnReader{conn: badAccount}, spec, domain.ErrProviderConfigInvalid},
	} {
		posts.Store(0)
		d := NewRedditDispatcher(tc.conn, identityEncryptor{}, reddit.WithBaseURL(api.URL+"/api/v3"), reddit.WithTokenURL(tok.URL))
		res, called, err := d.SendRedditConversionEvents(context.Background(), "cncf", model.ProviderRedditAds, tc.spec)
		if !errors.Is(err, tc.want) || called != (tc.want == nil) || (posts.Load() == 1) != called {
			t.Errorf("%s: called %v, %d POSTs, err %v", name, called, posts.Load(), err)
		}
		if tc.want == nil && (res == nil || res.AccountID != "t2_acct" || res.PixelID != "t2_5" || res.Sent != 1 || res.Processed == nil || *res.Processed != 1) {
			t.Errorf("%s: %+v", name, res)
		}
	}
}
