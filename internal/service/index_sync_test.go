// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// waitRecordingBriefRepo queues one outbox id per indexed write on the request's wait set, as
// the postgres repo's enqueue does, and records whether the write ran with one.
type waitRecordingBriefRepo struct {
	*fakeBriefRepo
	nextID  int64
	sawWait []bool
}

func (r *waitRecordingBriefRepo) record(ctx context.Context) {
	w := domain.IndexWaitFrom(ctx)
	r.sawWait = append(r.sawWait, w != nil)
	if w != nil {
		r.nextID++
		w.Add(r.nextID)
	}
}

func (r *waitRecordingBriefRepo) CreateBrief(ctx context.Context, b *model.CampaignBrief, p domain.IndexPayloadFunc) (*model.CampaignBrief, error) {
	out, err := r.fakeBriefRepo.CreateBrief(ctx, b, p)
	if err == nil {
		r.record(ctx)
	}
	return out, err
}

func (r *waitRecordingBriefRepo) ArchiveBrief(ctx context.Context, projectID, id string, by *model.Actor, p domain.IndexPayloadFunc) (*model.CampaignBrief, error) {
	out, err := r.fakeBriefRepo.ArchiveBrief(ctx, projectID, id, by, p)
	if err == nil {
		r.record(ctx)
	}
	return out, err
}

// fakeIndexWaiter answers every wait with result and records the ids it was asked about.
type fakeIndexWaiter struct {
	mu      sync.Mutex
	enabled bool
	reason  string
	result  domain.IndexWaitResult
	calls   [][]int64
}

func (w *fakeIndexWaiter) IndexWaitEnabled() (bool, string) { return w.enabled, w.reason }

func (w *fakeIndexWaiter) WaitForIndex(_ context.Context, ids []int64) domain.IndexWaitResult {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls = append(w.calls, ids)
	return w.result
}

func newXSyncService(t *testing.T, w domain.IndexWaiter) (*BriefService, *waitRecordingBriefRepo) {
	t.Helper()
	repo := &waitRecordingBriefRepo{fakeBriefRepo: newFakeBriefRepo()}
	s := newIndexTestBriefService(repo.fakeBriefRepo)
	camps := &fakeCampaignRepo{}
	jobs := newFakeJobRepo()
	s.SetBackend(repo, camps, jobs, NewOrchestrator(camps, jobs, nil))
	if w != nil {
		s.SetIndexWaiter(w)
	}
	return s, repo
}

func createXSyncBrief(s *BriefService, xSync bool) (*briefs.Brief, error) {
	return s.CreateBrief(context.Background(), &briefs.CreateBriefPayload{
		ProjectID: "cncf", XSync: xSync,
		Brief: &briefs.BriefInput{ProgramType: "events", EventSlug: "kubecon-2026"},
	})
}

// captureWarnings routes slog to a buffer for the test.
func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestXSync_CreateWaitsForTheRowsTheWriteQueued(t *testing.T) {
	w := &fakeIndexWaiter{enabled: true}
	s, repo := newXSyncService(t, w)

	b, err := createXSyncBrief(s, true)

	if err != nil {
		t.Fatalf("CreateBrief: %v", err)
	}
	if b == nil || b.ID == "" {
		t.Fatal("a confirmed write returns its normal result")
	}
	if len(repo.sawWait) != 1 || !repo.sawWait[0] {
		t.Fatalf("the write must run with a wait set, got %v", repo.sawWait)
	}
	if len(w.calls) != 1 || len(w.calls[0]) != 1 || w.calls[0][0] != 1 {
		t.Fatalf("the waiter must be asked about exactly the queued row, got %v", w.calls)
	}
}

func TestXSync_DeleteWaitsAndAnswersNoContent(t *testing.T) {
	w := &fakeIndexWaiter{enabled: true}
	s, repo := newXSyncService(t, w)
	b, err := createXSyncBrief(s, false)
	if err != nil {
		t.Fatal(err)
	}

	if err := s.DeleteBrief(context.Background(), &briefs.DeleteBriefPayload{ProjectID: "cncf", BriefID: b.ID, XSync: true}); err != nil {
		t.Fatalf("DeleteBrief: %v", err)
	}
	if got := repo.sawWait; len(got) != 2 || got[0] || !got[1] {
		t.Fatalf("only the X-Sync write runs with a wait set, got %v", got)
	}
	if len(w.calls) != 1 {
		t.Fatalf("one wait for the delete, got %d", len(w.calls))
	}
}

