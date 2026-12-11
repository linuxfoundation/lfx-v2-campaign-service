// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// A HubSpot slot takes no new version, so a completed email row is reused for every later create
// of its brief. These tests pin what happens when that row's draft has been deleted in HubSpot:
// the row is retired and the brief stages a fresh draft -- and that any doubt keeps the reuse,
// because a duplicate draft is what the reuse exists to prevent. Observed live before the fix: a
// draft staged a month earlier and since deleted came back from every Stage as "reused".

// presenceDispatcher is a dispatcher that can also answer UpstreamPresenceChecker.
type presenceDispatcher struct {
	countingDispatcher
	gone bool
	err  error
	// goneIDs, when set, answers per campaign id instead of gone: a test with several versions on
	// one slot can have one still upstream and another removed.
	goneIDs map[string]bool

	checkMu sync.Mutex
	checked []string
	// onCheck, when set, runs during the upstream check: it stands in for a CONCURRENT create
	// that saw the same deleted draft and got to the row first.
	onCheck func()
}

func (d *presenceDispatcher) UpstreamGone(_ context.Context, _ string, c *model.Campaign) (bool, error) {
	d.checkMu.Lock()
	defer d.checkMu.Unlock()
	d.checked = append(d.checked, c.PlatformCampaignID)
	if d.onCheck != nil {
		d.onCheck()
	}
	if d.goneIDs != nil {
		return d.goneIDs[c.PlatformCampaignID], d.err
	}
	return d.gone, d.err
}

func (d *presenceDispatcher) checks() []string {
	d.checkMu.Lock()
	defer d.checkMu.Unlock()
	return append([]string(nil), d.checked...)
}

func (d *presenceDispatcher) dispatches() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

// stagedRow is a completed campaign on brief b1, as a stage a while ago left it.
func stagedRow(p model.Provider) *model.Campaign {
	return &model.Campaign{
		ID: "row-1", ProjectID: "cncf", BriefID: "b1", Platform: p,
		PlatformCampaignID: "225163932254", Status: "created", SlotVersion: model.FirstSlotVersion, Version: 3,
		Result: []byte(`{"hubspotUrl":"https://app.hubspot.com/email/8112310/edit/225163932254/settings","portalId":"8112310"}`),
	}
}

// runCreate starts one create of brief b1 on the row's platform and waits for the job to finish.
// retirable seeds the row where DeleteCampaign finds it; without it the retirement fails.
func runCreate(t *testing.T, row *model.Campaign, disp PlatformDispatcher, retirable bool) string {
	t.Helper()
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{existing: map[string]*model.Campaign{"b1|" + string(row.Platform): row}}
	if retirable {
		camps.byID = map[string]*model.Campaign{row.ID: row}
	}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{row.Platform: disp})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{row.Platform}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	j := waitForTerminal(t, jobs, id)
	if j.Status != model.JobSucceeded {
		t.Fatalf("status = %s, want succeeded (result %s)", j.Status, j.Result)
	}
	return string(j.Result)
}

func TestOrchestrator_AHubSpotDraftDeletedUpstreamIsStagedAgain(t *testing.T) {
	row := stagedRow(model.ProviderHubSpot)
	disp := &presenceDispatcher{gone: true}

	result := runCreate(t, row, disp, true)

	if got := disp.dispatches(); got != 1 {
		t.Fatalf("dispatched %d times, want 1: a draft deleted in HubSpot must be cloned again", got)
	}
	if row.Status != model.CampaignStatusDeleted {
		t.Errorf("stale row status = %q, want %q: it must be retired, keeping its id for the audit trail", row.Status, model.CampaignStatusDeleted)
	}
	if strings.Contains(result, `"reused":true`) {
		t.Errorf("result = %s, want a fresh campaign, not a reuse", result)
	}
	if !strings.Contains(result, `"campaign_id":"pc-hubspot"`) || strings.Contains(result, "225163932254") {
		t.Errorf("result = %s, want the new draft's id and none of the deleted one's", result)
	}
}

