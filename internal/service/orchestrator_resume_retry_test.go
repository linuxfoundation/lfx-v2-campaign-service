// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// #898: a plain retry of a Display create that a failed ad left as a retained partial reaches
// the Display resume (#839) by reclaiming the row at the same slot version, and the campaign id
// is reserved on the claim before any write.

const (
	resumeRetryCampaignID = "24433950855"
	resumeRetryPriorJob   = "job-that-failed"
)

var resumeRetryConfig = json.RawMessage(`{"googleAdsConfig":{"budget":50,"channel":"display"}}`)

// retainedDisplayPartial is the row a Display create leaves when its ad mutate is refused: pending,
// holding the campaign id, the failed job's claim and its partial result.
func retainedDisplayPartial() *model.Campaign {
	job := resumeRetryPriorJob
	return &model.Campaign{
		ID: "row-1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		Variant: "display", SlotVersion: 1, JobID: &job, Status: "pending",
		PlatformCampaignID: resumeRetryCampaignID, CampaignName: "LFX | Display Campaign | tlf | KubeCon",
		Result: json.RawMessage(`{"campaignId":"` + resumeRetryCampaignID + `","steps":["Display ad refused"]}`),
	}
}

func resumeRetryRepo(row *model.Campaign, finished ...string) *fakeCampaignRepo {
	r := &fakeCampaignRepo{existing: map[string]*model.Campaign{}, finishedJobs: map[string]bool{}}
	if row != nil {
		r.storeRow(row)
	}
	for _, j := range finished {
		r.finishedJobs[j] = true
	}
	return r
}

// resumeRetryDispatcher stands in for the Google Ads dispatcher's side of the contract: it says
// whether it can finish a retained partial, and its create reserves the campaign it found through
// the claim's reservation before it writes, then returns what the resume returned.
type resumeRetryDispatcher struct {
	resumes bool
	// found is the campaign the create finds upstream and reserves; "" reserves nothing.
	found string
	// result is what the create returns once the reservation succeeded.
	result func() (*model.Campaign, error)

	mu          sync.Mutex
	calls       int
	asked       int
	slotVersion int
	resumeOnly  string
	reserveErr  error
}

func (d *resumeRetryDispatcher) ResumesRetainedPartial(_ json.RawMessage, _ *model.Campaign) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.asked++
	return d.resumes
}

func (d *resumeRetryDispatcher) Dispatch(ctx context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	d.mu.Lock()
	d.calls++
	d.slotVersion = model.DispatchSlotVersion(ctx)
	d.resumeOnly = model.DispatchResumeCampaign(ctx)
	d.mu.Unlock()
	if d.found != "" {
		reserve := model.DispatchCampaignReservation(ctx)
		if reserve == nil {
			return nil, errors.New("no reservation on the dispatch context")
		}
		if err := reserve(ctx, d.found); err != nil {
			d.mu.Lock()
			d.reserveErr = err
			d.mu.Unlock()
			// The resume's refusal: nothing written, campaign_name_taken, no campaign id.
			return &model.Campaign{Status: "pending", Result: json.RawMessage(`{"steps":["Resume not attempted"]}`)},
				errors.New("google-ads display campaign already exists")
		}
	}
	return d.result()
}

func resumedDisplayCampaign() (*model.Campaign, error) {
	return &model.Campaign{
		PlatformCampaignID: resumeRetryCampaignID, Status: "created", CampaignName: "LFX | Display Campaign | tlf | KubeCon",
		Result: json.RawMessage(`{"campaignId":"` + resumeRetryCampaignID + `","adId":"555","warnings":["Resumed an earlier create"]}`),
	}, nil
}

func startResumeRetry(t *testing.T, camps *fakeCampaignRepo, d PlatformDispatcher) (*fakeJobRepo, *model.CampaignJob, string) {
	t.Helper()
	jobs := newFakeJobRepo()
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: d})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, err := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderGoogleAds}, resumeRetryConfig)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return jobs, waitForTerminal(t, jobs, id), id
}