func TestXSync_AFailedWriteIsAnsweredWithoutWaiting(t *testing.T) {
	w := &fakeIndexWaiter{enabled: true}
	s, repo := newXSyncService(t, w)
	repo.createErr = errors.New("database unavailable")

	if _, err := createXSyncBrief(s, true); err == nil {
		t.Fatal("the write's own error must be returned")
	}
	if len(w.calls) != 0 {
		t.Fatalf("a failed write must not wait, got %v", w.calls)
	}
}

func TestXSync_WithoutTheHeaderNothingChanges(t *testing.T) {
	w := &fakeIndexWaiter{enabled: true}
	s, repo := newXSyncService(t, w)

	if _, err := createXSyncBrief(s, false); err != nil {
		t.Fatal(err)
	}
	if len(repo.sawWait) != 1 || repo.sawWait[0] {
		t.Fatalf("no wait set without X-Sync, got %v", repo.sawWait)
	}
	if len(w.calls) != 0 {
		t.Fatalf("the waiter must not be called, got %v", w.calls)
	}
}

// A header the service cannot honour is answered as without it, and logged once with why.
func TestXSync_NotHonouredIsLoggedOnceWithTheReason(t *testing.T) {
	cases := map[string]func() (*BriefService, *waitRecordingBriefRepo, *fakeIndexWaiter){
		"waiter disabled": func() (*BriefService, *waitRecordingBriefRepo, *fakeIndexWaiter) {
			w := &fakeIndexWaiter{reason: "the indexer is not reached over request/reply"}
			s, r := newXSyncService(t, w)
			return s, r, w
		},
		"indexing disabled": func() (*BriefService, *waitRecordingBriefRepo, *fakeIndexWaiter) {
			w := &fakeIndexWaiter{enabled: true}
			s, r := newXSyncService(t, w)
			s.DisableIndexing()
			return s, r, w
		},
		"no waiter": func() (*BriefService, *waitRecordingBriefRepo, *fakeIndexWaiter) {
			s, r := newXSyncService(t, nil)
			return s, r, &fakeIndexWaiter{}
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			logs := captureWarnings(t)
			s, repo, w := build()

			if _, err := createXSyncBrief(s, true); err != nil {
				t.Fatalf("CreateBrief: %v", err)
			}
			for _, saw := range repo.sawWait {
				if saw {
					t.Fatal("no wait set when the header is not honoured")
				}
			}
			if len(w.calls) != 0 {
				t.Fatalf("the waiter must not be called, got %v", w.calls)
			}
			if n := strings.Count(logs.String(), "X-Sync requested but not honoured"); n != 1 {
				t.Fatalf("want one not-honoured line, got %d:\n%s", n, logs.String())
			}
			if !strings.Contains(logs.String(), "reason=") {
				t.Errorf("the line must name the reason:\n%s", logs.String())
			}
		})
	}
}

// waitRecordingCampaignRepo queues one outbox id per ReplaceCampaign on the request's wait set.
type waitRecordingCampaignRepo struct {
	*budgetRepo
	sawWait []bool
}

func (r *waitRecordingCampaignRepo) ReplaceCampaign(ctx context.Context, c *model.Campaign, v int64, tok domain.CampaignLockToken, p domain.CampaignIndexPayloadFunc) (*model.Campaign, error) {
	out, err := r.budgetRepo.ReplaceCampaign(ctx, c, v, tok, p)
	if err == nil {
		w := domain.IndexWaitFrom(ctx)
		r.sawWait = append(r.sawWait, w != nil)
		if w != nil {
			w.Add(7)
		}
	}
	return out, err
}

