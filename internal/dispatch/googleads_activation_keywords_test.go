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

// #930: a Search row that records no keyword criterion may hold keywords added after create
// (G28). With GOOGLE_ADS_KEYWORD_ADD_ENABLED on, ACTIVATE reads the recorded ad groups' live
// keywords; off, it is the recorded-ids gate it always was.

// liveKwDispatcher answers the ad-group keyword read from keywordsByGroup (keyed by the ad group
// id in the query; a missing key is an empty result) or with readStatus when it is not 200, and
// every :mutate with a result naming the resource asked for.
func liveKwDispatcher(t *testing.T, readStatus int, keywordsByGroup map[string]string) (*GoogleAdsDispatcher, *toggleRecorder) {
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
		case strings.Contains(body, "FROM ad_group_criterion"):
			if readStatus != http.StatusOK {
				w.WriteHeader(readStatus)
				_, _ = io.WriteString(w, `{"error":{"message":"read failed"}}`)
				return
			}
			for group, rows := range keywordsByGroup {
				if strings.Contains(body, "ad_group.id = "+group+" ") {
					_, _ = io.WriteString(w, `{"results":[`+rows+`]}`)
					return
				}
			}
			_, _ = io.WriteString(w, `{"results":[]}`)
		case strings.Contains(r.URL.Path, "adGroups:mutate"):
			_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/adGroups/333"},{"resourceName":"customers/1234567890/adGroups/444"}]}`)
		case strings.Contains(r.URL.Path, "adGroupAds:mutate"):
			_, _ = io.WriteString(w, `{"results":[{"resourceName":"customers/1234567890/adGroupAds/333~777"},{"resourceName":"customers/1234567890/adGroupAds/444~888"}]}`)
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

func liveKwRow(adGroupID, criterionID, status string) string {
	return `{"campaign":{"id":"777"},"adGroup":{"id":"` + adGroupID + `"},"adGroupCriterion":{"criterionId":"` + criterionID +
		`","type":"KEYWORD","status":"` + status + `","keyword":{"text":"ebpf","matchType":"EXACT"}}}`
}

// searchNoKeywords is a Search row with one complete ad group and no recorded keyword: the case
// a Search create with no keywords leaves, to which the G28 add then adds keywords.
func searchNoKeywords() *model.Campaign {
	return &model.Campaign{
		Platform:           model.ProviderGoogleAds,
		PlatformCampaignID: "777",
		Variant:            model.VariantDefault,
		Result:             []byte(`{"adGroupId":"333","adId":"777","googleAdsUrl":"https://ads.google.com/"}`),
	}
}

func liveKwPaths(rec *toggleRecorder) (reads, mutates int) {
	paths, bodies := rec.seen()
	for i, p := range paths {
		switch {
		case strings.Contains(bodies[i], "FROM ad_group_criterion"):
			reads++
		case strings.Contains(p, ":mutate"):
			mutates++
		}
	}
	return reads, mutates
}

// An ENABLED keyword on the recorded ad group lets the activation through: the read comes first,
// scoped to this campaign and ad group, then the children-first cascade.
func TestToggleStatus_LiveKeywordLetsSearchActivate(t *testing.T) {
	enableGoogleKeywordAdd(t)
	d, rec := liveKwDispatcher(t, http.StatusOK, map[string]string{"333": liveKwRow("333", "11", googleads.StatusEnabled)})
	if err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds, searchNoKeywords(), model.CampaignRunActive); err != nil {
		t.Fatalf("a Search campaign holding a live ENABLED keyword must activate: %v", err)
	}
	paths, bodies := rec.seen()
	if len(paths) != 4 {
		t.Fatalf("want the keyword read, then ad group, ad and campaign mutates, got %v", paths)
	}
	if !strings.Contains(bodies[0], "FROM ad_group_criterion") || !strings.Contains(bodies[0], "campaign.id = 777") || !strings.Contains(bodies[0], "ad_group.id = 333") {
		t.Errorf("the first request must be the keyword read of this campaign's recorded ad group: %s", bodies[0])
	}
	if !strings.Contains(paths[3], "campaigns:mutate") {
		t.Errorf("the campaign must be flipped last, got %v", paths)
	}
}