func TestOrchestrator_AHubSpotDraftStillUpstreamIsReused(t *testing.T) {
	row := stagedRow(model.ProviderHubSpot)
	disp := &presenceDispatcher{gone: false}

	result := runCreate(t, row, disp, true)

	if got := disp.dispatches(); got != 0 {
		t.Fatalf("dispatched %d times, want 0: a draft that still exists is reused, never cloned twice", got)
	}
	if got := disp.checks(); len(got) != 1 || got[0] != "225163932254" {
		t.Errorf("checked %v, want exactly the reused draft's id", got)
	}
	if row.Status != "created" {
		t.Errorf("row status = %q, want it untouched", row.Status)
	}
	if !strings.Contains(result, `"reused":true`) || !strings.Contains(result, `"campaign_id":"225163932254"`) {
		t.Errorf("result = %s, want the existing draft reused", result)
	}
}

// Any doubt reuses the row: the check failing, and the retirement failing after a definite "gone".
func TestOrchestrator_DoubtAboutAnUpstreamDraftKeepsTheReuse(t *testing.T) {
	for _, tc := range []struct {
		name      string
		disp      *presenceDispatcher
		retirable bool
	}{
		{name: "the platform could not be read", disp: &presenceDispatcher{err: errors.New("hubspot: 503 synthetic")}, retirable: true},
		{name: "the row could not be retired", disp: &presenceDispatcher{gone: true}, retirable: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := stagedRow(model.ProviderHubSpot)

			result := runCreate(t, row, tc.disp, tc.retirable)

			if got := tc.disp.dispatches(); got != 0 {
				t.Fatalf("dispatched %d times, want 0", got)
			}
			if row.Status != "created" {
				t.Errorf("row status = %q, want it untouched", row.Status)
			}
			if !strings.Contains(result, `"reused":true`) {
				t.Errorf("result = %s, want the existing campaign reused", result)
			}
		})
	}
}

// A slot-versioned platform whose dispatcher cannot check is reused exactly as before: only a
// dispatcher that answers UpstreamPresenceChecker (HubSpot, Google Ads) is ever second-guessed.
func TestOrchestrator_APlatformThatCannotCheckIsNeverCheckedUpstream(t *testing.T) {
	row := stagedRow(model.ProviderMicrosoftAds)
	disp := &countingDispatcher{}

	result := runCreate(t, row, disp, true)

	if disp.calls != 0 {
		t.Fatalf("dispatched %d times, want 0", disp.calls)
	}
	if row.Status != "created" {
		t.Errorf("row status = %q, want it untouched", row.Status)
	}
	if !strings.Contains(result, `"reused":true`) {
		t.Errorf("result = %s, want the existing campaign reused", result)
	}
}

// Losing the retirement race is not doubt. Both requests have confirmed the draft is gone, so the
// loser must never report the deleted draft's id as a successful reuse: it answers from what the
// slot holds once the winner has acted.
func TestOrchestrator_LosingTheRetirementRaceNeverReusesTheDeletedDraft(t *testing.T) {
	const slot = "b1|" + string(model.ProviderHubSpot)
	for _, tc := range []struct {
		name string
		// winner mutates the repository the way the concurrent request left it.
		winner         func(camps *fakeCampaignRepo, row *model.Campaign)
		wantDispatches int
		wantInResult   []string
	}{
		{
			name: "the winner retired the row and the slot is free",
			winner: func(camps *fakeCampaignRepo, row *model.Campaign) {
				row.Status = model.CampaignStatusDeleted
				delete(camps.existing, slot)
			},
			wantDispatches: 1,
			wantInResult:   []string{`"campaign_id":"pc-hubspot"`},
		},
		{
			name: "the winner already staged the replacement",
			winner: func(camps *fakeCampaignRepo, row *model.Campaign) {
				row.Status = model.CampaignStatusDeleted
				camps.existing[slot] = &model.Campaign{
					ID: "row-2", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderHubSpot,
					PlatformCampaignID: "228610027856", Status: "created", SlotVersion: model.FirstSlotVersion, Version: 1,
				}
			},
			wantDispatches: 0,
			wantInResult:   []string{`"reused":true`, `"campaign_id":"228610027856"`},
		},
		{
			name: "the winner is still staging the replacement",
			winner: func(camps *fakeCampaignRepo, row *model.Campaign) {
				row.Status = model.CampaignStatusDeleted
				camps.existing[slot] = &model.Campaign{
					ID: "row-2", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderHubSpot,
					Status: model.CampaignStatusPending, SlotVersion: model.FirstSlotVersion, Version: 1,
				}
			},
			wantDispatches: 0,
			wantInResult:   []string{`"skipped":true`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := stagedRow(model.ProviderHubSpot)
			jobs := newFakeJobRepo()
			camps := &fakeCampaignRepo{
				existing: map[string]*model.Campaign{slot: row},
				byID:     map[string]*model.Campaign{row.ID: row},
			}
			disp := &presenceDispatcher{gone: true}
			disp.onCheck = func() {
				camps.mu.Lock()
				defer camps.mu.Unlock()
				tc.winner(camps, row)
			}
			orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderHubSpot: disp})
			brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
			id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderHubSpot}, nil)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			result := string(waitForTerminal(t, jobs, id).Result)

			if got := disp.dispatches(); got != tc.wantDispatches {
				t.Errorf("dispatched %d times, want %d (result %s)", got, tc.wantDispatches, result)
			}
			if strings.Contains(result, "225163932254") {
				t.Errorf("result = %s, must not carry the id of the draft this request confirmed deleted", result)
			}
			for _, want := range tc.wantInResult {
				if !strings.Contains(result, want) {
					t.Errorf("result = %s, want it to contain %s", result, want)
				}
			}
		})
	}
}

