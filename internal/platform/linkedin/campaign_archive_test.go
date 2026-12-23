// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestDecideArchive(t *testing.T) {
	s := func(v string) *CampaignSettings { return &CampaignSettings{Status: &v} }
	for name, tc := range map[string]struct {
		in       *CampaignSettings
		wantSend bool
		wantErr  error
	}{
		"paused":           {in: s("PAUSED"), wantSend: true},
		"draft":            {in: s("DRAFT"), wantSend: true},
		"completed":        {in: s("COMPLETED"), wantSend: true},
		"archived already": {in: s("ARCHIVED")},
		"active":           {in: s("ACTIVE"), wantErr: ErrArchiveActive},
		"canceled":         {in: s("CANCELED"), wantErr: ErrArchiveUnwritable},
		"pending deletion": {in: s("PENDING_DELETION"), wantErr: ErrArchiveUnwritable},
		"no status":        {in: &CampaignSettings{}, wantErr: ErrArchiveUnwritable},
		"no read":          {wantErr: ErrArchiveUnwritable},
	} {
		t.Run(name, func(t *testing.T) {
			send, err := DecideArchive(tc.in)
			if send != tc.wantSend || !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Fatalf("DecideArchive = %v, %v; want %v, %v", send, err, tc.wantSend, tc.wantErr)
			}
		})
	}
}

func TestArchiveCampaign(t *testing.T) {
	for name, tc := range map[string]struct {
		status          int
		wantRefused     bool
		wantUnconfirmed bool
	}{
		"applied":         {status: http.StatusNoContent},
		"refused 422":     {status: http.StatusUnprocessableEntity, wantRefused: true},
		"refused 400":     {status: http.StatusBadRequest, wantRefused: true},
		"unconfirmed 502": {status: http.StatusBadGateway, wantUnconfirmed: true},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var calls []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				calls = append(calls, r.Method+" "+r.URL.Path+" "+r.Header.Get("X-Restli-Method")+" "+string(body))
				mu.Unlock()
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL), WithClock(fixedClock()))
			err := c.ArchiveCampaign(context.Background(), "555")
			if (err == nil) != (!tc.wantRefused && !tc.wantUnconfirmed) || errors.Is(err, ErrArchiveRefused) != tc.wantRefused ||
				IsOutcomeUnconfirmed(err) != tc.wantUnconfirmed {
				t.Fatalf("err = %v (refused %v, unconfirmed %v)", err, errors.Is(err, ErrArchiveRefused), IsOutcomeUnconfirmed(err))
			}
			mu.Lock()
			defer mu.Unlock()
			want := "POST /adAccounts/" + testConfig().DefaultAccountID + "/adCampaigns/555 PARTIAL_UPDATE " + `{"patch":{"$set":{"status":"ARCHIVED"}}}`
			if len(calls) != 1 || calls[0] != want {
				t.Fatalf("calls = %q, want exactly one %q (sent once, never retried)", calls, want)
			}
		})
	}
}

func TestArchiveCampaign_RefusesABadIDBeforeSending(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("nothing may be sent") }))
	defer srv.Close()
	c := NewClient(Credentials{AccessToken: "t"}, testConfig(), WithBaseURL(srv.URL))
	if err := c.ArchiveCampaign(context.Background(), "12a"); err == nil {
		t.Fatal("want an error for a non-numeric id")
	}
}
