// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// requireSystemRowDefect is the #709 verdict: a malformed account id on the LF system row is a
// defect on that stored row, attributed to the system, and not the 404 "no connection" a project
// without a row of its own gets for an account the system row is not configured for. The error
// does not echo the stored value.
func requireSystemRowDefect(t *testing.T, err error) {
	t.Helper()
	requireSystemRowDefectWithReason(t, err, domain.ErrProviderConfigInvalid)
}

func requireSystemRowDefectWithReason(t *testing.T, err, reason error) {
	t.Helper()
	if errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err = %v, want a stored-connection defect, not domain.ErrNotFound", err)
	}
	for _, want := range []error{domain.ErrConnectionNotUsable, reason,
		domain.ErrSystemConnectionNotUsable, domain.ErrSystemConnectionOrigin} {
		if !errors.Is(err, want) {
			t.Errorf("err = %v, want it to wrap %v", err, want)
		}
	}
	if err != nil && strings.Contains(err.Error(), "bad id") {
		t.Errorf("err = %v, want the stored value left out of the message", err)
	}
}

// #709: every read on monitorResolver reports a malformed LF system account id as the stored
// connection defect, in both fallback modes, before any request is sent.
func TestMonitorResolver_MalformedSystemAccountIsAStoredDefect(t *testing.T) {
	for _, forced := range []bool{false, true} {
		mode := map[bool]string{false: "ordinary fallback", true: "forced-system mode"}[forced]

		t.Run("google ads monitor/"+mode, func(t *testing.T) {
			d, clientIDs := monitorFallbackDispatcher(t, &scopedConnReader{
				rows: map[string]*model.Connection{model.SystemProjectID: systemGoogleAdsConnFor("bad id")},
			})
			d.creds.forceSystemPaidAds = forced
			_, err := d.ReadAccountMonitor(context.Background(), "tlf", model.ProviderGoogleAds, "8666746580", 30)
			requireSystemRowDefect(t, err)
			if got := clientIDs(); len(got) != 0 {
				t.Errorf("token refreshes %v, want none", got)
			}
		})

		t.Run("meta monitor/"+mode, func(t *testing.T) {
			d, tokens := metaMonitorFallbackDispatcher(t, &scopedConnReader{
				rows: map[string]*model.Connection{model.SystemProjectID: systemMetaConnFor("bad id")},
			})
			d.creds.forceSystemPaidAds = forced
			_, err := d.ReadAccountMonitor(context.Background(), "tlf", model.ProviderMetaAds, "act_777", 30)
			requireSystemRowDefect(t, err)
			if got := tokens(); len(got) != 0 {
				t.Errorf("requests %v, want none", got)
			}
		})

		t.Run("reddit monitor/"+mode, func(t *testing.T) {
			d, clientIDs, apiCalls := redditMonitorFallbackDispatcher(t, &scopedConnReader{
				rows: map[string]*model.Connection{model.SystemProjectID: systemRedditConnFor("bad id")},
			})
			d.creds.forceSystemPaidAds = forced
			_, err := d.ReadAccountMonitor(context.Background(), "tlf", model.ProviderRedditAds, "t2_acct", 30)
			requireSystemRowDefect(t, err)
			if got, n := clientIDs(), apiCalls(); len(got) != 0 || n != 0 {
				t.Errorf("token refreshes %v, api calls %d; want none", got, n)
			}
		})

		t.Run("reddit audience and keyword reads/"+mode, func(t *testing.T) {
			t.Setenv(constants.EnvRedditMetricsEnabled, "true")
			s := newRedditAudienceServer(t)
			d := s.dispatcher(&scopedConnReader{
				rows: map[string]*model.Connection{model.SystemProjectID: systemRedditConnFor("bad id")},
			})
			d.creds.forceSystemPaidAds = forced
			_, err := d.ReadRedditAudienceInsights(context.Background(), "tlf", model.ProviderRedditAds, model.MetricsWindowLast30Days, redditScope("t3_a"), nil)
			requireSystemRowDefect(t, err)
			_, err = d.ReadRedditKeywordPerformance(context.Background(), "tlf", model.ProviderRedditAds, model.MetricsWindowLast30Days, redditScope("t3_a"))
			requireSystemRowDefect(t, err)
			if got := s.requests(); len(got) != 0 {
				t.Errorf("requests %v, want none", got)
			}
		})
	}
}

// storedAccountIDDefect is a defect only for a non-empty id its provider's validator refuses.
// Empty ids, providers outside the monitor reads, and a bare-digit Meta id (read elsewhere as
// act_<digits>) keep the resolver's existing answers.
func TestStoredAccountIDDefect(t *testing.T) {
	for _, tc := range []struct {
		provider model.Provider
		id       string
		defect   bool
	}{
		{model.ProviderGoogleAds, "8666746580", false},
		{model.ProviderGoogleAds, "866-674-6580", true},
		{model.ProviderMetaAds, "act_777", false},
		{model.ProviderMetaAds, "777", false},
		{model.ProviderMetaAds, "act_abc", true},
		{model.ProviderRedditAds, "t2_acct", false},
		{model.ProviderRedditAds, "bad id", true},
		{model.ProviderRedditAds, "  ", true},
		{model.ProviderGoogleAds, "", true},
		{model.ProviderLinkedInAds, "bad id", false},
	} {
		if got := storedAccountIDDefect(tc.provider, tc.id) != nil; got != tc.defect {
			t.Errorf("storedAccountIDDefect(%s, %q) defect = %v, want %v", tc.provider, tc.id, got, tc.defect)
		}
	}
}

// A blank account id on the LF system row never matches a requested account either, so it is the
// same stored defect, with the adapters' reason for it (ErrAccountNotSelected), not the 404.
func TestMonitorResolver_BlankSystemAccountIsAStoredDefect(t *testing.T) {
	d, clientIDs, apiCalls := redditMonitorFallbackDispatcher(t, &scopedConnReader{
		rows: map[string]*model.Connection{model.SystemProjectID: systemRedditConnFor("  ")},
	})
	_, err := d.ReadAccountMonitor(context.Background(), "tlf", model.ProviderRedditAds, "t2_acct", 30)
	requireSystemRowDefectWithReason(t, err, domain.ErrAccountNotSelected)
	if got, n := clientIDs(), apiCalls(); len(got) != 0 || n != 0 {
		t.Errorf("token refreshes %v, api calls %d; want none", got, n)
	}
}
