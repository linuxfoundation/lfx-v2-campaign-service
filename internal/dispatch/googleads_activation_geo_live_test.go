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
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// #1075: a Display row created with no location records googleAdsGeoNone, and the location change
// (#1062) records nothing. With GOOGLE_ADS_LOCATION_UPDATE_ENABLED on, ACTIVATE reads the
// campaign's live locations; off, it is the recorded-ids gate it always was.

// displayNoGeoResult is what a Display create with no geo records since #812.
const displayNoGeoResult = `{"adGroupId":"333","adId":"777","positiveGeoCriterionIds":[]}`

func displayNoGeo() *model.Campaign {
	return geoGateCampaign(googleAdsChannelDisplay, `{"geoTargets":null}`, displayNoGeoResult)
}

// liveGeoDispatcher answers the campaign_criterion read with rows (or readStatus when not 200)
// and every :mutate with a result naming the resource asked for.
func liveGeoDispatcher(t *testing.T, readStatus int, rows ...string) (*GoogleAdsDispatcher, *toggleRecorder) {
	t.Helper()
	rec := &toggleRecorder{}
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600,"token_type":"Bearer"}`)
	}))
	t.Cleanup(tokenSrv.Close)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		rec.record(r.URL.Path, body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(body, "FROM campaign_criterion"):
			if readStatus != http.StatusOK {
				w.WriteHeader(readStatus)
				_, _ = io.WriteString(w, `{"error":{"message":"read failed"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"results":[`+strings.Join(rows, ",")+`]}`)
		case strings.Contains(r.URL.Path, "adGroups:mutate"):
			_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/adGroups/333"}]}`)
		case strings.Contains(r.URL.Path, "adGroupAds:mutate"):
			_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/adGroupAds/333~777"}]}`)
		default:
			_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/campaigns/777"}]}`)
		}
	}))
	t.Cleanup(apiSrv.Close)
	d := NewGoogleAdsDispatcher(
		fakeConnReader{conn: activeGoogleAdsConn(goodGoogleAdsCreds)}, identityEncryptor{},
		googleads.WithTokenURL(tokenSrv.URL), googleads.WithBaseURL(apiSrv.URL),
	)
	return d, rec
}

func liveGeoRow(criterionID, geo, status string, negative bool) string {
	neg := "false"
	if negative {
		neg = "true"
	}
	return `{"campaign":{"id":"777"},"campaignCriterion":{"criterionId":"` + criterionID + `","type":"LOCATION","status":"` + status +
		`","negative":` + neg + `,"location":{"geoTargetConstant":"geoTargetConstants/` + geo + `"}}}`
}

func liveGeoRadiusRow(criterionID, status string, negative bool) string {
	neg := "false"
	if negative {
		neg = "true"
	}
	return `{"campaign":{"id":"777"},"campaignCriterion":{"criterionId":"` + criterionID + `","type":"PROXIMITY","status":"` + status + `","negative":` + neg + `}}`
}

func liveGeoPaths(rec *toggleRecorder) (reads, mutates int) {
	paths, bodies := rec.seen()
	for i, p := range paths {
		switch {
		case strings.Contains(bodies[i], "FROM campaign_criterion"):
			reads++
		case strings.Contains(p, ":mutate"):
			mutates++
		}
	}
	return reads, mutates
}

// An ENABLED targeted location, or an ENABLED radius, lets the activation through: one read of
// this campaign's locations, then the cascade.
func TestToggleStatus_LiveLocationLetsUntargetedDisplayActivate(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsLocationUpdateEnabled, "true")
	for name, rows := range map[string][]string{
		"location": {liveGeoRow("21", "2840", googleads.StatusEnabled, false)},
		"radius":   {liveGeoRadiusRow("31", googleads.StatusEnabled, false)},
	} {
		t.Run(name, func(t *testing.T) {
			d, rec := liveGeoDispatcher(t, http.StatusOK, rows...)
			if err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds, displayNoGeo(), model.CampaignRunActive); err != nil {
				t.Fatalf("a Display campaign holding a live ENABLED %s must activate: %v", name, err)
			}
			_, bodies := rec.seen()
			if !strings.Contains(bodies[0], "FROM campaign_criterion") || !strings.Contains(bodies[0], "campaign.id = 777") {
				t.Errorf("the first request must be this campaign's location read: %s", bodies[0])
			}
			if reads, mutates := liveGeoPaths(rec); reads != 1 || mutates == 0 {
				t.Errorf("want one read then the cascade, got %d reads, %d mutates", reads, mutates)
			}
		})
	}
}

// Exclusions, paused targets and paused radii bound nothing: the gate's own 409, nothing mutated.
func TestToggleStatus_LiveLocationNoneServingIsRefused(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsLocationUpdateEnabled, "true")
	for name, rows := range map[string][]string{
		"none":            nil,
		"exclusion":       {liveGeoRow("21", "2840", googleads.StatusEnabled, true)},
		"paused target":   {liveGeoRow("21", "2840", googleads.StatusPaused, false)},
		"paused radius":   {liveGeoRadiusRow("31", googleads.StatusPaused, false)},
		"excluded radius": {liveGeoRadiusRow("31", googleads.StatusEnabled, true)},
	} {
		t.Run(name, func(t *testing.T) {
			d, rec := liveGeoDispatcher(t, http.StatusOK, rows...)
			err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds, displayNoGeo(), model.CampaignRunActive)
			if !errors.Is(err, domain.ErrCampaignNotProvisioned) || !errors.Is(err, domain.ErrCampaignNoLocationTargeting) {
				t.Fatalf("want the no-location refusal, got %v", err)
			}
			if !strings.Contains(err.Error(), "holds no ENABLED targeted location") || !strings.Contains(err.Error(), "through LFX's location change") {
				t.Errorf("the live refusal must say what the read found and point back to LFX: %v", err)
			}
			if reads, mutates := liveGeoPaths(rec); reads != 1 || mutates != 0 {
				t.Errorf("want one read and no mutate, got %d reads, %d mutates", reads, mutates)
			}
		})
	}
}

