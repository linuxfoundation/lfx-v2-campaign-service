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
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// ─── add one creative (cs#1035) ───

// liAddAPI fakes campaign 777 under account 123456789: the campaign read (campaign), the creatives
// finder and single-creative read over existing, the dark post and creative POSTs, and the
// intendedStatus PARTIAL_UPDATE (activateStatus, 0: 204). Every mutating request is logged.
type liAddAPI struct {
	mu             sync.Mutex
	campaign       string
	existing       map[string][2]string // creative id -> campaign id, intendedStatus
	activateStatus int
	mutations      []string
}

func (a *liAddAPI) start(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		a.mu.Lock()
		defer a.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(p, liCampaignPath):
			_, _ = io.WriteString(w, a.campaign)
		case r.Method == http.MethodGet && strings.HasSuffix(p, "/adAccounts/123456789/creatives"):
			var els []string
			for id, c := range a.existing {
				if c[0] == "777" {
					els = append(els, fmt.Sprintf(`{"id":"urn:li:sponsoredCreative:%s"}`, id))
				}
			}
			_, _ = io.WriteString(w, `{"elements":[`+strings.Join(els, ",")+`],"metadata":{}}`)
		case r.Method == http.MethodGet && strings.Contains(p, "/creatives/urn:li:sponsoredCreative:"):
			id := p[strings.LastIndex(p, ":")+1:]
			c, ok := a.existing[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":"urn:li:sponsoredCreative:%s","account":"urn:li:sponsoredAccount:123456789","campaign":"urn:li:sponsoredCampaign:%s","intendedStatus":"%s"}`, id, c[0], c[1])
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/posts"):
			a.mutations = append(a.mutations, "post")
			w.Header().Set("x-restli-id", "urn:li:share:555")
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/adAccounts/123456789/creatives"):
			a.mutations = append(a.mutations, "creative "+string(body))
			w.Header().Set("x-restli-id", "urn:li:sponsoredCreative:950")
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost && strings.Contains(p, "/creatives/urn:li:sponsoredCreative:"):
			a.mutations = append(a.mutations, "status "+p[strings.LastIndex(p, ":")+1:]+" "+string(body))
			if a.activateStatus != 0 {
				w.WriteHeader(a.activateStatus)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, p)
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func (a *liAddAPI) writes() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.mutations...)
}

func liAddDispatcher(t *testing.T, a *liAddAPI) *LinkedInDispatcher {
	t.Helper()
	return NewLinkedInDispatcher(fakeConnReader{conn: activeLinkedInConn(goodLinkedInCreds)}, identityEncryptor{},
		linkedin.WithBaseURL(a.start(t)), linkedin.WithClock(liScheduleNow))
}

func liAddRow(snapshot string) *model.Campaign {
	row := liRow()
	row.ConfigSnapshot = json.RawMessage(snapshot)
	return row
}

func liAddBrief() *model.CampaignBrief {
	return &model.CampaignBrief{ID: "b1", ProjectID: "proj", URL: "https://events.example.org/register",
		EventDetails: json.RawMessage(`{"eventName":"KubeCon EU"}`)}
}

func liAdd() model.LinkedInCreativeAdd {
	return model.LinkedInCreativeAdd{IntroText: "Join us", Headline: "Register now"}
}

const liImageSnapshot = `{"variants":[{"introText":"a","headline":"b"}],"budgetUsd":100}`

func TestAddLinkedInCreative_CreatesADraftThenActivates(t *testing.T) {
	api := &liAddAPI{campaign: liCampaignJSON(), existing: map[string][2]string{"901": {"777", "ACTIVE"}, "902": {"777", "PAUSED"}}}
	d := liAddDispatcher(t, api)
	add := liAdd()
	add.Activate = true
	res, err := d.AddLinkedInCreative(context.Background(), "proj", model.ProviderLinkedInAds, liAddRow(liImageSnapshot), liAddBrief(), add)
	if err != nil {
		t.Fatalf("AddLinkedInCreative: %v", err)
	}
	if res.CreativeID != "950" || res.PostURN != "urn:li:share:555" || res.IntendedStatus != "ACTIVE" {
		t.Fatalf("result = %+v", res)
	}
	w := api.writes()
	if len(w) != 3 || w[0] != "post" || !strings.Contains(w[1], `"intendedStatus":"DRAFT"`) || !strings.Contains(w[1], `KubeCon EU | variant-3`) ||
		!strings.HasPrefix(w[2], "status 950 ") || !strings.Contains(w[2], `"ACTIVE"`) {
		t.Fatalf("writes = %q, want the dark post, a DRAFT creative named variant-3 (two exist), then ACTIVE on it", w)
	}
}

