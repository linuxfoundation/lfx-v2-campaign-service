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
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
)

// ─── archive a campaign (cs#1040) ───

// liArchiveAPI fakes campaign 777: the read answers campaign, the PARTIAL_UPDATE answers
// writeStatus (0: 204). Every write is logged.
type liArchiveAPI struct {
	mu          sync.Mutex
	campaign    string
	writeStatus int
	writes      []string
}

func (a *liArchiveAPI) dispatcher(t *testing.T) *LinkedInDispatcher {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		a.mu.Lock()
		defer a.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, liCampaignPath):
			_, _ = io.WriteString(w, a.campaign)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, liCampaignPath):
			a.writes = append(a.writes, string(body))
			if a.writeStatus != 0 {
				w.WriteHeader(a.writeStatus)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	return NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
		linkedin.WithBaseURL(srv.URL), linkedin.WithClock(liScheduleNow))
}

func (a *liArchiveAPI) sent() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.writes...)
}

func liStatus(s string) func(string) string {
	return func(in string) string { return strings.Replace(in, `"status":"ACTIVE"`, `"status":"`+s+`"`, 1) }
}

func TestArchiveLinkedInCampaign_Outcomes(t *testing.T) {
	for name, tc := range map[string]struct {
		status      string
		writeStatus int
		wantOutcome string
		wantWrites  int
		wantErr     error
		unconfirmed bool
	}{
		"paused is archived":             {status: "PAUSED", wantOutcome: model.MetaAdSetApplied, wantWrites: 1},
		"completed is archived":          {status: "COMPLETED", wantOutcome: model.MetaAdSetApplied, wantWrites: 1},
		"archived already sends nothing": {status: "ARCHIVED", wantOutcome: model.MetaAdSetAlreadyInState},
		"active is refused":              {status: "ACTIVE", wantErr: domain.ErrLinkedInArchiveActive},
		"canceled is refused":            {status: "CANCELED", wantErr: domain.ErrLinkedInArchiveUnwritable},
		"linkedin refuses":               {status: "PAUSED", writeStatus: http.StatusUnprocessableEntity, wantWrites: 1, wantErr: domain.ErrLinkedInArchiveRefused},
		"unclear outcome":                {status: "PAUSED", writeStatus: http.StatusBadGateway, wantWrites: 1, unconfirmed: true},
	} {
		t.Run(name, func(t *testing.T) {
			api := &liArchiveAPI{campaign: liCampaignJSON(liStatus(tc.status)), writeStatus: tc.writeStatus}
			res, err := api.dispatcher(t).ArchiveLinkedInCampaign(context.Background(), "proj", model.ProviderLinkedInAds, liRow())
			switch {
			case tc.unconfirmed:
				var u interface{ Unconfirmed() bool }
				if !errors.As(err, &u) || !u.Unconfirmed() {
					t.Fatalf("err = %v, want an unconfirmed error", err)
				}
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
			default:
				if err != nil || res.Outcome != tc.wantOutcome || res.PreviousStatus != tc.status {
					t.Fatalf("res = %+v, err = %v; want %s from %s", res, err, tc.wantOutcome, tc.status)
				}
			}
			w := api.sent()
			if len(w) != tc.wantWrites {
				t.Fatalf("writes = %q, want %d", w, tc.wantWrites)
			}
			if len(w) == 1 && w[0] != `{"patch":{"$set":{"status":"ARCHIVED"}}}` {
				t.Fatalf("write = %s", w[0])
			}
		})
	}
}

func TestArchiveLinkedInCampaign_RefusesBeforeAnyRead(t *testing.T) {
	for name, mut := range map[string]func(*model.Campaign){
		"adopted":       func(c *model.Campaign) { c.Result = json.RawMessage(`{"accountId":"123456789","adopted":true}`) },
		"bad stored id": func(c *model.Campaign) { c.PlatformCampaignID = "abc" },
	} {
		t.Run(name, func(t *testing.T) {
			api := &liArchiveAPI{campaign: liCampaignJSON(liStatus("PAUSED"))}
			row := liRow()
			mut(row)
			if _, err := api.dispatcher(t).ArchiveLinkedInCampaign(context.Background(), "proj", model.ProviderLinkedInAds, row); err == nil {
				t.Fatal("want a refusal")
			}
			if w := api.sent(); len(w) != 0 {
				t.Fatalf("writes = %q, want none", w)
			}
		})
	}
}

func TestArchiveLinkedInCampaign_OtherAccountIsRefused(t *testing.T) {
	api := &liArchiveAPI{campaign: liCampaignJSON(liStatus("PAUSED"),
		func(s string) string {
			return strings.Replace(s, "urn:li:sponsoredAccount:123456789", "urn:li:sponsoredAccount:999", 1)
		})}
	_, err := api.dispatcher(t).ArchiveLinkedInCampaign(context.Background(), "proj", model.ProviderLinkedInAds, liRow())
	if !errors.Is(err, domain.ErrCampaignAccountMismatch) || len(api.sent()) != 0 {
		t.Fatalf("err = %v, writes %q; want ErrCampaignAccountMismatch and nothing sent", err, api.sent())
	}
}
