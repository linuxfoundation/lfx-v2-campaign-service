// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// ─── per-creative pause/resume (cs#982) ───

// liCreativeAPI fakes the LinkedIn creative endpoints for campaign 777 under account 123456789:
// the creatives finder, the single-creative GET and its PARTIAL_UPDATE, and the campaign write.
type liCreativeAPI struct {
	mu sync.Mutex
	// creatives maps a creative id to its campaign id and intendedStatus.
	creatives map[string][2]string
	// writeStatus answers a creative write (0: 204, which applies it).
	writeStatus int
	writeBody   string
	// writes lists each creative write as "id=STATUS", in order; campaignWrites each campaign one.
	writes         []string
	campaignWrites []string
	creativeGETs   int
}

func (a *liCreativeAPI) start(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		a.mu.Lock()
		defer a.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		var patch struct {
			Patch struct {
				Set map[string]string `json:"$set"`
			} `json:"patch"`
		}
		_ = json.Unmarshal(body, &patch)
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/adAccounts/123456789/creatives"):
			var els []string
			for id, c := range a.creatives {
				if c[0] == "777" {
					els = append(els, fmt.Sprintf(`{"id":"urn:li:sponsoredCreative:%s"}`, id))
				}
			}
			_, _ = io.WriteString(w, `{"elements":[`+strings.Join(els, ",")+`],"metadata":{}}`)
		case strings.Contains(r.URL.Path, "/adAccounts/123456789/creatives/urn:li:sponsoredCreative:"):
			id := r.URL.Path[strings.LastIndex(r.URL.Path, ":")+1:]
			c, ok := a.creatives[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if r.Method == http.MethodGet {
				a.creativeGETs++
				_, _ = fmt.Fprintf(w, `{"id":"urn:li:sponsoredCreative:%s","account":"urn:li:sponsoredAccount:123456789","campaign":"urn:li:sponsoredCampaign:%s","intendedStatus":"%s"}`, id, c[0], c[1])
				return
			}
			st := patch.Patch.Set["intendedStatus"]
			a.writes = append(a.writes, id+"="+st)
			if a.writeStatus != 0 {
				w.WriteHeader(a.writeStatus)
				_, _ = io.WriteString(w, a.writeBody)
				return
			}
			a.creatives[id] = [2]string{c[0], st}
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, liCampaignPath) && r.Method == http.MethodPost:
			a.campaignWrites = append(a.campaignWrites, patch.Patch.Set["status"])
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func (a *liCreativeAPI) snapshot() (writes, campaignWrites []string, gets int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.writes...), append([]string(nil), a.campaignWrites...), a.creativeGETs
}

func liCreativeDispatcher(t *testing.T, a *liCreativeAPI) *LinkedInDispatcher {
	t.Helper()
	return NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
		linkedin.WithBaseURL(a.start(t)), linkedin.WithClock(liScheduleNow))
}

func liCreativeRow(result string) *model.Campaign {
	row := liRow()
	if result != "" {
		row.Result = json.RawMessage(result)
	}
	return row
}

func TestLinkedInCreativeStatus_PauseSendsOneWriteAfterTheRead(t *testing.T) {
	api := &liCreativeAPI{creatives: map[string][2]string{"901": {"777", "ACTIVE"}}}
	d := liCreativeDispatcher(t, api)
	hooked := 0
	res, err := d.ToggleLinkedInCreativeStatus(context.Background(), "proj", model.ProviderLinkedInAds, liCreativeRow(""), "901", "PAUSED",
		func(context.Context) error {
			hooked++
			// The record is written AFTER the read and BEFORE the write.
			if writes, _, gets := api.snapshot(); len(writes) != 0 || gets != 1 {
				t.Errorf("beforeWrite ran with writes=%v gets=%d, want none sent and one read", writes, gets)
			}
			return nil
		})
	if err != nil {
		t.Fatalf("toggle: %v", err)
	}
	writes, _, gets := api.snapshot()
	if res.Outcome != model.MetaAdSetApplied || res.PreviousStatus != "ACTIVE" || hooked != 1 || gets != 1 || len(writes) != 1 || writes[0] != "901=PAUSED" {
		t.Fatalf("outcome=%s previous=%s hooked=%d gets=%d writes=%v", res.Outcome, res.PreviousStatus, hooked, gets, writes)
	}
}