func TestAddLinkedInCreative_UnconfirmedActivationNamesTheCreative(t *testing.T) {
	api := &liAddAPI{campaign: liCampaignJSON(), activateStatus: http.StatusBadGateway}
	add := liAdd()
	add.Activate = true
	_, err := liAddDispatcher(t, api).AddLinkedInCreative(context.Background(), "proj", model.ProviderLinkedInAds, liAddRow(liImageSnapshot), liAddBrief(), add)
	var we *model.LinkedInCreativeAddWriteError
	if !errors.As(err, &we) || we.CreativeID != "950" || !we.ActivateUnconfirmed {
		t.Fatalf("err = %v, want a write error naming creative 950 with the activation unconfirmed", err)
	}
	if n := len(api.writes()); n != 3 {
		t.Fatalf("%d writes, want 3 (the ACTIVE write sent once, never retried)", n)
	}
}

// Every refusal is decided before anything is written.
func TestAddLinkedInCreative_RefusesBeforeAnyWrite(t *testing.T) {
	t.Setenv(constants.EnvLinkedInAdsLeadGenEnabled, "true")
	for name, tc := range map[string]struct {
		campaign string
		snapshot string
		mut      func(*model.LinkedInCreativeAdd)
		result   string
		want     error
	}{
		"carousel create": {snapshot: `{"format":"carousel"}`, want: domain.ErrLinkedInCreativeAddUnfit},
		"text create":     {snapshot: `{"format":"text"}`, want: domain.ErrLinkedInCreativeAddUnfit},
		"boost create":    {snapshot: `{"format":"boost"}`, want: domain.ErrLinkedInCreativeAddUnfit},
		"no snapshot":     {snapshot: ``, want: domain.ErrLinkedInCreativeAddUnfit},
		"video campaign, image creative": {snapshot: `{"variants":[{"videoAssetId":"0b7f6a7e-2c43-4a8e-9a3e-5c1d7f9b2e11"}]}`,
			want: domain.ErrLinkedInCreativeAddInvalid},
		"linkedin reports a carousel": {campaign: liCampaignJSON(func(s string) string {
			return strings.Replace(s, `"status":"ACTIVE"`, `"status":"ACTIVE","format":"CAROUSEL"`, 1)
		}), want: domain.ErrLinkedInCreativeAddUnfit},
		"linkedin reports archived": {campaign: liCampaignJSON(func(s string) string {
			return strings.Replace(s, `"status":"ACTIVE"`, `"status":"ARCHIVED"`, 1)
		}), want: domain.ErrLinkedInCreativeAddUnfit},
		"empty headline":     {mut: func(a *model.LinkedInCreativeAdd) { a.Headline = "  " }, want: domain.ErrLinkedInCreativeAddInvalid},
		"bad call to action": {mut: func(a *model.LinkedInCreativeAdd) { a.CallToAction = "CLICK" }, want: domain.ErrLinkedInCreativeAddInvalid},
		"bad image asset id": {mut: func(a *model.LinkedInCreativeAdd) { a.ImageAssetID = "nope" }, want: domain.ErrLinkedInCreativeAddInvalid},
		"replace of another campaign's creative": {mut: func(a *model.LinkedInCreativeAdd) { a.ReplacesCreativeID = "903" },
			want: domain.ErrLinkedInCreativeNotInCampaign},
		"replace of an archived creative": {mut: func(a *model.LinkedInCreativeAdd) { a.ReplacesCreativeID = "904" },
			want: domain.ErrLinkedInCreativeUnwritable},
		"lead gen, call to action": {snapshot: `{"objective":"lead_generation","leadGenForm":"42"}`,
			mut: func(a *model.LinkedInCreativeAdd) { a.CallToAction = "REGISTER" }, want: domain.ErrLinkedInCreativeAddInvalid},
		"lead gen record, linkedin objective differs": {snapshot: `{"objective":"lead_generation","leadGenForm":"42"}`,
			want: domain.ErrLinkedInCreativeAddUnfit},
		"adopted": {result: `{"accountId":"123456789","adopted":true}`, want: domain.ErrLinkedInCreativeAdopted},
	} {
		t.Run(name, func(t *testing.T) {
			campaign := tc.campaign
			if campaign == "" {
				campaign = liCampaignJSON()
			}
			snapshot := tc.snapshot
			if snapshot == "" && name != "no snapshot" {
				snapshot = liImageSnapshot
			}
			api := &liAddAPI{campaign: campaign, existing: map[string][2]string{"903": {"778", "ACTIVE"}, "904": {"777", "ARCHIVED"}}}
			add := liAdd()
			if tc.mut != nil {
				tc.mut(&add)
			}
			row := liAddRow(snapshot)
			if tc.result != "" {
				row.Result = json.RawMessage(tc.result)
			}
			_, err := liAddDispatcher(t, api).AddLinkedInCreative(context.Background(), "proj", model.ProviderLinkedInAds, row, liAddBrief(), add)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if w := api.writes(); len(w) != 0 {
				t.Fatalf("writes = %q, want none", w)
			}
		})
	}
}