// googleRow is a completed Google Ads Search campaign on brief b1, slot version 1, as a create
// left it before someone removed the campaign in Google Ads (#737).
func googleRow() *model.Campaign {
	return &model.Campaign{
		ID: "row-1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds, Variant: model.VariantDefault,
		PlatformCampaignID: "24583761114", Status: "created", SlotVersion: model.FirstSlotVersion, Version: 3,
		Result: []byte(`{"customerId":"8666746580"}`),
	}
}

// A Google campaign removed in Google Ads is never handed back as this create's success: the row
// is retired and a new campaign is created on the NEXT slot version, so its composed name cannot
// repeat the removed one's (#737). Observed live: KubeCon EU 2027 probes removed in Google Ads on
// 9 Dec still held their slots, and Create would have returned them.
func TestOrchestrator_AGoogleCampaignRemovedUpstreamIsCreatedAgainOnTheNextVersion(t *testing.T) {
	row := googleRow()
	disp := &presenceDispatcher{gone: true}
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{
		existing: map[string]*model.Campaign{"b1|" + string(model.ProviderGoogleAds): row},
		byID:     map[string]*model.Campaign{row.ID: row},
	}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: disp})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	j := waitForTerminal(t, jobs, id)
	result := string(j.Result)

	if got := disp.checks(); len(got) != 1 || got[0] != "24583761114" {
		t.Errorf("checked %v, want exactly the reused campaign's id", got)
	}
	if got := disp.dispatches(); got != 1 {
		t.Fatalf("dispatched %d times, want 1: a campaign removed in Google Ads must be created again (result %s)", got, result)
	}
	if row.Status != model.CampaignStatusDeleted {
		t.Errorf("stale row status = %q, want %q", row.Status, model.CampaignStatusDeleted)
	}
	if strings.Contains(result, `"reused":true`) || strings.Contains(result, "24583761114") {
		t.Errorf("result = %s, want a fresh campaign and none of the removed one's id", result)
	}
	if got := camps.claimSlotVersions; len(got) != 1 || got[0] != 2 {
		t.Errorf("claimed slot versions %v, want [2]: version 1 would compose the removed campaign's name again", got)
	}
}

// A Google campaign that is still in Google Ads is reused as before, and any doubt about it (the
// read failing, the row not retiring) keeps the reuse: a second paid campaign is the failure the
// reuse exists to prevent.
func TestOrchestrator_AGoogleCampaignStillUpstreamOrInDoubtIsReused(t *testing.T) {
	for _, tc := range []struct {
		name      string
		disp      *presenceDispatcher
		retirable bool
	}{
		{name: "the campaign is still in Google Ads", disp: &presenceDispatcher{gone: false}, retirable: true},
		{name: "Google Ads could not be read", disp: &presenceDispatcher{err: errors.New("google-ads: 503 synthetic")}, retirable: true},
		{name: "the row could not be retired", disp: &presenceDispatcher{gone: true}, retirable: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := googleRow()

			result := runCreate(t, row, tc.disp, tc.retirable)

			if got := tc.disp.checks(); len(got) != 1 || got[0] != "24583761114" {
				t.Errorf("checked %v, want exactly the reused campaign's id", got)
			}
			if got := tc.disp.dispatches(); got != 0 {
				t.Fatalf("dispatched %d times, want 0", got)
			}
			if row.Status != "created" {
				t.Errorf("row status = %q, want it untouched", row.Status)
			}
			if !strings.Contains(result, `"reused":true`) || !strings.Contains(result, `"campaign_id":"24583761114"`) {
				t.Errorf("result = %s, want the existing campaign reused", result)
			}
		})
	}
}