func TestLinkedInCreativeStatus_BeforeWriteFailureSendsNothing(t *testing.T) {
	api := &liCreativeAPI{creatives: map[string][2]string{"901": {"777", "ACTIVE"}}}
	d := liCreativeDispatcher(t, api)
	hookErr := errors.New("record write failed")
	_, err := d.ToggleLinkedInCreativeStatus(context.Background(), "proj", model.ProviderLinkedInAds, liCreativeRow(""), "901", "PAUSED",
		func(context.Context) error { return hookErr })
	if !errors.Is(err, hookErr) {
		t.Fatalf("err = %v, want the hook's error", err)
	}
	if writes, _, _ := api.snapshot(); len(writes) != 0 {
		t.Fatalf("writes = %v, want none after a failed record", writes)
	}
}

func TestLinkedInCreativeStatus_AlreadyInStateSendsNothing(t *testing.T) {
	api := &liCreativeAPI{creatives: map[string][2]string{"901": {"777", "PAUSED"}}}
	d := liCreativeDispatcher(t, api)
	res, err := d.ToggleLinkedInCreativeStatus(context.Background(), "proj", model.ProviderLinkedInAds, liCreativeRow(""), "901", "PAUSED",
		func(context.Context) error { t.Error("beforeWrite ran for ALREADY_IN_STATE"); return nil })
	if err != nil || res.Outcome != model.MetaAdSetAlreadyInState {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if writes, _, _ := api.snapshot(); len(writes) != 0 {
		t.Fatalf("writes = %v, want none", writes)
	}
}

// TestLinkedInCreativeStatus_RefusalsSendNoWrite: every guard is decided with no write.
func TestLinkedInCreativeStatus_RefusalsSendNoWrite(t *testing.T) {
	for name, tc := range map[string]struct {
		creatives map[string][2]string
		row       *model.Campaign
		id        string
		want      error
	}{
		"invalid id":          {nil, liCreativeRow(""), "0901", domain.ErrLinkedInCreativeInvalid},
		"another campaign":    {map[string][2]string{"901": {"778", "ACTIVE"}}, liCreativeRow(""), "901", domain.ErrLinkedInCreativeNotInCampaign},
		"archived":            {map[string][2]string{"901": {"777", "ARCHIVED"}}, liCreativeRow(""), "901", domain.ErrLinkedInCreativeUnwritable},
		"adopted":             {map[string][2]string{"901": {"777", "ACTIVE"}}, liCreativeRow(`{"accountId":"123456789","campaignId":"777","adopted":true}`), "901", domain.ErrLinkedInCreativeAdopted},
		"unreadable (404)":    {map[string][2]string{}, liCreativeRow(""), "901", nil},
		"unknown status":      {map[string][2]string{"901": {"777", "SOMETHING_NEW"}}, liCreativeRow(""), "901", nil},
		"unreported campaign": {map[string][2]string{"901": {"", "ACTIVE"}}, liCreativeRow(""), "901", domain.ErrLinkedInCreativeNotInCampaign},
	} {
		t.Run(name, func(t *testing.T) {
			api := &liCreativeAPI{creatives: tc.creatives}
			d := liCreativeDispatcher(t, api)
			_, err := d.ToggleLinkedInCreativeStatus(context.Background(), "proj", model.ProviderLinkedInAds, tc.row, tc.id, "PAUSED",
				func(context.Context) error { t.Error("beforeWrite ran on a refusal"); return nil })
			if err == nil {
				t.Fatal("want a refusal")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if writes, _, _ := api.snapshot(); len(writes) != 0 {
				t.Fatalf("writes = %v, want none", writes)
			}
		})
	}
}

// TestLinkedInCreativeStatus_WriteClassification: LinkedIn's answer to the single write.
func TestLinkedInCreativeStatus_WriteClassification(t *testing.T) {
	for name, tc := range map[string]struct {
		status      int
		body        string
		inReview    bool
		unconfirmed bool
	}{
		"in review 400":   {http.StatusBadRequest, `{"message":"Creative is UNDER_REVIEW and cannot be paused"}`, true, false},
		"other 400":       {http.StatusBadRequest, `{"message":"INVALID_FIELD"}`, false, false},
		"500 unconfirmed": {http.StatusInternalServerError, `{}`, false, true},
		"429 unconfirmed": {http.StatusTooManyRequests, `{}`, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			api := &liCreativeAPI{creatives: map[string][2]string{"901": {"777", "ACTIVE"}}, writeStatus: tc.status, writeBody: tc.body}
			d := liCreativeDispatcher(t, api)
			_, err := d.ToggleLinkedInCreativeStatus(context.Background(), "proj", model.ProviderLinkedInAds, liCreativeRow(""), "901", "PAUSED", nil)
			if err == nil {
				t.Fatal("want an error")
			}
			if got := errors.Is(err, domain.ErrLinkedInCreativeInReview); got != tc.inReview {
				t.Errorf("in review = %v, want %v (%v)", got, tc.inReview, err)
			}
			var u interface{ Unconfirmed() bool }
			if got := errors.As(err, &u) && u.Unconfirmed(); got != tc.unconfirmed {
				t.Errorf("unconfirmed = %v, want %v (%v)", got, tc.unconfirmed, err)
			}
			if writes, _, _ := api.snapshot(); len(writes) != 1 {
				t.Errorf("writes = %v, want exactly one (never retried)", writes)
			}
		})
	}
}

// TestLinkedInToggleStatus_ResumeKeepsDeliberatePause is the LC1 decision: a creative paused on
// purpose stays PAUSED when the campaign is resumed, while its siblings and the campaign activate.
func TestLinkedInToggleStatus_ResumeKeepsDeliberatePause(t *testing.T) {
	api := &liCreativeAPI{creatives: map[string][2]string{"900": {"777", "PAUSED"}, "901": {"777", "PAUSED"}}}
	d := liCreativeDispatcher(t, api)
	row := liCreativeRow(`{"accountId":"123456789","campaignId":"777","userPausedCreativeIds":["901"]}`)
	if err := d.ToggleStatus(context.Background(), "proj", model.ProviderLinkedInAds, row, model.CampaignRunActive); err != nil {
		t.Fatalf("resume: %v", err)
	}
	writes, campaignWrites, _ := api.snapshot()
	if len(writes) != 1 || writes[0] != "900=ACTIVE" {
		t.Fatalf("creative writes = %v, want only 900=ACTIVE (901 is held)", writes)
	}
	if len(campaignWrites) != 1 || campaignWrites[0] != "ACTIVE" {
		t.Fatalf("campaign writes = %v, want one ACTIVE", campaignWrites)
	}
}

// TestLinkedInToggleStatus_HeldRefusalsWriteNothing: a held creative ACTIVE on LinkedIn, or every
// creative held, refuses the resume before any write.
func TestLinkedInToggleStatus_HeldRefusalsWriteNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		creatives map[string][2]string
		held      string
		want      error
	}{
		"held is active": {map[string][2]string{"900": {"777", "PAUSED"}, "901": {"777", "ACTIVE"}}, `["901"]`, domain.ErrLinkedInHeldCreativeActive},
		"all held":       {map[string][2]string{"900": {"777", "PAUSED"}, "901": {"777", "PAUSED"}}, `["900","901"]`, domain.ErrLinkedInAllCreativesHeld},
	} {
		t.Run(name, func(t *testing.T) {
			api := &liCreativeAPI{creatives: tc.creatives}
			d := liCreativeDispatcher(t, api)
			row := liCreativeRow(`{"accountId":"123456789","campaignId":"777","userPausedCreativeIds":` + tc.held + `}`)
			err := d.ToggleStatus(context.Background(), "proj", model.ProviderLinkedInAds, row, model.CampaignRunActive)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			writes, campaignWrites, _ := api.snapshot()
			if len(writes) != 0 || len(campaignWrites) != 0 {
				t.Fatalf("writes = %v, campaign writes = %v, want none", writes, campaignWrites)
			}
		})
	}
}