func (r *fakeCampaignRepo) displayRow(t *testing.T) *model.Campaign {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.existing[slotKey("b1", model.ProviderGoogleAds, "display")]
	if c == nil {
		t.Fatal("the Display row is gone")
	}
	cp := *c
	return &cp
}

// The retry reclaims the failed attempt's row at the same slot version, the create reserves the
// row's own campaign, and the new ad id is saved on that row.
func TestOrchestrator_PlainRetryResumesARetainedDisplayPartial(t *testing.T) {
	camps := resumeRetryRepo(retainedDisplayPartial(), resumeRetryPriorJob)
	d := &resumeRetryDispatcher{resumes: true, found: resumeRetryCampaignID, result: resumedDisplayCampaign}
	_, j, jobID := startResumeRetry(t, camps, d)

	if j.Status != model.JobSucceeded {
		t.Fatalf("job = %s %s, want succeeded", j.Status, j.Result)
	}
	if d.calls != 1 || d.slotVersion != 1 || d.resumeOnly != resumeRetryCampaignID {
		t.Errorf("dispatch calls = %d at slot version %d resume-only %q, want one at the row's version 1, limited to %s",
			d.calls, d.slotVersion, d.resumeOnly, resumeRetryCampaignID)
	}
	if got := camps.reservations; len(got) != 1 || got[0] != resumeRetryCampaignID {
		t.Errorf("reservations = %q, want the row's campaign %s", got, resumeRetryCampaignID)
	}
	row := camps.displayRow(t)
	if row.ID != "row-1" || row.PlatformCampaignID != resumeRetryCampaignID || row.SlotVersion != 1 {
		t.Errorf("row = %s campaign %s slot %d, want the reclaimed row-1, %s, slot 1", row.ID, row.PlatformCampaignID, row.SlotVersion, resumeRetryCampaignID)
	}
	if row.JobID == nil || *row.JobID != jobID {
		t.Errorf("row job = %v, want the retry's job %s", row.JobID, jobID)
	}
	if row.Status != "created" || !strings.Contains(string(row.Result), `"adId":"555"`) {
		t.Errorf("row status %q result %s, want created with the new ad id 555", row.Status, row.Result)
	}
	if !strings.Contains(string(j.Result), "Resumed an earlier create") {
		t.Errorf("job result %s, want the resume's warning", j.Result)
	}
}

// A row whose job has not finished may still be written by that job, so it is never taken: the
// retry answers reconciliation required and the dispatcher is not called.
func TestOrchestrator_RetryDoesNotReclaimWhileThePriorJobRuns(t *testing.T) {
	before := retainedDisplayPartial()
	camps := resumeRetryRepo(retainedDisplayPartial()) // the prior job is not finished
	d := &resumeRetryDispatcher{resumes: true, found: resumeRetryCampaignID, result: resumedDisplayCampaign}
	_, j, _ := startResumeRetry(t, camps, d)

	if j.Status == model.JobSucceeded || !strings.Contains(string(j.Result), "reconciliation required") {
		t.Errorf("job = %s %s, want reconciliation required", j.Status, j.Result)
	}
	if d.calls != 0 {
		t.Errorf("dispatch calls = %d, want none", d.calls)
	}
	if row := camps.displayRow(t); !reflect.DeepEqual(row, before) {
		t.Errorf("row changed:\n got %+v\nwant %+v", row, before)
	}
}

