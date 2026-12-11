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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

// Google Ads answers the orchestrator's "is this campaign still there?" before a completed row is
// reused (#737), so a campaign removed in Google Ads no longer holds its brief's slot.
var _ service.UpstreamPresenceChecker = (*GoogleAdsDispatcher)(nil)

// upstreamGoneDispatcher serves searchJSON for every Google Ads search and records each query.
func upstreamGoneDispatcher(t *testing.T, status int, searchJSON string) (*GoogleAdsDispatcher, func() []string) {
	t.Helper()
	var (
		mu      sync.Mutex
		queries []string
	)
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		queries = append(queries, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, searchJSON)
	}))
	t.Cleanup(apiSrv.Close)
	d := NewGoogleAdsDispatcher(
		fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{},
		googleads.WithTokenURL(tokenSrv.URL), googleads.WithBaseURL(apiSrv.URL),
	)
	return d, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), queries...)
	}
}

// removedProbe is a completed Search row created under the connection's customer (1234567890).
func removedProbe() *model.Campaign {
	return &model.Campaign{
		ID: "row-1", Platform: model.ProviderGoogleAds, PlatformCampaignID: "777",
		Result: []byte(`{"customerId":"1234567890"}`),
	}
}

func TestGoogleAds_UpstreamGoneOnlyOnADefiniteAbsence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		search   string
		wantGone bool
	}{
		// GetCampaign excludes REMOVED server-side, so a removed campaign and an unknown id both
		// come back as no rows: the clean absence its contract promises.
		{name: "removed or unknown: no live row", search: `{"results":[]}`, wantGone: true},
		{name: "still live", search: `{"results":[{"campaign":{"resourceName":"customers/1234567890/campaigns/777","id":"777","name":"n","status":"PAUSED","advertisingChannelType":"SEARCH"}}]}`, wantGone: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, queries := upstreamGoneDispatcher(t, http.StatusOK, tc.search)

			gone, err := d.UpstreamGone(context.Background(), "proj", removedProbe())
			if err != nil {
				t.Fatalf("UpstreamGone: %v", err)
			}
			if gone != tc.wantGone {
				t.Errorf("gone = %v, want %v", gone, tc.wantGone)
			}
			q := queries()
			if len(q) != 1 || !strings.Contains(q[0], "campaign.id = 777") || !strings.Contains(q[0], "REMOVED") {
				t.Errorf("queries = %v, want one by-id read that excludes REMOVED", q)
			}
		})
	}
}

// Anything that cannot be settled is an error, never "gone": the orchestrator then keeps reusing
// the row rather than creating a second paid campaign.
func TestGoogleAds_UpstreamGoneRefusesWhatItCannotSettle(t *testing.T) {
	t.Run("Google Ads could not be read", func(t *testing.T) {
		d, _ := upstreamGoneDispatcher(t, http.StatusInternalServerError, `{"error":{"code":500,"message":"synthetic"}}`)
		if gone, err := d.UpstreamGone(context.Background(), "proj", removedProbe()); err == nil || gone {
			t.Errorf("gone, err = %v, %v; want an error and not gone", gone, err)
		}
	})
	for _, tc := range []struct {
		name    string
		result  string
		wantErr error
	}{
		{name: "the row records no creating customer", result: `{}`, wantErr: domain.ErrCampaignProvenanceUnknown},
		{name: "the connection now resolves to another customer", result: `{"customerId":"5555555555"}`, wantErr: domain.ErrCampaignAccountMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, queries := upstreamGoneDispatcher(t, http.StatusOK, `{"results":[]}`)
			c := removedProbe()
			c.Result = []byte(tc.result)

			gone, err := d.UpstreamGone(context.Background(), "proj", c)
			if !errors.Is(err, tc.wantErr) || gone {
				t.Errorf("gone, err = %v, %v; want not gone and %v", gone, err, tc.wantErr)
			}
			if q := queries(); len(q) != 0 {
				t.Errorf("queries = %v, want none: a campaign id is only meaningful in its own customer", q)
			}
		})
	}
	t.Run("the connection could not be resolved", func(t *testing.T) {
		d := NewGoogleAdsDispatcher(fakeConnReader{err: errors.New("no connection")}, identityEncryptor{})
		if gone, err := d.UpstreamGone(context.Background(), "proj", removedProbe()); err == nil || gone {
			t.Errorf("gone, err = %v, %v; want an error and not gone", gone, err)
		}
	})
}

func TestGoogleAds_UpstreamGoneIgnoresARowWithNoCampaign(t *testing.T) {
	d, queries := upstreamGoneDispatcher(t, http.StatusOK, `{"results":[]}`)
	c := removedProbe()
	c.PlatformCampaignID = " "
	if gone, err := d.UpstreamGone(context.Background(), "proj", c); err != nil || gone {
		t.Errorf("gone, err = %v, %v; want false, nil for a row with no upstream campaign", gone, err)
	}
	if q := queries(); len(q) != 0 {
		t.Errorf("queries = %v, want none", q)
	}
}

// A malformed stored customer id is a connection defect, classified before any lookup, even when
// the campaign's provenance carries the same id: the orchestrator then logs its reason token, not
// a validation message (Copilot on #739).
func TestGoogleAds_UpstreamGoneClassifiesAMalformedCustomerID(t *testing.T) {
	conn := activeGoogleAdsConn(goodGoogleAdsCreds)
	conn.AccountID = "123-456-7890"
	d := NewGoogleAdsDispatcher(fakeConnReader{conn: conn}, identityEncryptor{})
	row := removedProbe()
	row.Result = []byte(`{"customerId":"123-456-7890"}`)

	gone, err := d.UpstreamGone(context.Background(), "proj", row)
	if gone || err == nil {
		t.Fatalf("gone, err = %v, %v; want an error and not gone", gone, err)
	}
	if !errors.Is(err, domain.ErrConnectionNotUsable) || !errors.Is(err, domain.ErrProviderConfigInvalid) {
		t.Errorf("err = %v, want ErrConnectionNotUsable and ErrProviderConfigInvalid", err)
	}
}