// TestLinkedInToggleStatus_HeldElsewhereIsLeftAlone: a held creative whose own read reports another
// campaign neither blocks the resume (the creative lever refuses it too, so a refusal here could
// never be cleared) nor is lifted.
func TestLinkedInToggleStatus_HeldElsewhereIsLeftAlone(t *testing.T) {
	api := &liCreativeAPI{creatives: map[string][2]string{"900": {"777", "PAUSED"}, "901": {"777", "PAUSED"}}}
	d := NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
		linkedin.WithBaseURL(liMisreportingServer(t, api)), linkedin.WithClock(liScheduleNow))
	row := liCreativeRow(`{"accountId":"123456789","campaignId":"777","userPausedCreativeIds":["901"]}`)
	if err := d.ToggleStatus(context.Background(), "proj", model.ProviderLinkedInAds, row, model.CampaignRunActive); err != nil {
		t.Fatalf("resume: %v", err)
	}
	writes, campaignWrites, _ := api.snapshot()
	if strings.Join(writes, ",") != "900=ACTIVE" || strings.Join(campaignWrites, ",") != "ACTIVE" {
		t.Fatalf("creative writes = %v, campaign writes = %v; want only 900 lifted, then the campaign", writes, campaignWrites)
	}
}

// liMisreportingServer fronts api, answering creative 901's single GET as campaign 778.
func liMisreportingServer(t *testing.T, api *liCreativeAPI) string {
	t.Helper()
	inner := api.start(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "sponsoredCreative:901") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"urn:li:sponsoredCreative:901","campaign":"urn:li:sponsoredCampaign:778","intendedStatus":"PAUSED"}`)
			return
		}
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, inner+r.URL.RequestURI(), r.Body)
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}