// With the flag off (the dispatcher says it cannot finish the row), the retry's answer and the
// row are byte for byte what a dispatcher without the capability gets: nothing is reclaimed,
// reserved or dispatched.
func TestOrchestrator_RetryWithTheResumeOffIsUnchanged(t *testing.T) {
	run := func(d PlatformDispatcher) (*fakeCampaignRepo, *model.CampaignJob) {
		camps := resumeRetryRepo(retainedDisplayPartial(), resumeRetryPriorJob)
		_, j, _ := startResumeRetry(t, camps, d)
		return camps, j
	}
	baseCamps, base := run(&countingDispatcher{})
	off := &resumeRetryDispatcher{resumes: false, found: resumeRetryCampaignID, result: resumedDisplayCampaign}
	offCamps, got := run(off)

	if off.asked != 1 || off.calls != 0 {
		t.Errorf("asked %d dispatched %d, want asked once and never dispatched", off.asked, off.calls)
	}
	if len(offCamps.reclaims) != 0 || len(offCamps.reservations) != 0 {
		t.Errorf("reclaims %q reservations %q, want none", offCamps.reclaims, offCamps.reservations)
	}
	if got.Status != base.Status || string(got.Result) != string(base.Result) {
		t.Errorf("job = %s %s, want exactly %s %s", got.Status, got.Result, base.Status, base.Result)
	}
	if !strings.Contains(string(got.Result), "reconciliation required") {
		t.Errorf("job result %s, want reconciliation required", got.Result)
	}
	if a, b := offCamps.displayRow(t), baseCamps.displayRow(t); !reflect.DeepEqual(a, b) || !reflect.DeepEqual(a, retainedDisplayPartial()) {
		t.Errorf("row = %+v, want it untouched: %+v", a, b)
	}
}

// A resume that writes nothing (its checks or its reservation refused, or it failed before any
// write) leaves the reclaimed row as the failed attempt left it, never deleted and never
// overwritten with a result that lacks the campaign id. Only its claim moved to the retry's job.
func TestOrchestrator_RetryThatWritesNothingKeepsTheRetainedRow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result func() (*model.Campaign, error)
	}{
		{name: "refused with a partial", result: func() (*model.Campaign, error) {
			return &model.Campaign{Status: "pending", Result: json.RawMessage(`{"steps":["Resume not attempted: is not PAUSED"]}`)},
				errors.New("google-ads display campaign already exists")
		}},
		{name: "failed before any upstream call", result: func() (*model.Campaign, error) { return nil, preCreateErr{} }},
		{name: "no campaign returned", result: func() (*model.Campaign, error) { return nil, nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			camps := resumeRetryRepo(retainedDisplayPartial(), resumeRetryPriorJob)
			d := &resumeRetryDispatcher{resumes: true, result: tc.result}
			_, j, jobID := startResumeRetry(t, camps, d)

			if j.Status == model.JobSucceeded {
				t.Errorf("job = %s %s, want a failure", j.Status, j.Result)
			}
			if !strings.Contains(string(j.Result), resumeRetryCampaignID) {
				t.Errorf("job result %s, want it to name campaign %s", j.Result, resumeRetryCampaignID)
			}
			want := retainedDisplayPartial()
			want.JobID = &jobID
			if row := camps.displayRow(t); !reflect.DeepEqual(row, want) {
				t.Errorf("row:\n got %+v\nwant %+v", row, want)
			}
			if len(camps.upserted) != 0 {
				t.Errorf("upserts = %d, want none", len(camps.upserted))
			}
		})
	}
}

// A resume that wrote to the row's campaign and then stopped (an ad refused again) is recorded on
// the row as any retained partial is: still pending, still the campaign, with the new detail.
func TestOrchestrator_RetryThatStopsAgainRecordsTheNewPartial(t *testing.T) {
	camps := resumeRetryRepo(retainedDisplayPartial(), resumeRetryPriorJob)
	d := &resumeRetryDispatcher{resumes: true, found: resumeRetryCampaignID, result: func() (*model.Campaign, error) {
		return &model.Campaign{PlatformCampaignID: resumeRetryCampaignID, Status: "pending",
			Result: json.RawMessage(`{"campaignId":"` + resumeRetryCampaignID + `","steps":["Display ad refused again"]}`)}, errors.New("ad refused")
	}}
	_, j, jobID := startResumeRetry(t, camps, d)
	if j.Status == model.JobSucceeded {
		t.Errorf("job = %s, want a failure", j.Status)
	}
	row := camps.displayRow(t)
	if row.PlatformCampaignID != resumeRetryCampaignID || row.Status != "pending" || row.JobID == nil || *row.JobID != jobID ||
		!strings.Contains(string(row.Result), "refused again") {
		t.Errorf("row = %+v, want the pending partial of the retry's job with its new result", row)
	}
}