// After a Google retirement the slot is read again before the next version is claimed. A
// concurrent create that already acted is this request's answer: its finished replacement is
// reused, and one still being created is skipped. Neither makes a third campaign, and neither
// reports the removed campaign's id.
func TestOrchestrator_AGoogleReplacementMadeConcurrentlyIsNeverDuplicated(t *testing.T) {
	const slot = "b1|" + string(model.ProviderGoogleAds)
	for _, tc := range []struct {
		name         string
		replacement  *model.Campaign
		wantInResult []string
	}{
		{
			name: "the concurrent create finished its replacement",
			replacement: &model.Campaign{
				ID: "row-2", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds, Variant: model.VariantDefault,
				PlatformCampaignID: "24618149885", Status: "created", SlotVersion: 2, Version: 1,
			},
			wantInResult: []string{`"reused":true`, `"campaign_id":"24618149885"`, `"slot_version":2`},
		},
		{
			name: "the concurrent create is still making its replacement",
			replacement: &model.Campaign{
				ID: "row-2", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds, Variant: model.VariantDefault,
				Status: model.CampaignStatusPending, SlotVersion: 2, Version: 1,
			},
			wantInResult: []string{`"skipped":true`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := googleRow()
			jobs := newFakeJobRepo()
			camps := &fakeCampaignRepo{
				existing: map[string]*model.Campaign{slot: row},
				byID:     map[string]*model.Campaign{row.ID: row},
			}
			disp := &presenceDispatcher{gone: true}
			// The concurrent request's replacement lands after this request retired the row and
			// before it reads the slot again.
			camps.beforeSlotRead = func() {
				camps.mu.Lock()
				defer camps.mu.Unlock()
				camps.storeRow(tc.replacement)
			}
			orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: disp})
			brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
			id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			result := string(waitForTerminal(t, jobs, id).Result)

			if got := disp.dispatches(); got != 0 {
				t.Errorf("dispatched %d times, want 0 (result %s)", got, result)
			}
			if strings.Contains(result, "24583761114") {
				t.Errorf("result = %s, must not carry the removed campaign's id", result)
			}
			for _, want := range tc.wantInResult {
				if !strings.Contains(result, want) {
					t.Errorf("result = %s, want it to contain %s", result, want)
				}
			}
		})
	}
}

// olderGoogleRow is version 1 of the same Google slot, made before a new_version created
// googleRow's campaign as version 2. The live read returns only the highest live version, so it
// surfaces once version 2 is retired.
func olderGoogleRow() *model.Campaign {
	return &model.Campaign{
		ID: "row-0", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds, Variant: model.VariantDefault,
		PlatformCampaignID: "24590475567", Status: "created", SlotVersion: model.FirstSlotVersion, Version: 2,
		Result: []byte(`{"customerId":"8666746580"}`),
	}
}

// runTwoVersionGoogleCreate runs one plain create on a Google slot whose latest live campaign is
// version 2 and whose version 1 is still live in this service. Version 1 surfaces when version 2 is
// retired, as the real highest-live-version read would return it.
func runTwoVersionGoogleCreate(t *testing.T, disp *presenceDispatcher) (string, *fakeCampaignRepo, *model.Campaign, *model.Campaign) {
	t.Helper()
	const slot = "b1|" + string(model.ProviderGoogleAds)
	older, latest := olderGoogleRow(), googleRow()
	latest.SlotVersion = 2
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{
		existing: map[string]*model.Campaign{slot: latest},
		byID:     map[string]*model.Campaign{latest.ID: latest, older.ID: older},
	}
	surfaced := false
	camps.beforeSlotRead = func() {
		camps.mu.Lock()
		defer camps.mu.Unlock()
		if !surfaced && latest.Status == model.CampaignStatusDeleted {
			surfaced = true
			camps.storeRow(older)
		}
	}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: disp})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return string(waitForTerminal(t, jobs, id).Result), camps, older, latest
}