// A failed read fails closed: no activation, nothing mutated, and the error is neither the
// no-location 409 nor an unconfirmed status change (only a read ran).
func TestToggleStatus_LiveLocationReadFailureFailsClosed(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsLocationUpdateEnabled, "true")
	d, rec := liveGeoDispatcher(t, http.StatusInternalServerError)
	err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds, displayNoGeo(), model.CampaignRunActive)
	if err == nil {
		t.Fatal("a failed location read must refuse the activation")
	}
	if errors.Is(err, domain.ErrCampaignNotProvisioned) || errors.Is(err, domain.ErrCampaignNoLocationTargeting) {
		t.Errorf("a read failure is not proof the campaign is untargeted: %v", err)
	}
	var u interface{ Unconfirmed() bool }
	if (errors.As(err, &u) && u.Unconfirmed()) || googleads.IsOutcomeUnconfirmed(err) {
		t.Errorf("only a read ran, so the toggle must not report an unconfirmed change: %v", err)
	}
	if !strings.Contains(err.Error(), "could not be read") || !strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("the refusal must say the read failed and nothing changed: %v", err)
	}
	if _, mutates := liveGeoPaths(rec); mutates != 0 {
		t.Errorf("nothing may be mutated after a failed read, got %d mutates", mutates)
	}
}

// With the flag off, or on any row but an untargeted Display one, nothing is read: the gate
// decides from the row exactly as before. A PAUSE never reads.
func TestToggleStatus_LiveLocationReadOnlyWhereDue(t *testing.T) {
	enabled := liveGeoRow("21", "2840", googleads.StatusEnabled, false)
	cases := []struct {
		name, flag, status string
		camp               *model.Campaign
		wantRefused        bool
	}{
		{"flag off", "", model.CampaignRunActive, displayNoGeo(), true},
		{"flag not exactly true", "TRUE", model.CampaignRunActive, displayNoGeo(), true},
		{"Demand Gen is out of scope", "true", model.CampaignRunActive, geoGateCampaign(googleAdsChannelDemandGen, `{"geoTargets":null}`, displayNoGeoResult), true},
		{"Display whose geo was never created", "true", model.CampaignRunActive, geoGateCampaign(googleAdsChannelDisplay, `{"geoTargets":["US"]}`, geoGateServingResult), true},
		{"targeted Display", "true", model.CampaignRunActive, geoGateCampaign(googleAdsChannelDisplay, `{"geoTargets":["US"]}`, `{"adGroupId":"333","adId":"777","geoCriterionIds":["9"],"positiveGeoCriterionIds":["9"]}`), false},
		{"pause", "true", model.CampaignRunPaused, displayNoGeo(), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvGoogleAdsLocationUpdateEnabled, tc.flag)
			d, rec := liveGeoDispatcher(t, http.StatusOK, enabled)
			err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds, tc.camp, tc.status)
			if tc.wantRefused != errors.Is(err, domain.ErrCampaignNoLocationTargeting) {
				t.Fatalf("refused = %v, want %v (err %v)", err != nil, tc.wantRefused, err)
			}
			if !tc.wantRefused && err != nil {
				t.Fatalf("must succeed: %v", err)
			}
			if reads, _ := liveGeoPaths(rec); reads != 0 {
				t.Errorf("no location read is due here, got %d", reads)
			}
		})
	}
}

// The read runs after the account check: under another customer nothing is read or mutated.
func TestToggleStatus_LiveLocationReadAfterAccountCheck(t *testing.T) {
	t.Setenv(constants.EnvGoogleAdsLocationUpdateEnabled, "true")
	d, rec := liveGeoDispatcher(t, http.StatusOK, liveGeoRow("21", "2840", googleads.StatusEnabled, false))
	camp := displayNoGeo()
	camp.Result = []byte(`{"customerId":"9999999999","adGroupId":"333","adId":"777","positiveGeoCriterionIds":[]}`)
	err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds, camp, model.CampaignRunActive)
	if !errors.Is(err, domain.ErrCampaignAccountMismatch) {
		t.Fatalf("want ErrCampaignAccountMismatch, got %v", err)
	}
	if paths, _ := rec.seen(); len(paths) != 0 {
		t.Errorf("nothing may be read or mutated under another account, got %v", paths)
	}
}

// With the location change on, the create-time warning on an untargeted Display campaign points to
// adding locations, not to launching it outside LFX; Demand Gen and the flag off keep the old line.
func TestGoogleAdsNoGeoStep_FollowsTheLocationChangeFlag(t *testing.T) {
	cfg := googleAdsConfig{}
	t.Setenv(constants.EnvGoogleAdsLocationUpdateEnabled, "true")
	if step := googleAdsNoGeoStep(googleAdsChannelDisplay, cfg); strings.Contains(step, "cannot be activated from LFX") || !strings.Contains(step, "from LFX or in the Google Ads UI") {
		t.Errorf("Display with the flag on: %q", step)
	}
	if step := googleAdsNoGeoStep(googleAdsChannelDemandGen, cfg); !strings.Contains(step, "cannot be activated from LFX") {
		t.Errorf("Demand Gen keeps the old line: %q", step)
	}
	t.Setenv(constants.EnvGoogleAdsLocationUpdateEnabled, "")
	if step := googleAdsNoGeoStep(googleAdsChannelDisplay, cfg); !strings.Contains(step, "cannot be activated from LFX") {
		t.Errorf("Display with the flag off keeps the old line: %q", step)
	}
}