// Only PAUSED keywords, or none at all, cannot serve: refused with the gate's own 409, nothing mutated.
func TestToggleStatus_LiveKeywordNoneEnabledIsRefused(t *testing.T) {
	enableGoogleKeywordAdd(t)
	for name, rows := range map[string]map[string]string{
		"none":   nil,
		"paused": {"333": liveKwRow("333", "11", googleads.StatusPaused)},
	} {
		t.Run(name, func(t *testing.T) {
			d, rec := liveKwDispatcher(t, http.StatusOK, rows)
			err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds, searchNoKeywords(), model.CampaignRunActive)
			if !errors.Is(err, domain.ErrCampaignNotProvisioned) || !strings.Contains(err.Error(), "keyword targeting") {
				t.Fatalf("want the keyword ErrCampaignNotProvisioned, got %v", err)
			}
			if reads, mutates := liveKwPaths(rec); reads != 1 || mutates != 0 {
				t.Errorf("want one read and no mutate, got %d reads, %d mutates", reads, mutates)
			}
		})
	}
}

// A failed read fails closed: no activation, nothing mutated, and the error is neither the
// not-provisioned 409 nor an unconfirmed status change (only a read ran).
func TestToggleStatus_LiveKeywordReadFailureFailsClosed(t *testing.T) {
	enableGoogleKeywordAdd(t)
	d, rec := liveKwDispatcher(t, http.StatusInternalServerError, nil)
	err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds, searchNoKeywords(), model.CampaignRunActive)
	if err == nil {
		t.Fatal("a failed keyword read must refuse the activation")
	}
	if errors.Is(err, domain.ErrCampaignNotProvisioned) {
		t.Errorf("a read failure is not proof the campaign lacks keywords: %v", err)
	}
	var u interface{ Unconfirmed() bool }
	if (errors.As(err, &u) && u.Unconfirmed()) || googleads.IsOutcomeUnconfirmed(err) {
		t.Errorf("only a read ran, so the toggle must not report an unconfirmed change: %v", err)
	}
	if !strings.Contains(err.Error(), "could not be read") || !strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("the refusal must say the read failed and nothing changed: %v", err)
	}
	if _, mutates := liveKwPaths(rec); mutates != 0 {
		t.Errorf("nothing may be mutated after a failed read, got %d mutates", mutates)
	}
}

// Every recorded, toggleable ad group is read until one holds an ENABLED keyword.
func TestToggleStatus_LiveKeywordInSecondAdGroup(t *testing.T) {
	enableGoogleKeywordAdd(t)
	d, rec := liveKwDispatcher(t, http.StatusOK, map[string]string{"444": liveKwRow("444", "12", googleads.StatusEnabled)})
	camp := searchNoKeywords()
	camp.Result = []byte(`{"adGroupId":"333","adId":"777","adGroups":[{"name":"a","id":"333","adIds":["777"]},{"name":"b","id":"444","adIds":["888"]}]}`)
	if err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds, camp, model.CampaignRunActive); err != nil {
		t.Fatalf("a keyword in the second ad group must let the campaign activate: %v", err)
	}
	if reads, _ := liveKwPaths(rec); reads != 2 {
		t.Errorf("want both ad groups read, got %d reads", reads)
	}
}

// A row that records keywords takes exactly the old path: no read, flag on or off.
func TestToggleStatus_RecordedKeywordsSkipTheLiveRead(t *testing.T) {
	for _, flag := range []string{"true", "false"} {
		t.Run(flag, func(t *testing.T) {
			t.Setenv(constants.EnvGoogleAdsKeywordAddEnabled, flag)
			d, rec := liveKwDispatcher(t, http.StatusBadRequest, nil)
			camp := searchNoKeywords()
			camp.Result = []byte(`{"adGroupId":"333","adId":"777","keywordCriteriaIds":["11"]}`)
			if err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds, camp, model.CampaignRunActive); err != nil {
				t.Fatalf("a row recording keywords must activate as before: %v", err)
			}
			if reads, mutates := liveKwPaths(rec); reads != 0 || mutates != 3 {
				t.Errorf("want no read and the 3-mutate cascade, got %d reads, %d mutates", reads, mutates)
			}
		})
	}
}