// An OLDER live version found after a retirement is not a concurrent replacement (#737 review):
// it is checked upstream like the retired one. Removed too, it is retired and the replacement is
// numbered past both; still in Google Ads, it is the slot's live campaign and is reused.
func TestOrchestrator_AnOlderGoogleVersionIsCheckedNotTakenForAReplacement(t *testing.T) {
	t.Run("both versions were removed in Google Ads", func(t *testing.T) {
		disp := &presenceDispatcher{gone: true}
		result, camps, older, latest := runTwoVersionGoogleCreate(t, disp)

		if got := disp.checks(); len(got) != 2 || got[0] != "24583761114" || got[1] != "24590475567" {
			t.Errorf("checked %v, want version 2 then version 1", got)
		}
		if older.Status != model.CampaignStatusDeleted || latest.Status != model.CampaignStatusDeleted {
			t.Errorf("statuses v1=%q v2=%q, want both retired", older.Status, latest.Status)
		}
		if got := disp.dispatches(); got != 1 {
			t.Fatalf("dispatched %d times, want 1 (result %s)", got, result)
		}
		if got := camps.claimSlotVersions; len(got) != 1 || got[0] != 3 {
			t.Errorf("claimed slot versions %v, want [3]", got)
		}
		if strings.Contains(result, "24590475567") || strings.Contains(result, "24583761114") {
			t.Errorf("result = %s, must carry neither removed campaign's id", result)
		}
	})
	t.Run("the older version is still in Google Ads", func(t *testing.T) {
		disp := &presenceDispatcher{goneIDs: map[string]bool{"24583761114": true}}
		result, camps, older, _ := runTwoVersionGoogleCreate(t, disp)

		if got := disp.dispatches(); got != 0 {
			t.Fatalf("dispatched %d times, want 0 (result %s)", got, result)
		}
		if older.Status != "created" {
			t.Errorf("v1 status = %q, want it untouched", older.Status)
		}
		if len(camps.claimSlotVersions) != 0 {
			t.Errorf("claimed %v, want no claim", camps.claimSlotVersions)
		}
		if !strings.Contains(result, `"reused":true`) || !strings.Contains(result, `"campaign_id":"24590475567"`) {
			t.Errorf("result = %s, want version 1 reused after its own check", result)
		}
	})
}

// The replacement after a retirement claims through the new_version claim, which refuses a
// version a concurrent request used and deleted since the slot was read. Claimed the plain way
// instead, that version would compose a deleted campaign's upstream name again (#737 review).
func TestOrchestrator_AGoogleReplacementRefusesAVersionUsedSinceTheRead(t *testing.T) {
	row := googleRow()
	disp := &presenceDispatcher{gone: true}
	jobs := newFakeJobRepo()
	key := slotKey("b1", model.ProviderGoogleAds, model.VariantDefault)
	camps := &fakeCampaignRepo{
		existing: map[string]*model.Campaign{"b1|" + string(model.ProviderGoogleAds): row},
		byID:     map[string]*model.Campaign{row.ID: row},
	}
	// A concurrent request takes version 2, completes and is deleted right after this request's
	// read of the slot following the retirement (the first read, before it, leaves it alone).
	camps.afterSlotRead = func() {
		camps.mu.Lock()
		defer camps.mu.Unlock()
		if row.Status == model.CampaignStatusDeleted {
			camps.deletedSlotVersions[key] = 2
		}
	}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: disp})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	result := string(waitForTerminal(t, jobs, id).Result)

	if got := disp.dispatches(); got != 0 {
		t.Errorf("dispatched %d times, want 0 (result %s)", got, result)
	}
	if !strings.Contains(result, "skipped: a concurrent new_version request already used this version") {
		t.Errorf("result = %s, want the used-version skip", result)
	}
}

// A retry after a retirement whose follow-up failed finds the slot empty. On a versioned slot it
// numbers past the deleted version instead of claiming version 1 again, which would compose the
// removed campaign's upstream name (#737, Bugbot on #739).
func TestOrchestrator_APlainCreateOnAnEmptiedGoogleSlotClaimsPastTheDeletedVersion(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{
		deletedSlotVersions: map[string]int{slotKey("b1", model.ProviderGoogleAds, model.VariantDefault): 1},
	}
	disp := &presenceDispatcher{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: disp})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	result := string(waitForTerminal(t, jobs, id).Result)

	if got := disp.dispatches(); got != 1 {
		t.Fatalf("dispatched %d times, want 1 (result %s)", got, result)
	}
	if got := camps.claimSlotVersions; len(got) != 1 || got[0] != 2 {
		t.Errorf("claimed slot versions %v, want [2]: version 1 is the deleted campaign's", got)
	}
}