// The budget write persists on a context detached from the request so a disconnect cannot
// split the platform from the row. The wait set must survive that detachment, or X-Sync would
// answer before the index update without anyone noticing.
func TestXSync_ABudgetChangePersistedOnADetachedContextIsWaitedFor(t *testing.T) {
	w := &fakeIndexWaiter{enabled: true}
	camps := &waitRecordingCampaignRepo{budgetRepo: &budgetRepo{campaignEditRepo: &campaignEditRepo{cur: budgetCampaign()}}}
	jobs := newFakeJobRepo()
	d := &budgetWriterDispatcher{}
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderGoogleAds: d})
	s := NewBriefService(newFakeBriefRepo(), camps, jobs, orch)
	s.SetIndexWaiter(w)
	p := budgetPayload(2500, "daily", "3")
	p.XSync = true

	if _, err := s.UpdateCampaignBudget(ctxWithActor(&model.Actor{Username: "sinde"}), p); err != nil {
		t.Fatalf("UpdateCampaignBudget: %v", err)
	}
	if len(camps.sawWait) != 1 || !camps.sawWait[0] {
		t.Fatalf("the persist must run with the request's wait set, got %v", camps.sawWait)
	}
	if len(w.calls) != 1 || len(w.calls[0]) != 1 || w.calls[0][0] != 7 {
		t.Fatalf("the waiter must be asked about the queued row, got %v", w.calls)
	}
}

func TestXSync_UnconfirmedOutcomesNameTheCommittedResource(t *testing.T) {
	t.Run("pending is 504 with id and version", func(t *testing.T) {
		logs := captureWarnings(t)
		w := &fakeIndexWaiter{enabled: true, result: domain.IndexWaitResult{Outcome: domain.IndexWaitPending, Reason: "the search index did not confirm the update within 10s"}}
		s, repo := newXSyncService(t, w)

		_, err := createXSyncBrief(s, true)

		var pending *briefs.IndexPendingError
		if !errors.As(err, &pending) {
			t.Fatalf("want IndexPendingError, got %T %v", err, err)
		}
		stored, _ := repo.snapshot("cncf", "b-new")
		if pending.Code != "504" || pending.ID != "b-new" || pending.Version == nil || *pending.Version != stored.Version {
			t.Errorf("body = %+v, want code 504, the new id and its version", pending)
		}
		if !strings.Contains(pending.Message, "saved") || !strings.Contains(pending.Message, "within 10s") {
			t.Errorf("message must say the write was saved and why it is unconfirmed: %q", pending.Message)
		}
		if !strings.Contains(logs.String(), "outbox_ids") {
			t.Errorf("pending must be logged with the outbox ids:\n%s", logs.String())
		}
	})
	t.Run("rejected is 502 and not logged again", func(t *testing.T) {
		logs := captureWarnings(t)
		w := &fakeIndexWaiter{enabled: true, result: domain.IndexWaitResult{Outcome: domain.IndexWaitRejected, Reason: "the search index rejected the update: index: missing object_id"}}
		s, _ := newXSyncService(t, w)

		_, err := createXSyncBrief(s, true)

		var rejected *briefs.IndexRejectedError
		if !errors.As(err, &rejected) {
			t.Fatalf("want IndexRejectedError, got %T %v", err, err)
		}
		if rejected.Code != "502" || rejected.ID != "b-new" || !strings.Contains(rejected.Message, "missing object_id") {
			t.Errorf("body = %+v", rejected)
		}
		if strings.Contains(logs.String(), "X-Sync") {
			t.Errorf("the settle already logged the rejection:\n%s", logs.String())
		}
	})
	t.Run("a delete carries no version", func(t *testing.T) {
		w := &fakeIndexWaiter{enabled: true, result: domain.IndexWaitResult{Outcome: domain.IndexWaitPending, Reason: "r"}}
		s, _ := newXSyncService(t, w)
		b, err := createXSyncBrief(s, false)
		if err != nil {
			t.Fatal(err)
		}

		err = s.DeleteBrief(context.Background(), &briefs.DeleteBriefPayload{ProjectID: "cncf", BriefID: b.ID, XSync: true})

		var pending *briefs.IndexPendingError
		if !errors.As(err, &pending) {
			t.Fatalf("want IndexPendingError, got %T %v", err, err)
		}
		if pending.ID != b.ID || pending.Version != nil {
			t.Errorf("body = %+v, want the brief id and no version", pending)
		}
	})
}