// On a fresh claim (no retained row), the reservation binds the found campaign to this dispatch's
// claim, and refuses one another brief's live row binds, before the dispatcher writes.
func TestOrchestrator_DispatchReservationUsesTheClaimAndTheBindingRule(t *testing.T) {
	t.Run("free campaign", func(t *testing.T) {
		camps := resumeRetryRepo(nil)
		d := &resumeRetryDispatcher{resumes: true, found: resumeRetryCampaignID, result: resumedDisplayCampaign}
		_, j, jobID := startResumeRetry(t, camps, d)
		if j.Status != model.JobSucceeded || d.reserveErr != nil {
			t.Fatalf("job = %s %s reserve err %v, want succeeded", j.Status, j.Result, d.reserveErr)
		}
		row := camps.displayRow(t)
		if row.PlatformCampaignID != resumeRetryCampaignID || row.JobID == nil || *row.JobID != jobID {
			t.Errorf("row = %+v, want this job's row holding %s", row, resumeRetryCampaignID)
		}
	})
	t.Run("adopted by another brief", func(t *testing.T) {
		camps := resumeRetryRepo(nil)
		camps.storeRow(&model.Campaign{ID: "other", ProjectID: "cncf", BriefID: "b2", Platform: model.ProviderGoogleAds,
			Variant: "display", SlotVersion: 1, Status: "created", PlatformCampaignID: resumeRetryCampaignID})
		d := &resumeRetryDispatcher{resumes: true, found: resumeRetryCampaignID, result: resumedDisplayCampaign}
		_, j, _ := startResumeRetry(t, camps, d)
		if !errors.Is(d.reserveErr, domain.ErrPlatformCampaignAlreadyBound) {
			t.Errorf("reserve err = %v, want ErrPlatformCampaignAlreadyBound", d.reserveErr)
		}
		if j.Status == model.JobSucceeded {
			t.Errorf("job = %s, want a failure", j.Status)
		}
	})
}

// A dispatcher that returns a campaign other than the row's on a reclaimed retry leaves the row as
// it was and names the other campaign, which nothing tracks, rather than dropping it.
func TestOrchestrator_ReclaimedRetryNamesAnUntrackedCampaign(t *testing.T) {
	camps := resumeRetryRepo(retainedDisplayPartial(), resumeRetryPriorJob)
	d := &resumeRetryDispatcher{resumes: true, result: func() (*model.Campaign, error) {
		return &model.Campaign{PlatformCampaignID: "77777777777", Status: "created"}, nil
	}}
	_, j, jobID := startResumeRetry(t, camps, d)
	if j.Status == model.JobSucceeded || !strings.Contains(string(j.Result), "77777777777") || !strings.Contains(string(j.Result), "reconciliation required") {
		t.Errorf("job = %s %s, want a failure naming untracked campaign 77777777777", j.Status, j.Result)
	}
	want := retainedDisplayPartial()
	want.JobID = &jobID
	if row := camps.displayRow(t); !reflect.DeepEqual(row, want) {
		t.Errorf("row:\n got %+v\nwant %+v", row, want)
	}
}

// A fresh (not reclaimed) dispatch carries no resume-only limit.
func TestOrchestrator_FreshDispatchIsNotResumeOnly(t *testing.T) {
	camps := resumeRetryRepo(nil)
	d := &resumeRetryDispatcher{resumes: true, result: resumedDisplayCampaign}
	startResumeRetry(t, camps, d)
	if d.resumeOnly != "" {
		t.Errorf("resume-only = %q on a fresh claim, want none", d.resumeOnly)
	}
}