// A different row on the version this request just retired is a concurrent request's claim, not
// an older campaign to pass over: this request answers with it and claims nothing (Bugbot on #739).
func TestOrchestrator_AConcurrentClaimOnTheRetiredGoogleVersionIsNotDuplicated(t *testing.T) {
	row := googleRow()
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{
		existing: map[string]*model.Campaign{"b1|" + string(model.ProviderGoogleAds): row},
		byID:     map[string]*model.Campaign{row.ID: row},
	}
	stored := false
	camps.beforeSlotRead = func() {
		camps.mu.Lock()
		defer camps.mu.Unlock()
		if !stored && row.Status == model.CampaignStatusDeleted {
			stored = true
			camps.storeRow(&model.Campaign{
				ID: "row-9", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds, Variant: model.VariantDefault,
				Status: model.CampaignStatusPending, SlotVersion: model.FirstSlotVersion, Version: 1,
			})
		}
	}
	disp := &presenceDispatcher{gone: true}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: disp})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	result := string(waitForTerminal(t, jobs, id).Result)

	if got := disp.dispatches(); got != 0 {
		t.Errorf("dispatched %d times, want 0 (result %s)", got, result)
	}
	if len(camps.claimSlotVersions) != 0 {
		t.Errorf("claimed %v, want no claim", camps.claimSlotVersions)
	}
	if !strings.Contains(result, `"skipped":true`) {
		t.Errorf("result = %s, want the in-flight skip", result)
	}
}

// A slot with more removed versions than one create checks never reports the first unchecked one
// as a success: the create asks for a retry, and the versions it did check stay retired so the retry
// starts lower down (Copilot on #739).
func TestOrchestrator_ALongHistoryOfRemovedGoogleVersionsAsksForARetry(t *testing.T) {
	const versions = maxOlderVersionChecks + 2
	rows := make([]*model.Campaign, versions+1)
	byID := map[string]*model.Campaign{}
	for v := 1; v <= versions; v++ {
		rows[v] = &model.Campaign{
			ID: fmt.Sprintf("row-v%d", v), ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds, Variant: model.VariantDefault,
			PlatformCampaignID: fmt.Sprintf("2458376%04d", v), Status: "created", SlotVersion: v, Version: 1,
			Result: []byte(`{"customerId":"8666746580"}`),
		}
		byID[rows[v].ID] = rows[v]
	}
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{existing: map[string]*model.Campaign{"b1|" + string(model.ProviderGoogleAds): rows[versions]}, byID: byID}
	// The live read returns the highest live version: once one is retired, the next older surfaces.
	next := versions - 1
	camps.beforeSlotRead = func() {
		camps.mu.Lock()
		defer camps.mu.Unlock()
		if next >= 1 && rows[next+1].Status == model.CampaignStatusDeleted {
			camps.storeRow(rows[next])
			next--
		}
	}
	disp := &presenceDispatcher{gone: true}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: disp})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	result := string(waitForTerminal(t, jobs, id).Result)

	if strings.Contains(result, `"reused":true`) {
		t.Fatalf("result = %s, an unchecked older version must not be reported as reused", result)
	}
	if !strings.Contains(result, "retry the create") {
		t.Errorf("result = %s, want the retry message", result)
	}
	if got := disp.dispatches(); got != 0 {
		t.Errorf("dispatched %d times, want 0", got)
	}
	if rows[1].Status != "created" {
		t.Errorf("version 1 status = %q, want it untouched: it was never checked", rows[1].Status)
	}
}

// A concurrent replacement that already recorded something upstream is an orphan of a failed
// create, not one in progress: the create reports reconciliation, never a quiet skip (Copilot on #739).
func TestOrchestrator_AFailedConcurrentGoogleReplacementNeedsReconciliation(t *testing.T) {
	row := googleRow()
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{
		existing: map[string]*model.Campaign{"b1|" + string(model.ProviderGoogleAds): row},
		byID:     map[string]*model.Campaign{row.ID: row},
	}
	camps.beforeSlotRead = func() {
		camps.mu.Lock()
		defer camps.mu.Unlock()
		if row.Status == model.CampaignStatusDeleted {
			camps.storeRow(&model.Campaign{
				ID: "row-2", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds, Variant: model.VariantDefault,
				PlatformCampaignID: "24618149885", Status: model.CampaignStatusPending, SlotVersion: 2, Version: 1,
			})
		}
	}
	disp := &presenceDispatcher{gone: true}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: disp})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	result := string(waitForTerminal(t, jobs, id).Result)

	if strings.Contains(result, `"skipped":true`) || !strings.Contains(result, "reconciliation required") {
		t.Errorf("result = %s, want reconciliation required, not a skip", result)
	}
	if !strings.Contains(result, "24618149885") {
		t.Errorf("result = %s, want the orphan's upstream id", result)
	}
	if got := disp.dispatches(); got != 0 {
		t.Errorf("dispatched %d times, want 0", got)
	}
}