// Flag off (anything but exactly "true"): the refusal is the recorded-ids gate's, byte for byte,
// and nothing is contacted.
func TestToggleStatus_LiveKeywordFlagOffIsUnchanged(t *testing.T) {
	camp := searchNoKeywords()
	targets, kw, _ := googleAdsToggleTargets(camp)
	want := googleAdsActivationGate(camp, targets, kw, "", nil)
	if want == nil {
		t.Fatal("precondition: the recorded-ids gate must refuse this row")
	}
	for _, v := range []string{"", "false", "TRUE"} {
		t.Setenv(constants.EnvGoogleAdsKeywordAddEnabled, v)
		d, rec := liveKwDispatcher(t, http.StatusOK, map[string]string{"333": liveKwRow("333", "11", googleads.StatusEnabled)})
		err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds, camp, model.CampaignRunActive)
		if err == nil || err.Error() != want.Error() || !errors.Is(err, domain.ErrCampaignNotProvisioned) {
			t.Fatalf("flag %q: want exactly %q, got %v", v, want, err)
		}
		if paths, _ := rec.seen(); len(paths) != 0 {
			t.Errorf("flag %q: the refusal must contact nothing, got %v", v, paths)
		}
	}
}

// The read is only for ACTIVATE of a Search row: PAUSE and the non-Search channels never read.
func TestToggleStatus_LiveKeywordReadOnlyOnSearchActivate(t *testing.T) {
	enableGoogleKeywordAdd(t)
	cases := map[string]struct {
		camp   *model.Campaign
		status string
	}{
		"search pause":        {searchNoKeywords(), model.CampaignRunPaused},
		"demand gen activate": {demandGenCampaign(), model.CampaignRunActive},
		"display activate":    {geoBoundedNoKeywords(googleAdsChannelDisplay), model.CampaignRunActive},
		"video activate":      {geoBoundedNoKeywords(googleAdsChannelVideo), model.CampaignRunActive},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d, rec := liveKwDispatcher(t, http.StatusBadRequest, nil)
			if err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds, tc.camp, tc.status); err != nil {
				t.Fatalf("%s must succeed without a keyword read: %v", name, err)
			}
			if reads, _ := liveKwPaths(rec); reads != 0 {
				t.Errorf("%s must not read keywords, got %d reads", name, reads)
			}
		})
	}
}

// geoBoundedNoKeywords is a provisioned, location-bounded row of a channel that never records
// keywords, so it activates on the gate's ad-group arm alone.
func geoBoundedNoKeywords(variant string) *model.Campaign {
	camp := searchNoKeywords()
	camp.Variant = variant
	camp.Result = []byte(`{"adGroupId":"333","adId":"777","geoCriterionIds":["9"],"positiveGeoCriterionIds":["9"]}`)
	return camp
}

// The live read runs only after the account check: a row created under another customer is
// refused as a mismatch and nothing is read under the re-pointed connection.
func TestToggleStatus_LiveKeywordReadAfterAccountCheck(t *testing.T) {
	enableGoogleKeywordAdd(t)
	d, rec := liveKwDispatcher(t, http.StatusOK, map[string]string{"333": liveKwRow("333", "11", googleads.StatusEnabled)})
	camp := searchNoKeywords()
	camp.Result = []byte(`{"customerId":"9999999999","adGroupId":"333","adId":"777"}`)
	err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds, camp, model.CampaignRunActive)
	if !errors.Is(err, domain.ErrCampaignAccountMismatch) {
		t.Fatalf("want ErrCampaignAccountMismatch, got %v", err)
	}
	if paths, _ := rec.seen(); len(paths) != 0 {
		t.Errorf("nothing may be read or mutated under another account, got %v", paths)
	}
}

// A Search row with no toggleable ad group keeps the gate's own ad-group refusal and reads nothing.
func TestToggleStatus_LiveKeywordNeedsARecordedAdGroup(t *testing.T) {
	enableGoogleKeywordAdd(t)
	d, rec := liveKwDispatcher(t, http.StatusOK, nil)
	camp := searchNoKeywords()
	camp.Result = []byte(`{"googleAdsUrl":"https://ads.google.com/"}`)
	err := d.ToggleStatus(context.Background(), "proj", model.ProviderGoogleAds, camp, model.CampaignRunActive)
	if !errors.Is(err, domain.ErrCampaignNotProvisioned) || !strings.Contains(err.Error(), "ad group/ad") {
		t.Fatalf("want the ad-group refusal, got %v", err)
	}
	if paths, _ := rec.seen(); len(paths) != 0 {
		t.Errorf("the refusal must contact nothing, got %v", paths)
	}
}