// A reclaimed retry the dispatcher refused names why in the job, from its "Resume not attempted"
// steps, while the row keeps the earlier attempt's result.
func TestOrchestrator_ReclaimedRefusalSaysWhy(t *testing.T) {
	camps := resumeRetryRepo(retainedDisplayPartial(), resumeRetryPriorJob)
	d := &resumeRetryDispatcher{resumes: true, result: func() (*model.Campaign, error) {
		return &model.Campaign{Status: "pending", Result: json.RawMessage(`{"steps":["Campaign already exists","Resume not attempted: campaign 1 is not PAUSED"]}`)},
			errors.New("google-ads display campaign already exists")
	}}
	_, j, _ := startResumeRetry(t, camps, d)
	if !strings.Contains(string(j.Result), "Resume not attempted: campaign 1 is not PAUSED") || strings.Contains(string(j.Result), "Campaign already exists") {
		t.Errorf("job result %s, want the resume's refusal step and no other step", j.Result)
	}
}

// A reclaimed retry that fails before any upstream call keeps that classification in the job, so
// a connection to repair is still named.
func TestOrchestrator_ReclaimedPreCreateFailureKeepsItsClassification(t *testing.T) {
	camps := resumeRetryRepo(retainedDisplayPartial(), resumeRetryPriorJob)
	d := &resumeRetryDispatcher{resumes: true, result: func() (*model.Campaign, error) { return nil, preCreateErr{} }}
	_, j, _ := startResumeRetry(t, camps, d)
	want := DispatchFailureMessage(model.ProviderGoogleAds, preCreateErr{}, true)
	if !strings.Contains(string(j.Result), mustJSONString(t, want)) {
		t.Errorf("job result %s, want the pre-create message %q", j.Result, want)
	}
}

func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Trim(string(b), `"`)
}

// A fresh claim whose resume reserved the campaign and then wrote nothing (its context ended before
// the first write) records the refusal with the reserved id, so the binding holds and a later plain
// retry can reclaim the row; the outcome stays the dispatcher's.
func TestOrchestrator_FreshRefusalAfterReservationKeepsTheReservedID(t *testing.T) {
	camps := resumeRetryRepo(nil)
	d := &resumeRetryDispatcher{resumes: true, found: resumeRetryCampaignID, result: func() (*model.Campaign, error) {
		return &model.Campaign{Status: "pending", Result: json.RawMessage(`{"steps":["Resume not attempted: the context was done before the first write"]}`)},
			errors.New("google-ads display campaign already exists")
	}}
	_, j, jobID := startResumeRetry(t, camps, d)
	if j.Status == model.JobSucceeded {
		t.Errorf("job = %s, want a failure", j.Status)
	}
	row := camps.displayRow(t)
	if row.PlatformCampaignID != resumeRetryCampaignID || row.Status != "pending" || row.JobID == nil || *row.JobID != jobID {
		t.Errorf("row = %+v, want this job's pending row still holding the reserved %s", row, resumeRetryCampaignID)
	}
}

// On a reclaimed row, the same no-write refusal keeps the row as the earlier attempt left it.
func TestOrchestrator_ReclaimedRefusalAfterReservationKeepsTheRow(t *testing.T) {
	camps := resumeRetryRepo(retainedDisplayPartial(), resumeRetryPriorJob)
	d := &resumeRetryDispatcher{resumes: true, found: resumeRetryCampaignID, result: func() (*model.Campaign, error) {
		return &model.Campaign{Status: "pending", Result: json.RawMessage(`{"steps":["Resume not attempted: the context was done before the first write"]}`)},
			errors.New("google-ads display campaign already exists")
	}}
	_, j, jobID := startResumeRetry(t, camps, d)
	want := retainedDisplayPartial()
	want.JobID = &jobID
	if row := camps.displayRow(t); !reflect.DeepEqual(row, want) {
		t.Errorf("row:\n got %+v\nwant %+v", row, want)
	}
	if !strings.Contains(string(j.Result), "the context was done before the first write") {
		t.Errorf("job result %s, want the refusal step", j.Result)
	}
}