// A connection failure in the upstream check is logged by its reason token, never by its error
// text, which can quote decrypted credential material (Copilot on #739).
func TestOrchestrator_AFailedGoogleUpstreamCheckLogsNoCredentialCause(t *testing.T) {
	h := &capturingHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })

	disp := &presenceDispatcher{err: fmt.Errorf("decoding google-ads credentials: invalid character in %q: %w: %w",
		credentialCanary, domain.ErrConnectionNotUsable, domain.ErrCredentialsUndecodable)}
	runCreate(t, googleRow(), disp, true)

	found := false
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, rec := range h.recs {
		if strings.Contains(rec.Message, credentialCanary) {
			t.Fatalf("the log message carries the canary: %q", rec.Message)
		}
		rec.Attrs(func(a slog.Attr) bool {
			if strings.Contains(a.Value.String(), credentialCanary) {
				t.Errorf("attribute %q carries the credential canary", a.Key)
			}
			if a.Key == "reason" && a.Value.String() == "credentials_undecodable" {
				found = true
			}
			return true
		})
	}
	if !found {
		t.Errorf("no record logged reason=credentials_undecodable")
	}
}

// A decryption failure carries the encryptor's own cause and is not a connection-not-usable error,
// so it is logged by a fixed token too (Copilot on #739, round 3).
func TestOrchestrator_AGoogleUpstreamCheckDecryptFailureLogsNoCause(t *testing.T) {
	h := &capturingHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })

	disp := &presenceDispatcher{err: fmt.Errorf("resolving google-ads connection: %w: %w",
		domain.ErrCredentialDecryptionFailed, errors.New("cipher: message authentication failed near "+credentialCanary))}
	runCreate(t, googleRow(), disp, true)

	found := false
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, rec := range h.recs {
		if strings.Contains(rec.Message, credentialCanary) {
			t.Fatalf("the log message carries the canary: %q", rec.Message)
		}
		rec.Attrs(func(a slog.Attr) bool {
			if strings.Contains(a.Value.String(), credentialCanary) {
				t.Errorf("attribute %q carries the credential canary", a.Key)
			}
			if a.Key == "reason" && a.Value.String() == "credential_decryption_failed" {
				found = true
			}
			return true
		})
	}
	if !found {
		t.Errorf("no record logged reason=credential_decryption_failed")
	}
}

// A plain create that read a never-used Google slot claims with the deleted-version guard too: if
// version 1 was created and deleted since the read, it is refused instead of composing that
// campaign's name again (Copilot on #739; the plain counterpart of
// NewVersionOnAnEmptySlotDoesNotReclaimAConcurrentlyDeletedSlot1).
func TestOrchestrator_APlainCreateOnAnEmptySlotDoesNotReclaimAConcurrentlyDeletedSlot1(t *testing.T) {
	jobs := newFakeJobRepo()
	camps := &fakeCampaignRepo{}
	camps.afterSlotRead = func() {
		camps.afterSlotRead = nil
		camps.deletedSlotVersions = map[string]int{slotKey("b1", model.ProviderGoogleAds, model.VariantDefault): 1}
	}
	disp := &slotRecordingDispatcher{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: disp})

	j := startAndWait(t, orch, jobs, StartOptions{})

	if got := disp.seen(); len(got) != 0 {
		t.Fatalf("dispatcher saw slot versions %v, want none: slot 1 was used and deleted since the read", got)
	}
	if !strings.Contains(string(j.Result), "already used this version") {
		t.Errorf("result = %s, want it reported as skipped", j.Result)
	}
}

