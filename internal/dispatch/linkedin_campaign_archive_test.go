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
	readStatus  int // the campaign read's answer, 0: 200
	writes      []string
	reads       int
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
			a.reads++
			if a.readStatus != 0 {
				w.WriteHeader(a.readStatus)
				return
			}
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
			recorded := 0
			beforeWrite := func(context.Context) error {
				if len(api.sent()) != 0 {
					t.Fatal("beforeWrite ran after the write")
				}
				recorded++
				return nil
			}
			res, err := api.dispatcher(t).ArchiveLinkedInCampaign(context.Background(), "proj", model.ProviderLinkedInAds, liRow(), beforeWrite)
			// beforeWrite runs exactly when the write is sent, so a refusal never records.
			if recorded != tc.wantWrites {
				t.Fatalf("beforeWrite ran %d times, want %d", recorded, tc.wantWrites)
			}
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
	for name, tc := range map[string]struct {
		mut  func(*model.Campaign)
		want error
	}{
		"adopted": {mut: func(c *model.Campaign) { c.Result = json.RawMessage(`{"accountId":"123456789","adopted":true}`) },
			want: domain.ErrLinkedInArchiveUnwritable},
		"bad stored id": {mut: func(c *model.Campaign) { c.PlatformCampaignID = "abc" }, want: domain.ErrStoredPlatformIDInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			api := &liArchiveAPI{campaign: liCampaignJSON(liStatus("PAUSED"))}
			row := liRow()
			tc.mut(row)
			_, err := api.dispatcher(t).ArchiveLinkedInCampaign(context.Background(), "proj", model.ProviderLinkedInAds, row, nil)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			api.mu.Lock()
			reads := api.reads
			api.mu.Unlock()
			if w := api.sent(); len(w) != 0 || reads != 0 {
				t.Fatalf("writes = %q, reads = %d; want none", w, reads)
			}
		})
	}
}

// A campaign resume on a row that records the archive reads LinkedIn first: still ARCHIVED is
// ErrLinkedInArchivedActivate and a failed read is an error, both with nothing written.
func TestToggleStatus_ArchivedCampaignIsNotResumed(t *testing.T) {
	archived := func() *model.Campaign {
		row := liRow()
		res, err := model.WithLinkedInArchivedAt(row.Result, liScheduleNow())
		if err != nil {
			t.Fatal(err)
		}
		row.Result = res
		return row
	}
	t.Run("still archived", func(t *testing.T) {
		api := &liArchiveAPI{campaign: liCampaignJSON(liStatus("ARCHIVED"))}
		err := api.dispatcher(t).ToggleStatus(context.Background(), "proj", model.ProviderLinkedInAds, archived(), model.CampaignRunActive)
		if !errors.Is(err, domain.ErrLinkedInArchivedActivate) || len(api.sent()) != 0 {
			t.Fatalf("err = %v, writes %q; want ErrLinkedInArchivedActivate and nothing sent", err, api.sent())
		}
	})
	t.Run("no status reported", func(t *testing.T) {
		api := &liArchiveAPI{campaign: strings.Replace(liCampaignJSON(), `"status":"ACTIVE",`, ``, 1)}
		err := api.dispatcher(t).ToggleStatus(context.Background(), "proj", model.ProviderLinkedInAds, archived(), model.CampaignRunActive)
		if !errors.Is(err, domain.ErrLinkedInArchivedActivate) || len(api.sent()) != 0 {
			t.Fatalf("err = %v, writes %q; want ErrLinkedInArchivedActivate and nothing sent", err, api.sent())
		}
	})
	t.Run("pause of an archived campaign sends nothing", func(t *testing.T) {
		api := &liArchiveAPI{campaign: liCampaignJSON(liStatus("ARCHIVED"))}
		err := api.dispatcher(t).ToggleStatus(context.Background(), "proj", model.ProviderLinkedInAds, archived(), model.CampaignRunPaused)
		if err != nil || len(api.sent()) != 0 {
			t.Fatalf("err = %v, writes %q; want success with nothing sent (a PAUSED write would un-archive it)", err, api.sent())
		}
	})
	t.Run("read fails", func(t *testing.T) {
		api := &liArchiveAPI{campaign: liCampaignJSON(), readStatus: http.StatusBadGateway}
		err := api.dispatcher(t).ToggleStatus(context.Background(), "proj", model.ProviderLinkedInAds, archived(), model.CampaignRunActive)
		if err == nil || len(api.sent()) != 0 {
			t.Fatalf("err = %v, writes %q; want an error and nothing sent", err, api.sent())
		}
	})
}

func TestArchiveLinkedInCampaign_OtherAccountIsRefused(t *testing.T) {
	api := &liArchiveAPI{campaign: liCampaignJSON(liStatus("PAUSED"),
		func(s string) string {
			return strings.Replace(s, "urn:li:sponsoredAccount:123456789", "urn:li:sponsoredAccount:999", 1)
		})}
	_, err := api.dispatcher(t).ArchiveLinkedInCampaign(context.Background(), "proj", model.ProviderLinkedInAds, liRow(), nil)
	if !errors.Is(err, domain.ErrCampaignAccountMismatch) || len(api.sent()) != 0 {
		t.Fatalf("err = %v, writes %q; want ErrCampaignAccountMismatch and nothing sent", err, api.sent())
	}
}

// A failed record sends nothing: the archive is written only once beforeWrite has recorded it.
func TestArchiveLinkedInCampaign_BeforeWriteFailureSendsNothing(t *testing.T) {
	api := &liArchiveAPI{campaign: liCampaignJSON(liStatus("PAUSED"))}
	boom := errors.New("row write failed")
	_, err := api.dispatcher(t).ArchiveLinkedInCampaign(context.Background(), "proj", model.ProviderLinkedInAds, liRow(), func(context.Context) error { return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the beforeWrite error", err)
	}
	if w := api.sent(); len(w) != 0 {
		t.Fatalf("writes = %q, want none", w)
	}
}