// A live campaign that lands on the slot after a create read it is that create's answer, on each
// path that claims past every used version: the claim refuses under the slot lock and nothing is
// dispatched beside it (#740). A complete campaign (an adopt) is reused; an unfinished one is
// skipped while it is being created, or reported for reconciliation when it recorded something
// upstream.
func TestOrchestrator_ACampaignThatLandsAfterTheReadIsNeverDuplicated(t *testing.T) {
	key := slotKey("b1", model.ProviderGoogleAds, model.VariantDefault)
	landed := func(status, upstreamID string) *model.Campaign {
		return &model.Campaign{
			ID: "landed-row", BriefID: "b1", ProjectID: "cncf", Platform: model.ProviderGoogleAds,
			Variant: model.VariantDefault, SlotVersion: model.FirstSlotVersion,
			Status: status, PlatformCampaignID: upstreamID,
		}
	}
	cases := []struct {
		name string
		// setup returns the repo, the dispatcher and the options for the create.
		setup func() (*fakeCampaignRepo, *presenceDispatcher, StartOptions)
		// landAfterRead is which slot read the landed row follows (1 = the create's first read).
		landAfterRead int
		row           *model.Campaign
		wantInResult  []string
	}{
		{
			name: "plain create on an emptied slot, adopt lands",
			setup: func() (*fakeCampaignRepo, *presenceDispatcher, StartOptions) {
				return &fakeCampaignRepo{deletedSlotVersions: map[string]int{key: 1}}, &presenceDispatcher{}, StartOptions{}
			},
			landAfterRead: 1,
			row:           landed(model.CampaignStatusCreated, "740740"),
			wantInResult:  []string{`"reused":true`, `"campaign_id":"740740"`},
		},
		{
			name: "plain create on an emptied slot, another claim lands",
			setup: func() (*fakeCampaignRepo, *presenceDispatcher, StartOptions) {
				return &fakeCampaignRepo{deletedSlotVersions: map[string]int{key: 1}}, &presenceDispatcher{}, StartOptions{}
			},
			landAfterRead: 1,
			row:           landed("pending", ""),
			wantInResult:  []string{`"skipped":true`, "another campaign on this platform is still being created"},
		},
		{
			name: "plain create on an emptied slot, an orphan lands",
			setup: func() (*fakeCampaignRepo, *presenceDispatcher, StartOptions) {
				return &fakeCampaignRepo{deletedSlotVersions: map[string]int{key: 1}}, &presenceDispatcher{}, StartOptions{}
			},
			landAfterRead: 1,
			row:           landed("pending", "740741"),
			wantInResult:  []string{"reconciliation required", `"campaign_id":"740741"`},
		},
		{
			name: "new_version past a complete campaign deleted and replaced by an adopt",
			setup: func() (*fakeCampaignRepo, *presenceDispatcher, StartOptions) {
				row := googleRow()
				return &fakeCampaignRepo{
					existing: map[string]*model.Campaign{key: row},
					byID:     map[string]*model.Campaign{row.ID: row},
				}, &presenceDispatcher{}, newVersionSaw(model.FirstSlotVersion)
			},
			landAfterRead: 1,
			row:           landed(model.CampaignStatusCreated, "740742"),
			wantInResult:  []string{`"reused":true`, `"campaign_id":"740742"`},
		},
		{
			name: "replacement of a campaign removed upstream, adopt lands after the retirement",
			setup: func() (*fakeCampaignRepo, *presenceDispatcher, StartOptions) {
				row := googleRow()
				return &fakeCampaignRepo{
					existing: map[string]*model.Campaign{key: row},
					byID:     map[string]*model.Campaign{row.ID: row},
				}, &presenceDispatcher{gone: true}, StartOptions{}
			},
			landAfterRead: 2,
			row:           landed(model.CampaignStatusCreated, "740743"),
			wantInResult:  []string{`"reused":true`, `"campaign_id":"740743"`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			camps, disp, opts := tc.setup()
			reads := 0
			camps.afterSlotRead = func() {
				if reads++; reads != tc.landAfterRead {
					return
				}
				camps.mu.Lock()
				defer camps.mu.Unlock()
				camps.existing[key] = tc.row
			}
			if camps.existing == nil {
				camps.existing = map[string]*model.Campaign{}
			}
			jobs := newFakeJobRepo()
			orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: disp})

			result := string(startAndWait(t, orch, jobs, opts).Result)

			if got := disp.dispatches(); got != 0 {
				t.Fatalf("dispatched %d times, want 0: a campaign landed on the slot after the read (result %s)", got, result)
			}
			for _, want := range tc.wantInResult {
				if !strings.Contains(result, want) {
					t.Errorf("result = %s, want it to contain %s", result, want)
				}
			}
		})
	}
}
