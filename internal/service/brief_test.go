// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	briefsclient "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/client"
	briefsserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/indexer"
	goahttp "goa.design/goa/v3/http"
)

// fakeBriefRepo is a minimal in-memory BriefRepository for handler tests.
type fakeBriefRepo struct {
	briefs map[string]*model.CampaignBrief // key: projectID|id
	// onGet, when set, fires once after the next GetBrief read, modelling a
	// concurrent brief mutation that commits in the approve→dispatch window.
	onGet func()
	// lastIndexPayload is the outbox payload built during the last ArchiveBrief.
	lastIndexPayload []byte
	// indexPayloads records EVERY co-committed message, so a test can assert that a write was
	// indexed at all rather than only inspecting the most recent one.
	indexPayloads [][]byte
	// createErr, when set, fails CreateBrief BEFORE it stores anything — the shape of a
	// version conflict or a database error, where the handler ran but no row committed.
	createErr error
	// archiveErr, when set, fails every ArchiveBrief. Deliberately NOT ErrNotFound: it models
	// a TRANSIENT failure (rolled-back transaction, dropped connection) where the brief stays
	// LIVE and the caller can keep using it — the case a deletion side effect must not act on.
	archiveErr error
	// getErr, when set, fails every GetBrief. It is deliberately NOT ErrNotFound: it models
	// the case where the service cannot tell what the brief's state is (pool exhausted,
	// deadline expired), which must never be answered with a claim about what somebody else
	// did to the brief.
	getErr error
}

func newFakeBriefRepo() *fakeBriefRepo {
	return &fakeBriefRepo{briefs: map[string]*model.CampaignBrief{}}
}

func briefKey(projectID, id string) string { return projectID + "|" + id }

// snapshot reads a brief WITHOUT firing onGet. The audience fake's claim uses it because the
// real claim reads the brief inside its own transaction, under a row lock — that read is not
// a window a second request can be delayed in, so a test hook that pretends it is would model
// a race the database does not have.
func (r *fakeBriefRepo) snapshot(projectID, id string) (*model.CampaignBrief, bool) {
	b, ok := r.briefs[briefKey(projectID, id)]
	if !ok {
		return nil, false
	}
	cp := *b
	return &cp, true
}

// FindBriefByEventSlug scans for a non-archived brief matching the slug, mirroring the
// repo's partial-unique-index semantics (archived rows free the slug).
// Matches on the FULL key, exactly as uq_campaign_briefs_project_event_delivery_stage does. A fake
// that matched on (project, slug) alone would return an arbitrary member of an event's brief set --
// which is the precise defect the widened key exists to prevent, so the fake would hide it.
func (r *fakeBriefRepo) FindBriefByEventSlug(
	_ context.Context,
	projectID, eventSlug string,
	deliveryType model.DeliveryType,
	stage string,
) (*model.CampaignBrief, error) {
	for _, b := range r.briefs {
		if b.ProjectID == projectID && b.EventSlug == eventSlug &&
			b.DeliveryType == deliveryType && b.Stage == stage &&
			b.Status != model.BriefArchived {
			cp := *b
			return &cp, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (r *fakeBriefRepo) GetBrief(_ context.Context, projectID, id string) (*model.CampaignBrief, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	b, ok := r.briefs[briefKey(projectID, id)]
	if !ok {
		return nil, domain.ErrNotFound
	}
	// Return a snapshot copy so a caller holding the result observes the state as
	// of the read, even if the stored brief is subsequently mutated (used to model
	// a concurrent replace committing in the approve→dispatch window).
	cp := *b
	// onGet, if set, fires after the read to simulate a concurrent mutation
	// committing between this read and a later guarded write.
	if r.onGet != nil {
		hook := r.onGet
		r.onGet = nil // one-shot
		hook()
	}
	return &cp, nil
}

// ConfirmBriefApproved answers from the CURRENT stored row and does NOT fire onGet.
//
// Not firing it is the point. The real one holds a row lock, so an in-flight writer either
// commits before this read (and is seen) or after it (and is a different race entirely) —
// there is no moment inside the read for a hook to mutate. A fake that fired onGet here would
// model a window the lock removes, and a test written against it would pass whether or not
// the implementation locked at all.
func (r *fakeBriefRepo) ConfirmBriefApproved(_ context.Context, projectID, id string, expectedVersion int64) error {
	b, ok := r.snapshot(projectID, id)
	if !ok || b.Status == model.BriefArchived {
		return domain.ErrNotFound
	}
	if b.Status != model.BriefApproved || b.Version != expectedVersion {
		return domain.ErrStaleApproval
	}
	return nil
}

func (r *fakeBriefRepo) CreateBrief(_ context.Context, b *model.CampaignBrief, indexPayload domain.IndexPayloadFunc) (*model.CampaignBrief, error) {
	if r.createErr != nil {
		return nil, r.createErr
	}
	b.ID = "b-new"
	b.Version = 1
	// createBriefQuery binds ONE placeholder ($11) to both created_by and updated_by, so a
	// freshly inserted row already answers "who touched this last". A fake that left
	// UpdatedBy nil would let that half of the insert be deleted with every test still green.
	b.UpdatedBy = b.CreatedBy
	r.briefs[briefKey(b.ProjectID, b.ID)] = b
	return b, r.enqueue(b, indexPayload)
}

func (r *fakeBriefRepo) ReplaceBrief(_ context.Context, b *model.CampaignBrief, _ int64, indexPayload domain.IndexPayloadFunc) (*model.CampaignBrief, error) {
	// replaceBriefQuery is an UPDATE: it never touches created_by, so the stored row keeps
	// its original author. The caller builds a fresh model with CreatedBy unset, so a fake
	// that simply overwrote the map entry would DROP the author — and an assertion that the
	// edit did not rewrite authorship would then pass against a repository that erased it.
	prev, ok := r.briefs[briefKey(b.ProjectID, b.ID)]
	if ok {
		b.CreatedBy = prev.CreatedBy
		// The identity guard, modelled as the real repository enforces it: an ASSERTION that
		// disagrees with the stored row is refused, and an absent one is not a change request.
		// Without this the fake would accept an identity change the database rejects, and a
		// service test could not tell whether UpdateBrief forwards the assertions at all.
		if b.AssertDeliveryType != nil && *b.AssertDeliveryType != prev.DeliveryType {
			return nil, domain.ErrBriefIdentityImmutable
		}
		if b.AssertStage != nil && *b.AssertStage != prev.Stage {
			return nil, domain.ErrBriefIdentityImmutable
		}
		// delivery_type and stage are NOT in replaceBriefQuery's SET list, so the stored row keeps
		// its own -- the same reason created_by is carried over above.
		b.DeliveryType = prev.DeliveryType
		b.Stage = prev.Stage
	}
	r.briefs[briefKey(b.ProjectID, b.ID)] = b
	return b, r.enqueue(b, indexPayload)
}

func (r *fakeBriefRepo) Approve(_ context.Context, projectID, id string, by *model.Actor, expectedVersion int64, indexPayload domain.IndexPayloadFunc) (*model.CampaignBrief, error) {
	b, ok := r.briefs[briefKey(projectID, id)]
	if !ok {
		return nil, domain.ErrNotFound
	}
	if b.Version != expectedVersion {
		return nil, domain.ErrPreconditionFailed
	}
	b.Status = model.BriefApproved
	// approveBriefQuery binds $1 to BOTH approved_by and updated_by: approving is a write,
	// so it moves "who touched this last" as well as "who signed off".
	b.ApprovedBy = by
	b.UpdatedBy = by
	return b, r.enqueue(b, indexPayload)
}

// ArchiveBrief mirrors the real repo's single-statement semantics: it applies the archive AND
// returns the committed row. Modelling the mutation (status + version bump) matters — a fake
// that only reported success would let a caller publishing a stale snapshot pass.
// It also models the actor stamp: the real UPDATE sets updated_by in the same statement,
// so a fake that dropped the argument would let a caller that never passes an actor pass.
func (r *fakeBriefRepo) ArchiveBrief(_ context.Context, projectID, id string, by *model.Actor, indexPayload domain.IndexPayloadFunc) (*model.CampaignBrief, error) {
	// archiveErr models a TRANSIENT failure -- a rolled-back transaction, a dropped
	// connection -- as distinct from the ErrNotFound below. The brief stays LIVE, which is
	// the state a caller can keep using.
	if r.archiveErr != nil {
		return nil, r.archiveErr
	}
	b, ok := r.briefs[briefKey(projectID, id)]
	if !ok || b.Status == model.BriefArchived {
		// The real query guards on status <> 'archived', so a second archive is ErrNotFound.
		return nil, domain.ErrNotFound
	}
	b.Status = model.BriefArchived
	b.UpdatedBy = by
	b.Version++
	return b, r.enqueue(b, indexPayload)
}

// enqueue mirrors the real repo's co-commit: the payload builder runs INSIDE the "transaction",
// after the row is updated, and a build error fails the write. Recording every payload is what
// lets tests assert that a mutation is indexed at all — the whole point of routing writes
// through the outbox is that no write publishes outside it.
func (r *fakeBriefRepo) enqueue(b *model.CampaignBrief, indexPayload domain.IndexPayloadFunc) error {
	if indexPayload == nil {
		return nil
	}
	payload, err := indexPayload(b)
	if err != nil {
		return err
	}
	r.lastIndexPayload = payload
	r.indexPayloads = append(r.indexPayloads, payload)
	return nil
}

// A BriefService built with nil repos (DATABASE_URL unset) must return the typed
// 503 ServiceUnavailable for every route rather than panicking on a nil repo, so
// runtime matches the published OpenAPI contract (mirrors the connection service).
func TestBriefService_NilRepo_ReturnsServiceUnavailable(t *testing.T) {
	s := NewBriefService(nil, nil, nil, nil)
	ctx := context.Background()

	if _, err := s.GetBrief(ctx, &briefs.GetBriefPayload{ProjectID: "cncf", BriefID: "b1"}); !isBriefUnavailable(err) {
		t.Errorf("GetBrief: expected *briefs.ConnServiceUnavailableError, got %T (%v)", err, err)
	}
	if _, err := s.CreateBrief(ctx, &briefs.CreateBriefPayload{ProjectID: "cncf", Brief: &briefs.BriefInput{}}); !isBriefUnavailable(err) {
		t.Errorf("CreateBrief: expected *briefs.ConnServiceUnavailableError, got %T (%v)", err, err)
	}
	if _, err := s.GetJob(ctx, &briefs.GetJobPayload{ProjectID: "cncf", JobID: "j1"}); !isBriefUnavailable(err) {
		t.Errorf("GetJob: expected *briefs.ConnServiceUnavailableError, got %T (%v)", err, err)
	}
	if err := s.DeleteBrief(ctx, &briefs.DeleteBriefPayload{ProjectID: "cncf", BriefID: "b1"}); !isBriefUnavailable(err) {
		t.Errorf("DeleteBrief: expected *briefs.ConnServiceUnavailableError, got %T (%v)", err, err)
	}
	// FindBrief must 503 like every other route during a cold start. Without this, a refactor
	// touching only the lookup could drop its ready() call and start returning 404 instead —
	// telling the caller "no brief exists" when the truth is "the database is not up yet",
	// which for this endpoint means silently regenerating a brief that already exists.
	if _, err := s.FindBrief(ctx, &briefs.FindBriefPayload{ProjectID: "cncf", EventSlug: "kubecon-eu-2026"}); !isBriefUnavailable(err) {
		t.Errorf("FindBrief: expected *briefs.ConnServiceUnavailableError, got %T (%v)", err, err)
	}
}

// TestBriefService_SetBackend_LateBinding verifies the container can inject the
// repos + orchestrator after construction (the DB cold-start retry path): a service
// booted with nil repos returns 503, and once SetBackend injects live collaborators
// the same call succeeds — without rebuilding the service (its routes are already
// mounted). This is the fix for "briefs stay broken after DB retry".
func TestBriefService_SetBackend_LateBinding(t *testing.T) {
	s := NewBriefService(nil, nil, nil, nil)
	ctx := context.Background()

	// Before the pool is ready: brief + job routes return 503.
	if _, err := s.GetBrief(ctx, &briefs.GetBriefPayload{ProjectID: "cncf", BriefID: "b1"}); !isBriefUnavailable(err) {
		t.Fatalf("expected 503 before backend is set, got %T (%v)", err, err)
	}
	if _, err := s.GetJob(ctx, &briefs.GetJobPayload{ProjectID: "cncf", JobID: "j1"}); !isBriefUnavailable(err) {
		t.Fatalf("GetJob: expected 503 before backend is set, got %T (%v)", err, err)
	}
	if _, err := s.FindBrief(ctx, &briefs.FindBriefPayload{ProjectID: "cncf", EventSlug: "kubecon-eu-2026"}); !isBriefUnavailable(err) {
		t.Fatalf("FindBrief: expected 503 before backend is set, got %T (%v)", err, err)
	}

	// Inject live collaborators (as the background DB-init goroutine does).
	repo := newFakeBriefRepo()
	camps := &fakeCampaignRepo{}
	jobs := newFakeJobRepo()
	orch := NewOrchestrator(camps, jobs, nil)
	s.SetBackend(repo, camps, jobs, orch)

	// After the swap: the repo is consulted; a missing brief is NotFound, NOT 503 —
	// proving the backend went live without a pod restart.
	if _, err := s.GetBrief(ctx, &briefs.GetBriefPayload{ProjectID: "cncf", BriefID: "missing"}); isBriefUnavailable(err) {
		t.Fatalf("expected the live repo to be consulted after SetBackend, still got 503")
	}
	if _, err := s.GetJob(ctx, &briefs.GetJobPayload{ProjectID: "cncf", JobID: "missing"}); isBriefUnavailable(err) {
		t.Fatalf("GetJob: expected the live repo after SetBackend, still got 503")
	}
	// A slug with no saved brief is the ordinary first-generation case: NotFound, not 503.
	if _, err := s.FindBrief(ctx, &briefs.FindBriefPayload{ProjectID: "cncf", EventSlug: "brand-new-event"}); isBriefUnavailable(err) {
		t.Fatalf("FindBrief: expected the live repo after SetBackend, still got 503")
	}
}

// A missing bearer token is a CREDENTIAL problem and must map to 401, not 500 (a 500
// misrepresents it as a server fault and can trigger ops alerting) and not 400 (which
// conflated it with a malformed payload — a client cannot then tell "refresh and retry"
// from "do not retry unchanged", and the two want opposite handling).
//
// The verifier has to be WIRED for this to be the case it claims. Without one the guard
// takes its own no-verifier branch, which is a 503 — this service failing, not the caller
// — and the assertion below would pass for the wrong reason before that split existed.
func TestBriefService_JWTAuth_EmptyTokenIsUnauthorized(t *testing.T) {
	s := NewBriefService(nil, nil, nil, nil)
	s.SetTokenVerifier(&stubVerifier{})
	_, err := s.JWTAuth(context.Background(), "", nil)
	ue, ok := err.(*briefs.UnauthorizedError)
	if !ok {
		t.Fatalf("expected *briefs.UnauthorizedError for empty token, got %T (%v)", err, err)
	}
	// The status alone is not the contract: RFC 9110 §15.5.2 makes the challenge
	// mandatory on a 401, and it reaches the wire only because Goa maps this field onto
	// the WWW-Authenticate header. An empty one is a spec-violating bare 401 that no
	// status assertion would catch.
	if ue.WwwAuthenticate != "Bearer" {
		t.Errorf("WwwAuthenticate = %q, want %q", ue.WwwAuthenticate, "Bearer")
	}
	if ue.Code != "401" {
		t.Errorf("Code = %q, want \"401\"", ue.Code)
	}
}

// TestBriefService_JWTAuth_UnverifiableIsUnavailable pins the other half at the boundary
// the client actually sees. A JWKS outage and an unwired verifier are both this service
// unable to CHECK the token; 400 would blame the caller for it and tell them not to retry.
func TestBriefService_JWTAuth_UnverifiableIsUnavailable(t *testing.T) {
	t.Run("no verifier wired", func(t *testing.T) {
		s := NewBriefService(nil, nil, nil, nil)
		_, err := s.JWTAuth(context.Background(), "any-token", nil)
		if _, ok := err.(*briefs.ConnServiceUnavailableError); !ok {
			t.Fatalf("err = %T (%v), want *briefs.ConnServiceUnavailableError", err, err)
		}
	})
	t.Run("signing keys unavailable", func(t *testing.T) {
		s := NewBriefService(nil, nil, nil, nil)
		s.SetTokenVerifier(&stubVerifier{err: fmt.Errorf("fetch jwks: %w", domain.ErrKeyUnavailable)})
		_, err := s.JWTAuth(context.Background(), "a-perfectly-good-token", nil)
		if _, ok := err.(*briefs.ConnServiceUnavailableError); !ok {
			t.Fatalf("err = %T (%v), want *briefs.ConnServiceUnavailableError", err, err)
		}
	})
}

func isBriefUnavailable(err error) bool {
	_, ok := err.(*briefs.ConnServiceUnavailableError)
	return ok
}

func newTestBriefService(repo *fakeBriefRepo) *BriefService {
	camps := &fakeCampaignRepo{}
	jobs := newFakeJobRepo()
	orch := NewOrchestrator(camps, jobs, nil)
	return NewBriefService(repo, camps, jobs, orch)
}

func TestBriefService_CreateAndGet_HappyPath(t *testing.T) {
	repo := newFakeBriefRepo()
	s := newTestBriefService(repo)
	created, err := s.CreateBrief(context.Background(), &briefs.CreateBriefPayload{
		ProjectID: "cncf",
		Brief:     &briefs.BriefInput{ProgramType: "events", EventSlug: "kubecon-2025"},
	})
	if err != nil {
		t.Fatalf("CreateBrief: %v", err)
	}
	got, err := s.GetBrief(context.Background(), &briefs.GetBriefPayload{ProjectID: "cncf", BriefID: created.ID})
	if err != nil {
		t.Fatalf("GetBrief: %v", err)
	}
	if got.EventSlug != "kubecon-2025" {
		t.Errorf("event_slug = %q, want kubecon-2025", got.EventSlug)
	}
}

// CreateCampaigns must reject a brief that has not been approved (400), the
// approval-gate invariant from the architecture (a brief must be approved
// before campaigns can be created from it).
func TestBriefService_CreateCampaigns_RejectsUnapprovedBrief(t *testing.T) {
	repo := newFakeBriefRepo()
	repo.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{
		ID: "b1", ProjectID: "cncf", Status: model.BriefDraft,
	}
	s := newTestBriefService(repo)
	_, err := s.CreateCampaigns(context.Background(), &briefs.CreateCampaignsPayload{
		ProjectID: "cncf", BriefID: "b1",
		Input: &briefs.CampaignCreateInput{Platforms: []string{"google-ads"}},
	})
	if _, ok := err.(*briefs.BadRequestError); !ok {
		t.Fatalf("expected *briefs.BadRequestError for unapproved brief, got %T (%v)", err, err)
	}
}

// TestBriefService_CreateCampaigns_MatchesTheChannelToTheSurface pins the delivery discriminator
// at DISPATCH, which is where it was missing.
//
// `delivery_type` became part of a brief's identity in 000030, but nothing compared it to the
// channel a caller asked to launch on. So an EMAIL brief could start paid ads and a PAID brief
// could stage a HubSpot send -- each dispatching content the platform has no field for (RSA
// headlines and keywords on one side, a subject and preheader on the other) and each recording a
// campaign row against a brief that never meant it.
//
// Both directions are asserted, and so is the MATCHING case: a guard that refused everything would
// pass a test that only checked refusals.
func TestBriefService_CreateCampaigns_MatchesTheChannelToTheSurface(t *testing.T) {
	newService := func(delivery model.DeliveryType, stage string) *BriefService {
		repo := newFakeBriefRepo()
		repo.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{
			ID: "b1", ProjectID: "cncf", EventSlug: "kubecon-eu-2026",
			DeliveryType: delivery, Stage: stage,
			Status: model.BriefApproved, Version: 1,
		}
		return newTestBriefService(repo)
	}
	create := func(s *BriefService, platform string) error {
		_, err := s.CreateCampaigns(context.Background(), &briefs.CreateCampaignsPayload{
			ProjectID: "cncf", BriefID: "b1",
			Input: &briefs.CampaignCreateInput{Platforms: []string{platform}},
		})
		return err
	}

	t.Run("an email brief cannot launch paid ads", func(t *testing.T) {
		var bad *briefs.BadRequestError
		if err := create(newService(model.DeliveryEmail, "CFP Launch"), "google-ads"); !errors.As(err, &bad) {
			t.Fatalf("CreateCampaigns(email brief, google-ads): err = %v, want *briefs.BadRequestError", err)
		}
	})

	t.Run("a paid brief cannot stage an email", func(t *testing.T) {
		var bad *briefs.BadRequestError
		if err := create(newService(model.DeliveryPaidMarketing, ""), "hubspot"); !errors.As(err, &bad) {
			t.Fatalf("CreateCampaigns(paid brief, hubspot): err = %v, want *briefs.BadRequestError", err)
		}
	})

	// ADOPTION is the other way a campaign binds to a brief, and it had the same gap. Enforcing on
	// one path and not the other is the more dangerous shape: whoever reads the CreateCampaigns
	// check would reasonably assume the invariant holds everywhere.
	adopt := func(s *BriefService, platform string) error {
		_, err := s.AdoptCampaign(context.Background(), &briefs.AdoptCampaignPayload{
			ProjectID: "cncf", BriefID: "b1", Platform: platform, PlatformCampaignID: "123456",
		})
		return err
	}

	t.Run("an email brief cannot adopt a paid campaign", func(t *testing.T) {
		err := adopt(newService(model.DeliveryEmail, "CFP Launch"), "google-ads")

		// The MESSAGE, not merely the type. `AdoptCampaign` returns a BadRequestError from several
		// earlier guards -- including `ready()`, which this harness does not satisfy -- so an
		// `errors.As` check alone passed even with the surface guard removed. Asserting the text
		// is what makes this test bind to the guard it is named for.
		var bad *briefs.BadRequestError
		if !errors.As(err, &bad) {
			t.Fatalf("AdoptCampaign(email brief, google-ads): err = %v, want *briefs.BadRequestError", err)
		}
		if !strings.Contains(bad.Message, "authored for") {
			t.Errorf("AdoptCampaign rejected for the wrong reason: %q -- want the surface mismatch", bad.Message)
		}
	})

	// The matching cases must still work, or the guard is just an outage.
	t.Run("a paid brief launches paid ads", func(t *testing.T) {
		if err := create(newService(model.DeliveryPaidMarketing, ""), "google-ads"); err != nil {
			t.Fatalf("CreateCampaigns(paid brief, google-ads): %v", err)
		}
	})

	t.Run("an email brief stages an email", func(t *testing.T) {
		if err := create(newService(model.DeliveryEmail, "CFP Launch"), "hubspot"); err != nil {
			t.Fatalf("CreateCampaigns(email brief, hubspot): %v", err)
		}
	})
}

// CreateCampaigns must reject an empty platform set (400) rather than creating a
// no-op job that instantly aggregates to succeeded.
// CreateBrief and CreateCampaigns must reject a project_id that is a UUID (or any
// non-slug value): it is stamped into the campaign-name Project segment, and a UUID
// there breaks the data-pipeline's slug-based attribution join. Goa does not enforce
// path-param patterns, so this is guarded app-side.
func TestBriefService_CreateBriefAndCampaigns_RejectNonSlugProjectID(t *testing.T) {
	uuid := "a09410d0-0ec0-11ea-8e8f-416e2d8da950"
	for _, bad := range []string{uuid, "CNCF", "cncf_x", "-cncf", "with space", "foo--bar", "cncf-"} {
		s := newTestBriefService(newFakeBriefRepo())
		if _, err := s.CreateBrief(context.Background(), &briefs.CreateBriefPayload{
			ProjectID: bad, Brief: &briefs.BriefInput{ProgramType: "events", EventSlug: "kubecon"},
		}); err == nil {
			t.Errorf("CreateBrief must reject non-slug project_id %q", bad)
		} else if _, ok := err.(*briefs.BadRequestError); !ok {
			t.Errorf("CreateBrief(%q) error = %T, want *BadRequestError", bad, err)
		}
		if _, err := s.CreateCampaigns(context.Background(), &briefs.CreateCampaignsPayload{
			ProjectID: bad, BriefID: "b1", Input: &briefs.CampaignCreateInput{Platforms: []string{"google-ads"}},
		}); err == nil {
			t.Errorf("CreateCampaigns must reject non-slug project_id %q", bad)
		} else if _, ok := err.(*briefs.BadRequestError); !ok {
			t.Errorf("CreateCampaigns(%q) error = %T, want *BadRequestError", bad, err)
		}
	}
	// A valid slug must PASS the slug guard (it fails later for a different reason —
	// unknown brief — proving the guard itself didn't reject it).
	s := newTestBriefService(newFakeBriefRepo())
	_, err := s.CreateCampaigns(context.Background(), &briefs.CreateCampaignsPayload{
		ProjectID: "cncf", BriefID: "nope", Input: &briefs.CampaignCreateInput{Platforms: []string{"google-ads"}},
	})
	if err != nil && strings.Contains(err.Error(), "canonical") {
		t.Errorf("a valid slug must pass the slug guard, got %v", err)
	}
}

func TestBriefService_CreateCampaigns_RejectsEmptyPlatforms(t *testing.T) {
	repo := newFakeBriefRepo()
	repo.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{
		ID: "b1", ProjectID: "cncf", Status: model.BriefApproved,
	}
	s := newTestBriefService(repo)
	_, err := s.CreateCampaigns(context.Background(), &briefs.CreateCampaignsPayload{
		ProjectID: "cncf", BriefID: "b1",
		Input: &briefs.CampaignCreateInput{Platforms: []string{}},
	})
	if _, ok := err.(*briefs.BadRequestError); !ok {
		t.Fatalf("expected *briefs.BadRequestError for empty platforms, got %T (%v)", err, err)
	}
}

// CreateCampaigns must reject a duplicate platform (400) rather than dispatching
// the same platform twice, which would create two paid upstream campaigns.
func TestBriefService_CreateCampaigns_RejectsDuplicatePlatforms(t *testing.T) {
	repo := newFakeBriefRepo()
	repo.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{
		ID: "b1", ProjectID: "cncf", Status: model.BriefApproved,
	}
	s := newTestBriefService(repo)
	_, err := s.CreateCampaigns(context.Background(), &briefs.CreateCampaignsPayload{
		ProjectID: "cncf", BriefID: "b1",
		Input: &briefs.CampaignCreateInput{Platforms: []string{"google-ads", "google-ads"}},
	})
	if _, ok := err.(*briefs.BadRequestError); !ok {
		t.Fatalf("expected *briefs.BadRequestError for duplicate platforms, got %T (%v)", err, err)
	}
}

// new_version is refused synchronously for any platform that is not on the slot-version
// allowlist. Since cs-4 every ad platform is on it; HubSpot, which clones an email under the
// same name, is the one provider left outside, so it carries the refusal. The 400 must come
// before a job exists.
func TestBriefService_CreateCampaigns_NewVersionRefusedOutsideTheAllowlist(t *testing.T) {
	repo := newFakeBriefRepo()
	repo.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{
		ID: "b1", ProjectID: "cncf", Status: model.BriefApproved, DeliveryType: model.DeliveryEmail,
	}
	jobs := newFakeJobRepo()
	s := NewBriefService(repo, &fakeCampaignRepo{}, jobs, NewOrchestrator(&fakeCampaignRepo{}, jobs, nil))
	_, err := s.CreateCampaigns(context.Background(), &briefs.CreateCampaignsPayload{
		ProjectID: "cncf", BriefID: "b1",
		Input: &briefs.CampaignCreateInput{Platforms: []string{"hubspot"}, NewVersion: true},
	})
	var bad *briefs.BadRequestError
	if !errors.As(err, &bad) || !strings.Contains(bad.Message, "new_version is not supported for hubspot") {
		t.Errorf("expected a 400 naming hubspot, got %T (%v)", err, err)
	}
	if len(jobs.jobs) != 0 {
		t.Errorf("a job was created for a refused request")
	}
}

// Create/Get must round-trip the full brief content (event_details, copy,
// keywords, targeting), not drop it from the response.
func TestBriefService_ResponseIncludesBriefContent(t *testing.T) {
	repo := newFakeBriefRepo()
	s := newTestBriefService(repo)
	details := map[string]any{"venue": "Salt Lake City"}
	kw := []any{"kubernetes", "cloud native"}
	created, err := s.CreateBrief(context.Background(), &briefs.CreateBriefPayload{
		ProjectID: "cncf",
		Brief: &briefs.BriefInput{
			ProgramType:  "events",
			EventSlug:    "kubecon-2025",
			EventDetails: details,
			Keywords:     kw,
		},
	})
	if err != nil {
		t.Fatalf("CreateBrief: %v", err)
	}
	if created.EventDetails == nil {
		t.Error("create response dropped event_details")
	}
	got, err := s.GetBrief(context.Background(), &briefs.GetBriefPayload{ProjectID: "cncf", BriefID: created.ID})
	if err != nil {
		t.Fatalf("GetBrief: %v", err)
	}
	if got.EventDetails == nil {
		t.Error("get response dropped event_details")
	}
	if got.Keywords == nil {
		t.Error("get response dropped keywords")
	}
}

// ApproveBrief requires an If-Match and is gated on version, so a brief that was
// replaced since the approver fetched it cannot be approved on stale content.
func TestBriefService_ApproveBrief_VersionGated(t *testing.T) {
	repo := newFakeBriefRepo()
	repo.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{
		ID: "b1", ProjectID: "cncf", Status: model.BriefDraft, Version: 3,
	}
	s := newTestBriefService(repo)

	// Missing If-Match -> 428 PreconditionRequired.
	if _, err := s.ApproveBrief(context.Background(), &briefs.ApproveBriefPayload{ProjectID: "cncf", BriefID: "b1"}); err == nil {
		t.Fatal("expected an error when If-Match is missing")
	} else if _, ok := err.(*briefs.PreconditionRequiredError); !ok {
		t.Fatalf("missing If-Match: got %T (%v), want *PreconditionRequiredError", err, err)
	}

	// Stale version -> 412 PreconditionFailed.
	stale := "2"
	if _, err := s.ApproveBrief(context.Background(), &briefs.ApproveBriefPayload{ProjectID: "cncf", BriefID: "b1", IfMatch: &stale}); err == nil {
		t.Fatal("expected an error approving a stale version")
	} else if _, ok := err.(*briefs.PreconditionFailedError); !ok {
		t.Fatalf("stale version: got %T (%v), want *PreconditionFailedError", err, err)
	}

	// Current version -> approved.
	cur := "3"
	got, err := s.ApproveBrief(context.Background(), &briefs.ApproveBriefPayload{ProjectID: "cncf", BriefID: "b1", IfMatch: &cur})
	if err != nil {
		t.Fatalf("approve at current version: %v", err)
	}
	if got.Status != "approved" {
		t.Errorf("status = %q, want approved", got.Status)
	}
}

// parseBriefIfMatch accepts a bare version and a strong quoted entity-tag, and
// rejects non-numeric input AND weak validators (If-Match requires strong
// comparison per RFC 7232).
func TestParseBriefIfMatch_AcceptsQuotedETag(t *testing.T) {
	cases := map[string]int64{`3`: 3, `"3"`: 3, ` "42" `: 42}
	for in, want := range cases {
		v, err := parseBriefIfMatch(&in)
		if err != nil {
			t.Errorf("parseBriefIfMatch(%q) error: %v", in, err)
			continue
		}
		if v != want {
			t.Errorf("parseBriefIfMatch(%q) = %d, want %d", in, v, want)
		}
	}
	for _, weak := range []string{`W/"3"`, `w/"3"`} {
		if _, err := parseBriefIfMatch(&weak); err == nil {
			t.Errorf("parseBriefIfMatch(%q) = nil error, want weak-tag rejection", weak)
		}
	}
	bad := `abc`
	if _, err := parseBriefIfMatch(&bad); err == nil {
		t.Errorf("parseBriefIfMatch(%q) = nil error, want BadRequest", bad)
	}
	var nilp *string
	if _, err := parseBriefIfMatch(nilp); err == nil {
		t.Error("parseBriefIfMatch(nil) = nil error, want PreconditionRequired")
	}
}

// versionGuardedJobRepo models the atomic approve-re-check that
// CreateJobForApprovedBrief performs in SQL: it creates a job only if the brief
// in the shared store is still 'approved' at the expected version. It lets a test
// exercise the approve→dispatch TOCTOU guard without a real database.
type versionGuardedJobRepo struct {
	fakeJobRepo
	store *fakeBriefRepo
}

func (r *versionGuardedJobRepo) CreateJobForApprovedBrief(_ context.Context, _, briefID string, expectedVersion int64) (*model.CampaignJob, error) {
	// Re-verify approval atomically with the create, mirroring the real repo's
	// SELECT ... FOR UPDATE re-check inside the job-insert transaction: any
	// concurrent replace/archive that bumped the version or changed the status
	// fails the guard.
	var stillApproved bool
	for _, b := range r.store.briefs {
		if b.ID == briefID && b.Status == model.BriefApproved && b.Version == expectedVersion {
			stillApproved = true
			break
		}
	}
	if !stillApproved {
		// Mirror the real repo: the approve→dispatch guard fires with the
		// state-conflict sentinel (not the generic uniqueness ErrConflict).
		return nil, domain.ErrStaleApproval
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.createLocked(briefID)
}

// TestBriefService_CreateCampaigns_TOCTOURaceFailsClosed verifies the
// approve→dispatch race is closed: if a concurrent replace resets the brief to
// draft (and bumps its version) AFTER CreateCampaigns reads it as approved but
// BEFORE the job is created, the request FAILS (409 conflict) rather than
// launching paid campaigns from the stale "approved" snapshot.
func TestBriefService_CreateCampaigns_TOCTOURaceFailsClosed(t *testing.T) {
	repo := newFakeBriefRepo()
	// The brief is approved at version 5 when CreateCampaigns reads it.
	repo.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{
		ID: "b1", ProjectID: "cncf", Status: model.BriefApproved, Version: 5,
	}
	camps := &fakeCampaignRepo{}
	jobs := &versionGuardedJobRepo{
		fakeJobRepo: fakeJobRepo{jobs: map[string]*model.CampaignJob{}},
		store:       repo,
	}
	orch := NewOrchestrator(camps, jobs, nil)
	s := NewBriefService(repo, camps, jobs, orch)

	// Model the concurrent replace committing in the window: it fires AFTER
	// CreateCampaigns reads the brief as approved@v5 (GetBrief returns a snapshot)
	// but BEFORE the guarded job create re-checks the store. It resets the brief to
	// draft and bumps the version, exactly as ReplaceBrief does, so the guarded
	// create must now fail (409) rather than dispatch from the stale snapshot.
	repo.onGet = func() {
		repo.briefs[briefKey("cncf", "b1")].Status = model.BriefDraft
		repo.briefs[briefKey("cncf", "b1")].Version = 6
	}

	_, err := s.CreateCampaigns(context.Background(), &briefs.CreateCampaignsPayload{
		ProjectID: "cncf", BriefID: "b1",
		Input: &briefs.CampaignCreateInput{Platforms: []string{"google-ads"}},
	})
	ce, ok := err.(*briefs.ConflictError)
	if !ok {
		t.Fatalf("expected *briefs.ConflictError (concurrent replace closed the TOCTOU race), got %T (%v)", err, err)
	}
	// The message must describe the version/approval conflict accurately (refresh
	// and re-approve), NOT the misleading uniqueness "already exists" — a client
	// needs to know to re-approve and retry.
	if !strings.Contains(ce.Message, "no longer approved") || !strings.Contains(ce.Message, "re-approve") {
		t.Errorf("conflict message = %q, want it to describe the stale-approval remedy (re-approve and retry)", ce.Message)
	}
	if strings.Contains(ce.Message, "already exists") {
		t.Errorf("conflict message = %q, must not misdescribe a version conflict as a uniqueness one", ce.Message)
	}
	if len(jobs.jobs) != 0 {
		t.Errorf("a job was created despite the brief no longer being approved: %d jobs", len(jobs.jobs))
	}
}

// TestBriefService_CreateCampaigns_ApprovedAtVersionSucceeds verifies the guard
// does not over-reject: when the brief is still approved at the read version, the
// job is created normally.
func TestBriefService_CreateCampaigns_ApprovedAtVersionSucceeds(t *testing.T) {
	repo := newFakeBriefRepo()
	repo.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{
		ID: "b1", ProjectID: "cncf", Status: model.BriefApproved, Version: 5,
	}
	camps := &fakeCampaignRepo{}
	jobs := &versionGuardedJobRepo{
		fakeJobRepo: fakeJobRepo{jobs: map[string]*model.CampaignJob{}},
		store:       repo,
	}
	orch := NewOrchestrator(camps, jobs, nil)
	s := NewBriefService(repo, camps, jobs, orch)

	resp, err := s.CreateCampaigns(context.Background(), &briefs.CreateCampaignsPayload{
		ProjectID: "cncf", BriefID: "b1",
		Input: &briefs.CampaignCreateInput{Platforms: []string{"google-ads"}},
	})
	if err != nil {
		t.Fatalf("CreateCampaigns: %v", err)
	}
	if resp.JobID == "" {
		t.Error("expected a job id for a brief still approved at the read version")
	}
}

// campaignEditRepo is a minimal CampaignRepository for UpdateCampaign tests.
type campaignEditRepo struct {
	got *model.Campaign // the campaign passed to ReplaceCampaign
	cur *model.Campaign // the stored campaign returned by GetCampaign
	// indexPayloads records the co-committed index messages, so a test can assert the update
	// is indexed rather than only persisted.
	indexPayloads [][]byte
	// claims counts ClaimCampaignVersion calls. The claim deliberately does NOT bump the
	// version — production keeps the increment inside ReplaceCampaign's outbox transaction —
	// so "was the claim taken?" cannot be inferred from the version; it must be observed.
	claims int
	// claimErr, when set, is returned by ClaimCampaignVersion instead of a token. It models
	// the try-lock losing: the real repo answers ErrCampaignWriteInProgress immediately
	// rather than waiting for the holder.
	claimErr error
	// replaceErr, when set, is returned by ReplaceCampaign instead of the written campaign,
	// and nothing is recorded. It models the refusals the real repo decides INSIDE its
	// transaction — where a fake cannot stand in for the lock — so a service test can still
	// pin how such a sentinel is mapped onto the wire.
	replaceErr error
}

func (r *campaignEditRepo) GetCampaign(context.Context, string, string, string) (*model.Campaign, error) {
	cp := *r.cur
	return &cp, nil
}

func (r *campaignEditRepo) ListProjectPlatformCampaignIDs(context.Context, string, model.Provider) ([]model.ProjectCampaignScope, error) {
	return nil, nil
}

func (r *campaignEditRepo) ListProjectPlatformDeletedCampaignIDs(context.Context, string, model.Provider) ([]model.ProjectCampaignScope, error) {
	return nil, nil
}

func (r *campaignEditRepo) ListProjectPlatformMonitorCampaignIDs(context.Context, string, model.Provider) ([]model.ProjectCampaignScope, error) {
	return nil, nil
}

func (r *campaignEditRepo) RecordedCampaignOwners(context.Context, model.Provider, []string) ([]model.RecordedCampaignOwner, error) {
	return nil, nil
}

func (r *campaignEditRepo) ListRecentProjectPlatformCampaigns(context.Context, string, model.Provider, int) ([]*model.Campaign, error) {
	return nil, nil
}

// ResolvePlatformCampaign is unused by this fake's tests — they exercise brief editing, which
// never resolves an upstream id. Returns no matches rather than a canned ref so a test that
// starts using it fails loudly instead of quietly acting on a fabricated campaign.
func (r *campaignEditRepo) ResolvePlatformCampaign(context.Context, string, model.Provider, string) ([]model.LocalCampaignRef, error) {
	return nil, nil
}

// ListCampaignsForBrief returns the single stored campaign, matching what this fake's
// GetCampaign serves. Returns an empty slice rather than nil when there is none, mirroring
// the real repository's "a brief with no campaigns is an ordinary state" contract.
func (r *campaignEditRepo) ListCampaignsForBrief(context.Context, string, string) ([]*model.Campaign, error) {
	if r.cur == nil {
		return []*model.Campaign{}, nil
	}
	return []*model.Campaign{r.cur}, nil
}

func (r *campaignEditRepo) GetCampaignByPlatform(context.Context, string, string, model.Provider, string) (*model.Campaign, error) {
	return nil, domain.ErrNotFound
}
func (r *campaignEditRepo) GetCampaignByPlatformWithMaxSlotVersion(context.Context, string, string, model.Provider, string) (*model.Campaign, int, []string, error) {
	return nil, 0, nil, domain.ErrNotFound
}
func (r *campaignEditRepo) ClaimCampaignDispatch(context.Context, string, string, model.Provider, string, int, string, *model.Actor, model.CampaignLabels) (bool, *model.Campaign, error) {
	return true, nil, nil
}
func (r *campaignEditRepo) ClaimNewCampaignVersion(context.Context, string, string, model.Provider, string, int, string, *model.Actor, model.CampaignLabels, *domain.SlotSeen) (bool, *model.Campaign, error) {
	return true, nil, nil
}
func (r *campaignEditRepo) DeleteDispatchClaim(context.Context, string, model.Provider, string, int, string) error {
	return nil
}
func (r *campaignEditRepo) ReclaimRetainedPartial(context.Context, *model.Campaign, string, *model.Actor) (*model.Campaign, error) {
	return nil, nil
}
func (r *campaignEditRepo) ReserveDispatchCampaign(context.Context, string, string, model.Provider, string, int, string, string) error {
	return nil
}
func (r *campaignEditRepo) UpsertCampaign(_ context.Context, c *model.Campaign, _ domain.CampaignIndexPayloadFunc) (*model.Campaign, error) {
	return c, nil
}
func (r *campaignEditRepo) AdoptCampaign(_ context.Context, c *model.Campaign, _ int64, _ domain.CampaignIndexPayloadFunc) (*model.Campaign, error) {
	return c, nil
}
func (r *campaignEditRepo) ReplaceCampaign(_ context.Context, c *model.Campaign, _ int64, _ domain.CampaignLockToken, indexPayload domain.CampaignIndexPayloadFunc) (*model.Campaign, error) {
	r.got = c
	if r.replaceErr != nil {
		// Refused inside the transaction: no version bump and no index payload, because the
		// real repo rolls back rather than committing a row it then refuses.
		return nil, r.replaceErr
	}
	// The version bump lives here, not in the claim — mirroring the real repo, which
	// increments inside the same transaction that writes the outbox event.
	r.cur.Version++
	c.Version = r.cur.Version
	return c, r.recordIndex(c, indexPayload)
}

// recordIndex runs the payload builder the way the real repo does — inside the "transaction",
// after the row is written — so a test can assert the update is actually indexed.
func (r *campaignEditRepo) recordIndex(c *model.Campaign, indexPayload domain.CampaignIndexPayloadFunc) error {
	if indexPayload == nil {
		return nil
	}
	payload, err := indexPayload(c)
	if err != nil {
		return err
	}
	r.indexPayloads = append(r.indexPayloads, payload)
	return nil
}
func (r *campaignEditRepo) ConfirmBriefApprovedUnderClaim(context.Context, string, string, int64, domain.CampaignLockToken) error {
	return errors.New("unused")
}

func (r *campaignEditRepo) VerifyClaimedVersion(_ context.Context, _, _, campaignID string, expectedVersion int64, _ domain.CampaignLockToken) (*model.Campaign, error) {
	if r.cur.Version != expectedVersion {
		return nil, domain.ErrPreconditionFailed
	}
	cp := *r.cur
	return &cp, nil
}
func (r *campaignEditRepo) ClaimCampaignVersion(_ context.Context, _, _, campaignID string, expectedVersion int64) (*model.Campaign, domain.CampaignLockToken, error) {
	r.claims++
	if r.claimErr != nil {
		return nil, domain.CampaignLockToken{}, r.claimErr
	}
	if r.cur.Version != expectedVersion {
		return nil, domain.CampaignLockToken{}, domain.ErrPreconditionFailed
	}
	// No bump: the real claim takes an advisory lock and leaves the version alone.
	cp := *r.cur
	return &cp, domain.NewCampaignLockToken(campaignID, &cp), nil
}
func (r *campaignEditRepo) ReleaseCampaignLock(context.Context, domain.CampaignLockToken) error {
	return nil
}
func (r *campaignEditRepo) ReleaseCampaignLockAfterCooldown(domain.CampaignLockToken, time.Duration) {
}

// UpdateCampaign must validate status BEFORE claiming. The claim takes the campaign's
// advisory lock on a dedicated pooled connection and EXCLUDES every other writer for that
// campaign until release, so a request that is going to be rejected anyway must never take
// it. Because the lock is a try, not a wait, taking it needlessly does not merely delay the
// other writers — it turns their requests into 409s. (The claim does not bump the version —
// only ReplaceCampaign does — so this is about not rejecting legitimate writers, not about
// ETag invalidation.)
func TestBriefService_UpdateCampaign_ValidationBeforeClaim(t *testing.T) {
	camps := &campaignEditRepo{cur: &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Version: 5,
		CampaignName: "old", Status: "created",
	}}
	s := &BriefService{briefs: &fakeBriefRepo{briefs: map[string]*model.CampaignBrief{}}, campaigns: camps, jobs: newFakeJobRepo(), orch: NewOrchestrator(camps, newFakeJobRepo(), nil)}
	v := "5"
	// Attempt a status change (run status), which should fail validation before claiming
	_, err := s.UpdateCampaign(context.Background(), &briefs.UpdateCampaignPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &v,
		Campaign: &briefs.CampaignUpdateInput{CampaignName: "old", Status: "active"}, // invalid: run status change
	})
	var badReq *briefs.BadRequestError
	if !errors.As(err, &badReq) {
		t.Fatalf("expected 400 BadRequestError, got %T: %v", err, err)
	}
	// Observe the claim directly. The version cannot stand in for it: the real claim takes
	// an advisory lock and leaves the version untouched, so a version of 5 here is equally
	// consistent with "never claimed" and "claimed, then rejected" — only the counter tells
	// the two apart.
	if camps.claims != 0 {
		t.Errorf("ClaimCampaignVersion was called %d times before validation rejected the request, want 0", camps.claims)
	}
	if camps.cur.Version != 5 {
		t.Errorf("version changed on a rejected request: got %d, want 5", camps.cur.Version)
	}
}

// A stale If-Match must be reported as 412, not misclassified as a 400 run-status
// rejection. If the stored row's status changed (e.g. a concurrent toggle) since the
// client's version, the status-mismatch check must not run against the new row before
// the version is checked — otherwise a stale-ETag conflict surfaces as "use the
// status-toggle endpoint" instead of "refetch and retry".
func TestBriefService_UpdateCampaign_StaleVersionIsPreconditionFailed(t *testing.T) {
	camps := &campaignEditRepo{cur: &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Version: 6,
		CampaignName: "old", Status: "active", // a concurrent toggle moved this to "active" at v6
	}}
	s := &BriefService{briefs: &fakeBriefRepo{briefs: map[string]*model.CampaignBrief{}}, campaigns: camps, jobs: newFakeJobRepo(), orch: NewOrchestrator(camps, newFakeJobRepo(), nil)}
	v := "5" // client last saw v5, where status was "paused"
	_, err := s.UpdateCampaign(context.Background(), &briefs.UpdateCampaignPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &v,
		Campaign: &briefs.CampaignUpdateInput{CampaignName: "old", Status: "paused"}, // round-trips the client's stale view
	})
	var preFailed *briefs.PreconditionFailedError
	if !errors.As(err, &preFailed) {
		t.Fatalf("expected 412 PreconditionFailedError for a stale If-Match, got %T: %v", err, err)
	}
	if camps.got != nil {
		t.Error("ReplaceCampaign must NOT be called when the If-Match version is stale")
	}
}
func (r *campaignEditRepo) DeleteCampaign(_ context.Context, _ string, _ string, _ string, _ int64, _ *model.Actor, indexPayload domain.CampaignIndexPayloadFunc) error {
	if indexPayload != nil {
		// Record that the deletion was indexed, matching the real repo's behavior.
		payload, _ := indexPayload(&model.Campaign{})
		r.indexPayloads = append(r.indexPayloads, payload)
	}
	return nil
}

func (r *campaignEditRepo) AbandonCampaign(context.Context, string, string, string, int64, *model.Actor, domain.CampaignIndexPayloadFunc) error {
	return nil
}

// UpdateCampaign must NOT wipe the stored config when the caller omits config, and it must
// leave the run status untouched (the caller round-trips the CURRENT status on a name edit;
// run-state changes go through the toggle, not this DB-only path).
func TestBriefService_UpdateCampaign_PreservesConfigWhenOmitted(t *testing.T) {
	camps := &campaignEditRepo{cur: &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Version: 2,
		CampaignName: "old", Status: "active",
		ConfigSnapshot: []byte(`{"budget":100}`),
	}}
	s := &BriefService{briefs: &fakeBriefRepo{briefs: map[string]*model.CampaignBrief{}}, campaigns: camps, jobs: newFakeJobRepo(), orch: NewOrchestrator(camps, newFakeJobRepo(), nil)}
	v := "2"
	_, err := s.UpdateCampaign(context.Background(), &briefs.UpdateCampaignPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &v,
		Campaign: &briefs.CampaignUpdateInput{CampaignName: "new", Status: "active"}, // status unchanged; Config omitted
	})
	if err != nil {
		t.Fatalf("UpdateCampaign: %v", err)
	}
	if string(camps.got.ConfigSnapshot) != `{"budget":100}` {
		t.Errorf("config was overwritten: %s, want the stored {\"budget\":100}", camps.got.ConfigSnapshot)
	}
	if camps.got.CampaignName != "new" {
		t.Errorf("name not applied: %q", camps.got.CampaignName)
	}
	if camps.got.Status != "active" {
		t.Errorf("status must be preserved verbatim by the DB-only update, got %q want %q", camps.got.Status, "active")
	}
}

// UpdateCampaign must REFUSE a run-status change (active<->paused): persisting a run state
// without contacting the ad platform would recreate the DB/platform divergence the toggle
// endpoint exists to prevent. The refusal is a 400 that routes the caller to the toggle.
func TestBriefService_UpdateCampaign_RejectsRunStatusChange(t *testing.T) {
	camps := &campaignEditRepo{cur: &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Version: 2,
		CampaignName: "old", Status: "active",
	}}
	s := &BriefService{briefs: &fakeBriefRepo{briefs: map[string]*model.CampaignBrief{}}, campaigns: camps, jobs: newFakeJobRepo(), orch: NewOrchestrator(camps, newFakeJobRepo(), nil)}
	v := "2"
	_, err := s.UpdateCampaign(context.Background(), &briefs.UpdateCampaignPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &v,
		Campaign: &briefs.CampaignUpdateInput{CampaignName: "old", Status: "paused"}, // active -> paused via DB path
	})
	var badReq *briefs.BadRequestError
	if !errors.As(err, &badReq) {
		t.Fatalf("a run-status change via update-campaign must be a 400 BadRequestError, got %T: %v", err, err)
	}
	if camps.got != nil {
		t.Error("ReplaceCampaign must NOT be called when the run-status change is rejected")
	}
}

// getJobTestService builds a BriefService whose job repo returns the given job
// verbatim from GetJob, for exercising the poll-response decoding path.
func getJobTestService(job *model.CampaignJob) *BriefService {
	repo := newFakeBriefRepo()
	camps := &fakeCampaignRepo{}
	jobs := newFakeJobRepo()
	jobs.jobs[job.ID] = job
	orch := NewOrchestrator(camps, jobs, nil)
	return NewBriefService(repo, camps, jobs, orch)
}

// GetJob must NOT silently discard a persisted result that won't decode: a
// malformed result on a terminal succeeded/partial job would otherwise return a
// 200 poll response with NO per-platform results, masking corruption as success.
// It must surface a 500 InternalServerError instead.
func TestBriefService_GetJob_MalformedResultIsInternalError(t *testing.T) {
	s := getJobTestService(&model.CampaignJob{
		ID: "j1", BriefID: "b1", Status: model.JobSucceeded,
		Result: []byte(`{"not":"an array"}`), // valid JSON, wrong shape → unmarshal error
	})
	_, err := s.GetJob(context.Background(), &briefs.GetJobPayload{ProjectID: "cncf", JobID: "j1"})
	if _, ok := err.(*briefs.InternalServerError); !ok {
		t.Fatalf("expected *briefs.InternalServerError for a malformed job result, got %T (%v)", err, err)
	}
}

// A terminal succeeded/partial job is an aggregate over per-platform outcomes, so
// an empty/absent result on that status means the row is corrupt. GetJob must
// surface a 500 rather than a 200 with no results (which would misrepresent
// corruption as a successful dispatch).
func TestBriefService_GetJob_TerminalWithoutResultsIsInternalError(t *testing.T) {
	for _, st := range []model.JobStatus{model.JobSucceeded, model.JobPartial} {
		s := getJobTestService(&model.CampaignJob{ID: "j1", BriefID: "b1", Status: st, Result: nil})
		_, err := s.GetJob(context.Background(), &briefs.GetJobPayload{ProjectID: "cncf", JobID: "j1"})
		if _, ok := err.(*briefs.InternalServerError); !ok {
			t.Fatalf("status %s: expected *briefs.InternalServerError for a terminal job with no results, got %T (%v)", st, err, err)
		}
	}
}

// A succeeded/partial job whose stored Result is the raw JSON null or [] decodes
// to an EMPTY slice with len(j.Result) > 0, so it slips past the outer length
// guard. GetJob must still treat this as corruption on a terminal-aggregate status
// and surface a 500, not a 200 with zero per-platform results.
func TestBriefService_GetJob_EmptyDecodedResultIsInternalError(t *testing.T) {
	for _, raw := range []string{`null`, `[]`} {
		for _, st := range []model.JobStatus{model.JobSucceeded, model.JobPartial} {
			s := getJobTestService(&model.CampaignJob{
				ID: "j1", BriefID: "b1", Status: st, Result: []byte(raw),
			})
			_, err := s.GetJob(context.Background(), &briefs.GetJobPayload{ProjectID: "cncf", JobID: "j1"})
			if _, ok := err.(*briefs.InternalServerError); !ok {
				t.Fatalf("raw %q status %s: expected *briefs.InternalServerError for an empty decoded result on a terminal job, got %T (%v)", raw, st, err, err)
			}
		}
	}
}

// The orchestrator persists a skipped platform with BOTH skipped=true AND a raw
// internal error string ("skipped: another concurrent dispatch owns..."). GetJob
// must check the skipped case before the error case so it surfaces the explicit
// "not a failure" message rather than leaking the internal string.
func TestBriefService_GetJob_SkippedWithInternalErrorSurfacesNonFailure(t *testing.T) {
	s := getJobTestService(&model.CampaignJob{
		ID: "j1", BriefID: "b1", Status: model.JobSucceeded,
		Result: []byte(`[{"platform":"google-ads","ok":true,"campaign_id":"pc-1"},{"platform":"linkedin-ads","ok":false,"skipped":true,"error":"skipped: another concurrent dispatch owns this platform"}]`),
	})
	resp, err := s.GetJob(context.Background(), &briefs.GetJobPayload{ProjectID: "cncf", JobID: "j1"})
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	var li *briefs.PlatformResult
	for _, r := range resp.Result {
		if r.Platform == "linkedin-ads" {
			li = r
		}
	}
	if li == nil {
		t.Fatal("linkedin-ads result missing")
	}
	if li.Error == nil || !strings.Contains(*li.Error, "not a failure") {
		t.Errorf("skipped platform must surface the friendly non-failure message, got %v", li.Error)
	}
	if li.Error != nil && strings.Contains(*li.Error, "another concurrent dispatch owns") {
		t.Errorf("skipped platform leaked the internal error string: %v", *li.Error)
	}
}

// A valid persisted result decodes into typed per-platform results, and a failed
// job carrying only an error (no results — a legitimate finalize-marshal-failure
// outcome) is NOT treated as corruption: it returns 200 with the error surfaced.
func TestBriefService_GetJob_ValidResultsAndFailedErrorOnly(t *testing.T) {
	// Valid result on a succeeded job round-trips into typed results.
	s := getJobTestService(&model.CampaignJob{
		ID: "j1", BriefID: "b1", Status: model.JobSucceeded,
		Result: []byte(`[{"platform":"google-ads","ok":true,"campaign_id":"pc-1"}]`),
	})
	resp, err := s.GetJob(context.Background(), &briefs.GetJobPayload{ProjectID: "cncf", JobID: "j1"})
	if err != nil {
		t.Fatalf("GetJob (valid result): %v", err)
	}
	if len(resp.Result) != 1 || resp.Result[0].Platform != "google-ads" || !resp.Result[0].OK {
		t.Errorf("decoded result = %+v, want one ok google-ads result", resp.Result)
	}

	// A failed job with only an error message (no results) is a legitimate outcome
	// (e.g. the finalize marshal failed), not corruption → 200 with the error.
	s2 := getJobTestService(&model.CampaignJob{
		ID: "j2", BriefID: "b1", Status: model.JobFailed, Result: nil, Error: "failed to serialize job result",
	})
	resp2, err := s2.GetJob(context.Background(), &briefs.GetJobPayload{ProjectID: "cncf", JobID: "j2"})
	if err != nil {
		t.Fatalf("GetJob (failed, error-only): %v", err)
	}
	if resp2.Error == nil || *resp2.Error != "failed to serialize job result" {
		t.Errorf("failed job error = %v, want the surfaced error message", resp2.Error)
	}
}

// TestBriefService_GetJob_HubspotURL guards the last hop of the hubspotUrl seam: a stored
// per-platform result's hubspot_url decodes into PlatformResult.HubspotURL as a non-nil
// pointer, and an absent/empty one leaves it nil rather than a pointer to "". The Result blob
// is built by marshalling the real platformResult (orchestrator.go), not a raw string literal,
// so a rename of its hubspot_url tag breaks this test rather than leaving it green — the same
// tag GetJob's anonymous decode struct has to keep matching by hand.
func TestBriefService_GetJob_HubspotURL(t *testing.T) {
	resultJSON, err := json.Marshal([]platformResult{
		{Platform: "hubspot", OK: true, CampaignID: "999", HubspotURL: "https://app.hubspot.com/email/8112310/edit/999/settings"},
		{Platform: "google-ads", OK: true, CampaignID: "pc-1"},
	})
	if err != nil {
		t.Fatalf("marshal platformResult fixture: %v", err)
	}
	s := getJobTestService(&model.CampaignJob{
		ID: "j1", BriefID: "b1", Status: model.JobSucceeded,
		Result: resultJSON,
	})
	resp, err := s.GetJob(context.Background(), &briefs.GetJobPayload{ProjectID: "cncf", JobID: "j1"})
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}

	var hs, ga *briefs.PlatformResult
	for _, r := range resp.Result {
		switch r.Platform {
		case "hubspot":
			hs = r
		case "google-ads":
			ga = r
		}
	}
	if hs == nil {
		t.Fatal("hubspot result missing")
	}
	if hs.HubspotURL == nil || *hs.HubspotURL != "https://app.hubspot.com/email/8112310/edit/999/settings" {
		t.Errorf("hubspot result HubspotURL = %v, want a pointer to the stored hubspot_url", hs.HubspotURL)
	}

	if ga == nil {
		t.Fatal("google-ads result missing")
	}
	if ga.HubspotURL != nil {
		t.Errorf("google-ads result HubspotURL = %q, want nil (no hubspot_url was stored for this platform)", *ga.HubspotURL)
	}
}

// TestBriefService_GetJob_ABTestVariantID guards the ab_test_variant_id seam the same way: a
// stored hubspot result's variant id decodes into PlatformResult.AbTestVariantID as a non-nil
// pointer, and a result that stored none leaves it nil.
func TestBriefService_GetJob_ABTestVariantID(t *testing.T) {
	resultJSON, err := json.Marshal([]platformResult{
		{Platform: "hubspot", OK: true, CampaignID: "999", ABTestVariantID: "1000"},
		{Platform: "google-ads", OK: true, CampaignID: "pc-1"},
	})
	if err != nil {
		t.Fatalf("marshal platformResult fixture: %v", err)
	}
	s := getJobTestService(&model.CampaignJob{
		ID: "j1", BriefID: "b1", Status: model.JobSucceeded,
		Result: resultJSON,
	})
	resp, err := s.GetJob(context.Background(), &briefs.GetJobPayload{ProjectID: "cncf", JobID: "j1"})
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}

	var hs, ga *briefs.PlatformResult
	for _, r := range resp.Result {
		switch r.Platform {
		case "hubspot":
			hs = r
		case "google-ads":
			ga = r
		}
	}
	if hs == nil {
		t.Fatal("hubspot result missing")
	}
	if hs.AbTestVariantID == nil || *hs.AbTestVariantID != "1000" {
		t.Errorf("hubspot result AbTestVariantID = %v, want a pointer to the stored ab_test_variant_id", hs.AbTestVariantID)
	}
	if ga == nil {
		t.Fatal("google-ads result missing")
	}
	if ga.AbTestVariantID != nil {
		t.Errorf("google-ads result AbTestVariantID = %q, want nil (none was stored for this platform)", *ga.AbTestVariantID)
	}
}

// TestABTestVariantIDFromResult pins the probe of the dispatch's Result blob: only a present
// abTestVariant object with an id yields one, and a blob that is empty, malformed or without
// the key yields "", so a draft staged without a test never reports a variant.
func TestABTestVariantIDFromResult(t *testing.T) {
	cases := []struct{ blob, want string }{
		{``, ``},
		{`{"id":"999","hubspotUrl":"https://app.hubspot.com/email/8112310/edit/999/settings"}`, ``},
		{`{"id":"999","abTestVariant":{"id":"1000","name":"Issue (Variation B)"}}`, `1000`},
		{`{"id":"999","abTestVariant":null}`, ``},
		{`not json`, ``},
	}
	for _, tc := range cases {
		if got := abTestVariantIDFromResult(json.RawMessage(tc.blob)); got != tc.want {
			t.Errorf("abTestVariantIDFromResult(%s) = %q, want %q", tc.blob, got, tc.want)
		}
	}
}

// TestBriefService_GetJob_Warnings guards the last hop of the warnings seam: a stored
// per-platform result's warnings decode into PlatformResult.Warnings, and a platform that stored
// none leaves it nil. Built from the real platformResult so a rename of its warnings tag breaks
// this test instead of leaving it green.
func TestBriefService_GetJob_Warnings(t *testing.T) {
	const warning = "The hero image could not be added to the email: the image could not be downloaded from the event page."
	resultJSON, err := json.Marshal([]platformResult{
		{Platform: "hubspot", OK: true, CampaignID: "999", Warnings: []string{warning}},
		{Platform: "google-ads", OK: true, CampaignID: "pc-1"},
	})
	if err != nil {
		t.Fatalf("marshal platformResult fixture: %v", err)
	}
	s := getJobTestService(&model.CampaignJob{
		ID: "j1", BriefID: "b1", Status: model.JobSucceeded,
		Result: resultJSON,
	})
	resp, err := s.GetJob(context.Background(), &briefs.GetJobPayload{ProjectID: "cncf", JobID: "j1"})
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	for _, r := range resp.Result {
		switch r.Platform {
		case "hubspot":
			if len(r.Warnings) != 1 || r.Warnings[0] != warning {
				t.Errorf("hubspot Warnings = %v, want [%q]", r.Warnings, warning)
			}
		case "google-ads":
			if r.Warnings != nil {
				t.Errorf("google-ads Warnings = %v, want nil", r.Warnings)
			}
		}
	}
}

// TestBriefService_GetJob_SkippedSurfacesNonFailure verifies a skipped platform
// (ok=false, skipped=true) on a succeeded job is surfaced with an explicit
// non-failure message rather than an unexplained ok=false that reads as a failure.
func TestBriefService_GetJob_SkippedSurfacesNonFailure(t *testing.T) {
	s := getJobTestService(&model.CampaignJob{
		ID: "j1", BriefID: "b1", Status: model.JobSucceeded,
		Result: []byte(`[{"platform":"google-ads","ok":true,"campaign_id":"pc-1"},{"platform":"linkedin-ads","ok":false,"skipped":true}]`),
	})
	resp, err := s.GetJob(context.Background(), &briefs.GetJobPayload{ProjectID: "cncf", JobID: "j1"})
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	var li *briefs.PlatformResult
	for _, r := range resp.Result {
		if r.Platform == "linkedin-ads" {
			li = r
		}
	}
	if li == nil {
		t.Fatal("linkedin-ads result missing")
	}
	if li.OK {
		t.Errorf("skipped platform OK = true, want false")
	}
	if li.Error == nil || !strings.Contains(*li.Error, "skipped") || !strings.Contains(*li.Error, "not a failure") {
		t.Errorf("skipped platform must surface a non-failure 'skipped' message, got %v", li.Error)
	}
}

// --- status toggle -----------------------------------------------------------

// toggleCampaignRepo is a minimal CampaignRepository for the toggle handler: it serves one
// campaign from GetCampaign and records the ReplaceCampaign it receives.
type toggleCampaignRepo struct {
	fakeCampaignRepo
	// claimMu is this fake's analog of the real repo's per-campaign Postgres advisory
	// lock (see CampaignRepo.ClaimCampaignVersion): held from a successful claim until
	// ReleaseCampaignLock, and taken with TryLock, so a concurrent second claim is REFUSED
	// immediately rather than parking — exactly as pg_try_advisory_lock behaves, and the
	// interleaving a sequential (non-goroutine) test cannot otherwise exercise.
	claimMu sync.Mutex
	// dataMu guards got/replaced against concurrent goroutines racing GetCampaign
	// (called outside claimMu, before any claim is held) against the claim holder's
	// ReplaceCampaign.
	dataMu         sync.Mutex
	got            *model.Campaign
	replaced       *model.Campaign
	getErr         error
	claimStatusErr error
	// indexPayloads records the co-committed index messages for the toggle path.
	indexPayloads [][]byte
	// reads, when set, makes GetCampaign a rendezvous point so a concurrency test can
	// GUARANTEE that every racing caller read the same pre-claim version, instead of
	// hoping a sleep was long enough. Nil for the sequential tests.
	reads *readBarrier
}

// readBarrier is an n-party rendezvous. The first n callers of wait all block until the
// n-th arrives; every later call returns immediately. Used to pin down the interleaving a
// concurrency test depends on: without it, one goroutine can finish its whole
// claim→platform→persist→release cycle before the other has even read, so the second
// caller fails on a version it never observed and the test passes while proving nothing
// about serialization.
type readBarrier struct {
	mu      sync.Mutex
	n       int
	arrived int
	release chan struct{}
}

func newReadBarrier(n int) *readBarrier {
	return &readBarrier{n: n, release: make(chan struct{})}
}

func (b *readBarrier) wait() {
	b.mu.Lock()
	if b.arrived >= b.n {
		b.mu.Unlock()
		return
	}
	b.arrived++
	tripped := b.arrived == b.n
	b.mu.Unlock()
	if tripped {
		close(b.release)
		return
	}
	<-b.release
}

func (r *toggleCampaignRepo) GetCampaign(context.Context, string, string, string) (*model.Campaign, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	r.dataMu.Lock()
	cp := *r.got
	r.dataMu.Unlock()
	// Rendezvous AFTER the snapshot is taken and dataMu is dropped: holding dataMu here
	// would deadlock against the claim holder's ReplaceCampaign. No write can land in
	// between, because every party is still parked on this barrier and no one has claimed.
	if r.reads != nil {
		r.reads.wait()
	}
	return &cp, nil
}
func (r *toggleCampaignRepo) ReplaceCampaign(_ context.Context, c *model.Campaign, expectedVersion int64, _ domain.CampaignLockToken, indexPayload domain.CampaignIndexPayloadFunc) (*model.Campaign, error) {
	// Mirror the real implementation: gate on expectedVersion and bump the version.
	r.dataMu.Lock()
	if r.got.Version != expectedVersion {
		r.dataMu.Unlock()
		return nil, domain.ErrPreconditionFailed
	}
	r.got.Version++
	c.Version = r.got.Version
	r.dataMu.Unlock()
	r.replaced = c
	if indexPayload == nil {
		return c, nil
	}
	payload, err := indexPayload(c)
	if err != nil {
		return nil, err
	}
	r.indexPayloads = append(r.indexPayloads, payload)
	return c, nil
}

// ClaimCampaignVersion mirrors the real implementation: it gates on expectedVersion
// and acquires a lock, but does NOT bump the version (that happens in ReplaceCampaign).
//
// TryLock, not Lock — the real claim is pg_try_advisory_lock. An earlier version of this
// fake BLOCKED, which is the opposite of production, and it made the tests using it assert
// the wrong contract: a loser that parks and resumes eventually re-reads the bumped version
// and gets a 412, whereas the real service refuses it immediately with
// ErrCampaignWriteInProgress → 409, having never touched the row. Tests written against the
// blocking fake would keep passing if the production try-lock were changed to a wait, which
// is precisely the regression that matters here (a waiter pins a pool connection for the
// length of the holder's platform call).
func (r *toggleCampaignRepo) ClaimCampaignVersion(_ context.Context, _, _, campaignID string, expectedVersion int64) (*model.Campaign, domain.CampaignLockToken, error) {
	if !r.claimMu.TryLock() {
		return nil, domain.CampaignLockToken{}, domain.ErrCampaignWriteInProgress
	}
	if r.claimStatusErr != nil {
		r.claimMu.Unlock()
		return nil, domain.CampaignLockToken{}, r.claimStatusErr
	}
	r.dataMu.Lock()
	ver := r.got.Version
	cp := *r.got
	r.dataMu.Unlock()
	if ver != expectedVersion {
		r.claimMu.Unlock()
		return nil, domain.CampaignLockToken{}, domain.ErrPreconditionFailed
	}
	return &cp, domain.NewCampaignLockToken(campaignID, &cp), nil
}

// ReleaseCampaignLock releases the advisory-lock analog acquired by ClaimCampaignVersion.
func (r *toggleCampaignRepo) ReleaseCampaignLock(context.Context, domain.CampaignLockToken) error {
	r.claimMu.Unlock()
	return nil
}

// ConfirmBriefApprovedUnderClaim is overridden by adSetRepo, whose tests reach it.
func (r *toggleCampaignRepo) ConfirmBriefApprovedUnderClaim(context.Context, string, string, int64, domain.CampaignLockToken) error {
	return errors.New("unused")
}

// VerifyClaimedVersion mirrors the real implementation: it checks that the version
// still matches without modifying it, using the same dataMu protection as ClaimCampaignVersion.
func (r *toggleCampaignRepo) VerifyClaimedVersion(_ context.Context, _, _, _ string, expectedVersion int64, _ domain.CampaignLockToken) (*model.Campaign, error) {
	r.dataMu.Lock()
	defer r.dataMu.Unlock()
	if r.got.Version != expectedVersion {
		return nil, domain.ErrPreconditionFailed
	}
	cp := *r.got
	return &cp, nil
}

// ReleaseCampaignLockAfterCooldown overrides the embedded fakeCampaignRepo's
// no-op: the real ToggleCampaignStatus UNCONFIRMED path calls this instead of
// ReleaseCampaignLock, so without an override claimMu is never unlocked here
// and any later claim on the same fake deadlocks. The fake ignores the
// cooldown duration and releases immediately — there's no real connection to
// hold open, and the test only cares that the lock is eventually released.
func (r *toggleCampaignRepo) ReleaseCampaignLockAfterCooldown(_ domain.CampaignLockToken, _ time.Duration) {
	r.claimMu.Unlock()
}

// stubToggler implements PlatformDispatcher + StatusToggler, recording the toggle call.
type stubToggler struct {
	err     error
	gotID   string
	gotStat string
}

func (d *stubToggler) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}
func (d *stubToggler) ToggleStatus(_ context.Context, _ string, _ model.Provider, campaign *model.Campaign, status string) error {
	if campaign != nil {
		d.gotID = campaign.PlatformCampaignID
	}
	d.gotStat = status
	return d.err
}

func newToggleService(camp *model.Campaign, tog *stubToggler) (*BriefService, *toggleCampaignRepo) {
	repo := newFakeBriefRepo()
	camps := &toggleCampaignRepo{got: camp}
	jobs := newFakeJobRepo()
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderRedditAds: tog})
	s := NewBriefService(repo, camps, jobs, orch)
	// A real (non-Noop) publisher: a Noop service deliberately enqueues nothing, which is the
	// disabled-deployment path rather than the behaviour these tests exercise.
	s.SetIndexer(&failingIndexer{})
	orch.SetIndexer(&failingIndexer{})
	return s, camps
}

func TestBriefService_ToggleCampaignStatus_PlatformThenPersist(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "t3_c", Status: "created", Version: 3,
	}
	tog := &stubToggler{}
	s, camps := newToggleService(camp, tog)
	im := "3"
	res, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunPaused,
	})
	if err != nil {
		t.Fatalf("ToggleCampaignStatus: %v", err)
	}
	// The platform was called with the stored upstream id + requested status.
	if tog.gotID != "t3_c" || tog.gotStat != model.CampaignRunPaused {
		t.Errorf("platform toggle got (%q,%q), want (t3_c,paused)", tog.gotID, tog.gotStat)
	}
	// The row was persisted with the new status AFTER the platform confirmed.
	if camps.replaced == nil || camps.replaced.Status != model.CampaignRunPaused {
		t.Errorf("persisted status = %+v, want paused", camps.replaced)
	}
	if res.Status != model.CampaignRunPaused {
		t.Errorf("result status = %q, want paused", res.Status)
	}
}

func TestBriefService_ToggleCampaignStatus_PlatformFailLeavesRowUntouched(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "t3_c", Status: "created", Version: 1,
	}
	tog := &stubToggler{err: errors.New("reddit 500")}
	s, camps := newToggleService(camp, tog)
	im := "1"
	if _, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunPaused,
	}); err == nil {
		t.Fatal("expected an error when the platform rejects the toggle")
	}
	// Critically: the DB row must NOT be updated when the platform call failed.
	if camps.replaced != nil {
		t.Errorf("row was persisted despite a platform failure: %+v", camps.replaced)
	}
}

func TestBriefService_ToggleCampaignStatus_StaleIfMatchSkipsPlatform(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "t3_c", Status: "created", Version: 5,
	}
	tog := &stubToggler{}
	s, _ := newToggleService(camp, tog)
	im := "2" // stale (row is version 5)
	if _, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunActive,
	}); err == nil {
		t.Fatal("expected a precondition error on a stale If-Match")
	}
	if tog.gotID != "" {
		t.Error("a stale If-Match must fail BEFORE the platform is called")
	}
}

// concurrentStubToggler implements PlatformDispatcher + StatusToggler for the genuine
// concurrency test below. Unlike stubToggler, its ToggleStatus is safe to call from
// multiple goroutines and tracks how many calls were ever IN FLIGHT AT ONCE — the thing
// a broken claim would let happen — rather than just the final state one caller left
// behind, which a sequential test cannot observe by construction.
type concurrentStubToggler struct {
	mu          sync.Mutex
	calls       int
	inFlight    int32
	maxInFlight int32
}

func (d *concurrentStubToggler) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *concurrentStubToggler) ToggleStatus(context.Context, string, model.Provider, *model.Campaign, string) error {
	n := atomic.AddInt32(&d.inFlight, 1)
	for {
		max := atomic.LoadInt32(&d.maxInFlight)
		if n <= max || atomic.CompareAndSwapInt32(&d.maxInFlight, max, n) {
			break
		}
	}
	// Widen the window a broken (unserialized) claim would let a second call overlap in.
	// This only sharpens the maxInFlight probe; the test's guarantees do not rest on it.
	// What both callers observing the same pre-claim version rests on is the read barrier
	// in toggleCampaignRepo.GetCampaign, which is a rendezvous, not a duration.
	time.Sleep(20 * time.Millisecond)
	atomic.AddInt32(&d.inFlight, -1)
	d.mu.Lock()
	d.calls++
	d.mu.Unlock()
	return nil
}

// TestBriefService_ToggleCampaignStatus_ConcurrentTogglesSerialize pins the actual race
// LFXV2-2901 closes: two GENUINELY CONCURRENT toggles (real goroutines, released at the
// same instant) reading the same version must not both reach the platform. toggleCampaignRepo
// models the real repo's per-campaign advisory TRY-lock, so this exercises the actual
// interleaving the production code depends on rather than asserting the same outcome via
// two calls made one after the other, which the fake's earliest version already appeared to
// satisfy without ever serializing anything.
//
// The loser gets 409, not 412, and the difference is the whole contract. A 412 would mean it
// read a version that had already moved; a 409 means it was refused before looking, while the
// version it holds is still current. Retrying is the right response to exactly one of those.
func TestBriefService_ToggleCampaignStatus_ConcurrentTogglesSerialize(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "t3_c", Status: "created", Version: 3,
	}
	tog := &concurrentStubToggler{}
	repo := newFakeBriefRepo()
	// Both goroutines must read version 3 BEFORE either claims — otherwise the loser is
	// rejected on a version it never saw and nothing about serialization is proven.
	camps := &toggleCampaignRepo{got: camp, reads: newReadBarrier(2)}
	jobs := newFakeJobRepo()
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderRedditAds: tog})
	s := NewBriefService(repo, camps, jobs, orch)
	s.SetIndexer(&failingIndexer{})
	orch.SetIndexer(&failingIndexer{})

	im := "3"
	statuses := [2]string{model.CampaignRunPaused, model.CampaignRunActive}
	errs := [2]error{}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start // both goroutines release at the same instant
			_, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
				ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: statuses[i],
			})
			errs[i] = err
		}(i)
	}
	close(start)
	wg.Wait()

	if tog.maxInFlight > 1 {
		t.Fatalf("platform saw %d toggle calls in flight at once; the version claim did not serialize them", tog.maxInFlight)
	}
	if tog.calls != 1 {
		t.Fatalf("platform was called %d times, want exactly 1 — the losing concurrent toggle must be rejected at claim time, not reach the platform", tog.calls)
	}

	successes, failures := 0, 0
	for _, err := range errs {
		if err == nil {
			successes++
			continue
		}
		failures++
		var conflict *briefs.ConflictError
		if !errors.As(err, &conflict) {
			t.Errorf("expected the losing concurrent toggle to fail with a retryable 409 (the claim is a "+
				"try-lock: it is refused outright, it does not park and then observe a bumped version), got %T: %v", err, err)
		}
	}
	if successes != 1 || failures != 1 {
		t.Fatalf("got %d successes and %d failures, want exactly 1 of each", successes, failures)
	}
	// The claim leaves the version alone — it takes a lock, it does not bump. The winner
	// therefore reaches ReplaceCampaign at the claimed version 3, and ReplaceCampaign's own
	// `version=version+1` produces 4. That 4 is what must be persisted: it comes from the
	// write that co-commits the outbox event, NOT from the stale IfMatch either caller sent.
	if camps.replaced == nil || camps.replaced.Version != 4 {
		t.Fatalf("persisted version = %+v, want 4 (claimed 3, bumped by ReplaceCampaign — not the stale IfMatch)", camps.replaced)
	}
}

func TestBriefService_ToggleCampaignStatus_NotProvisionedIs409(t *testing.T) {
	// A campaign with no upstream platform id (still creating / ambiguous create) must be a
	// 409 client error, NOT a 503 "platform rejected" — the platform is never called.
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "", Status: "pending", Version: 1,
	}
	tog := &stubToggler{}
	s, camps := newToggleService(camp, tog)
	im := "1"
	_, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunPaused,
	})
	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected a ConflictError (409) for an unprovisioned campaign, got %T: %v", err, err)
	}
	if tog.gotID != "" {
		t.Error("the platform must NOT be called for an unprovisioned campaign")
	}
	if camps.replaced != nil {
		t.Error("the row must not be modified for an unprovisioned campaign")
	}
}

// A toggle refused because the campaign belongs to a different ad account than the project's
// current connection is a STATE error the dispatcher raises BEFORE contacting the platform —
// a retry now is refused identically. It must map to 409, not the 503 the default branch
// would give it, and the client message must not leak either customer id.
func TestBriefService_ToggleCampaignStatus_AccountMismatchIs409(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	// Google Ads raises this today, but the mapping is platform-neutral and the shared
	// toggle harness wires its stub under Reddit — so the campaign is Reddit and only the
	// sentinel identifies the condition, which is the contract being pinned.
	tog := &stubToggler{err: fmt.Errorf(
		"toggle campaign status: campaign ga-1 was created under ad account 5555555555 but the project's current connection resolves to ad account 1234567890: %w",
		ErrCampaignAccountMismatch)}
	s, camps := newToggleService(camp, tog)
	im := "1"
	_, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunPaused,
	})
	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected a ConflictError (409) for a foreign-account campaign, got %T: %v", err, err)
	}
	if strings.Contains(conflict.Message, "5555555555") || strings.Contains(conflict.Message, "1234567890") {
		t.Errorf("client message must not carry ad account ids, got %q", conflict.Message)
	}
	if camps.replaced != nil {
		t.Error("the row must not be modified when the toggle was refused before the platform was contacted")
	}
}

// unconfirmedErr implements the Unconfirmed() behavioral interface the toggle handler
// checks (mirrors the dispatch layer's unconfirmedToggleError).
type unconfirmedErr struct{}

func (unconfirmedErr) Error() string     { return "unconfirmed" }
func (unconfirmedErr) Unconfirmed() bool { return true }

func TestBriefService_ToggleCampaignStatus_UnconfirmedIsSurfaced(t *testing.T) {
	// An UNCONFIRMED platform outcome (the PATCH may have applied) must be reported as
	// unconfirmed (verify-before-retry), NOT as a flat "not modified", and must NOT write
	// the DB row (it might already be right, or not).
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "t3_c", Status: "created", Version: 1,
	}
	tog := &stubToggler{err: unconfirmedErr{}}
	s, camps := newToggleService(camp, tog)
	im := "1"
	_, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunPaused,
	})
	su, ok := err.(*briefs.ConnServiceUnavailableError)
	if !ok {
		t.Fatalf("expected a 503 ConnServiceUnavailableError, got %T: %v", err, err)
	}
	if !strings.Contains(su.Message, "unconfirmed") {
		t.Errorf("message = %q, want it to say the change is unconfirmed", su.Message)
	}
	if camps.replaced != nil {
		t.Error("the row must NOT be written on an unconfirmed outcome")
	}
}

func TestBriefService_ToggleCampaignStatus_DegradedNotActivatable(t *testing.T) {
	// A created_degraded campaign WITH a real upstream id must NOT be ACTIVATED: doing so
	// would put an incomplete campaign in front of an audience and overwrite the
	// reconciliation marker. It is a 409, the platform is never called, and the row is
	// untouched. (Pausing one IS allowed — see the test below.)
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "t3_c", Status: model.CampaignStatusCreatedDegraded, Version: 1,
	}
	tog := &stubToggler{}
	s, camps := newToggleService(camp, tog)
	im := "1"
	_, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunActive,
	})
	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected a 409 ConflictError for activating a degraded campaign, got %T: %v", err, err)
	}
	// The message has to point at the one thing the caller CAN still do, or an operator
	// watching a degraded campaign spend reads the 409 as "nothing to be done here".
	if !strings.Contains(conflict.Message, "PAUSED") {
		t.Errorf("409 message = %q; it must tell the caller the campaign can still be paused", conflict.Message)
	}
	if tog.gotID != "" {
		t.Error("the platform must NOT be called to activate a degraded campaign")
	}
	if camps.replaced != nil {
		t.Error("the row (and its degraded reconciliation marker) must NOT be overwritten")
	}
}

// TestBriefService_ToggleCampaignStatus_DegradedCanStillBePaused pins the one direction the
// reconciliation guard must not block.
//
// 'created_degraded' means the campaign definitely EXISTS upstream while this service does not
// know its full wiring. Adoption (LFXV2-3042) reaches that status by binding a campaign the
// lookup found, and that lookup treats ENABLED and PAUSED alike as live — so an adopted
// campaign can already be serving and spending. Refusing every toggle made the campaign most
// likely to need stopping the one campaign this service could not stop, even though the
// dispatchers explicitly support pausing a campaign with no child ids.
//
// The marker is the other half: pausing reconciles nothing, so writing 'paused' over
// 'created_degraded' would erase the only record that the wiring is unverified. The row is
// therefore left alone and the campaign comes back at its unchanged status and version.
func TestBriefService_ToggleCampaignStatus_DegradedCanStillBePaused(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "t3_c", Status: model.CampaignStatusCreatedDegraded, Version: 4,
	}
	tog := &stubToggler{}
	s, camps := newToggleService(camp, tog)
	im := "4"
	res, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunPaused,
	})
	if err != nil {
		t.Fatalf("pausing a degraded campaign must be allowed, got %T: %v", err, err)
	}
	if tog.gotID != "t3_c" || tog.gotStat != model.CampaignRunPaused {
		t.Errorf("platform toggle got (%q,%q), want (t3_c,paused) — the pause must actually reach the platform", tog.gotID, tog.gotStat)
	}
	if camps.replaced != nil {
		t.Errorf("the row was rewritten to %+v; 'created_degraded' is the only record that this campaign's wiring is unverified, and a pause reconciles nothing", camps.replaced)
	}
	if res.Status != model.CampaignStatusCreatedDegraded {
		t.Errorf("result status = %q, want %q — the response must report what the row actually says", res.Status, model.CampaignStatusCreatedDegraded)
	}
}

// TestBriefService_ToggleCampaignStatus_PendingCannotBePausedEither is the boundary of the
// exception above. 'pending' and the partial-orphan statuses do not mean "exists upstream" —
// the create may never have completed — so there is nothing for a pause to act on, and a
// pause that reached the platform would be a mutation against an id whose meaning is unknown.
func TestBriefService_ToggleCampaignStatus_PendingCannotBePausedEither(t *testing.T) {
	for _, status := range []string{model.CampaignStatusPending, model.CampaignStatusGroupCreated, model.CampaignStatusUnconfirmed} {
		t.Run(status, func(t *testing.T) {
			camp := &model.Campaign{
				ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
				PlatformCampaignID: "t3_c", Status: status, Version: 1,
			}
			tog := &stubToggler{}
			s, _ := newToggleService(camp, tog)
			im := "1"
			_, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
				ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunPaused,
			})
			var conflict *briefs.ConflictError
			if !errors.As(err, &conflict) {
				t.Fatalf("expected a 409 pausing a %q campaign, got %T: %v", status, err, err)
			}
			if tog.gotID != "" {
				t.Errorf("the platform must NOT be called to pause a %q campaign", status)
			}
		})
	}
}

func TestBriefService_ToggleCampaignStatus_PendingWithIDNotToggleable(t *testing.T) {
	// A pending ambiguous orphan can carry a non-empty upstream id (campaign POST succeeded,
	// a later step failed). The toggle must reject it (409), not activate the incomplete
	// campaign — the empty-id check alone would miss this.
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "t3_c", Status: model.CampaignStatusPending, Version: 1,
	}
	tog := &stubToggler{}
	s, _ := newToggleService(camp, tog)
	im := "1"
	_, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunActive,
	})
	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected a 409 for a pending campaign with an id, got %T: %v", err, err)
	}
	if tog.gotID != "" {
		t.Error("the platform must NOT be called for a pending campaign")
	}
}

// newIndexTestBriefService wires a BriefService with live collaborators around repo.
func newIndexTestBriefService(repo *fakeBriefRepo) *BriefService {
	camps := &fakeCampaignRepo{}
	jobs := newFakeJobRepo()
	s := NewBriefService(nil, nil, nil, nil)
	orch := NewOrchestrator(camps, jobs, nil)
	s.SetBackend(repo, camps, jobs, orch)
	// Inject a real (non-Noop) publisher: these tests assert INDEXING behaviour, and a service
	// left on the default Noop deliberately enqueues nothing — that is the disabled-deployment
	// path (NATS_URL=""), not the one under test here.
	s.SetIndexer(&failingIndexer{})
	orch.SetIndexer(&failingIndexer{})
	return s
}

// failingIndexer records calls and models a publisher whose delivery fails. Publish has no
// error return by contract, so a real failure is invisible to the caller — which is exactly
// the property under test.
type failingIndexer struct{ calls int }

func (f *failingIndexer) Publish(context.Context, indexer.Transaction) { f.calls++ }
func (f *failingIndexer) Close()                                       {}

// TestCreateBrief_IndexingNeverFailsTheWrite pins the contract that a broker problem can never
// become a write failure: the database is the source of truth, and indexing costs
// discoverability at worst. If indexing could fail a write, a NATS outage would become a
// campaign-service outage.
//
// The MECHANISM changed with the outbox — a create no longer publishes directly at all, it
// co-commits an outbox row that the relay delivers — so the assertion is now that the write
// succeeds and enqueued its message while the broker is failing, and that NOTHING was published
// on the request path. That is stronger than the old "exactly one publish": a direct publish
// here would be the ordering hazard the outbox exists to remove.
func TestCreateBrief_IndexingNeverFailsTheWrite(t *testing.T) {
	ctx := context.Background()
	repo := newFakeBriefRepo()
	s := newIndexTestBriefService(repo)
	idx := &failingIndexer{}
	s.SetIndexer(idx)

	res, err := s.CreateBrief(ctx, &briefs.CreateBriefPayload{
		ProjectID: "cncf",
		Brief:     &briefs.BriefInput{EventSlug: "kubecon-eu-2026"},
	})
	if err != nil {
		t.Fatalf("a broken indexer must not fail the write: %v", err)
	}
	if res == nil {
		t.Fatal("expected the created brief to be returned")
	}
	if len(repo.indexPayloads) != 1 {
		t.Fatalf("expected the create to co-commit exactly one index message, got %d", len(repo.indexPayloads))
	}
	if idx.calls != 0 {
		t.Errorf("a brief write must publish only via the outbox relay, got %d direct publishes", idx.calls)
	}
	// The co-committed message must describe a CREATE of this brief, not merely exist.
	var msg struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal(repo.indexPayloads[0], &msg); err != nil {
		t.Fatalf("co-committed payload is not valid JSON: %v", err)
	}
	if msg.Action != indexer.ActionCreated {
		t.Errorf("action = %q, want %q", msg.Action, indexer.ActionCreated)
	}
}

// TestBriefService_DefaultsToNoopIndexer guards the nil path: every write calls publishIndex
// unconditionally, so a service constructed without SetIndexer must not panic.
func TestBriefService_DefaultsToNoopIndexer(t *testing.T) {
	ctx := context.Background()
	repo := newFakeBriefRepo()
	s := newIndexTestBriefService(repo) // no SetIndexer call

	if _, err := s.CreateBrief(ctx, &briefs.CreateBriefPayload{
		ProjectID: "cncf",
		Brief:     &briefs.BriefInput{EventSlug: "no-indexer"},
	}); err != nil {
		t.Fatalf("a service with no indexer configured must still write: %v", err)
	}
}

// TestDeleteBrief_CoCommitsAnArchivedTombstone pins the archive path against leaving a stale
// search document. Archiving is a SOFT delete: if it doesn't emit an index event the brief
// keeps its pre-archive _source and goes on matching searches forever, and archiving is
// TERMINAL — there is no later write to repair it.
//
// The message is now CO-COMMITTED to the outbox rather than published on the request path, so
// the assertions read the enqueued payload. Everything the old direct-publish test pinned still
// holds: the action must be a DELETE (republishing as an update leaves the document findable),
// the data must be the bare object id (the indexer type-asserts delete data to a string and
// rejects an object with "expected string"), and the object type must route to the brief index.
func TestDeleteBrief_CoCommitsAnArchivedTombstone(t *testing.T) {
	ctx := context.Background()
	repo := newFakeBriefRepo()
	s := newIndexTestBriefService(repo)

	created, err := s.CreateBrief(ctx, &briefs.CreateBriefPayload{
		ProjectID: "cncf",
		Brief:     &briefs.BriefInput{EventSlug: "kubecon-eu-2026"},
	})
	if err != nil {
		t.Fatalf("CreateBrief: %v", err)
	}

	// A failing indexer proves the tombstone does not depend on the broker being up: the row
	// is what carries it, and the relay delivers it later.
	idx := &failingIndexer{}
	s.SetIndexer(idx)
	before := len(repo.indexPayloads)

	if err := s.DeleteBrief(ctx, &briefs.DeleteBriefPayload{
		ProjectID: "cncf", BriefID: created.ID,
	}); err != nil {
		t.Fatalf("DeleteBrief: %v", err)
	}

	if len(repo.indexPayloads) != before+1 {
		t.Fatalf("archiving must co-commit exactly one index message, got %d (a stale search document survives)",
			len(repo.indexPayloads)-before)
	}
	if idx.calls != 0 {
		t.Errorf("the archive must publish only via the relay, got %d direct publishes", idx.calls)
	}

	var got indexer.Transaction
	if uerr := json.Unmarshal(repo.indexPayloads[len(repo.indexPayloads)-1], &got); uerr != nil {
		t.Fatalf("co-committed payload is not valid JSON: %v", uerr)
	}
	// Archiving is a soft DELETE: republishing it as an update would leave the document
	// findable, which is the whole failure this test guards.
	if got.Action != indexer.ActionDeleted {
		t.Errorf("action = %q, want %q — an archived brief must be removed from the index", got.Action, indexer.ActionDeleted)
	}
	if got.IndexingConfig == nil || got.IndexingConfig.ObjectID != created.ID {
		t.Errorf("indexing_config.object_id = %+v, want %q", got.IndexingConfig, created.ID)
	}
	// A DELETE carries the bare object id, not a document: the indexer type-asserts delete
	// data to a string and rejects an object with "expected string", so passing a document
	// means the archived brief is never removed from search.
	id, ok := got.Data.(string)
	if !ok {
		t.Fatalf("co-committed data = %T, want the bare object id string", got.Data)
	}
	if id != created.ID {
		t.Errorf("co-committed id = %q, want %q", id, created.ID)
	}
	// The stored payload must carry NO credential: the outbox is JSONB retained for audit with
	// no pruning, so a token written here would persist as a live credential indefinitely.
	if auth := got.Headers["authorization"]; auth != "" {
		t.Errorf("stored payload carries an authorization header (%q); the relay must stamp it at publish time", auth)
	}
}

// TestDeleteBrief_ArchiveReturnsTheCommittedRow pins that the archive and the read of its
// result are ONE statement. That is what closes the read-then-archive race: a concurrent
// ReplaceBrief/Approve committing between a separate read and the archive would make the
// archive apply to the newer row while the index received the older snapshot.
//
// It asserts on the REPOSITORY CONTRACT (ArchiveBrief returns the row it committed) rather
// than on published version numbers. An in-memory fake hands back the same pointer for both
// the read and the archive, so racy and correct implementations produce identical published
// versions — a version-based assertion passes either way. (Verified: an earlier version of
// this test did exactly that and stayed green against a deliberately racy DeleteBrief.) The
// real guarantee lives in the SQL — UPDATE ... RETURNING — and in the port's signature, which
// no longer makes a separate read possible.
func TestDeleteBrief_ArchiveReturnsTheCommittedRow(t *testing.T) {
	ctx := context.Background()
	repo := newFakeBriefRepo()
	s := newIndexTestBriefService(repo)

	created, err := s.CreateBrief(ctx, &briefs.CreateBriefPayload{
		ProjectID: "cncf",
		Brief:     &briefs.BriefInput{EventSlug: "kubecon-eu-2026"},
	})
	if err != nil {
		t.Fatalf("CreateBrief: %v", err)
	}

	// The port returns the archived row, so a caller cannot publish a separately-read snapshot.
	archived, aerr := repo.ArchiveBrief(ctx, "cncf", created.ID, nil, nil)
	if aerr != nil {
		t.Fatalf("ArchiveBrief: %v", aerr)
	}
	if archived == nil {
		t.Fatal("ArchiveBrief must return the committed row, not just an error")
	}
	if archived.Status != model.BriefArchived {
		t.Errorf("returned status = %q, want %q", archived.Status, model.BriefArchived)
	}

	// Archiving twice must be ErrNotFound: the real query guards on status <> 'archived', so a
	// second archive commits nothing and therefore has no row to return.
	if _, second := repo.ArchiveBrief(ctx, "cncf", created.ID, nil, nil); !errors.Is(second, domain.ErrNotFound) {
		t.Errorf("second archive = %v, want ErrNotFound (nothing was committed, so nothing to index)", second)
	}
}

// TestIndexedBriefDocCarriesTheWholeIdentity pins delivery_type and stage into the indexed
// document, and pins that the paid brief's EMPTY stage is still emitted.
//
// Brief lists and revision history are served from the Query Service, which sees only this
// document. Without these two fields an event's paid brief and every stage of its email series
// index as the same thing -- same project_id, same event_slug, nothing to tell them apart -- so a
// consumer cannot say which send a document describes, and 000030's whole point is invisible
// downstream.
//
// The empty-stage case is the one worth a test rather than a comment. `omitempty` would be the
// obvious tag and is wrong here: "" is the paid brief's REAL stage, so omitting it publishes a
// document where a missing field means both "this is the paid brief" and "this producer predates
// stages". A consumer cannot distinguish those, and the failure is silent at index time.
func TestIndexedBriefDocCarriesTheWholeIdentity(t *testing.T) {
	// Plain strings, not pointers: both are Required() on the Brief response, since they come from
	// NOT NULL columns that briefResult always supplies.
	raw, err := json.Marshal(briefDoc(&briefs.Brief{
		ID: "b1", ProjectID: "cncf", ProgramType: "events", EventSlug: "kubecon-eu-2026",
		DeliveryType: "email", Stage: "Registration Push", Status: "approved", Version: 1,
	}))
	if err != nil {
		t.Fatalf("marshal brief doc: %v", err)
	}
	for _, want := range []string{`"delivery_type":"email"`, `"stage":"Registration Push"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("indexed brief doc missing %s: a consumer cannot tell this document from "+
				"another stage of the same event\ngot: %s", want, raw)
		}
	}

	// The paid brief. Its stage is "" and that is a VALUE, so it must appear on the wire.
	raw, err = json.Marshal(briefDoc(&briefs.Brief{
		ID: "b2", ProjectID: "cncf", ProgramType: "events", EventSlug: "kubecon-eu-2026",
		DeliveryType: "paid-marketing", Stage: "", Status: "approved", Version: 1,
	}))
	if err != nil {
		t.Fatalf("marshal paid brief doc: %v", err)
	}
	if !strings.Contains(string(raw), `"stage":""`) {
		t.Errorf(`paid brief doc omits "stage":"" -- with omitempty a consumer cannot tell the `+
			"paid brief from a producer that predates stages"+"\ngot: %s", raw)
	}
}

// TestIndexedDocsUseSnakeCase pins the INDEXED wire shape.
//
// The generated goa types carry no json tags, so publishing them directly emitted Go field
// names ("ProjectID", "EventSlug") instead of the snake_case the HTTP API uses. Such a document
// indexes cleanly and then matches nothing for a consumer filtering on the API's field names —
// indistinguishable from indexing being broken.
func TestIndexedDocsUseSnakeCase(t *testing.T) {
	url := "https://events.lfx.dev/k"
	raw, err := json.Marshal(briefDoc(&briefs.Brief{
		ID: "b1", ProjectID: "cncf", ProgramType: "events",
		EventSlug: "kubecon-eu-2026", URL: &url, Status: "approved", Version: 3,
	}))
	if err != nil {
		t.Fatalf("marshal brief doc: %v", err)
	}
	for _, want := range []string{`"project_id":"cncf"`, `"event_slug":"kubecon-eu-2026"`, `"program_type":"events"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("brief doc missing %s\ngot: %s", want, raw)
		}
	}
	for _, bad := range []string{`"ProjectID"`, `"EventSlug"`, `"ProgramType"`} {
		if strings.Contains(string(raw), bad) {
			t.Errorf("brief doc leaks the Go field name %s: consumers filtering on the API shape match nothing\ngot: %s", bad, raw)
		}
	}

	pcid := "pc-9"
	raw, err = json.Marshal(campaignDoc(&briefs.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: "hubspot",
		PlatformCampaignID: &pcid, CampaignName: "n", Status: "created", SlotVersion: 2, Version: 1,
	}))
	if err != nil {
		t.Fatalf("marshal campaign doc: %v", err)
	}
	// slot_version is indexed: lists come from the Query Service, and without it two live
	// campaigns on one slot (a first and a new_version second) would read as duplicates.
	for _, want := range []string{`"project_id":"cncf"`, `"brief_id":"b1"`, `"platform_campaign_id":"pc-9"`, `"campaign_name":"n"`, `"slot_version":2`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("campaign doc missing %s\ngot: %s", want, raw)
		}
	}
	for _, bad := range []string{`"ProjectID"`, `"BriefID"`, `"PlatformCampaignID"`} {
		if strings.Contains(string(raw), bad) {
			t.Errorf("campaign doc leaks the Go field name %s\ngot: %s", bad, raw)
		}
	}

	// A nil optional must not become "null" in the document.
	raw, _ = json.Marshal(campaignDoc(&briefs.Campaign{ID: "c2"}))
	if strings.Contains(string(raw), "null") {
		t.Errorf("nil optionals must be omitted, not emitted as null\ngot: %s", raw)
	}
	// The bidding fields (LFXV2-2665, PR #332 review) are indexed like the API returns them:
	// absent when not recorded (above), present when they are.
	for _, absent := range []string{`"bidding_strategy"`, `"max_cpc_bid"`} {
		if strings.Contains(string(raw), absent) {
			t.Errorf("an unrecorded %s must be omitted\ngot: %s", absent, raw)
		}
	}
	manual, bid := "manual", 1.25
	raw, err = json.Marshal(campaignDoc(campaignResult(&model.Campaign{
		ID: "c3", BiddingStrategy: func() *model.BiddingStrategy { s := model.BiddingManual; return &s }(), MaxCPCBid: &bid,
	})))
	if err != nil {
		t.Fatalf("marshal campaign doc: %v", err)
	}
	for _, want := range []string{`"bidding_strategy":"` + manual + `"`, `"max_cpc_bid":1.25`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("campaign doc missing %s\ngot: %s", want, raw)
		}
	}
	for _, bad := range []string{`"BiddingStrategy"`, `"MaxCPCBid"`, `"MaxCpcBid"`} {
		if strings.Contains(string(raw), bad) {
			t.Errorf("campaign doc leaks the Go field name %s\ngot: %s", bad, raw)
		}
	}
}

// TestBriefDoc_CarriesRevisableContent pins that the indexed projection includes the fields an
// edit actually changes. The Query Service serves revision history from these documents, so a
// projection limited to identity fields would make a copy-only revision indistinguishable from
// a no-op: the version increments and nothing visible differs.
func TestBriefDoc_CarriesRevisableContent(t *testing.T) {
	doc := briefDoc(&briefs.Brief{
		ID: "b1", ProjectID: "cncf", ProgramType: "events", EventSlug: "kubecon",
		Status: "approved", Version: 2,
		Platforms:    []string{"hubspot"},
		EventDetails: map[string]any{"eventName": "KubeCon"},
		Copy:         map[string]any{"headline": "Join us"},
		Keywords:     []any{"cloud"},
		Targeting:    map[string]any{"geo": "KR"},
	})

	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{"platforms", "event_details", "copy", "keywords", "targeting"} {
		if !strings.Contains(string(raw), `"`+want+`"`) {
			t.Errorf("indexed brief is missing %q — revision history would show a new version with nothing changed\ngot: %s", want, raw)
		}
	}
	if !strings.Contains(string(raw), "Join us") {
		t.Errorf("the revised copy must reach the index\ngot: %s", raw)
	}

	// Absent optionals stay out of the document rather than appearing as null.
	raw, _ = json.Marshal(briefDoc(&briefs.Brief{ID: "b2"}))
	if strings.Contains(string(raw), "null") {
		t.Errorf("absent optionals must be omitted, not null\ngot: %s", raw)
	}
}

// newBriefServiceWithRepo builds a BriefService with live collaborators around repo,
// matching how the container injects them once the DB pool is ready.
func newBriefServiceWithRepo(t *testing.T, repo *fakeBriefRepo) *BriefService {
	t.Helper()
	s := NewBriefService(nil, nil, nil, nil)
	camps := &fakeCampaignRepo{}
	jobs := newFakeJobRepo()
	s.SetBackend(repo, camps, jobs, NewOrchestrator(camps, jobs, nil))
	return s
}

// TestFindBrief_ReturnsSavedBriefForEventSlug covers the re-paste path: a brief was already
// generated and saved for this event, so the lookup returns it (with its AI-generated
// copy/keywords/targeting and any later edits) instead of the caller regenerating.
// TestFindBrief_ParallelChannelsAndEmailSeries pins the model 000030 exists for: paid and email
// are PARALLEL channels on one event, and an email campaign is a SERIES rather than a document.
// Before the widened key this state was unrepresentable -- the second channel to save either
// overwrote the first or was refused, and an event could hold only one email brief.
//
// Asserts on the ID returned rather than merely on "no error", because the defect this prevents is
// returning the WRONG member of the set, which a nil-error check cannot see.
func TestFindBrief_ParallelChannelsAndEmailSeries(t *testing.T) {
	ctx := context.Background()
	repo := newFakeBriefRepo()
	seed := func(id, delivery, stage string) {
		repo.briefs[briefKey("cncf", id)] = &model.CampaignBrief{
			ID: id, ProjectID: "cncf", EventSlug: "kubecon-eu-2026",
			DeliveryType: model.DeliveryType(delivery), Stage: stage,
			Status: model.BriefDraft,
		}
	}
	// One event, five live briefs: one paid plan and a four-stage email series.
	seed("paid", "paid-marketing", "")
	seed("cfp", "email", "CFP Launch")
	seed("reg", "email", "Registration Push")
	seed("discount", "email", "Discount Offer")
	seed("final", "email", "Final Countdown")
	s := newBriefServiceWithRepo(t, repo)

	for _, tc := range []struct{ delivery, stage, wantID string }{
		{"paid-marketing", "", "paid"},
		{"email", "CFP Launch", "cfp"},
		{"email", "Registration Push", "reg"},
		{"email", "Discount Offer", "discount"},
		{"email", "Final Countdown", "final"},
	} {
		got, err := s.FindBrief(ctx, &briefs.FindBriefPayload{
			ProjectID: "cncf", EventSlug: "kubecon-eu-2026",
			DeliveryType: tc.delivery, Stage: tc.stage,
		})
		if err != nil {
			t.Fatalf("FindBrief(%s, %q): %v", tc.delivery, tc.stage, err)
		}
		if got.ID != tc.wantID {
			t.Errorf("FindBrief(%s, %q) = %q, want %q", tc.delivery, tc.stage, got.ID, tc.wantID)
		}
	}

	// A stage nobody has written is absent, not "some other stage of the series".
	if _, err := s.FindBrief(ctx, &briefs.FindBriefPayload{
		ProjectID: "cncf", EventSlug: "kubecon-eu-2026",
		DeliveryType: "email", Stage: "Post-Event",
	}); err == nil {
		t.Error("FindBrief for an unwritten stage returned a brief; want NotFound")
	}
}

func TestFindBrief_ReturnsSavedBriefForEventSlug(t *testing.T) {
	ctx := context.Background()
	repo := newFakeBriefRepo()
	// An EXPLICIT paid-marketing, as 000030 backfills every pre-existing row. Seeding the zero
	// value instead made this pass against a lookup that queried the raw `""` -- see
	// TestFindBrief_ZeroDeliveryTypeQueriesPaid, which exists because that masking hid a real bug.
	repo.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{
		ID: "b1", ProjectID: "cncf", EventSlug: "kubecon-eu-2026",
		DeliveryType: model.DeliveryPaidMarketing,
		Status:       model.BriefDraft,
		Copy:         json.RawMessage(`{"headlines":["Join KubeCon EU 2026"]}`),
	}
	s := newBriefServiceWithRepo(t, repo)

	got, err := s.FindBrief(ctx, &briefs.FindBriefPayload{ProjectID: "cncf", EventSlug: "kubecon-eu-2026"})
	if err != nil {
		t.Fatalf("FindBrief: %v", err)
	}
	if got.ID != "b1" {
		t.Errorf("brief id = %q, want b1", got.ID)
	}
}

// TestUpdateBrief_ForwardsTheIdentityAssertions pins the SERVICE-layer wiring that the live tests
// cannot reach: they construct `AssertDeliveryType`/`AssertStage` themselves, so deleting the two
// assignments in `UpdateBrief` leaves them green while an HTTP update silently ignores an identity
// change again -- the exact behaviour those fields were added to stop.
//
// Three cases, because the contract has three states and only one of them is "reject":
//   - OMITTED: the payload says nothing about identity, and an ordinary content edit must succeed.
//   - RESTATED: the payload names the identity it already has, which is not a change.
//   - CHANGED: the payload names a different identity, which is refused as 409.
//
// The explicit-empty stage is the case a value comparison cannot see: `""` is the PAID brief's real
// stage, so `{"stage": ""}` on an email brief is a genuine request to move it, not an omission.
func TestUpdateBrief_ForwardsTheIdentityAssertions(t *testing.T) {
	seed := func() *fakeBriefRepo {
		r := newFakeBriefRepo()
		r.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{
			ID: "b1", ProjectID: "cncf", EventSlug: "kubecon-eu-2026",
			DeliveryType: model.DeliveryEmail, Stage: "Registration Push",
			Status: model.BriefDraft, Version: 1,
		}
		return r
	}
	ifMatch := "1"
	payload := func(delivery, stage *string) *briefs.UpdateBriefPayload {
		return &briefs.UpdateBriefPayload{
			ProjectID: "cncf", BriefID: "b1", IfMatch: &ifMatch,
			Brief: &briefs.BriefInput{
				ProgramType: "events", EventSlug: "kubecon-eu-2026",
				DeliveryType: delivery, Stage: stage,
			},
		}
	}
	str := func(v string) *string { return &v }

	t.Run("an omitted identity is not a change", func(t *testing.T) {
		got, err := newBriefServiceWithRepo(t, seed()).UpdateBrief(context.Background(), payload(nil, nil))
		if err != nil {
			t.Fatalf("UpdateBrief without restating the identity: %v", err)
		}
		// It must also SURVIVE: the columns are not in the UPDATE's SET list.
		if got.DeliveryType != "email" || got.Stage != "Registration Push" {
			t.Errorf("identity after a content edit = (%q, %q), want (email, Registration Push)", got.DeliveryType, got.Stage)
		}
	})

	t.Run("a restated identity is not a change", func(t *testing.T) {
		_, err := newBriefServiceWithRepo(t, seed()).UpdateBrief(context.Background(),
			payload(str("email"), str("Registration Push")))
		if err != nil {
			t.Fatalf("UpdateBrief restating the identity it already has: %v", err)
		}
	})

	for _, tc := range []struct {
		name     string
		delivery *string
		stage    *string
	}{
		{"a different delivery type", str("paid-marketing"), nil},
		{"a different stage", nil, str("Final Countdown")},
		{"an explicitly empty stage", nil, str("")},
	} {
		t.Run(tc.name+" is refused", func(t *testing.T) {
			_, err := newBriefServiceWithRepo(t, seed()).UpdateBrief(context.Background(), payload(tc.delivery, tc.stage))

			var conflict *briefs.ConflictError
			if !errors.As(err, &conflict) {
				t.Fatalf("UpdateBrief with %s: err = %v, want *briefs.ConflictError", tc.name, err)
			}
		})
	}
}

// TestBriefIdentityPairsRejectedAt400 pins the ERROR MAPPING for an impossible identity pair, at
// both call sites, which the database tests cannot reach.
//
// The live tests prove the CHECK refuses such a write. They say nothing about what a CALLER sees:
// a constraint violation is SQLSTATE 23514, which no repository path classifies, so without the
// service-layer guard it surfaces as a 500 on create and as a misleading 404 on find. Those are
// the outcomes this guard exists to replace, and only a service test can observe them.
//
// Asserting the repository is never touched is the other half. A guard that ran AFTER the write
// would still return 400 while leaving the row's fate to the CHECK, which is a different contract
// -- and on find it would mean the useless 404 is merely relabelled rather than avoided.
func TestBriefIdentityPairsRejectedAt400(t *testing.T) {
	for _, tc := range []struct {
		name     string
		delivery string
		stage    string
	}{
		{"paid with an email stage", "paid-marketing", "Registration Push"},
		{"email with no stage", "email", ""},
		{"email with an unknown stage", "email", "Nonsense Stage"},
	} {
		t.Run("create rejects "+tc.name, func(t *testing.T) {
			repo := newFakeBriefRepo()
			s := newBriefServiceWithRepo(t, repo)

			_, err := s.CreateBrief(context.Background(), &briefs.CreateBriefPayload{
				ProjectID: "cncf",
				Brief: &briefs.BriefInput{
					ProgramType: "events", EventSlug: "kubecon-eu-2026",
					DeliveryType: &tc.delivery, Stage: &tc.stage,
				},
			})

			var bad *briefs.BadRequestError
			if !errors.As(err, &bad) {
				t.Fatalf("CreateBrief(%q, %q): err = %v, want *briefs.BadRequestError", tc.delivery, tc.stage, err)
			}
			if len(repo.briefs) != 0 {
				t.Errorf("CreateBrief wrote a row for an impossible pair; the guard must run BEFORE the repository")
			}
		})

		t.Run("find rejects "+tc.name, func(t *testing.T) {
			repo := newFakeBriefRepo()
			s := newBriefServiceWithRepo(t, repo)

			_, err := s.FindBrief(context.Background(), &briefs.FindBriefPayload{
				ProjectID: "cncf", EventSlug: "kubecon-eu-2026",
				DeliveryType: tc.delivery, Stage: tc.stage,
			})

			var bad *briefs.BadRequestError
			if !errors.As(err, &bad) {
				t.Fatalf("FindBrief(%q, %q): err = %v, want *briefs.BadRequestError (a 404 would send "+
					"the caller looking for a row that could never exist)", tc.delivery, tc.stage, err)
			}
		})
	}
}

// TestFindBrief_ZeroDeliveryTypeQueriesPaid pins that FindBrief normalizes ONCE — that the value
// it validates is the value it queries.
//
// A direct Go caller leaves DeliveryType at the zero string; Goa applies the design default only
// for HTTP. An earlier revision normalized for the pair validation and then passed the RAW value
// to the repository, so the query asked for `delivery_type = ”` while every row 000030 migrated
// stores `paid-marketing`, and the caller got a 404 for a brief sitting right there.
//
// The seeded row carries an EXPLICIT paid-marketing, which is what makes this able to fail: the
// fake matches DeliveryType exactly, so a raw-value query finds nothing. A row seeded with the
// zero value would match the broken query and pass vacuously.
func TestFindBrief_ZeroDeliveryTypeQueriesPaid(t *testing.T) {
	ctx := context.Background()
	repo := newFakeBriefRepo()
	repo.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{
		ID: "b1", ProjectID: "cncf", EventSlug: "kubecon-eu-2026",
		DeliveryType: model.DeliveryPaidMarketing,
		Status:       model.BriefDraft,
	}
	s := newBriefServiceWithRepo(t, repo)

	got, err := s.FindBrief(ctx, &briefs.FindBriefPayload{ProjectID: "cncf", EventSlug: "kubecon-eu-2026"})
	if err != nil {
		t.Fatalf("FindBrief with a zero delivery type must address the paid brief: %v", err)
	}
	if got.ID != "b1" {
		t.Errorf("brief id = %q, want b1", got.ID)
	}
	// The RESPONSE carries the identity too, not merely the right row. Both fields are Required()
	// on the wire, so a briefResult that stopped populating either would publish a document whose
	// own identity is missing -- and asserting only the id cannot see that.
	if got.DeliveryType != "paid-marketing" || got.Stage != "" {
		t.Errorf("response identity = (%q, %q), want (paid-marketing, \"\")", got.DeliveryType, got.Stage)
	}
}

// TestFindBrief_NotFoundIsTheFirstGenerationCase pins the ordinary first-time path: no brief
// exists for this event yet, so the lookup 404s and the caller generates one. This must be a
// clean NotFound, not a server error — it is the COMMON case, not a failure.
func TestFindBrief_NotFoundIsTheFirstGenerationCase(t *testing.T) {
	ctx := context.Background()
	s := newBriefServiceWithRepo(t, newFakeBriefRepo())

	_, err := s.FindBrief(ctx, &briefs.FindBriefPayload{ProjectID: "cncf", EventSlug: "brand-new-event"})
	if err == nil {
		t.Fatal("expected a not-found error for an event with no brief")
	}
	var nf *briefs.NotFoundError
	if !errors.As(err, &nf) {
		t.Errorf("want a 404 NotFoundError (first-generation case), got %T: %v", err, err)
	}
}

// TestFindBrief_ArchivedBriefDoesNotMatch mirrors the partial unique index: archiving frees
// the slug, so a re-paste after archiving must 404 and generate afresh rather than resurrect
// the archived brief.
func TestFindBrief_ArchivedBriefDoesNotMatch(t *testing.T) {
	ctx := context.Background()
	repo := newFakeBriefRepo()
	repo.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{
		// DeliveryType is set so the lookup MATCHES on identity and this test reaches the thing it
		// names. Since FindBrief normalizes an omitted delivery type to paid-marketing, a fixture
		// left at the zero value 404s on an identity mismatch instead -- so the test passed even
		// with a DRAFT row, proving nothing about archiving. Verified before this line was added.
		ID: "b1", ProjectID: "cncf", EventSlug: "kubecon-eu-2026",
		DeliveryType: model.DeliveryPaidMarketing, Status: model.BriefArchived,
	}
	s := newBriefServiceWithRepo(t, repo)

	if _, err := s.FindBrief(ctx, &briefs.FindBriefPayload{ProjectID: "cncf", EventSlug: "kubecon-eu-2026"}); err == nil {
		t.Fatal("an archived brief must not be returned — the slug is free for a new brief")
	}
}

// TestFindBrief_HandlesLongSlugs checks the SERVICE layer passes a long slug straight through
// to the repo without truncating or rejecting it.
//
// This test alone does NOT pin the absence of a MaxLength on the contract: it calls FindBrief
// directly, and a design-level cap is enforced by the generated DECODER, which this bypasses.
// TestFindBriefDecoder_RejectsEmptySlugButNotLongOnes is what binds that.
func TestFindBrief_HandlesLongSlugs(t *testing.T) {
	ctx := context.Background()
	longSlug := strings.Repeat("a", 512)
	repo := newFakeBriefRepo()
	repo.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{
		ID: "b1", ProjectID: "cncf", EventSlug: longSlug,
		DeliveryType: model.DeliveryPaidMarketing,
		Status:       model.BriefDraft,
	}
	s := newBriefServiceWithRepo(t, repo)

	got, err := s.FindBrief(ctx, &briefs.FindBriefPayload{ProjectID: "cncf", EventSlug: longSlug})
	if err != nil {
		t.Fatalf("a slug the create contract accepts must be recallable: %v", err)
	}
	if got.ID != "b1" {
		t.Errorf("brief id = %q, want b1", got.ID)
	}
}

// TestFindBriefDecoder_RejectsEmptySlugButNotLongOnes pins the find-brief QUERY-PARAM contract
// at the layer that actually enforces it: the generated decoder.
//
// The load-bearing half is the LONG slug. A MaxLength MUST NOT be (re)introduced on this
// lookup: BriefInput.event_slug is uncapped and the column is unbounded TEXT, so a cap
// here would make a brief the CREATE contract accepted permanently unrecallable — the caller
// would get a validation error instead of its saved brief, then collide on re-create against
// the brief unique index (all four identity columns since 000030). The service-level test
// above cannot catch that,
// because a cap lives in design/brief.go and is generated into DecodeFindBriefRequest, not
// into the service method. Verified binding: adding MaxLength(64) to design/brief.go and
// regenerating fails this test.
//
// The empty-slug half is a guard, not a proof. Because event_slug is a REQUIRED query param,
// goa rejects "" with a MissingFieldError from Required() alone — so this assertion still
// passes if MinLength(1) is dropped from the design. MinLength(1) is therefore belt-and-braces
// on THIS endpoint; the constraint that genuinely does work is the one on BriefInput
// (a JSON body field, where Required() only checks key presence), which
// TestBriefInput_RejectsEmptyEventSlug pins.
func TestFindBriefDecoder_RejectsEmptySlugButNotLongOnes(t *testing.T) {
	mux := goahttp.NewMuxer()
	decode := briefsserver.DecodeFindBriefRequest(mux, goahttp.RequestDecoder)

	// Route through the muxer so mux.Vars(r) resolves {project_id}; decoding a raw
	// httptest request would silently yield an empty project_id and not exercise the
	// real path. The handler runs synchronously inside ServeHTTP, so capturing the
	// routed request without a lock is safe.
	var routed *http.Request
	mux.Handle(http.MethodGet, "/projects/{project_id}/briefs", func(_ http.ResponseWriter, rr *http.Request) {
		routed = rr
	})
	newReq := func(t *testing.T, slug string) *http.Request {
		t.Helper()
		routed = nil
		mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet,
			"/projects/cncf/briefs?event_slug="+url.QueryEscape(slug), nil))
		if routed == nil {
			t.Fatal("request was not routed; the decoder would not see path params")
		}
		return routed
	}

	// An empty slug must be rejected: it can never match a stored row. (Satisfied by
	// Required() alone — see the doc comment.)
	if _, err := decode(newReq(t, "")); err == nil {
		t.Error("an empty event_slug must be rejected by the decoder")
	}

	// A very long slug must still decode. A MaxLength added to design/brief.go and regenerated
	// would fail here — which is the regression this test exists to catch.
	longSlug := strings.Repeat("a", 512)
	got, err := decode(newReq(t, longSlug))
	if err != nil {
		t.Fatalf("a long slug must decode (no MaxLength on the contract), got: %v", err)
	}
	if got.EventSlug != longSlug {
		t.Errorf("event_slug was altered by decoding: len = %d, want %d", len(got.EventSlug), len(longSlug))
	}
	if got.ProjectID != "cncf" {
		t.Errorf("project_id = %q, want cncf", got.ProjectID)
	}
}

// TestFindBrief_IsScopedToProject guards tenancy: the same event slug under a DIFFERENT
// project must not leak across.
func TestFindBrief_IsScopedToProject(t *testing.T) {
	ctx := context.Background()
	repo := newFakeBriefRepo()
	repo.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{
		// Same reason as the archived fixture above: without an explicit delivery type the lookup
		// misses on identity, and this test would pass without ever exercising project scoping.
		ID: "b1", ProjectID: "cncf", EventSlug: "kubecon-eu-2026",
		DeliveryType: model.DeliveryPaidMarketing, Status: model.BriefDraft,
	}
	s := newBriefServiceWithRepo(t, repo)

	if _, err := s.FindBrief(ctx, &briefs.FindBriefPayload{ProjectID: "other-foundation", EventSlug: "kubecon-eu-2026"}); err == nil {
		t.Fatal("a brief must not be visible to a different project")
	}
}

// TestBriefInput_RejectsEmptyEventSlug pins that the CREATE contract and the find-by-slug
// LOOKUP contract agree on event_slug.
//
// They originally did not. goa's Required() checks only that the JSON key is PRESENT, so an
// explicit "" satisfied it, and the TEXT NOT NULL column accepts it — meaning a brief with an
// empty slug was creatable, occupied a slot in the brief unique index -- then
// (project_id, event_slug), now all four identity columns -- and could never
// be recalled through find-brief (whose own MinLength(1) rejects the request with a 400
// instead of the documented 404/200).
//
// Asserting on the GENERATED validator is the point: the constraint lives in design/brief.go,
// so this fails if someone drops MinLength(1) there and regenerates.
func TestBriefInput_RejectsEmptyEventSlug(t *testing.T) {
	empty := ""
	programType := "events"

	err := briefsserver.ValidateBriefInputRequestBody(&briefsserver.BriefInputRequestBody{
		ProgramType: &programType,
		EventSlug:   &empty,
	})
	if err == nil {
		t.Fatal("an empty event_slug must be rejected at create: it is creatable but permanently unrecallable")
	}
	if !strings.Contains(err.Error(), "event_slug") {
		t.Errorf("error should name the offending field, got: %v", err)
	}

	// A real slug still passes — the constraint must not reject ordinary input.
	slug := "kubecon-eu-2026"
	if verr := briefsserver.ValidateBriefInputRequestBody(&briefsserver.BriefInputRequestBody{
		ProgramType: &programType,
		EventSlug:   &slug,
	}); verr != nil {
		t.Errorf("a real slug must still validate, got: %v", verr)
	}
}

// TestBriefResponse_StillDecodesLegacyEmptySlug pins the OTHER half of the empty-slug contract:
// requests reject an empty event_slug, but RESPONSES must still carry one.
//
// The constraint originally lived on BriefInput, which the Brief response type Reference()s —
// and goa copies validations through Reference, so it landed in all five response validators
// too. Any already-persisted empty-slug row then became undecodable by generated clients,
// breaking even get-brief for exactly the rows the create-side fix exists to prevent going
// forward. Hence the separate BriefInput and BriefData types.
func TestBriefResponse_StillDecodesLegacyEmptySlug(t *testing.T) {
	// A response body carrying the legacy empty slug must validate.
	empty := ""
	id := "b1"
	projectID := "cncf"
	programType := "events"
	status := "approved"
	var version int64 = 1

	// `delivery_type` and `stage` ARE supplied, because they are Required() on the response and a
	// real one always carries them: 000030 declares both NOT NULL with defaults and backfills every
	// pre-existing row, and `briefResult` sets both unconditionally. A legacy row is legacy in its
	// SLUG, not in these — so omitting them here would test a body the service cannot produce.
	deliveryType := "paid-marketing"
	if err := briefsclient.ValidateGetBriefResponseBody(&briefsclient.GetBriefResponseBody{
		ID: &id, ProjectID: &projectID, ProgramType: &programType,
		EventSlug: &empty, DeliveryType: &deliveryType, Stage: &empty,
		Status: &status, Version: &version,
	}); err != nil {
		t.Fatalf("a legacy empty-slug row must still be readable, got: %v", err)
	}

	// ...while the WRITE path still rejects it.
	if err := briefsserver.ValidateBriefInputRequestBody(&briefsserver.BriefInputRequestBody{
		ProgramType: &programType, EventSlug: &empty,
	}); err == nil {
		t.Error("the create/update payload must still reject an empty event_slug")
	}
}

// nonTogglerDispatcher is a PlatformDispatcher that does NOT implement StatusToggler, which
// is exactly the shape of the hubspot (email) adapter: it stages a draft and has no run state.
type nonTogglerDispatcher struct{}

func (nonTogglerDispatcher) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("not used in this test")
}

// TestToggleUnsupported_EmailGetsADistinctMessage drives the REAL handler path — repo,
// orchestrator, and a dispatcher lacking StatusToggler — and asserts the message a caller
// actually receives. An earlier version of this test only re-asserted Provider.Kind(), so the
// email-specific message could have been deleted and it would have stayed green.
func TestToggleUnsupported_EmailGetsADistinctMessage(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name        string
		platform    model.Provider
		wantContain string
	}{
		// Email: nothing to pause BY DESIGN. The message must say so, or an operator reads a
		// generic "not supported" as a missing feature and files a bug.
		{"email channel", model.ProviderHubSpot, "email channel"},
		// A paid platform with no toggler wired keeps the generic message — there it really
		// IS unimplemented, and claiming "email has no run state" would be wrong.
		{"paid platform", model.ProviderRedditAds, "not supported for this campaign's platform"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeBriefRepo()
			repo.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{
				ID: "b1", ProjectID: "cncf", EventSlug: "ev", Status: model.BriefApproved,
			}
			camps := &fakeCampaignRepo{}
			camps.byID = map[string]*model.Campaign{
				"c1": {
					ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: tc.platform,
					PlatformCampaignID: "up-1", Status: model.CampaignStatusCreated, Version: 1,
				},
			}
			jobs := newFakeJobRepo()
			// The dispatcher exists (so it is not "no dispatcher registered") but does not
			// implement StatusToggler — the real hubspot situation.
			orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
				tc.platform: nonTogglerDispatcher{},
			})
			s := NewBriefService(nil, nil, nil, nil)
			s.SetBackend(repo, camps, jobs, orch)

			etag := `"1"` // matches the campaign's Version, satisfying the If-Match gate
			_, err := s.ToggleCampaignStatus(ctx, &briefs.ToggleCampaignStatusPayload{
				ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
				Status: model.CampaignRunPaused, IfMatch: &etag,
			})
			if err == nil {
				t.Fatal("expected a 400 when the platform has no toggle capability")
			}
			var bad *briefs.BadRequestError
			if !errors.As(err, &bad) {
				t.Fatalf("want a BadRequestError (400), got %T: %v", err, err)
			}
			if !strings.Contains(bad.Message, tc.wantContain) {
				t.Errorf("message = %q, want it to contain %q", bad.Message, tc.wantContain)
			}
		})

	}
}

// TestDeleteBrief_EnqueuesTheIndexMessageWithTheArchive pins the outbox co-commit for the
// TERMINAL write. Archiving has no "next write" to repair the index, so if the post-commit
// publish is dropped the brief stays searchable forever. The outbox row is written in the SAME
// transaction as the archive, so the relay can deliver it even if the process dies immediately
// after the commit.
func TestDeleteBrief_EnqueuesTheIndexMessageWithTheArchive(t *testing.T) {
	ctx := context.Background()
	repo := newFakeBriefRepo()
	s := newIndexTestBriefService(repo)

	created, err := s.CreateBrief(ctx, &briefs.CreateBriefPayload{
		ProjectID: "cncf",
		Brief:     &briefs.BriefInput{EventSlug: "kubecon-eu-2026", ProgramType: "events"},
	})
	if err != nil {
		t.Fatalf("CreateBrief: %v", err)
	}

	if derr := s.DeleteBrief(ctx, &briefs.DeleteBriefPayload{
		ProjectID: "cncf", BriefID: created.ID,
	}); derr != nil {
		t.Fatalf("DeleteBrief: %v", derr)
	}

	if len(repo.lastIndexPayload) == 0 {
		t.Fatal("no index message was enqueued with the archive: a dropped publish would leave the brief searchable forever")
	}

	var msg map[string]any
	if uerr := json.Unmarshal(repo.lastIndexPayload, &msg); uerr != nil {
		t.Fatalf("the enqueued payload must be a valid index message: %v", uerr)
	}
	// The payload is frozen at write time under the CURRENT contract, so the relay never
	// re-derives it — assert the parts the indexer requires.
	if msg["action"] != indexer.ActionDeleted {
		t.Errorf("action = %v, want %q (an archived brief must be REMOVED from the index)", msg["action"], indexer.ActionDeleted)
	}
	if msg["data"] != created.ID {
		t.Errorf("delete data = %v, want the bare object id %q", msg["data"], created.ID)
	}
	if _, ok := msg["indexing_config"]; !ok {
		t.Error("the enqueued message must carry indexing_config or the indexer drops it")
	}
}

// TestBriefWrites_AllGoThroughTheOutbox pins the property that closes the resurrection race.
//
// While SOME brief writes published directly after commit and only the archive went through the
// outbox, the two paths could not be ordered against each other: a replace could commit, stall
// before its publish, and land its update AFTER the archive had been replayed and its row
// retired — putting a deleted brief back in the index with no pending tombstone left to repair
// it. The publisher's per-object lock cannot prevent this; it is process-local and only orders
// calls in the order they arrive, which says nothing about a replica that stalled.
//
// The fix is structural rather than a tighter lock: every mutation co-commits its message, so
// each brief has ONE ordered sequence carried by the table — which is also what makes it correct
// across replicas. This test therefore asserts on the MECHANISM (nothing publishes directly),
// because that is the only thing that actually rules the interleaving out.
func TestBriefWrites_AllGoThroughTheOutbox(t *testing.T) {
	ctx := context.Background()
	repo := newFakeBriefRepo()
	s := newIndexTestBriefService(repo)
	idx := &failingIndexer{}
	s.SetIndexer(idx)

	created, err := s.CreateBrief(ctx, &briefs.CreateBriefPayload{
		ProjectID: "cncf",
		Brief:     &briefs.BriefInput{EventSlug: "kubecon-eu-2026"},
	})
	if err != nil {
		t.Fatalf("CreateBrief: %v", err)
	}

	v1 := "1"
	if _, uerr := s.UpdateBrief(ctx, &briefs.UpdateBriefPayload{
		ProjectID: "cncf", BriefID: created.ID, IfMatch: &v1,
		Brief: &briefs.BriefInput{EventSlug: "kubecon-eu-2026"},
	}); uerr != nil {
		t.Fatalf("UpdateBrief: %v", uerr)
	}

	// The fake stores the replacement brief as-is, so its version is 0 after the replace.
	// Approve gates on the CURRENT version; a mismatch here would be a precondition failure,
	// which is not what this test is about.
	v0 := "0"
	if _, aerr := s.ApproveBrief(ctx, &briefs.ApproveBriefPayload{
		ProjectID: "cncf", BriefID: created.ID, IfMatch: &v0,
	}); aerr != nil {
		t.Fatalf("ApproveBrief: %v", aerr)
	}

	if derr := s.DeleteBrief(ctx, &briefs.DeleteBriefPayload{
		ProjectID: "cncf", BriefID: created.ID,
	}); derr != nil {
		t.Fatalf("DeleteBrief: %v", derr)
	}

	if len(repo.indexPayloads) != 4 {
		t.Fatalf("create, replace, approve and archive must each co-commit one index message, got %d",
			len(repo.indexPayloads))
	}
	if idx.calls != 0 {
		t.Errorf("no brief write may publish on the request path (got %d): a direct publish cannot be "+
			"ordered against an outbox replay, which is how an archived brief got resurrected", idx.calls)
	}

	// The sequence must END in a delete. That is the ordering the outbox guarantees and the
	// direct-publish path could not: whatever else happened, the brief finishes archived.
	var last indexer.Transaction
	if uerr := json.Unmarshal(repo.indexPayloads[len(repo.indexPayloads)-1], &last); uerr != nil {
		t.Fatalf("co-committed payload is not valid JSON: %v", uerr)
	}
	if last.Action != indexer.ActionDeleted {
		t.Errorf("final index action = %q, want %q — the archive must be the last event for the brief",
			last.Action, indexer.ActionDeleted)
	}
}

// TestCampaignWrites_UpdateAndToggleCoCommitTheirIndex closes the last direct-publish path.
//
// Creates went through the outbox while UpdateCampaign and ToggleCampaignStatus still published
// after ReplaceCampaign. Mixing the two cannot be ordered: a replayed create could land AFTER a
// newer update or toggle and overwrite it in the index, leaving search stale until some later
// write happened to repair it — the same interleaving already fixed for briefs.
//
// The toggle case carries a second hazard. Its write is deliberately detached (persistCtx) so a
// cancelled request still records a platform change that already happened; publishing on the
// REQUEST context dropped exactly those index events, leaving the status right in the database
// and stale in search for the requests most likely to need reconciling. Co-committing means the
// row and its message share one fate.
func TestCampaignWrites_UpdateAndToggleCoCommitTheirIndex(t *testing.T) {
	t.Run("update", func(t *testing.T) {
		cur := &model.Campaign{
			ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
			CampaignName: "old", Status: "created", Version: 1,
		}
		repo := &campaignEditRepo{cur: cur}
		s := &BriefService{briefs: newFakeBriefRepo(), campaigns: repo, jobs: newFakeJobRepo(),
			orch: NewOrchestrator(repo, newFakeJobRepo(), nil)}
		s.SetIndexer(&failingIndexer{})
		im := "1"

		if _, err := s.UpdateCampaign(context.Background(), &briefs.UpdateCampaignPayload{
			ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im,
			Campaign: &briefs.CampaignUpdateInput{CampaignName: "new", Status: "created"},
		}); err != nil {
			t.Fatalf("UpdateCampaign: %v", err)
		}
		assertOneCampaignIndexMessage(t, repo.indexPayloads)
	})

	t.Run("status toggle", func(t *testing.T) {
		camp := &model.Campaign{
			ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
			PlatformCampaignID: "t3_c", Status: "created", Version: 1,
		}
		s, camps := newToggleService(camp, &stubToggler{})
		im := "1"
		if _, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
			ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunPaused,
		}); err != nil {
			t.Fatalf("ToggleCampaignStatus: %v", err)
		}
		assertOneCampaignIndexMessage(t, camps.indexPayloads)
	})
}

// assertOneCampaignIndexMessage checks that exactly one message was co-committed, that it
// describes an update, and that it carries NO caller credential — the relay stamps a service
// token at publish time, and the outbox is retained for audit with no pruning, so a JWT written
// there would persist as a live credential.
func assertOneCampaignIndexMessage(t *testing.T, payloads [][]byte) {
	t.Helper()
	if len(payloads) != 1 {
		t.Fatalf("expected exactly one co-committed index message, got %d", len(payloads))
	}
	var msg indexer.Transaction
	if err := json.Unmarshal(payloads[0], &msg); err != nil {
		t.Fatalf("co-committed payload is not valid JSON: %v", err)
	}
	if msg.Action != indexer.ActionUpdated {
		t.Errorf("action = %q, want %q", msg.Action, indexer.ActionUpdated)
	}
	// NOT asserted: msg.ObjectType(). It is unexported state that does not survive the JSON
	// round-trip by design — the indexer derives the type from the SUBJECT, and the relay routes
	// from the outbox row's object_type column rather than the payload.
	if auth := msg.Headers["authorization"]; auth != "" {
		t.Errorf("stored payload carries an authorization header (%q); the relay must stamp it at publish time", auth)
	}
}

// TestUpdateBrief_CoCommitsIndexMessage pins that an update operation co-commits an index message
// the same way CreateBrief and ArchiveBrief do. A future refactor that drops the index-payload
// argument from the ReplaceBrief call would compile and pass the existing suite; this assertion
// catches that regression before it makes updates unsearchable.
func TestUpdateBrief_CoCommitsIndexMessage(t *testing.T) {
	ctx := context.Background()
	repo := newFakeBriefRepo()
	// Pre-populate a brief to update
	repo.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{
		ID: "b1", ProjectID: "cncf", Status: model.BriefDraft, Version: 1,
		EventSlug: "kubecon-eu-2026", ProgramType: model.ProgramEvents,
	}
	s := newIndexTestBriefService(repo)
	s.SetIndexer(&failingIndexer{})

	ver := "1"
	updated, err := s.UpdateBrief(ctx, &briefs.UpdateBriefPayload{
		ProjectID: "cncf", BriefID: "b1", IfMatch: &ver,
		Brief: &briefs.BriefInput{
			EventSlug:   "kubecon-north-america-2026",
			ProgramType: "events",
		},
	})
	if err != nil {
		t.Fatalf("UpdateBrief: %v", err)
	}
	if updated == nil {
		t.Fatal("expected the updated brief to be returned")
	}
	if len(repo.indexPayloads) == 0 {
		t.Fatal("expected UpdateBrief to co-commit an index message")
	}
	// Assertion on the last payload: if there were multiple, we want the update's message, not an earlier one
	var msg struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal(repo.indexPayloads[len(repo.indexPayloads)-1], &msg); err != nil {
		t.Fatalf("co-committed payload is not valid JSON: %v", err)
	}
	if msg.Action != indexer.ActionUpdated {
		t.Errorf("action = %q, want %q", msg.Action, indexer.ActionUpdated)
	}
}

// TestApproveBrief_CoCommitsIndexMessage pins that an approve operation co-commits an index
// message. A future refactor that drops the index-payload argument from the Approve call would
// compile and pass the existing suite; this assertion catches that regression before it makes
// approvals unsearchable.
func TestApproveBrief_CoCommitsIndexMessage(t *testing.T) {
	ctx := context.Background()
	repo := newFakeBriefRepo()
	// Pre-populate a brief to approve
	repo.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{
		ID: "b1", ProjectID: "cncf", Status: model.BriefDraft, Version: 2,
		EventSlug: "kubecon-eu-2026", ProgramType: model.ProgramEvents,
	}
	s := newIndexTestBriefService(repo)
	s.SetIndexer(&failingIndexer{})

	ver := "2"
	approved, err := s.ApproveBrief(ctx, &briefs.ApproveBriefPayload{
		ProjectID: "cncf", BriefID: "b1", IfMatch: &ver,
	})
	if err != nil {
		t.Fatalf("ApproveBrief: %v", err)
	}
	if approved == nil {
		t.Fatal("expected the approved brief to be returned")
	}
	if len(repo.indexPayloads) == 0 {
		t.Fatal("expected ApproveBrief to co-commit an index message")
	}
	// Assertion on the last payload
	var msg struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal(repo.indexPayloads[len(repo.indexPayloads)-1], &msg); err != nil {
		t.Fatalf("co-committed payload is not valid JSON: %v", err)
	}
	if msg.Action != indexer.ActionUpdated {
		t.Errorf("action = %q, want %q", msg.Action, indexer.ActionUpdated)
	}
}

// TestDisabledIndexing_EnqueuesNothing pins the source-level answer to unbounded outbox growth.
//
// Pending rows are NEVER pruned — they are undelivered work and this service has no reindex
// path, so discarding one is unrecoverable (a terminal brief archive has no later write to
// repair it). That makes it essential that rows which can never be delivered are not written in
// the first place. When indexing is DELIBERATELY disabled (NATS_URL="" → the Noop publisher),
// the payload builder is nil and the repo skips the enqueue entirely.
//
// A missing CREDENTIAL is deliberately NOT treated this way: that is a provisioning gap, the
// rows are real work, and the relay drains them once the token lands.
func TestDisabledIndexing_EnqueuesNothing(t *testing.T) {
	ctx := context.Background()
	repo := newFakeBriefRepo()
	camps := &fakeCampaignRepo{}
	jobs := newFakeJobRepo()
	// DisableIndexing is the CONFIG signal the container sets when NATS_URL is empty — the same
	// call production makes. Deliberately not "construct without SetIndexer": that state also
	// arises from a wiring bug or a broker outage, and those must still enqueue.
	s := NewBriefService(repo, camps, jobs, NewOrchestrator(camps, jobs, nil))
	s.SetIndexer(&failingIndexer{}) // a real publisher, to prove the gate is the CONFIG flag
	s.DisableIndexing()

	created, err := s.CreateBrief(ctx, &briefs.CreateBriefPayload{
		ProjectID: "cncf",
		Brief:     &briefs.BriefInput{EventSlug: "kubecon-eu-2026"},
	})
	if err != nil {
		t.Fatalf("a disabled indexer must not fail the write: %v", err)
	}
	if derr := s.DeleteBrief(ctx, &briefs.DeleteBriefPayload{
		ProjectID: "cncf", BriefID: created.ID,
	}); derr != nil {
		t.Fatalf("nor the archive: %v", derr)
	}

	if n := len(repo.indexPayloads); n != 0 {
		t.Errorf("wrote %d outbox row(s) that can never be delivered; pending rows are never "+
			"pruned, so this grows without bound", n)
	}
}

// TestBrokerDown_StillEnqueues is the counterpart to TestDisabledIndexing_EnqueuesNothing, and
// guards the distinction the whole gate rests on.
//
// NewNATSPublisher returns a Noop for BOTH an empty NATS_URL and an unreachable broker. If the
// enqueue were gated on "is the publisher a Noop", a pod that happened to start during a broker
// restart would skip the outbox for its ENTIRE life — the publisher is built once and never
// re-dialled — and those writes would be lost permanently, since pending rows are never pruned
// and there is no reindex path. That is strictly worse than the unbounded growth the gate exists
// to prevent.
//
// So the gate keys on CONFIG (DisableIndexing), and a service with a dead publisher but indexing
// configured must still write its outbox row. The relay delivers it once NATS reconnects.
func TestBrokerDown_StillEnqueues(t *testing.T) {
	ctx := context.Background()
	repo := newFakeBriefRepo()
	camps := &fakeCampaignRepo{}
	jobs := newFakeJobRepo()

	s := NewBriefService(repo, camps, jobs, NewOrchestrator(camps, jobs, nil))
	// Exactly what the container does when NATS is unreachable at boot: a Noop publisher, but
	// NO DisableIndexing, because NATS_URL is configured.
	s.SetIndexer(indexer.Noop{})
	if !s.IndexerIsNoop() {
		t.Fatal("precondition: the publisher must be a Noop, modelling an unreachable broker")
	}

	created, err := s.CreateBrief(ctx, &briefs.CreateBriefPayload{
		ProjectID: "cncf",
		Brief:     &briefs.BriefInput{EventSlug: "kubecon-eu-2026"},
	})
	if err != nil {
		t.Fatalf("CreateBrief: %v", err)
	}
	if derr := s.DeleteBrief(ctx, &briefs.DeleteBriefPayload{
		ProjectID: "cncf", BriefID: created.ID,
	}); derr != nil {
		t.Fatalf("DeleteBrief: %v", derr)
	}

	if n := len(repo.indexPayloads); n != 2 {
		t.Errorf("wrote %d outbox rows, want 2: a broker outage must not skip the enqueue, or "+
			"the write is lost forever once the pod's publisher never recovers", n)
	}
}

// --- get campaign metrics -----------------------------------------------------

func newMetricsService(camp *model.Campaign, disp PlatformDispatcher) *BriefService {
	repo := newFakeBriefRepo()
	camps := &fakeCampaignRepo{byID: map[string]*model.Campaign{camp.ID: camp}}
	jobs := newFakeJobRepo()
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{camp.Platform: disp})
	return NewBriefService(repo, camps, jobs, orch)
}

func TestBriefService_GetCampaignMetrics_HappyPath(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	disp := &metricsOnlyDispatcher{metrics: &model.CampaignMetrics{
		CampaignID: "ga-1", Window: model.MetricsWindowLast30Days, Impressions: 100, Clicks: 10, CostMicros: 5000000, Ctr: 0.1,
	}}
	s := newMetricsService(camp, disp)
	window := "last_30_days"
	res, err := s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", Window: &window,
	})
	if err != nil {
		t.Fatalf("GetCampaignMetrics: %v", err)
	}
	if res.CampaignID != "c1" || res.PlatformCampaignID != "ga-1" || res.Window != "last_30_days" ||
		res.Impressions != 100 || res.Clicks != 10 || res.CostMicros != 5000000 || res.Ctr != 0.1 {
		t.Errorf("unexpected result: %+v", res)
	}
	if disp.gotWindow != model.MetricsWindowLast30Days {
		t.Errorf("dispatcher got window %q, want last_30_days", disp.gotWindow)
	}
}

// The campaign-scoped endpoint must keep the absent/measured distinction its own, rather than
// relying on the brief-wide path's wiring test.
//
// These are two separate mappings in brief.go, and only the brief-wide one was covered. A
// future dereference or zero-default here would break the public campaign-scoped route while
// the brief-wide test stayed green — so nil and pointer-to-zero are asserted to remain
// distinguishable on THIS route, along with the fractional value neither integer rounding nor
// a zero default can represent.
func TestBriefService_GetCampaignMetrics_ConversionsAbsentZeroAndFractionAreDistinct(t *testing.T) {
	row := func(t *testing.T, conv *float64) *briefs.CampaignMetrics {
		t.Helper()
		camp := &model.Campaign{
			ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
			PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
		}
		disp := &metricsOnlyDispatcher{metrics: &model.CampaignMetrics{
			CampaignID: "ga-1", Window: model.MetricsWindowLast30Days,
			Impressions: 100, Clicks: 10, CostMicros: 5000000, Ctr: 0.1, Conversions: conv,
		}}
		res, err := newMetricsService(camp, disp).GetCampaignMetrics(context.Background(),
			&briefs.GetCampaignMetricsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"})
		if err != nil {
			t.Fatalf("GetCampaignMetrics: %v", err)
		}
		return res
	}

	// A platform that cannot measure conversions: the field must be ABSENT on the wire.
	if got := row(t, nil); got.Conversions != nil {
		t.Errorf("conversions = %v for a platform that reports none; an unmeasured count "+
			"became a measurement on the campaign-scoped route", *got.Conversions)
	}

	// A measured zero: present, and NOT collapsed into absence.
	zero := 0.0
	if got := row(t, &zero); got.Conversions == nil {
		t.Error("conversions is nil for a MEASURED zero; the campaign-scoped route erased a " +
			"real measurement, and no_conversions can never be justified from this response")
	} else if *got.Conversions != 0 {
		t.Errorf("conversions = %v, want a measured 0", *got.Conversions)
	}

	// A fractional credit: neither rounded away nor treated as zero.
	frac := 0.4
	if got := row(t, &frac); got.Conversions == nil || *got.Conversions != 0.4 {
		t.Errorf("conversions = %v, want 0.4: a partial conversion was rounded away on the "+
			"campaign-scoped route", got.Conversions)
	}
}

func TestBriefService_GetCampaignMetrics_DefaultWindowIsLast30Days(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	disp := &metricsOnlyDispatcher{metrics: &model.CampaignMetrics{
		CampaignID: "ga-1", Window: model.MetricsWindowLast30Days, Impressions: 200, Clicks: 20, CostMicros: 9000000, Ctr: 0.1,
	}}
	s := newMetricsService(camp, disp)
	res, err := s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})
	if err != nil {
		t.Fatalf("GetCampaignMetrics: %v", err)
	}
	if disp.gotWindow != model.MetricsWindowLast30Days {
		t.Errorf("dispatcher got window %q, want last_30_days (the default for most platforms)", disp.gotWindow)
	}
	if res.Window != "last_30_days" {
		t.Errorf("response Window = %q, want last_30_days", res.Window)
	}
}

// TestBriefService_GetCampaignMetrics_DefaultWindowIsPlatformAwareForTwitter pins the fix
// for a platform trap: X Ads' stats endpoint caps queryable date ranges at 7 days per
// request, so last_30_days — the default for every other platform — is a window
// twitterMetricsWindow always rejects. If the default were a single global constant, every
// omitted-window request against an X campaign would fail with a guaranteed 400.
func TestBriefService_GetCampaignMetrics_DefaultWindowIsPlatformAwareForTwitter(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderTwitterAds,
		PlatformCampaignID: "x-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	disp := &metricsOnlyDispatcher{metrics: &model.CampaignMetrics{
		CampaignID: "x-1", Window: model.MetricsWindowLast7Days, Impressions: 100, Clicks: 10, CostMicros: 5000000, Ctr: 0.1,
	}}
	s := newMetricsService(camp, disp)
	res, err := s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})
	if err != nil {
		t.Fatalf("GetCampaignMetrics: %v", err)
	}
	if disp.gotWindow != model.MetricsWindowLast7Days {
		t.Errorf("dispatcher got window %q, want last_7_days (X Ads' widest supported window)", disp.gotWindow)
	}
	if res.Window != "last_7_days" {
		t.Errorf("response Window = %q, want last_7_days", res.Window)
	}
}

func TestBriefService_GetCampaignMetrics_PlatformUnsupportedIs400(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	s := newMetricsService(camp, nonMetricsDispatcher{})
	_, err := s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})
	var bad *briefs.BadRequestError
	if !errors.As(err, &bad) {
		t.Fatalf("expected a BadRequestError (400), got %T: %v", err, err)
	}
}

func TestBriefService_GetCampaignMetrics_NotProvisionedIs409(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "", Status: "pending", Version: 1,
	}
	s := newMetricsService(camp, &metricsOnlyDispatcher{})
	_, err := s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})
	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected a ConflictError (409) for an unprovisioned campaign, got %T: %v", err, err)
	}
}

func TestBriefService_GetCampaignMetrics_PlatformFailureIs503(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	disp := &metricsOnlyDispatcher{err: errors.New("google ads 500")}
	s := newMetricsService(camp, disp)
	_, err := s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})
	var unavailable *briefs.ConnServiceUnavailableError
	if !errors.As(err, &unavailable) {
		t.Fatalf("expected a ConnServiceUnavailableError (503), got %T: %v", err, err)
	}
}

// A campaign whose ad account no longer matches the project's connection is a STATE error,
// not a transport one — a retry now fails identically — so it must map to 409, not the 503
// the default branch would give it. The message must also not leak either customer id.
func TestBriefService_GetCampaignMetrics_AccountMismatchIs409(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	disp := &metricsOnlyDispatcher{err: fmt.Errorf(
		"campaign ga-1 was created under customer 5555555555 but the project's current connection resolves to customer 1234567890: %w",
		ErrCampaignAccountMismatch)}
	s := newMetricsService(camp, disp)
	_, err := s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})
	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected a ConflictError (409) for a foreign-account campaign, got %T: %v", err, err)
	}
	if strings.Contains(conflict.Message, "5555555555") || strings.Contains(conflict.Message, "1234567890") {
		t.Errorf("client message must not carry ad account ids, got %q", conflict.Message)
	}
}

// A campaign whose row records NO creating tenant at all is an ABSENCE, not a mismatch, and
// must get different remedy text: "reconnect the original account" (the mismatch arm's
// message) tells the operator to point the connection back at a tenant this row never named,
// which is not something they can do. The only fix is to re-dispatch the row.
func TestBriefService_GetCampaignMetrics_ProvenanceUnknownIs409WithReDispatchRemedy(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderHubSpot,
		PlatformCampaignID: "4242", Status: model.CampaignStatusCreated, Version: 1,
	}
	disp := &metricsOnlyDispatcher{err: fmt.Errorf(
		"campaign c1 does not record which portal email 4242 was created in, so its id cannot be resolved against portal 8112310: %w",
		errors.Join(domain.ErrCampaignProvenanceUnknown, ErrCampaignAccountMismatch))}
	s := newMetricsService(camp, disp)
	_, err := s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})
	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected a ConflictError (409) for a campaign with no recorded provenance, got %T: %v", err, err)
	}
	if strings.Contains(conflict.Message, "reconnect") {
		t.Errorf("a row with no recorded provenance cannot be reconnected -- nothing was recorded to reconnect to; got %q", conflict.Message)
	}
	if !strings.Contains(conflict.Message, "re-dispatch") {
		t.Errorf("expected the message to tell the operator to re-dispatch the campaign, got %q", conflict.Message)
	}
}

func TestBriefService_GetCampaignMetrics_WindowUnsupportedIs400(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderTwitterAds,
		PlatformCampaignID: "x-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	disp := &metricsOnlyDispatcher{err: fmt.Errorf("x ads: %w", ErrMetricsWindowUnsupported)}
	s := newMetricsService(camp, disp)
	window := "last_30_days"
	_, err := s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", Window: &window,
	})
	var bad *briefs.BadRequestError
	if !errors.As(err, &bad) {
		t.Fatalf("expected a BadRequestError (400) for a platform rejecting this window, got %T: %v", err, err)
	}
}

// TestBriefService_GetCampaignMetrics_TwitterWindowUnsupportedIncludesPlatformGuidance
// verifies that when X Ads rejects an unsupported window, the error message includes
// the 7-day API limit guidance so the caller understands the constraint.
func TestBriefService_GetCampaignMetrics_TwitterWindowUnsupportedIncludesPlatformGuidance(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderTwitterAds,
		PlatformCampaignID: "x-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	disp := &metricsOnlyDispatcher{err: fmt.Errorf("x ads: %w", ErrMetricsWindowUnsupported)}
	s := newMetricsService(camp, disp)
	window := "last_30_days"
	_, err := s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", Window: &window,
	})
	var bad *briefs.BadRequestError
	if !errors.As(err, &bad) {
		t.Fatalf("expected a BadRequestError (400), got %T: %v", err, err)
	}
	if !strings.Contains(bad.Message, "7-day") {
		t.Errorf("expected error message to mention X's 7-day limit, got: %s", bad.Message)
	}
	if !strings.Contains(bad.Message, "yesterday") || !strings.Contains(bad.Message, "today") {
		t.Errorf("expected error message to list supported windows, got: %s", bad.Message)
	}
}

func TestBriefService_GetCampaignMetrics_InvalidWindowIs400(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	s := newMetricsService(camp, &metricsOnlyDispatcher{})
	window := "not_a_real_window"
	_, err := s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", Window: &window,
	})
	var bad *briefs.BadRequestError
	if !errors.As(err, &bad) {
		t.Fatalf("expected a BadRequestError (400) for an invalid window, got %T: %v", err, err)
	}
}

// ─── DeleteCampaign ───

// deleteCampaignRepo records the DeleteCampaign call and returns a configurable error,
// so the service-layer tests can pin how each repo sentinel is mapped to the API.
type deleteCampaignRepo struct {
	fakeCampaignRepo
	err error
	// called records the arguments of the last DeleteCampaign call.
	called          bool
	gotProject      string
	gotBrief        string
	gotCampaign     string
	gotExpectedVers int64
	// gotActor is the actor stamped onto updated_by by the soft delete.
	gotActor *model.Actor
	// gotIndexPayload is the JSON the builder produced when invoked with the deleted
	// row, mirroring what the real repo does before it commits (see
	// CampaignRepo.DeleteCampaign's enqueueCampaignIndex call). nil if the builder
	// itself was nil (indexing disabled) or was never invoked.
	gotIndexPayload []byte
}

func (r *deleteCampaignRepo) DeleteCampaign(_ context.Context, projectID, briefID, id string, expectedVersion int64, by *model.Actor, indexPayload domain.CampaignIndexPayloadFunc) error {
	r.called = true
	r.gotProject, r.gotBrief, r.gotCampaign, r.gotExpectedVers = projectID, briefID, id, expectedVersion
	r.gotActor = by
	if r.err == nil && indexPayload != nil {
		payload, perr := indexPayload(&model.Campaign{
			ID: id, BriefID: briefID, ProjectID: projectID, Status: model.CampaignStatusDeleted,
		})
		if perr != nil {
			return perr
		}
		r.gotIndexPayload = payload
	}
	return r.err
}

func newDeleteService(repoErr error) (*BriefService, *deleteCampaignRepo) {
	camps := &deleteCampaignRepo{err: repoErr}
	jobs := newFakeJobRepo()
	return NewBriefService(newFakeBriefRepo(), camps, jobs, NewOrchestrator(camps, jobs, nil)), camps
}

// A successful delete forwards the parsed If-Match version to the repo, which is what
// makes the delete optimistically concurrent: without it a client could delete a
// campaign that changed (e.g. finished dispatching) since it was read.
func TestBriefService_DeleteCampaign_ForwardsVersionAndScope(t *testing.T) {
	s, camps := newDeleteService(nil)
	im := "7"
	if err := s.DeleteCampaign(context.Background(), &briefs.DeleteCampaignPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im,
	}); err != nil {
		t.Fatalf("DeleteCampaign: %v", err)
	}
	if !camps.called {
		t.Fatal("repo DeleteCampaign was not called")
	}
	if camps.gotExpectedVers != 7 {
		t.Errorf("expectedVersion = %d, want 7 (the If-Match value must gate the delete)", camps.gotExpectedVers)
	}
	// Project and brief must both be forwarded: they scope the delete for tenant
	// isolation, so a campaign UUID alone cannot delete across projects.
	if camps.gotProject != "cncf" || camps.gotBrief != "b1" || camps.gotCampaign != "c1" {
		t.Errorf("scope = (%q,%q,%q), want (cncf,b1,c1)", camps.gotProject, camps.gotBrief, camps.gotCampaign)
	}
}

// If-Match is REQUIRED. A delete is destructive and unrecoverable through the API (the
// row becomes invisible), so an unconditional delete must be refused with 428 and must
// never reach the repo.
func TestBriefService_DeleteCampaign_RequiresIfMatch(t *testing.T) {
	s, camps := newDeleteService(nil)
	err := s.DeleteCampaign(context.Background(), &briefs.DeleteCampaignPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: nil,
	})
	var pre *briefs.PreconditionRequiredError
	if !errors.As(err, &pre) {
		t.Fatalf("err = %#v, want PreconditionRequiredError (428)", err)
	}
	if camps.called {
		t.Error("the repo was called despite a missing If-Match; the delete must be refused before it reaches persistence")
	}
}

// TestBriefService_DeleteCampaign_EnqueuesTheDeletedTombstone pins that the service
// passes a REAL builder producing an ActionDeleted tombstone for the deleted campaign,
// not just some indexPayload value. Without this, deleteCampaignRepo.DeleteCampaign's
// indexPayload argument could be dropped or built with the wrong action and every
// other test here would still pass, leaving a successful 204 with the old live
// campaign still visible in Query Service.
func TestBriefService_DeleteCampaign_EnqueuesTheDeletedTombstone(t *testing.T) {
	s, camps := newDeleteService(nil)
	im := "1"
	if err := s.DeleteCampaign(context.Background(), &briefs.DeleteCampaignPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im,
	}); err != nil {
		t.Fatalf("DeleteCampaign: %v", err)
	}

	if len(camps.gotIndexPayload) == 0 {
		t.Fatal("no index message was built for the delete: a dropped builder would leave the campaign searchable forever")
	}

	var msg map[string]any
	if uerr := json.Unmarshal(camps.gotIndexPayload, &msg); uerr != nil {
		t.Fatalf("the enqueued payload must be a valid index message: %v", uerr)
	}
	if msg["action"] != indexer.ActionDeleted {
		t.Errorf("action = %v, want %q (a deleted campaign must be REMOVED from the index)", msg["action"], indexer.ActionDeleted)
	}
	if msg["data"] != "c1" {
		t.Errorf("delete data = %v, want the bare object id %q", msg["data"], "c1")
	}
}

// A mid-dispatch campaign surfaces as a 409 whose message says the dispatch is in
// flight and to retry. mapBriefErr would otherwise render domain.ErrConflict as "the
// resource already exists" — a uniqueness message that misdescribes the state and
// gives the caller nothing actionable.
func TestBriefService_DeleteCampaign_PendingIsActionableConflict(t *testing.T) {
	s, _ := newDeleteService(domain.ErrConflict)
	im := "1"
	err := s.DeleteCampaign(context.Background(), &briefs.DeleteCampaignPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im,
	})
	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("err = %#v, want ConflictError (409)", err)
	}
	if strings.Contains(conflict.Message, "already exists") {
		t.Errorf("message = %q; the generic uniqueness wording misdescribes a mid-dispatch campaign", conflict.Message)
	}
	if !strings.Contains(conflict.Message, "dispatch") {
		t.Errorf("message = %q, want it to explain that a dispatch is in flight", conflict.Message)
	}
}

// TestBriefService_LostClaimIsARetryable409 pins how a LOST try-lock reaches the client.
//
// The claim is a try, not a wait (see domain.ErrCampaignWriteInProgress): a second writer for
// the same campaign is answered immediately rather than parked, so this sentinel is now on
// every campaign write path and its mapping is the whole caller-facing contract for it. Two
// wrong answers are easy to fall into and neither would fail any other test:
//
//   - 412. The loser's ETag may be perfectly current — it lost a race, not a version check.
//     A 412 tells them to refetch and rebuild a request that was already correct, and a
//     client that automates that never retries the write at all.
//   - 409 "the resource already exists", which is what mapBriefErr renders for the
//     neighbouring domain.ErrConflict. Right status, but it describes a uniqueness
//     violation, so it reads as permanent and gives the caller nothing to act on.
//
// Both subtests matter because the two paths map errors differently: DeleteCampaign
// intercepts domain.ErrConflict itself before delegating, so it is the path where a
// mis-ordered case could swallow this sentinel.
func TestBriefService_LostClaimIsARetryable409(t *testing.T) {
	assertRetryable := func(t *testing.T, err error) {
		t.Helper()
		var pf *briefs.PreconditionFailedError
		if errors.As(err, &pf) {
			t.Fatalf("err = 412 %q; losing the claim says nothing about the caller's ETag, so a "+
				"refetch-and-rebuild is exactly the wrong advice", pf.Message)
		}
		var conflict *briefs.ConflictError
		if !errors.As(err, &conflict) {
			t.Fatalf("err = %#v, want ConflictError (409)", err)
		}
		if strings.Contains(conflict.Message, "already exists") {
			t.Errorf("message = %q; that is domain.ErrConflict's uniqueness wording, which reads as "+
				"permanent — this condition clears on its own", conflict.Message)
		}
		if !strings.Contains(conflict.Message, "retry") {
			t.Errorf("message = %q, want it to tell the caller to retry", conflict.Message)
		}
	}

	t.Run("update campaign", func(t *testing.T) {
		camps := &campaignEditRepo{
			cur: &model.Campaign{
				ID: "c1", ProjectID: "cncf", BriefID: "b1", Version: 5,
				CampaignName: "old", Status: "created",
			},
			claimErr: domain.ErrCampaignWriteInProgress,
		}
		s := &BriefService{
			briefs:    &fakeBriefRepo{briefs: map[string]*model.CampaignBrief{}},
			campaigns: camps,
			jobs:      newFakeJobRepo(),
			orch:      NewOrchestrator(camps, newFakeJobRepo(), nil),
		}
		v := "5"
		_, err := s.UpdateCampaign(context.Background(), &briefs.UpdateCampaignPayload{
			ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &v,
			// Status is re-sent unchanged: update-campaign rejects a run-status change
			// outright, and that 400 lands BEFORE the claim, so omitting it would make
			// this subtest pass without ever reaching the claim at all.
			Campaign: &briefs.CampaignUpdateInput{CampaignName: "new", Status: "created"},
		})
		assertRetryable(t, err)
	})

	t.Run("delete campaign", func(t *testing.T) {
		s, _ := newDeleteService(domain.ErrCampaignWriteInProgress)
		im := "1"
		err := s.DeleteCampaign(context.Background(), &briefs.DeleteCampaignPayload{
			ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im,
		})
		assertRetryable(t, err)
	})
}

// The remaining repo sentinels keep their standard mappings, so a deleted/absent
// campaign is a 404 and a stale ETag is a 412 (not, say, a 500).
func TestBriefService_DeleteCampaign_MapsRepoErrors(t *testing.T) {
	t.Run("not found", func(t *testing.T) {
		s, _ := newDeleteService(domain.ErrNotFound)
		im := "1"
		err := s.DeleteCampaign(context.Background(), &briefs.DeleteCampaignPayload{
			ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im,
		})
		var nf *briefs.NotFoundError
		if !errors.As(err, &nf) {
			t.Fatalf("err = %#v, want NotFoundError (404)", err)
		}
	})
	t.Run("stale version", func(t *testing.T) {
		s, _ := newDeleteService(domain.ErrPreconditionFailed)
		im := "1"
		err := s.DeleteCampaign(context.Background(), &briefs.DeleteCampaignPayload{
			ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im,
		})
		var pf *briefs.PreconditionFailedError
		if !errors.As(err, &pf) {
			t.Fatalf("err = %#v, want PreconditionFailedError (412)", err)
		}
	})
}

// sequencedToggler returns a scripted error per call, so a test can make the FIRST
// platform call UNCONFIRMED and a later one succeed. stubToggler cannot: it returns the
// same err forever, so a second toggle could never get past the platform.
type sequencedToggler struct {
	mu   sync.Mutex
	errs []error
	n    int
}

func (d *sequencedToggler) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *sequencedToggler) ToggleStatus(context.Context, string, model.Provider, *model.Campaign, string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	i := d.n
	d.n++
	if i < len(d.errs) {
		return d.errs[i]
	}
	return nil
}

func (d *sequencedToggler) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.n
}

// cooldownToggleRepo makes the UNCONFIRMED cooldown OBSERVABLE.
//
// toggleCampaignRepo's ReleaseCampaignLockAfterCooldown unlocks IMMEDIATELY — deliberately,
// so the sequential toggle tests don't deadlock — but that is exactly what makes those tests
// unable to bind the guarantee this cooldown exists for. With an immediate release, a
// ToggleCampaignStatus that (wrongly) took the ordinary release path would behave
// identically and every existing test would still pass. This repo instead holds the lock
// until the test says so, which is what turns "was the cooldown release used?" into an
// observable difference rather than an implementation detail.
type cooldownToggleRepo struct {
	*toggleCampaignRepo
	// releaseNow stands in for the cooldown elapsing. Closed by the test.
	releaseNow chan struct{}
	// cooldowns records each ReleaseCampaignLockAfterCooldown call and its duration.
	cooldowns chan time.Duration
	// immediate counts ordinary ReleaseCampaignLock calls, which the UNCONFIRMED path must
	// NOT make — releasing inline is precisely the defect the cooldown replaces.
	immediate atomic.Int32
}

func (r *cooldownToggleRepo) ReleaseCampaignLock(ctx context.Context, tok domain.CampaignLockToken) error {
	r.immediate.Add(1)
	return r.toggleCampaignRepo.ReleaseCampaignLock(ctx, tok)
}

func (r *cooldownToggleRepo) ReleaseCampaignLockAfterCooldown(tok domain.CampaignLockToken, d time.Duration) {
	r.cooldowns <- d
	go func() {
		<-r.releaseNow
		// Not the counted override: this release IS the cooldown completing, not the
		// inline release the assertions are looking for.
		_ = r.toggleCampaignRepo.ReleaseCampaignLock(context.Background(), tok)
	}()
}

// TestBriefService_ToggleCampaignStatus_UnconfirmedHoldsTheClaimForTheCooldown pins the
// guarantee the UNCONFIRMED path's `releaseNow = false` exists to make: while a toggle's
// outcome is unknown, a second writer must NOT be able to claim the same still-unbumped
// version and call the platform again. Doubling up on an already-ambiguous change is the
// one thing the cooldown prevents, and it is invisible to every other toggle test because
// their fake releases the lock immediately.
//
// The second caller here is legitimate in every other respect — it reads the same version 3
// the first caller did, because the UNCONFIRMED path deliberately writes nothing — so
// nothing but the held claim stops it.
func TestBriefService_ToggleCampaignStatus_UnconfirmedHoldsTheClaimForTheCooldown(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "t3_c", Status: "created", Version: 3,
	}
	tog := &sequencedToggler{errs: []error{unconfirmedErr{}}} // first call UNCONFIRMED, later calls succeed
	camps := &cooldownToggleRepo{
		toggleCampaignRepo: &toggleCampaignRepo{got: camp},
		releaseNow:         make(chan struct{}),
		cooldowns:          make(chan time.Duration, 4),
	}
	jobs := newFakeJobRepo()
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderRedditAds: tog})
	s := NewBriefService(newFakeBriefRepo(), camps, jobs, orch)
	s.SetIndexer(&failingIndexer{})
	orch.SetIndexer(&failingIndexer{})

	im := "3"
	toggle := func(status string) error {
		_, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
			ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: status,
		})
		return err
	}

	if err := toggle(model.CampaignRunPaused); err == nil {
		t.Fatal("expected the UNCONFIRMED toggle to surface an error")
	} else if _, ok := err.(*briefs.ConnServiceUnavailableError); !ok {
		t.Fatalf("expected a 503 ConnServiceUnavailableError, got %T: %v", err, err)
	}
	select {
	case d := <-camps.cooldowns:
		if d != unconfirmedLockCooldown {
			t.Errorf("cooldown = %v, want %v", d, unconfirmedLockCooldown)
		}
	default:
		t.Fatal("the UNCONFIRMED path did not request a cooldown release; the claim was handed back the instant the outcome became ambiguous")
	}
	if n := camps.immediate.Load(); n != 0 {
		t.Fatalf("ReleaseCampaignLock was called %d times on the UNCONFIRMED path, want 0 — the deferred inline release must be skipped so the cooldown is what governs the lock", n)
	}

	// A second toggle, same still-unbumped version. The claim is a try-lock, so this one is
	// REFUSED on the spot rather than parked, and — the part that matters — it never reaches
	// the platform. It runs inline: there is nothing to wait for.
	err := toggle(model.CampaignRunActive)
	if err == nil {
		t.Fatal("the second toggle succeeded while the first outcome was still UNCONFIRMED — it claimed version 3 and called the platform a second time on an ambiguous change")
	}
	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected the refused second toggle to surface a retryable 409 ConflictError, got %T: %v", err, err)
	}
	if n := tog.count(); n != 1 {
		t.Fatalf("the platform was called %d times during the cooldown, want 1", n)
	}

	close(camps.releaseNow) // the cooldown elapses

	// Nothing was queued on the refused caller's behalf, so nothing resumes by itself: the
	// retry is a FRESH request. Poll, because the cooldown release runs on its own goroutine
	// and "released" is not observable from here except by the claim succeeding.
	deadline := time.Now().Add(5 * time.Second)
	for {
		err = toggle(model.CampaignRunActive)
		if err == nil || time.Now().After(deadline) {
			break
		}
		if !errors.As(err, &conflict) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("a toggle retried after the cooldown released the claim still failed: %v — the cooldown must DELAY the next writer, not lock it out permanently", err)
	}
	if n := tog.count(); n != 2 {
		t.Fatalf("the platform was called %d times in total, want 2 — only the retry may reach it", n)
	}
}

// blockingToggler parks inside the platform call until the test releases it, so another
// writer can be observed arriving while the claim is genuinely held across external I/O.
type blockingToggler struct {
	entered chan struct{}
	release chan struct{}
}

func (d *blockingToggler) Dispatch(context.Context, *model.CampaignBrief, model.Provider, json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("unused")
}

func (d *blockingToggler) ToggleStatus(context.Context, string, model.Provider, *model.Campaign, string) error {
	close(d.entered)
	<-d.release
	return nil
}

// TestBriefService_UpdateCampaignIsRefusedDuringAToggle is the cross-endpoint half of
// LFXV2-2901. The existing concurrency test races two TOGGLES; this one races the two
// DIFFERENT writers, which is the interleaving that motivated adding the claim to
// UpdateCampaign in the first place.
//
// Without the claim in UpdateCampaign, a name edit that arrives while a toggle is inside
// its platform call would take version 3 for itself and commit; the toggle's own
// post-platform persist would then find version 4 and fail — leaving the ad platform
// paused while the row says otherwise, even though each request was individually
// consistent. The rendezvous makes that ordering deterministic rather than probable: the
// update is issued only once the platform call has been entered.
//
// REFUSED, not blocked. The claim is pg_try_advisory_lock, so the update returns 409
// straight away with the row untouched; it does not park until the toggle releases and
// then discover a bumped version. The distinction is the contract: a 409 says "your
// request is fine, retry it", a 412 says "your ETag is stale, refetch first". Only one of
// those is true here, and only a non-blocking fake can tell them apart.
func TestBriefService_UpdateCampaignIsRefusedDuringAToggle(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "t3_c", CampaignName: "original", Status: "created", Version: 3,
	}
	tog := &blockingToggler{entered: make(chan struct{}), release: make(chan struct{})}
	camps := &toggleCampaignRepo{got: camp}
	jobs := newFakeJobRepo()
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderRedditAds: tog})
	s := NewBriefService(newFakeBriefRepo(), camps, jobs, orch)
	s.SetIndexer(&failingIndexer{})
	orch.SetIndexer(&failingIndexer{})

	im := "3"
	toggleErr := make(chan error, 1)
	go func() {
		_, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
			ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunPaused,
		})
		toggleErr <- err
	}()

	<-tog.entered // the toggle holds the claim and is inside the platform call

	// Runs inline: a refused claim returns without waiting for anything.
	_, uerr := s.UpdateCampaign(context.Background(), &briefs.UpdateCampaignPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im,
		// Same version the toggle claimed, and the same status round-tripped, so this
		// request is rejected by the CLAIM and nothing else.
		Campaign: &briefs.CampaignUpdateInput{CampaignName: "renamed", Status: "created"},
	})
	var conflict *briefs.ConflictError
	if !errors.As(uerr, &conflict) {
		t.Fatalf("expected UpdateCampaign to be refused with a retryable 409 while a toggle held the claim for the same campaign, got %T: %v — anything else means it took the version the toggle already reserved", uerr, uerr)
	}

	close(tog.release) // the platform call returns; the toggle persists and releases

	if err := <-toggleErr; err != nil {
		t.Fatalf("the toggle failed: %v — a refused update must not disturb the writer that holds the claim", err)
	}

	// Assert the toggle's own write before any retry lands on top of it.
	togWrite := camps.replaced
	if togWrite == nil {
		t.Fatal("the toggle never persisted")
	}
	if togWrite.Version != 4 {
		t.Errorf("persisted version = %d, want 4 (the toggle claimed 3; ReplaceCampaign bumped it)", togWrite.Version)
	}
	if togWrite.Status != model.CampaignRunPaused {
		t.Errorf("persisted status = %q, want %q — the platform change must be what lands", togWrite.Status, model.CampaignRunPaused)
	}
	if togWrite.CampaignName != "original" {
		t.Errorf("persisted name = %q, want %q — the refused update must not have written", togWrite.CampaignName, "original")
	}

	// Nothing resumed on the refused update's behalf, so the retry is a fresh request. Its
	// original ETag is genuinely stale now — the toggle bumped the version — and 412 is the
	// honest answer to THAT, unlike the 412 a blocking claim would have produced for a
	// request whose ETag was still current when it arrived.
	_, uerr = s.UpdateCampaign(context.Background(), &briefs.UpdateCampaignPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im,
		Campaign: &briefs.CampaignUpdateInput{CampaignName: "renamed", Status: "created"},
	})
	var precond *briefs.PreconditionFailedError
	if !errors.As(uerr, &precond) {
		t.Fatalf("expected the stale-ETag retry to fail with 412, got %T: %v", uerr, uerr)
	}

	// Refetched and retried at the current version, it goes through: the claim excluded it
	// for the duration of one platform call, not permanently.
	cur := "4"
	if _, err := s.UpdateCampaign(context.Background(), &briefs.UpdateCampaignPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &cur,
		// Still "created": this fake's ReplaceCampaign bumps the stored version but does not
		// fold the rest of the write back into the row GetCampaign serves, so the status the
		// update must round-trip is the one it can actually read.
		Campaign: &briefs.CampaignUpdateInput{CampaignName: "renamed", Status: "created"},
	}); err != nil {
		t.Fatalf("the update retried at the current version still failed: %v", err)
	}

	if camps.replaced.CampaignName != "renamed" || camps.replaced.Version != 5 {
		t.Errorf("final persisted state = %q at version %d, want %q at 5 — the retry must land once the claim is free",
			camps.replaced.CampaignName, camps.replaced.Version, "renamed")
	}
}

// TestSafeErrSummary covers the scrubbing applied to an ad-platform error before it
// reaches the metrics failure log. The vector is real: Meta's *APIError.Error()
// renders the Graph Message field verbatim, and the non-Graph fallback fills that
// field from the raw response body, so newlines in an upstream body could otherwise
// forge additional lines in a line-oriented log sink.
func TestSafeErrSummary(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "nil error yields empty string", err: nil, want: ""},
		{
			name: "printable text passes through unchanged",
			err:  errors.New("meta api error (#100): Invalid parameter"),
			want: "meta api error (#100): Invalid parameter",
		},
		{
			name: "newlines cannot forge a second log line",
			err:  errors.New("boom\nlevel=INFO msg=\"campaign deleted\""),
			want: "boom�level=INFO msg=\"campaign deleted\"",
		},
		{
			name: "carriage returns and tabs are replaced, not dropped",
			err:  errors.New("a\r\tb"),
			want: "a��b",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := safeErrSummary(tt.err); got != tt.want {
				t.Errorf("safeErrSummary() = %q, want %q", got, tt.want)
			}
		})
	}

	t.Run("an unbounded upstream body is capped", func(t *testing.T) {
		got := safeErrSummary(errors.New(strings.Repeat("x", 5000)))
		// errSummaryMaxRunes content runes plus the single-rune ellipsis marker.
		if n := len([]rune(got)); n != errSummaryMaxRunes+1 {
			t.Fatalf("summary is %d runes, want %d", n, errSummaryMaxRunes+1)
		}
		if !strings.HasSuffix(got, "…") {
			t.Errorf("truncated summary %q does not end with the ellipsis marker", got)
		}
	})

	t.Run("a multi-byte body is capped by runes, not bytes", func(t *testing.T) {
		// Guards against a []byte slice, which would both mis-count and split a rune.
		got := safeErrSummary(errors.New(strings.Repeat("é", 5000)))
		if n := len([]rune(got)); n != errSummaryMaxRunes+1 {
			t.Fatalf("summary is %d runes, want %d", n, errSummaryMaxRunes+1)
		}
		if strings.ContainsRune(strings.TrimSuffix(got, "…"), unicode.ReplacementChar) {
			t.Errorf("multi-byte input was corrupted into replacement characters: %q", got)
		}
	})
}

// TestGetCampaignMetrics_PlatformErrorIsScrubbedBeforeLogging binds safeErrSummary to
// the call site. TestSafeErrSummary alone would still pass if the handler logged merr
// directly, so this one drives a real 503 through the handler and asserts on what
// actually reaches the log record.
//
// It deliberately does NOT assert "a raw newline never reaches the sink": slog's
// TextHandler and JSONHandler both quote attribute values, so that particular vector is
// already closed by the handler and such an assertion would pass with or without the
// fix. What the handler does NOT do is bound the value, and it does not normalize
// control characters for a handler that writes values unquoted. Those two are
// safeErrSummary's guarantees, so those are what this test pins.
// TestGetCampaignMetrics_WindowUnsupportedErrorIsScrubbedBeforeLogging covers the OTHER
// failure-path log in this handler. The 2026-08-06 fragment claimed both call sites went
// through safeErrSummary; only the default branch did. The window-unsupported branch is
// reachable with the SAME kind of payload — its wrapped detail comes from the adapter,
// which for Meta can carry the raw non-Graph response body — so an unbounded, control-
// character-bearing string reached the sink through it. One test per call site, because a
// test on either one alone passes while the other logs verbatim.
func TestGetCampaignMetrics_WindowUnsupportedErrorIsScrubbedBeforeLogging(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderMetaAds,
		PlatformCampaignID: "meta-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	raw := "window rejected upstream\nlevel=ERROR msg=forged " + strings.Repeat("x", 5000)
	disp := &metricsOnlyDispatcher{err: fmt.Errorf("%w: %s", ErrMetricsWindowUnsupported, raw)}
	s := newMetricsService(camp, disp)
	if _, err := s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	}); err == nil {
		t.Fatal("expected the unsupported window to surface as an error")
	}

	logged := buf.String()
	if !strings.Contains(logged, "window rejected upstream") {
		t.Fatalf("scrubbing dropped the diagnostic text entirely:\n%s", logged)
	}
	if len(logged) > 1000 {
		t.Errorf("the unbounded upstream body reached the log sink: record is %d bytes", len(logged))
	}
	if !strings.Contains(logged, "\\ufffd") && !strings.ContainsRune(logged, unicode.ReplacementChar) {
		t.Errorf("the control character was not normalized before logging:\n%s", logged)
	}
}

// The two account-mismatch branches — metrics read and status toggle — log an error that
// embeds client.CustomerID(), sourced from the connection's account_id. That attribute
// carries no Pattern, MaxLength, or charset constraint in design/connection.go, unlike
// Meta's act_<digits> or X's alphanumeric ids, so the value is arbitrary operator-supplied
// text. It is also worse than the default branch: this guard fires BEFORE any request, so
// the client's own validateAccountIDs has not run for the instance yet — nothing upstream
// of this log line has ever looked at the string.
//
// One test per branch. Both branches wrap the same sentinel and read almost identically,
// which is exactly why a single test would leave the other logging verbatim: they are
// separate switch arms in separate handlers.
func TestGetCampaignMetrics_AccountMismatchErrorIsScrubbedBeforeLogging(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	// An account_id the design layer would accept unchanged: a control character and a
	// body far longer than any useful diagnostic.
	raw := "connection resolves to customer boom\nlevel=ERROR msg=forged " + strings.Repeat("x", 5000)
	disp := &metricsOnlyDispatcher{err: fmt.Errorf("%s: %w", raw, ErrCampaignAccountMismatch)}
	s := newMetricsService(camp, disp)
	if _, err := s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	}); err == nil {
		t.Fatal("expected the account mismatch to surface as an error")
	}

	logged := buf.String()
	if !strings.Contains(logged, "boom") {
		t.Fatalf("scrubbing dropped the diagnostic text entirely:\n%s", logged)
	}
	if len(logged) > 1000 {
		t.Errorf("the unbounded account_id reached the log sink: record is %d bytes", len(logged))
	}
	if !strings.Contains(logged, "\\ufffd") && !strings.ContainsRune(logged, unicode.ReplacementChar) {
		t.Errorf("the control character was not normalized before logging:\n%s", logged)
	}
}

func TestToggleCampaignStatus_AccountMismatchErrorIsScrubbedBeforeLogging(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	raw := "connection resolves to ad account boom\nlevel=ERROR msg=forged " + strings.Repeat("x", 5000)
	tog := &stubToggler{err: fmt.Errorf("%s: %w", raw, ErrCampaignAccountMismatch)}
	s, _ := newToggleService(camp, tog)
	im := "1"
	if _, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunPaused,
	}); err == nil {
		t.Fatal("expected the account mismatch to surface as an error")
	}

	logged := buf.String()
	if !strings.Contains(logged, "boom") {
		t.Fatalf("scrubbing dropped the diagnostic text entirely:\n%s", logged)
	}
	if len(logged) > 1000 {
		t.Errorf("the unbounded account_id reached the log sink: record is %d bytes", len(logged))
	}
	if !strings.Contains(logged, "\\ufffd") && !strings.ContainsRune(logged, unicode.ReplacementChar) {
		t.Errorf("the control character was not normalized before logging:\n%s", logged)
	}
}

func TestGetCampaignMetrics_PlatformErrorIsScrubbedBeforeLogging(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderMetaAds,
		PlatformCampaignID: "meta-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	// Models Meta's non-Graph fallback, which puts the RAW response body into Message:
	// a control character followed by a body far longer than any useful diagnostic.
	raw := "meta api error: boom\nlevel=ERROR msg=forged " + strings.Repeat("x", 5000)
	disp := &metricsOnlyDispatcher{err: errors.New(raw)}
	s := newMetricsService(camp, disp)
	if _, err := s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	}); err == nil {
		t.Fatal("expected the platform failure to surface as an error")
	}

	logged := buf.String()
	if !strings.Contains(logged, "boom") {
		t.Fatalf("scrubbing dropped the diagnostic text entirely:\n%s", logged)
	}
	// The unbounded body must not reach the sink. 5000 x-runes would blow past this;
	// the whole record with a capped summary stays well under it.
	if len(logged) > 1000 {
		t.Errorf("the unbounded upstream body reached the log sink: record is %d bytes", len(logged))
	}
	if !strings.Contains(logged, "\\ufffd") && !strings.ContainsRune(logged, unicode.ReplacementChar) {
		t.Errorf("the control character was not normalized before logging:\n%s", logged)
	}
}

// TestGetCampaignMetrics_UnusableConnectionIs409 and its toggle twin pin the fix for a
// defect that credentials-first bootstrap made COMMON, not one it created. An account-less
// row was always storable: Goa's Required("account_id") was a presence check on the JSON
// KEY — the generated validator was `if body.AccountID == nil` — and the Go field is a plain
// string, so `"account_id": ""` satisfied it. The state was reachable but unintended, which
// is why its 503 went unexamined. Now the ordinary first state of a
// connection — credentials stored, account not yet chosen — reaches these handlers, and a
// 503 tells the caller "the platform did not respond, try later" about a platform that was
// never contacted and a condition that changes only when a human edits the connection.
//
// Asserting the STATUS, not just that an error occurred: the default arm below also
// errors, so a test that only checked for non-nil would pass against the bug.
//
// One test per handler. The two arms are near-identical prose in two different switches,
// which is exactly why a single test would leave the other one at 503.
func TestGetCampaignMetrics_UnusableConnectionIs409(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	disp := &metricsOnlyDispatcher{err: fmt.Errorf("no account id: %w: %w",
		domain.ErrConnectionNotUsable, domain.ErrAccountNotSelected)}
	s := newMetricsService(camp, disp)
	_, err := s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})

	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("want a 409 ConflictError, got %T: %v", err, err)
	}
	if conflict.Code != "409" {
		t.Errorf("code = %q, want 409", conflict.Code)
	}
	// The MESSAGE has to name the missing account, not just the status. ErrAccountNotSelected
	// is always wrapped alongside ErrConnectionNotUsable, so a broad match still produces a
	// 409 — the status alone cannot distinguish the fix from the bug.
	if !strings.Contains(conflict.Message, "no ad account selected") {
		t.Errorf("message = %q, want it to name the missing account specifically", conflict.Message)
	}
	assertNoAccountsEndpointPromised(t, conflict.Message)
	assertAccountNotSelectedLog(t, buf.String())
}

// A platform that answers successfully with no data is a 409, not the 503 default. For the
// email channel this is the ORDINARY state — Dispatch stages a draft and a human sends it —
// so the default would report an outage on a healthy integration for every read taken before
// the send.
func TestGetCampaignMetrics_NoDataInWindowIs409NotAnOutage(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderHubSpot,
		PlatformCampaignID: "4242", Status: model.CampaignStatusCreated, Version: 1,
	}
	disp := &metricsOnlyDispatcher{err: fmt.Errorf("get email metrics from hubspot: %w",
		domain.ErrNoMetricsInWindow)}
	s := newMetricsService(camp, disp)
	_, err := s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})

	var unavailable *briefs.ConnServiceUnavailableError
	if errors.As(err, &unavailable) {
		t.Fatalf("an empty window was reported as a platform outage: %v", err)
	}
	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("want a 409 ConflictError, got %T: %v", err, err)
	}
	// The three causes are indistinguishable upstream, so the message must not commit to one --
	// but on the email channel it says them in HubSpot's terms, leading with the unsent draft.
	if !strings.Contains(conflict.Message, "HubSpot has no send statistics for this email yet") {
		t.Errorf("message = %q, want the email channel's own wording", conflict.Message)
	}
	for _, cause := range []string{"unsent draft", "outside the selected window", "deleted in HubSpot"} {
		if !strings.Contains(conflict.Message, cause) {
			t.Errorf("message = %q, want it to still name the cause %q", conflict.Message, cause)
		}
	}
}

// The email counters reach the wire, and an ad platform's response still carries none. Both
// halves in one test because the second is what makes the first meaningful: an unconditional
// struct literal would populate email for every platform and pass a presence-only assertion.
func TestGetCampaignMetrics_EmailCountersAreRenderedOnlyForEmail(t *testing.T) {
	emailCamp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderHubSpot,
		PlatformCampaignID: "4242", Status: model.CampaignStatusCreated, Version: 1,
	}
	emailDisp := &metricsOnlyDispatcher{metrics: &model.CampaignMetrics{
		CampaignID: "c1", Impressions: 400, Clicks: 80,
		Email: &model.EmailMetrics{Sent: 1000, Delivered: 950, Opens: 400, Clicks: 80, Bounces: 50, Unsubscribes: 7},
	}}
	res, err := newMetricsService(emailCamp, emailDisp).GetCampaignMetrics(context.Background(),
		&briefs.GetCampaignMetricsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"})
	if err != nil {
		t.Fatalf("GetCampaignMetrics: %v", err)
	}
	if res.Email == nil {
		t.Fatal("the email counters were dropped from the response")
	}
	if res.Email.Delivered != 950 || res.Email.Unsubscribes != 7 {
		t.Errorf("email counters = %+v", res.Email)
	}

	adCamp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	adDisp := &metricsOnlyDispatcher{metrics: &model.CampaignMetrics{CampaignID: "c1", Impressions: 5}}
	adRes, err := newMetricsService(adCamp, adDisp).GetCampaignMetrics(context.Background(),
		&briefs.GetCampaignMetricsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"})
	if err != nil {
		t.Fatalf("GetCampaignMetrics (ad platform): %v", err)
	}
	if adRes.Email != nil {
		t.Errorf("an ad platform response carried email counters: %+v", adRes.Email)
	}
}

// TestGetCampaignMetrics_OtherUnusableCauseKeepsTheGeneralMessage is the contrast that makes
// the test above binding: an unusable connection for a DIFFERENT reason must still get the
// general message. Without this, moving the specific message onto the broad arm would pass
// both tests while telling an operator with rotted credentials to go pick an account.
func TestGetCampaignMetrics_OtherUnusableCauseKeepsTheGeneralMessage(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	disp := &metricsOnlyDispatcher{err: fmt.Errorf("bad blob: %w: %w",
		domain.ErrConnectionNotUsable, domain.ErrCredentialsIncomplete)}
	s := newMetricsService(camp, disp)
	_, err := s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})

	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("want a 409 ConflictError, got %T: %v", err, err)
	}
	if strings.Contains(conflict.Message, "no ad account selected") {
		t.Errorf("message = %q, want the general unusable-connection wording for a credential fault", conflict.Message)
	}
}

// A project with NO connection row is answered 404, not 503. Both were "the toggle failed"
// before, and the difference matters to the caller: 503 says retry, and no amount of retrying
// creates a connection. Reaching this arm means credsSource.resolve missed the project's own
// row AND the shared system account, so there is genuinely nothing to resolve.
// The 404 and 500 arms must sit ABOVE the general ErrConnectionNotUsable arm. Both sentinels
// CAN be wrapped alongside it, and a broad match placed first would swallow them — answering
// "repair this project's connection" for a project that has none, or for a key mismatch its
// admin cannot see.
//
// resolve() wraps them alone today, so this pins an ORDERING that is currently un-exercised by
// the other tests: it drives an error carrying BOTH sentinels, which only the arm order
// distinguishes.
// The METRICS half of the same classification. Both switches resolve credentials through the
// same credsSource, so the identical causes are reachable on both — and improving one while
// leaving its sibling on 503 would mean the same broken connection answered 404 on a toggle and
// "retry later" on a metrics read, which is worse than either answer alone because it makes the
// status code look arbitrary.
func TestGetCampaignMetrics_PermanentConnectionDefectsAreNot503(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		assert func(*testing.T, error)
	}{
		{
			name: "no connection row is 404",
			err:  fmt.Errorf("no google-ads connection configured for project cncf: %w", domain.ErrNotFound),
			assert: func(t *testing.T, err error) {
				var nf *briefs.NotFoundError
				if !errors.As(err, &nf) {
					t.Fatalf("want 404, got %T", err)
				}
			},
		},
		{
			name: "undecryptable credentials are 500",
			err:  fmt.Errorf("decrypt google-ads credentials: %w", domain.ErrCredentialDecryptionFailed),
			assert: func(t *testing.T, err error) {
				var ise *briefs.InternalServerError
				if !errors.As(err, &ise) {
					t.Fatalf("want 500, got %T", err)
				}
			},
		},
		{
			// Order, same as the toggle: both sentinels CAN be wrapped together, and the
			// general arm placed first would swallow the specific one.
			name: "not found wins over the general unusable arm",
			err:  fmt.Errorf("no connection: %w: %w", domain.ErrConnectionNotUsable, domain.ErrNotFound),
			assert: func(t *testing.T, err error) {
				var nf *briefs.NotFoundError
				if !errors.As(err, &nf) {
					t.Fatalf("the general arm swallowed it; got %T", err)
				}
			},
		},
		{
			// The metrics twin of the toggle's second ordering case. Without it the 500 arm's
			// POSITION is unpinned here — moving it below the general arm would leave the
			// suite green while the two switches silently diverged.
			name: "decryption failure wins over the general unusable arm",
			err:  fmt.Errorf("decrypt: %w: %w", domain.ErrConnectionNotUsable, domain.ErrCredentialDecryptionFailed),
			assert: func(t *testing.T, err error) {
				var ise *briefs.InternalServerError
				if !errors.As(err, &ise) {
					t.Fatalf("the general arm swallowed it; got %T", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			camp := &model.Campaign{
				ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
				PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
			}
			s := newMetricsService(camp, &metricsOnlyDispatcher{err: tc.err})
			window := "last_30_days"
			_, err := s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
				ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", Window: &window,
			})

			// The shared property first: none of these may be the retry-me answer.
			var unavailable *briefs.ConnServiceUnavailableError
			if errors.As(err, &unavailable) {
				t.Fatalf("%s is permanent; got a 503 telling the caller to retry: %v", tc.name, err)
			}
			tc.assert(t, err)
		})
	}
}

// TestGetCampaignMetrics_DecryptFailureLogsNoErrorText is the metrics twin of
// TestToggleCampaignStatus_DecryptFailureLogsNoErrorText.
//
// The two decrypt arms are separate switches that happen to log the same way, so the
// non-disclosure property holds on each of them independently — the toggle test cannot fail
// for a regression introduced here. Pinning only the returned TYPE on this path, as
// TestGetCampaignMetrics_PermanentConnectionDefectsAreNot503 does, would leave a metrics arm
// that reverted to logging `merr` green.
func TestGetCampaignMetrics_DecryptFailureLogsNoErrorText(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	// A hostile encryptor error, standing in for an implementation that quotes what it failed
	// on. Nothing resembling this may reach the log record.
	const leaked = "SUPERSECRETCIPHERTEXTBYTES"
	disp := &metricsOnlyDispatcher{err: fmt.Errorf("%w: aesgcm: open failed on %s",
		domain.ErrCredentialDecryptionFailed, leaked)}
	s := newMetricsService(camp, disp)
	window := "last_30_days"
	_, _ = s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", Window: &window,
	})

	if logged := buf.String(); strings.Contains(logged, leaked) {
		t.Errorf("the decryptor's error text reached the metrics log, so an Encryptor that "+
			"quotes ciphertext or key material would disclose it; safeErrSummary would NOT "+
			"prevent this — it normalises and truncates, it does not redact.\nlog: %s", logged)
	}
}

// TestGetCampaignMetrics_SystemRowDecryptFailureIsAttributedToTheSystemRow is the metrics twin
// of TestToggleCampaignStatus_SystemRowDecryptFailureIsAttributedToTheSystemRow, and pins the
// same attribution on the other switch: one corrupt LF system row is reachable from every
// project that falls back to it, so blaming the REQUESTER would read as a deployment-wide key
// problem rather than the single row it is.
func TestGetCampaignMetrics_SystemRowDecryptFailureIsAttributedToTheSystemRow(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	// The shape credsSource.resolve produces for a fallback failure: the origin sentinel wraps
	// the decrypt sentinel.
	disp := &metricsOnlyDispatcher{err: fmt.Errorf("%w: decrypt google-ads credentials: %w",
		domain.ErrSystemConnectionOrigin, domain.ErrCredentialDecryptionFailed)}
	s := newMetricsService(camp, disp)
	window := "last_30_days"
	_, _ = s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", Window: &window,
	})

	logged := buf.String()
	if !strings.Contains(logged, "project_id="+model.SystemProjectID) {
		t.Errorf("the failing row is the LF system row, but the metrics log blames the caller's "+
			"project; one corrupt system row would look like unrelated per-project failures."+
			"\nlog: %s", logged)
	}
	if !strings.Contains(logged, "requested_by_project_id=cncf") {
		t.Errorf("the requester must stay visible alongside the failing row.\nlog: %s", logged)
	}
}

func TestToggleCampaignStatus_SpecificArmsWinOverTheGeneralUnusableArm(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		assert func(*testing.T, error)
	}{
		{
			name: "not found beats unusable",
			err:  fmt.Errorf("no connection: %w: %w", domain.ErrConnectionNotUsable, domain.ErrNotFound),
			assert: func(t *testing.T, err error) {
				var nf *briefs.NotFoundError
				if !errors.As(err, &nf) {
					t.Fatalf("want 404, got %T: %v — the general arm swallowed it", err, err)
				}
			},
		},
		{
			name: "decryption failure beats unusable",
			err:  fmt.Errorf("decrypt: %w: %w", domain.ErrConnectionNotUsable, domain.ErrCredentialDecryptionFailed),
			assert: func(t *testing.T, err error) {
				var ise *briefs.InternalServerError
				if !errors.As(err, &ise) {
					t.Fatalf("want 500, got %T: %v — the general arm swallowed it", err, err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			camp := &model.Campaign{
				ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
				PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
			}
			s, _ := newToggleService(camp, &stubToggler{err: tc.err})
			im := "1"
			_, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
				ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunPaused,
			})
			tc.assert(t, err)
		})
	}
}

func TestToggleCampaignStatus_NoConnectionIs404(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	tog := &stubToggler{err: fmt.Errorf("no reddit-ads connection configured for project cncf: %w", domain.ErrNotFound)}
	s, _ := newToggleService(camp, tog)
	im := "1"
	_, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunPaused,
	})

	var notFound *briefs.NotFoundError
	if !errors.As(err, &notFound) {
		t.Fatalf("want a 404 NotFoundError, got %T: %v", err, err)
	}
	if notFound.Code != "404" {
		t.Errorf("code = %q, want 404", notFound.Code)
	}
	// "connect the platform", NOT "repair the connection" — 409 is the repair answer, and
	// sending someone to edit a row that does not exist is its own dead end.
	if !strings.Contains(notFound.Message, "no connection") {
		t.Errorf("message = %q, want it to say no connection exists", notFound.Message)
	}
}

// A credential blob that fails GCM authentication is permanent and NOT the caller's to fix: it
// means a wrong or rotated application key, or a corrupted row. Neither is repaired by
// reconnecting, so the message names an administrator rather than telling the project admin to
// try again.
//
// Answered 500, matching the system-connection arm's reasoning: a 409 tells the caller to repair
// THEIR connection, and an encryption-key mismatch is not a scope a project admin owns.
func TestToggleCampaignStatus_UndecryptableCredentialsIsNot503(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	tog := &stubToggler{err: fmt.Errorf("decrypt reddit-ads credentials: %w", domain.ErrCredentialDecryptionFailed)}
	s, _ := newToggleService(camp, tog)
	im := "1"
	_, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunPaused,
	})

	// The property that matters is that it is NOT the retry-me answer.
	var unavailable *briefs.ConnServiceUnavailableError
	if errors.As(err, &unavailable) {
		t.Fatalf("an undecryptable credential is permanent; got a 503 telling the caller to retry: %v", err)
	}
	var internal *briefs.InternalServerError
	if !errors.As(err, &internal) {
		t.Fatalf("want a 500 InternalServerError, got %T: %v", err, err)
	}
	if internal.Code != "500" {
		t.Errorf("code = %q, want 500", internal.Code)
	}
	// And it must NOT be a 409 either: that would tell a project admin to repair a connection
	// whose credentials are fine — the key is what is wrong, and they cannot see it.
	var conflict *briefs.ConflictError
	if errors.As(err, &conflict) {
		t.Errorf("an encryption-key mismatch is not the project's connection to repair; got a 409: %v", err)
	}
}

// TestToggleCampaignStatus_SystemRowDecryptFailureIsAttributedToTheSystemRow pins WHO the
// decrypt-failure log blames.
//
// A project with no connection of its own falls back to the LF system row, so a single corrupt
// system row is reachable from every such project. Logging the REQUESTER's project id would
// spread one row's failure across all of them and read as a deployment-wide key problem — the
// opposite of the single-row cause. The error carries ErrSystemConnectionOrigin for exactly this,
// and `requested_by_project_id` keeps the caller visible without owning the blame.
func TestToggleCampaignStatus_SystemRowDecryptFailureIsAttributedToTheSystemRow(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	// The shape credsSource.resolve produces for a fallback failure: the origin sentinel wraps
	// the decrypt sentinel.
	tog := &stubToggler{err: fmt.Errorf("%w: decrypt reddit-ads credentials: %w",
		domain.ErrSystemConnectionOrigin, domain.ErrCredentialDecryptionFailed)}
	s, _ := newToggleService(camp, tog)
	im := "1"
	_, _ = s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunPaused,
	})

	logged := buf.String()
	if !strings.Contains(logged, "project_id="+model.SystemProjectID) {
		t.Errorf("the failing row is the LF system row, but the log blames the caller's project; "+
			"one corrupt system row would look like unrelated per-project failures.\nlog: %s", logged)
	}
	if !strings.Contains(logged, "requested_by_project_id=cncf") {
		t.Errorf("the requester must stay visible alongside the failing row.\nlog: %s", logged)
	}
}

// TestToggleCampaignStatus_DecryptFailureLogsNoErrorText pins that the decrypt arm logs no
// error text at all.
//
// The chain on this arm ends in the `domain.Encryptor` implementation's own error, and that is
// an INTERFACE — what the error carries is not this package's to guarantee, and an implementation
// is free to quote the ciphertext or key material it failed on. `safeErrSummary` is not a
// defence: it replaces non-graphic runes and truncates to 200 characters, which makes arbitrary
// text safe to PRINT, not safe to DISCLOSE. Nothing is lost by dropping it — the classification
// is already decided, and the failing row and requester are logged.
func TestToggleCampaignStatus_DecryptFailureLogsNoErrorText(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	// A hostile encryptor error, standing in for an implementation that quotes what it failed
	// on. Nothing resembling this may reach the log record.
	const leaked = "SUPERSECRETCIPHERTEXTBYTES"
	tog := &stubToggler{err: fmt.Errorf("%w: aesgcm: open failed on %s", domain.ErrCredentialDecryptionFailed, leaked)}
	s, _ := newToggleService(camp, tog)
	im := "1"
	_, _ = s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunPaused,
	})

	if logged := buf.String(); strings.Contains(logged, leaked) {
		t.Errorf("the decryptor's error text reached the log, so an Encryptor that quotes "+
			"ciphertext or key material would disclose it; safeErrSummary would NOT prevent "+
			"this — it normalises and truncates, it does not redact.\nlog: %s", logged)
	}
}

func TestToggleCampaignStatus_UnusableConnectionIs409(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	tog := &stubToggler{err: fmt.Errorf("no account id: %w: %w",
		domain.ErrConnectionNotUsable, domain.ErrAccountNotSelected)}
	s, _ := newToggleService(camp, tog)
	im := "1"
	_, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunPaused,
	})

	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("want a 409 ConflictError, got %T: %v", err, err)
	}
	if conflict.Code != "409" {
		t.Errorf("code = %q, want 409", conflict.Code)
	}
	if !strings.Contains(conflict.Message, "no ad account selected") {
		t.Errorf("message = %q, want it to name the missing account specifically", conflict.Message)
	}
	assertNoAccountsEndpointPromised(t, conflict.Message)
	assertAccountNotSelectedLog(t, buf.String())
}

// TestToggleCampaignStatus_OtherUnusableCauseKeepsTheGeneralMessage is the toggle's half of
// the contrast — one per handler, because the two arms are near-identical prose in two
// different switches and a single test would leave the other one broad.
func TestToggleCampaignStatus_OtherUnusableCauseKeepsTheGeneralMessage(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	tog := &stubToggler{err: fmt.Errorf("inactive: %w: %w",
		domain.ErrConnectionNotUsable, domain.ErrConnectionInactive)}
	s, _ := newToggleService(camp, tog)
	im := "1"
	_, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunPaused,
	})

	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("want a 409 ConflictError, got %T: %v", err, err)
	}
	if strings.Contains(conflict.Message, "no ad account selected") {
		t.Errorf("message = %q, want the general unusable-connection wording for an inactive connection", conflict.Message)
	}
}

// assertNoAccountsEndpointPromised guards the remedy the 409 prescribes. Only Google Ads has
// an accounts endpoint (design/connection.go, list-google-ads-accounts); Reddit, X/Twitter and
// Microsoft Ads reach this same arm and have none. A message telling those callers to "choose
// one from the connection's accounts endpoint" sends them to a route that 404s, which is worse
// than no remedy at all — the caller reads it as a bug in the service rather than a value they
// have to supply. Saving the id directly works on every provider, so that is what it must say.
func assertNoAccountsEndpointPromised(t *testing.T, message string) {
	t.Helper()
	if strings.Contains(message, "accounts endpoint") {
		t.Errorf("message = %q promises an accounts endpoint, but only Google Ads has one: "+
			"every other provider reaching this arm would be sent to a route that does not exist", message)
	}
}

// assertAccountNotSelectedLog checks both halves of the logging contract on these arms:
// the fixed reason token IS present (an operator has to be able to tell "no account
// chosen" apart from "credentials rotted"), and the wrapped cause is NOT — one of the
// conditions behind ErrConnectionNotUsable is detected by decoding the DECRYPTED
// credential blob, so this vocabulary is the only thing these arms may log.
func assertAccountNotSelectedLog(t *testing.T, logged string) {
	t.Helper()
	if !strings.Contains(logged, "account_not_selected") {
		t.Errorf("log is missing the reason token, so the two unusable-connection causes are\n"+
			"indistinguishable to an operator:\n%s", logged)
	}
	if strings.Contains(logged, "no account id") {
		t.Errorf("the wrapped cause reached the log; only the fixed reason token may be logged\n"+
			"on this arm:\n%s", logged)
	}
}

// TestSystemConnectionDefectsPageAnOperatorNotTheProject is the test the previous round
// should have had. #93 moved the systemScoped TAG onto every caller; it did not give the tag
// an INSPECTOR outside account discovery, so metrics and toggle still matched the broad
// ErrConnectionNotUsable arm and answered a 409 reading "repair this project's connection"
// — to a caller who has no connection of their own and cannot address the LF system scope.
// That misdirection is the only reason the sentinel exists, so without this the tag was
// decorative on two of its three consumers.
//
// The mechanism worth naming: systemScoped WRAPS
// (`fmt.Errorf("%w: %w", ErrSystemConnectionNotUsable, err)`), so errors.Is still reports
// ErrConnectionNotUsable and ErrAccountNotSelected. Arm ORDER is the whole fix, which is why
// each case asserts the STATUS TYPE — a test that only checked "an error occurred" passes
// against the bug, since the broad arm errors too.
//
// Both defect classes are covered because they reach different arms: account-not-selected
// matches the specific arm, a credential fault the general one. Fixing only the arm your one
// test happens to hit is exactly the partial fix this PR is already correcting once.
func TestSystemConnectionDefectsPageAnOperatorNotTheProject(t *testing.T) {
	// systemErr builds what the dispatcher now actually returns for a system-owned row:
	// the origin tag wrapped AROUND the usability sentinels, not instead of them.
	systemErr := func(cause error) error {
		return fmt.Errorf("%w: %w", domain.ErrSystemConnectionNotUsable, cause)
	}

	for _, tc := range []struct {
		name  string
		cause error
	}{
		{
			"no account selected on the system row",
			fmt.Errorf("no account id: %w: %w", domain.ErrConnectionNotUsable, domain.ErrAccountNotSelected),
		},
		{
			"system row credentials are unusable",
			fmt.Errorf("bad blob: %w: %w", domain.ErrConnectionNotUsable, domain.ErrCredentialsIncomplete),
		},
	} {
		t.Run("metrics/"+tc.name, func(t *testing.T) {
			camp := &model.Campaign{
				ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
				PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
			}
			disp := &metricsOnlyDispatcher{err: systemErr(tc.cause)}
			s := newMetricsService(camp, disp)
			_, err := s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
				ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
			})

			var conflict *briefs.ConflictError
			if errors.As(err, &conflict) {
				t.Fatalf("got a 409 telling the caller to repair a connection they do not own: %q", conflict.Message)
			}
			var ise *briefs.InternalServerError
			if !errors.As(err, &ise) {
				t.Fatalf("want a 500 InternalServerError so an operator is paged, got %T: %v", err, err)
			}
			if ise.Code != "500" {
				t.Errorf("code = %q, want 500", ise.Code)
			}
			// The response must say nothing the caller could act on, because there is
			// nothing they can act on. Leaking the system scope into a project-facing
			// message would invite a support ticket against the wrong owner.
			if strings.Contains(ise.Message, "connection") {
				t.Errorf("message = %q, want it to point the caller at nothing they cannot fix", ise.Message)
			}
		})

		t.Run("toggle/"+tc.name, func(t *testing.T) {
			camp := &model.Campaign{
				ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderRedditAds,
				PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
			}
			tog := &stubToggler{err: systemErr(tc.cause)}
			s, _ := newToggleService(camp, tog)
			im := "1"
			_, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
				ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunPaused,
			})

			var conflict *briefs.ConflictError
			if errors.As(err, &conflict) {
				t.Fatalf("got a 409 telling the caller to repair a connection they do not own: %q", conflict.Message)
			}
			var ise *briefs.InternalServerError
			if !errors.As(err, &ise) {
				t.Fatalf("want a 500 InternalServerError so an operator is paged, got %T: %v", err, err)
			}
			if ise.Code != "500" {
				t.Errorf("code = %q, want 500", ise.Code)
			}
		})
	}
}

// TestProjectOwnedConnectionDefectsStillReachTheProject is the contrast that makes the test
// above binding. Without it, hoisting the system arm to match EVERY unusable connection would
// pass every assertion there while silently converting the ordinary "your credentials need
// attention" 409 — the actionable one, on the overwhelmingly common path — into an opaque 500.
func TestProjectOwnedConnectionDefectsStillReachTheProject(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	// No systemScoped tag: this project owns its connection.
	disp := &metricsOnlyDispatcher{err: fmt.Errorf("bad blob: %w: %w",
		domain.ErrConnectionNotUsable, domain.ErrCredentialsIncomplete)}
	s := newMetricsService(camp, disp)
	_, err := s.GetCampaignMetrics(context.Background(), &briefs.GetCampaignMetricsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})

	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("want the actionable 409 for a connection the project owns, got %T: %v", err, err)
	}
	if !strings.Contains(conflict.Message, "repair the connection") {
		t.Errorf("message = %q, want it to tell the owner to repair their connection", conflict.Message)
	}
}

// ---- GetCampaignSettings (LFXV2-3067) ------------------------------------

// settingsOnlyDispatcher implements PlatformDispatcher + SettingsReader, recording the
// campaign it was handed so a test can prove the handler did not mutate it.
type settingsOnlyDispatcher struct {
	readback *model.CampaignSettingsReadback
	err      error
	gotCamp  *model.Campaign
}

func (settingsOnlyDispatcher) Dispatch(_ context.Context, _ *model.CampaignBrief, _ model.Provider, _ json.RawMessage) (*model.Campaign, error) {
	return nil, errors.New("Dispatch should not be called in these tests")
}

func (d *settingsOnlyDispatcher) ReadSettings(_ context.Context, _ string, _ model.Provider, camp *model.Campaign) (*model.CampaignSettingsReadback, error) {
	d.gotCamp = camp
	return d.readback, d.err
}

// TestBriefService_GetCampaignSettings_ReportsUpstreamDivergence is the binding test at the
// service layer: the UPSTREAM value must reach the HTTP response, with a `diverged` verdict.
//
// Asserting only that a value came back would pass against a handler that echoed the row.
// "750.00" exists only on the upstream side.
func TestBriefService_GetCampaignSettings_ReportsUpstreamDivergence(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	recorded, upstream := "500.00", "750.00"
	rb := &model.CampaignSettingsReadback{
		CampaignID: "c1", PlatformCampaignID: "ga-1", Platform: model.ProviderGoogleAds,
		ReadAt: time.Now().UTC(),
		Fields: []model.CampaignSettingsField{
			model.CompareSettingsField("budget_amount", &recorded, &upstream),
		},
	}
	rb.SummariseSettings()
	s := newMetricsService(camp, &settingsOnlyDispatcher{readback: rb})

	res, err := s.GetCampaignSettings(context.Background(), &briefs.GetCampaignSettingsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})
	if err != nil {
		t.Fatalf("GetCampaignSettings: %v", err)
	}
	if len(res.Fields) != 1 {
		t.Fatalf("Fields = %d, want 1", len(res.Fields))
	}
	f := res.Fields[0]
	if f.Comparison != string(model.SettingsDiverged) {
		t.Errorf("comparison = %q, want diverged", f.Comparison)
	}
	if f.Upstream == nil || *f.Upstream != "750.00" {
		t.Errorf("upstream = %v, want 750.00 — the value the PLATFORM reported must reach the response", f.Upstream)
	}
	if f.Recorded == nil || *f.Recorded != "500.00" {
		t.Errorf("recorded = %v, want 500.00", f.Recorded)
	}
	if res.DivergedCount != 1 {
		t.Errorf("diverged_count = %d, want 1", res.DivergedCount)
	}
	if res.ReadAt == "" {
		t.Error("read_at is empty; a readback must say when it was observed")
	}
}

// TestBriefService_GetCampaignSettings_PersistsNothing pins the read-only doctrine at the
// SERVICE layer, where it was previously unpinned.
//
// The dispatch-layer test (TestGoogleAds_ReadSettings_DoesNotWriteBackOntoTheRow) proves the
// adapter does not mutate the campaign STRUCT it is handed. That is a different property from
// this one: a handler can leave the struct pristine and still persist the observation through
// the repository. A mutation that added an UpsertCampaign call to this handler survived the
// whole suite, which is what this test now kills.
//
// It matters because the row means "what this dispatch asked for". Persisting the observation
// would change the column's meaning from request to observation and erase the very thing the
// readback compares against — after one such write, every subsequent read reports `match` no
// matter how far the platform has drifted.
func TestBriefService_GetCampaignSettings_PersistsNothing(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	recorded, upstream := "500.00", "750.00"
	rb := &model.CampaignSettingsReadback{
		CampaignID: "c1", PlatformCampaignID: "ga-1", Platform: model.ProviderGoogleAds,
		ReadAt: time.Now().UTC(),
		Fields: []model.CampaignSettingsField{
			model.CompareSettingsField("budget_amount", &recorded, &upstream),
		},
	}
	rb.SummariseSettings()

	repo := newFakeBriefRepo()
	camps := &fakeCampaignRepo{byID: map[string]*model.Campaign{camp.ID: camp}}
	jobs := newFakeJobRepo()
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		camp.Platform: &settingsOnlyDispatcher{readback: rb},
	})
	s := NewBriefService(repo, camps, jobs, orch)

	if _, err := s.GetCampaignSettings(context.Background(), &briefs.GetCampaignSettingsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	}); err != nil {
		t.Fatalf("GetCampaignSettings: %v", err)
	}

	camps.mu.Lock()
	upserted, adopted := len(camps.upserted), len(camps.adopted)
	camps.mu.Unlock()
	if upserted != 0 {
		t.Errorf("the readback persisted %d campaign row(s) via UpsertCampaign; it must write NOTHING — "+
			"the row records what was REQUESTED, and writing the observation onto it erases what the readback compares against", upserted)
	}
	if adopted != 0 {
		t.Errorf("the readback persisted %d campaign row(s) via AdoptCampaign; it must write NOTHING", adopted)
	}
	// The struct handed to the dispatcher must also come back untouched in the compared
	// fields, so a future in-memory write cannot slip through this layer either.
	if camp.Status != model.CampaignStatusCreated || camp.Version != 1 {
		t.Errorf("campaign row was mutated in memory: status=%q version=%d, want created/1", camp.Status, camp.Version)
	}
}

// TestBriefService_GetCampaignSettings_UnknownStaysAbsentInTheResponse pins that an
// unreadable side survives to the wire as ABSENT (a nil the encoder omits) rather than as
// an empty string. An "" in the response would be indistinguishable from a real empty
// value and would read as a comparison that happened.
func TestBriefService_GetCampaignSettings_UnknownStaysAbsentInTheResponse(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	recorded := "500.00"
	rb := &model.CampaignSettingsReadback{
		CampaignID: "c1", PlatformCampaignID: "ga-1", Platform: model.ProviderGoogleAds,
		ReadAt: time.Now().UTC(),
		Fields: []model.CampaignSettingsField{
			model.CompareSettingsField("budget_amount", &recorded, nil),
		},
	}
	rb.SummariseSettings()
	s := newMetricsService(camp, &settingsOnlyDispatcher{readback: rb})

	res, err := s.GetCampaignSettings(context.Background(), &briefs.GetCampaignSettingsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})
	if err != nil {
		t.Fatalf("GetCampaignSettings: %v", err)
	}
	f := res.Fields[0]
	if f.Upstream != nil {
		t.Errorf("upstream = %q, want nil (absent) — an unread field must never be defaulted", *f.Upstream)
	}
	if f.Comparison != string(model.SettingsUnknown) {
		t.Errorf("comparison = %q, want unknown", f.Comparison)
	}
	if res.UnknownCount != 1 {
		t.Errorf("unknown_count = %d, want 1", res.UnknownCount)
	}
	if res.DivergedCount != 0 {
		t.Errorf("diverged_count = %d, want 0 — an unknown is not a divergence", res.DivergedCount)
	}
}

// TestBriefService_GetCampaignSettings_DoesNotPersistTheReadback pins design decision 1 at
// the service layer: the endpoint is read-only with respect to the stored row.
//
// It asserts on the REPOSITORY, not on the returned struct: a handler that wrote the
// observation back would leave the change in the repo even if it returned an untouched
// copy. Any update at all is the failure.
func TestBriefService_GetCampaignSettings_DoesNotPersistTheReadback(t *testing.T) {
	recordedBudget := 500.0
	bt := model.BudgetDaily
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
		CampaignName: "recorded name", BudgetAmount: &recordedBudget, BudgetType: &bt,
	}
	recorded, upstream := "500.00", "750.00"
	rb := &model.CampaignSettingsReadback{
		CampaignID: "c1", PlatformCampaignID: "ga-1", Platform: model.ProviderGoogleAds,
		ReadAt: time.Now().UTC(),
		Fields: []model.CampaignSettingsField{
			model.CompareSettingsField("budget_amount", &recorded, &upstream),
		},
	}
	rb.SummariseSettings()

	repo := newFakeBriefRepo()
	camps := &fakeCampaignRepo{byID: map[string]*model.Campaign{camp.ID: camp}}
	jobs := newFakeJobRepo()
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{
		camp.Platform: &settingsOnlyDispatcher{readback: rb},
	})
	s := NewBriefService(repo, camps, jobs, orch)

	if _, err := s.GetCampaignSettings(context.Background(), &briefs.GetCampaignSettingsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	}); err != nil {
		t.Fatalf("GetCampaignSettings: %v", err)
	}

	stored := camps.byID["c1"]
	if stored.BudgetAmount == nil || *stored.BudgetAmount != 500.0 {
		t.Errorf("stored BudgetAmount = %v, want 500 — the row records the REQUEST and must never be overwritten by an observation", stored.BudgetAmount)
	}
	if stored.CampaignName != "recorded name" {
		t.Errorf("stored CampaignName = %q, want %q", stored.CampaignName, "recorded name")
	}
	if stored.Version != 1 {
		t.Errorf("stored Version = %d, want 1 — a pure read must not bump the row's version", stored.Version)
	}
}

// TestBriefService_GetCampaignSettings_PlatformUnsupportedIs400: a platform with no
// SettingsReader wired is a clean, permanent "not supported", not an outage.
func TestBriefService_GetCampaignSettings_PlatformUnsupportedIs400(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	s := newMetricsService(camp, nonMetricsDispatcher{})
	_, err := s.GetCampaignSettings(context.Background(), &briefs.GetCampaignSettingsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})
	var bad *briefs.BadRequestError
	if !errors.As(err, &bad) {
		t.Fatalf("expected a BadRequestError (400), got %T: %v", err, err)
	}
}

// TestBriefService_GetCampaignSettings_NotProvisionedIs409: a row with no upstream id has
// no counterpart to compare against, and the platform is never contacted.
func TestBriefService_GetCampaignSettings_NotProvisionedIs409(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "", Status: "pending", Version: 1,
	}
	s := newMetricsService(camp, &settingsOnlyDispatcher{})
	_, err := s.GetCampaignSettings(context.Background(), &briefs.GetCampaignSettingsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})
	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected a ConflictError (409), got %T: %v", err, err)
	}
}

// TestBriefService_GetCampaignSettings_AbsentUpstreamIs404: the platform answered and holds
// no such campaign. That must not fall into the 503 default, which would tell an operator
// to retry a read that will keep succeeding at reporting nothing.
func TestBriefService_GetCampaignSettings_AbsentUpstreamIs404(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	s := newMetricsService(camp, &settingsOnlyDispatcher{err: domain.ErrPlatformCampaignAbsent})
	_, err := s.GetCampaignSettings(context.Background(), &briefs.GetCampaignSettingsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})
	var nf *briefs.NotFoundError
	if !errors.As(err, &nf) {
		t.Fatalf("expected a NotFoundError (404) when the platform holds no such campaign, got %T: %v", err, err)
	}
}

// TestBriefService_GetCampaignSettings_AccountMismatchIs409: reading under a re-pointed
// connection could return another campaign's configuration, which would be reported as a
// divergence of THIS campaign. Refused, and actionable.
func TestBriefService_GetCampaignSettings_AccountMismatchIs409(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	s := newMetricsService(camp, &settingsOnlyDispatcher{err: domain.ErrCampaignAccountMismatch})
	_, err := s.GetCampaignSettings(context.Background(), &briefs.GetCampaignSettingsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})
	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected a ConflictError (409), got %T: %v", err, err)
	}
}

// TestBriefService_GetCampaignSettings_ResponseValidationFailureIsNotAConnectivityClaim
// pins that the 503 default does not diagnose the network.
//
// The fallback is reached by TWO different classes of failure, and only one of them is a
// transport problem. Pre-contact failures — a refused dial, a timeout, a 5xx — genuinely mean
// the platform could not be reached. But every RESPONSE-VALIDATION refusal in
// campaign_settings.go arrives here too: more than one row for a unique id, a row whose two
// identity fields disagree, an id filter the platform did not honour, mutually exclusive
// budget amounts, a period contradicting its amount, an unparseable budget, a duplicate JSON
// key. Those are cases where the platform WAS reached and answered — the answer just could not
// be trusted.
//
// Telling an operator "the platform could not be reached" for those sends them to check
// connectivity, credentials and Google's status page, none of which is the fault. Worse, this
// endpoint's whole purpose is to report what the platform says, so a response this service
// refused to read is a finding, not an outage. The message must stay accurate for BOTH classes.
//
// The error here is a response-validation refusal spelled exactly as the client spells it,
// carrying no transport error underneath, so a message claiming unreachability is false on
// its face.
func TestBriefService_GetCampaignSettings_ResponseValidationFailureIsNotAConnectivityClaim(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	validationErr := errors.New("google-ads campaign settings: expected at most 1 row for campaign ga-1, got 2; refusing to trust this response")
	s := newMetricsService(camp, &settingsOnlyDispatcher{err: validationErr})
	_, err := s.GetCampaignSettings(context.Background(), &briefs.GetCampaignSettingsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})
	var unavailable *briefs.ConnServiceUnavailableError
	if !errors.As(err, &unavailable) {
		t.Fatalf("expected a ServiceUnavailable (503), got %T: %v", err, err)
	}
	if strings.Contains(unavailable.Message, "could not be reached") {
		t.Errorf("503 message = %q; the platform WAS reached and answered here — the response "+
			"could not be trusted. Claiming unreachability gives the operator a false "+
			"connectivity diagnosis and sends them to check a network that is fine",
			unavailable.Message)
	}
}

// TestBriefService_GetCampaignSettings_PlatformFailureIs503: an unclassified upstream
// failure is the retryable default.
func TestBriefService_GetCampaignSettings_PlatformFailureIs503(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	s := newMetricsService(camp, &settingsOnlyDispatcher{err: errors.New("google ads 500")})
	_, err := s.GetCampaignSettings(context.Background(), &briefs.GetCampaignSettingsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})
	var unavailable *briefs.ConnServiceUnavailableError
	if !errors.As(err, &unavailable) {
		t.Fatalf("expected a ServiceUnavailable (503), got %T: %v", err, err)
	}
}

// TestBriefService_GetCampaignSettings_NoConnectionIs404: no connection row for this
// project and provider, and no shared system account either. PERMANENT — nothing exists to
// retry against, so it must not be the 503 default.
func TestBriefService_GetCampaignSettings_NoConnectionIs404(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	s := newMetricsService(camp, &settingsOnlyDispatcher{err: domain.ErrNotFound})
	_, err := s.GetCampaignSettings(context.Background(), &briefs.GetCampaignSettingsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})
	var nf *briefs.NotFoundError
	if !errors.As(err, &nf) {
		t.Fatalf("expected a NotFoundError (404), got %T: %v", err, err)
	}
}

// TestGetCampaignSettings_PermanentConnectionDefectsAreNot503 pins the ORDER of the
// settings handler's error switch, which several of its own comments call load-bearing but
// which nothing pinned.
//
// Five sentinels here are wrapped ALONGSIDE a broader one — systemScoped wraps rather than
// replaces, and ErrAccountNotSelected always travels with ErrConnectionNotUsable — so a
// general arm placed first silently swallows the specific one. Every arm below stays green
// if the switch is reordered UNLESS the ordering cases are present, which is why they are.
// The consequence of a swallow is not cosmetic: the caller gets told to repair a connection
// they do not own, or to wait for a defect that will never clear.
func TestGetCampaignSettings_PermanentConnectionDefectsAreNot503(t *testing.T) {
	wantConflict := func(t *testing.T, err error) {
		t.Helper()
		var c *briefs.ConflictError
		if !errors.As(err, &c) {
			t.Fatalf("want 409, got %T: %v", err, err)
		}
	}
	wantInternal := func(t *testing.T, err error) {
		t.Helper()
		var ise *briefs.InternalServerError
		if !errors.As(err, &ise) {
			t.Fatalf("want 500, got %T: %v", err, err)
		}
	}
	for _, tc := range []struct {
		name   string
		err    error
		assert func(*testing.T, error)
	}{
		{
			name:   "unknown provenance is 409",
			err:    fmt.Errorf("no customer recorded: %w", domain.ErrCampaignProvenanceUnknown),
			assert: wantConflict,
		},
		{
			// The connection IS the recorded account, so the account-mismatch message
			// ("reconnect the original account") would be unactionable; this has its own
			// fixed message telling the operator to re-dispatch, with no ids or account text.
			name: "an upstream identity mismatch is 409 with a re-dispatch remedy",
			err:  fmt.Errorf("meta reports campaign 555 under act_999: %w", domain.ErrCampaignUpstreamIdentityMismatch),
			assert: func(t *testing.T, err error) {
				var c *briefs.ConflictError
				if !errors.As(err, &c) {
					t.Fatalf("want 409, got %T: %v", err, err)
				}
				if !strings.Contains(c.Message, "re-dispatch") || strings.Contains(c.Message, "reconnect") ||
					strings.Contains(c.Message, "555") || strings.Contains(c.Message, "act_999") {
					t.Fatalf("message = %q, want the fixed re-dispatch remedy with no upstream text", c.Message)
				}
			},
		},
		{
			name:   "no ad account selected is 409",
			err:    fmt.Errorf("no account: %w: %w", domain.ErrConnectionNotUsable, domain.ErrAccountNotSelected),
			assert: wantConflict,
		},
		{
			name:   "a generally unusable connection is 409",
			err:    fmt.Errorf("inactive: %w", domain.ErrConnectionNotUsable),
			assert: wantConflict,
		},
		{
			name:   "an unusable LF system connection is 500",
			err:    fmt.Errorf("system row: %w", domain.ErrSystemConnectionNotUsable),
			assert: wantInternal,
		},
		{
			name:   "undecryptable credentials are 500",
			err:    fmt.Errorf("decrypt: %w", domain.ErrCredentialDecryptionFailed),
			assert: wantInternal,
		},
		{
			// ORDERING. ErrAccountNotSelected is always wrapped alongside
			// ErrConnectionNotUsable, so the general 409 arm placed first would swallow it and
			// blame credentials that are fine.
			name: "account-not-selected wins over the general unusable arm",
			err:  fmt.Errorf("no account: %w: %w", domain.ErrConnectionNotUsable, domain.ErrAccountNotSelected),
			assert: func(t *testing.T, err error) {
				var c *briefs.ConflictError
				if !errors.As(err, &c) {
					t.Fatalf("want 409, got %T", err)
				}
				if !strings.Contains(c.Message, "no ad account selected") {
					t.Fatalf("the general arm swallowed the specific one; message = %q", c.Message)
				}
			},
		},
		{
			// ORDERING. systemScoped WRAPS, so errors.Is still reports ErrConnectionNotUsable
			// here. A broad match first would answer 409 "repair this project's connection"
			// for a project that has none — the misdirection the sentinel exists to prevent.
			name:   "system-connection wins over the general unusable arm",
			err:    fmt.Errorf("system: %w: %w", domain.ErrConnectionNotUsable, domain.ErrSystemConnectionNotUsable),
			assert: wantInternal,
		},
		{
			// ORDERING. resolveExisting reports a missing LF system row as
			// errors.Join(ErrSystemConnectionMissing, ErrNotFound), so the ErrNotFound arm
			// matches it too and wins if placed first. Under force-system mode the project's
			// own connection is exactly what is ignored, so a 404 "connect it before reading
			// settings" is advice the caller cannot act on, and the operator who must install
			// the LF row is never paged. GetCampaignMetrics and ToggleCampaignStatus both
			// answer 500 here; the settings readback must not disagree with its siblings about
			// who owns the repair. Asserting the STATUS CLASS, not the message text.
			name: "missing LF system connection wins over the not-found arm",
			err:  errors.Join(domain.ErrSystemConnectionMissing, domain.ErrNotFound),
			assert: func(t *testing.T, err error) {
				var nf *briefs.NotFoundError
				if errors.As(err, &nf) {
					t.Fatalf("a missing LF SYSTEM row answered 404 %q — that tells the caller to connect a project connection which force-system mode ignores, and pages nobody who can install the LF row", nf.Message)
				}
				var ise *briefs.InternalServerError
				if !errors.As(err, &ise) {
					t.Fatalf("want 500 for an operator-owned defect, got %T: %v", err, err)
				}
			},
		},
		{
			// ORDERING. ErrNotFound must not fall into the general unusable arm: there is no
			// connection to repair, so 409 "reconnect it" names a resource that does not exist.
			name: "not-found wins over the general unusable arm",
			err:  fmt.Errorf("absent: %w: %w", domain.ErrConnectionNotUsable, domain.ErrNotFound),
			assert: func(t *testing.T, err error) {
				var nf *briefs.NotFoundError
				if !errors.As(err, &nf) {
					t.Fatalf("the general arm swallowed it; got %T", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			camp := &model.Campaign{
				ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
				PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
			}
			s := newMetricsService(camp, &settingsOnlyDispatcher{err: tc.err})
			_, err := s.GetCampaignSettings(context.Background(), &briefs.GetCampaignSettingsPayload{
				ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
			})
			if err == nil {
				t.Fatal("expected an error")
			}
			tc.assert(t, err)
		})
	}
}

// TestGetCampaignSettings_SystemOriginAttributesTheCredentialFailureToTheSystemRow pins the
// one branch inside the 500 arm that changes what gets LOGGED rather than what is returned:
// a corrupt LF system row is ONE row, and attributing it to the requesting project would
// scatter the same defect across every project that fell back to it.
func TestGetCampaignSettings_SystemOriginAttributesTheCredentialFailureToTheSystemRow(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
		PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	err := fmt.Errorf("decrypt: %w: %w", domain.ErrCredentialDecryptionFailed, domain.ErrSystemConnectionOrigin)
	s := newMetricsService(camp, &settingsOnlyDispatcher{err: err})
	_, gerr := s.GetCampaignSettings(context.Background(), &briefs.GetCampaignSettingsPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1",
	})
	var ise *briefs.InternalServerError
	if !errors.As(gerr, &ise) {
		t.Fatalf("want 500, got %T: %v", gerr, gerr)
	}
	// The client-facing message must stay generic whichever row failed — which row it was is
	// an operator's diagnosis, not an API consumer's.
	if ise.Message != "campaign settings could not be read" {
		t.Errorf("message = %q, want the generic one", ise.Message)
	}
}

// TestDeleteBrief_ScrubsWizardSessionPersonalData pins the retention half of the delete.
//
// ArchiveBrief is a SOFT delete, and it touches only the brief row. The wizard's sessions for
// that brief carry `chat_history` -- free text the user typed -- plus `created_by`/`updated_by`
// actor blobs, and nothing else in the service ever removes them: there is no TTL on the table,
// no purge job, and no other deletion path. Without this, an operator who deletes a brief to
// remove its content leaves every word of it behind indefinitely, with the UI showing the brief
// as gone.
//
// The scrub is scoped by project AND brief for the same reason the reads are: a scrub keyed on
// the brief alone would wipe another tenant's sessions if brief ids ever collide across
// projects, and that is unrecoverable -- there is no undo for a cleared column.
func TestDeleteBrief_ScrubsWizardSessionPersonalData(t *testing.T) {
	ctx := context.Background()
	repo := newFakeBriefRepo()
	s := newIndexTestBriefService(repo)
	sessions := newFakeWizardSessionRepo()
	s.SetWizardBackend(sessions, nil, nil)

	created, err := s.CreateBrief(ctx, &briefs.CreateBriefPayload{
		ProjectID: "cncf",
		Brief:     &briefs.BriefInput{EventSlug: "kubecon-eu-2026"},
	})
	if err != nil {
		t.Fatalf("CreateBrief: %v", err)
	}

	actor := &model.Actor{}
	victim, err := sessions.CreateSession(ctx, &model.WizardSession{
		ProjectID:   "cncf",
		BriefID:     created.ID,
		ChatHistory: json.RawMessage(`[{"role":"user","content":"my unpublished keynote"}]`),
		CreatedBy:   actor,
		UpdatedBy:   actor,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// A session on a DIFFERENT brief, same project. If the scrub were keyed on the project
	// alone it would take this one too, destroying data for a brief nobody deleted.
	bystander, err := sessions.CreateSession(ctx, &model.WizardSession{
		ProjectID:   "cncf",
		BriefID:     "another-brief",
		ChatHistory: json.RawMessage(`[{"role":"user","content":"unrelated"}]`),
		CreatedBy:   actor,
	})
	if err != nil {
		t.Fatalf("CreateSession (bystander): %v", err)
	}

	if derr := s.DeleteBrief(ctx, &briefs.DeleteBriefPayload{
		ProjectID: "cncf", BriefID: created.ID,
	}); derr != nil {
		t.Fatalf("DeleteBrief: %v", derr)
	}

	got, err := sessions.GetSession(ctx, "cncf", created.ID, victim.ID)
	if err != nil {
		t.Fatalf("GetSession after delete: %v", err)
	}
	if len(got.ChatHistory) != 0 {
		t.Errorf("chat_history survived the delete: %s -- the user's typed content is retained forever", got.ChatHistory)
	}
	if got.CreatedBy != nil || got.UpdatedBy != nil {
		t.Errorf("actor blobs survived the delete (created_by=%v updated_by=%v)", got.CreatedBy, got.UpdatedBy)
	}

	other, err := sessions.GetSession(ctx, "cncf", "another-brief", bystander.ID)
	if err != nil {
		t.Fatalf("GetSession (bystander): %v", err)
	}
	if len(other.ChatHistory) == 0 {
		t.Error("the scrub took a session belonging to a brief that was NOT deleted")
	}
}

// TestDeleteBrief_SurvivesAScrubFailure pins the scrub as BEST-EFFORT. The brief is already
// archived by the time it runs, so returning the scrub's error would report a failure for a
// delete that did happen -- and leave the operator retrying a delete that can never succeed.
func TestDeleteBrief_SurvivesAScrubFailure(t *testing.T) {
	ctx := context.Background()
	repo := newFakeBriefRepo()
	s := newIndexTestBriefService(repo)
	sessions := newFakeWizardSessionRepo()
	sessions.scrubE = errors.New("boom")
	s.SetWizardBackend(sessions, nil, nil)

	created, err := s.CreateBrief(ctx, &briefs.CreateBriefPayload{
		ProjectID: "cncf",
		Brief:     &briefs.BriefInput{EventSlug: "kubecon-eu-2026"},
	})
	if err != nil {
		t.Fatalf("CreateBrief: %v", err)
	}

	if derr := s.DeleteBrief(ctx, &briefs.DeleteBriefPayload{
		ProjectID: "cncf", BriefID: created.ID,
	}); derr != nil {
		t.Fatalf("a failed scrub must not fail the delete, got %v", derr)
	}
}

// TestDeleteBrief_WithNoWizardBackendStillDeletes pins the nil-guard: the wizard backend is
// late-bound and may be unwired (cold start, or a deployment without it), and a delete must not
// nil-panic there.
func TestDeleteBrief_WithNoWizardBackendStillDeletes(t *testing.T) {
	ctx := context.Background()
	repo := newFakeBriefRepo()
	s := newIndexTestBriefService(repo)

	created, err := s.CreateBrief(ctx, &briefs.CreateBriefPayload{
		ProjectID: "cncf",
		Brief:     &briefs.BriefInput{EventSlug: "kubecon-eu-2026"},
	})
	if err != nil {
		t.Fatalf("CreateBrief: %v", err)
	}

	if derr := s.DeleteBrief(ctx, &briefs.DeleteBriefPayload{
		ProjectID: "cncf", BriefID: created.ID,
	}); derr != nil {
		t.Fatalf("DeleteBrief with no wizard backend: %v", derr)
	}
}

// TestDeleteBrief_AFailedScrubIsRetriedByReDeleting pins the RECOVERY path for the retention
// scrub.
//
// The scrub is best-effort, so a cancelled request or a transient database error leaves the
// personal data in place. There is no purge job and no TTL, so the only way back is to issue
// the delete again -- and that only works because the scrub runs even when ArchiveBrief answers
// ErrNotFound. The archive's status guard makes an already-archived brief answer ErrNotFound
// forever, so returning on it would strand the data permanently: every retry would stop before
// reaching the scrub, while the API reported the brief as already deleted.
func TestDeleteBrief_AFailedScrubIsRetriedByReDeleting(t *testing.T) {
	ctx := context.Background()
	repo := newFakeBriefRepo()
	s := newIndexTestBriefService(repo)
	sessions := newFakeWizardSessionRepo()
	s.SetWizardBackend(sessions, nil, nil)

	created, err := s.CreateBrief(ctx, &briefs.CreateBriefPayload{
		ProjectID: "cncf",
		Brief:     &briefs.BriefInput{EventSlug: "kubecon-eu-2026"},
	})
	if err != nil {
		t.Fatalf("CreateBrief: %v", err)
	}

	actor := &model.Actor{}
	session, err := sessions.CreateSession(ctx, &model.WizardSession{
		ProjectID:   "cncf",
		BriefID:     created.ID,
		ChatHistory: json.RawMessage(`[{"role":"user","content":"my unpublished keynote"}]`),
		CreatedBy:   actor,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// First delete: the archive lands, the scrub fails.
	sessions.scrubE = errors.New("connection reset")
	if derr := s.DeleteBrief(ctx, &briefs.DeleteBriefPayload{
		ProjectID: "cncf", BriefID: created.ID,
	}); derr != nil {
		t.Fatalf("a failed scrub must not fail the delete, got %v", derr)
	}
	stranded, err := sessions.GetSession(ctx, "cncf", created.ID, session.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if len(stranded.ChatHistory) == 0 {
		t.Fatal("fixture precondition: the scrub was supposed to fail, so the data must still be here")
	}

	// The operator re-issues the delete. The brief is already archived, so the archive answers
	// ErrNotFound -- and the scrub must still run.
	sessions.scrubE = nil
	derr := s.DeleteBrief(ctx, &briefs.DeleteBriefPayload{ProjectID: "cncf", BriefID: created.ID})
	if derr == nil {
		t.Error("re-deleting an archived brief should still report 404 to the caller")
	}

	recovered, err := sessions.GetSession(ctx, "cncf", created.ID, session.ID)
	if err != nil {
		t.Fatalf("GetSession after retry: %v", err)
	}
	if len(recovered.ChatHistory) != 0 {
		t.Errorf("chat_history = %s -- a scrub that failed once can never be retried, so the data is stranded forever",
			recovered.ChatHistory)
	}
}

// TestDeleteBrief_ATransientArchiveFailureDoesNotScrub pins the scrub against destroying the
// work of a brief that is still LIVE.
//
// The scrub runs on two outcomes -- the archive succeeded, or it reported ErrNotFound (the
// retry path for an already-archived brief). It must NOT run on any other error. A rolled-back
// transaction or a dropped connection leaves the brief live: the caller sees the delete fail
// and goes on using it. Scrubbing there would clear the transcript, the operator's guidance and
// the generated bodies of a brief nobody deleted, and nothing would report it -- the operator
// would simply find the wizard work gone.
//
// ErrNotFound is the only archive failure that PROVES the brief is not live, which is why it is
// the only one that authorises the side effect.
func TestDeleteBrief_ATransientArchiveFailureDoesNotScrub(t *testing.T) {
	ctx := context.Background()
	repo := newFakeBriefRepo()
	s := newIndexTestBriefService(repo)
	sessions := newFakeWizardSessionRepo()
	s.SetWizardBackend(sessions, nil, nil)

	created, err := s.CreateBrief(ctx, &briefs.CreateBriefPayload{
		ProjectID: "cncf",
		Brief:     &briefs.BriefInput{EventSlug: "kubecon-eu-2026"},
	})
	if err != nil {
		t.Fatalf("CreateBrief: %v", err)
	}

	session, err := sessions.CreateSession(ctx, &model.WizardSession{
		ProjectID:   "cncf",
		BriefID:     created.ID,
		ChatHistory: json.RawMessage(`[{"role":"user","content":"my unpublished keynote"}]`),
		PlanResult:  json.RawMessage(`{"extra_context":"write it for sponsors"}`),
		CreatedBy:   &model.Actor{},
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	repo.archiveErr = errors.New("connection reset by peer")
	if derr := s.DeleteBrief(ctx, &briefs.DeleteBriefPayload{
		ProjectID: "cncf", BriefID: created.ID,
	}); derr == nil {
		t.Fatal("a failed archive must be reported to the caller")
	}

	// The brief is still live, so its wizard work must be untouched.
	got, err := sessions.GetSession(ctx, "cncf", created.ID, session.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if len(got.ChatHistory) == 0 {
		t.Error("chat_history was scrubbed although the delete FAILED and the brief is still live")
	}
	if len(got.PlanResult) == 0 {
		t.Error("plan_result was scrubbed although the delete FAILED and the brief is still live")
	}
	if got.CreatedBy == nil {
		t.Error("created_by was cleared although the delete FAILED and the brief is still live")
	}
}

// TestMapBriefErr_ABTestUnsupportedSendTypeIsAReasonedConflict pins the contract the front end
// keys on.
//
// The BFF shows no upstream text for a rejected create -- it replaces every definite 4xx with
// one generic sentence -- so the ONLY way it can tell "your A/B test cannot be built on this
// template" from any other rejection is this 409's `reason`. The slug is therefore the contract
// and is pinned literally; it must also differ from the plain "already exists" 409 that carries
// no reason, or the two would be indistinguishable again.
//
// The message reaches the caller, so it is asserted free of anything source-specific: the
// sentinel can be wrapped with a source email id on its way up, and none of it may leak.
func TestMapBriefErr_ABTestUnsupportedSendTypeIsAReasonedConflict(t *testing.T) {
	wrapped := fmt.Errorf("source email 555 sends by recipients' time zone: %w", domain.ErrABTestUnsupportedSendType)

	var conflict *briefs.ConflictError
	if !errors.As(mapBriefErr(wrapped), &conflict) {
		t.Fatalf("mapBriefErr(%v) is not a *briefs.ConflictError", wrapped)
	}
	if conflict.Code != "409" {
		t.Errorf("code = %q, want 409", conflict.Code)
	}
	if conflict.Reason == nil {
		t.Fatal("no reason on the A/B refusal: the front end has nothing but prose to tell it from any other 409")
	}
	if *conflict.Reason != "ab_test_unsupported_send_type" {
		t.Errorf("reason = %q, want %q -- this slug is the part clients are promised, so renaming it breaks them silently",
			*conflict.Reason, "ab_test_unsupported_send_type")
	}
	if !strings.Contains(conflict.Message, "A/B testing") || !strings.Contains(conflict.Message, "time zone") {
		t.Errorf("message %q does not say what was refused", conflict.Message)
	}
	if strings.Contains(conflict.Message, "555") {
		t.Errorf("message %q leaks the wrapped source email id", conflict.Message)
	}

	// The generic conflict has no reason; if it ever gained this one, the two would merge.
	var generic *briefs.ConflictError
	if !errors.As(mapBriefErr(domain.ErrConflict), &generic) {
		t.Fatal("mapBriefErr(ErrConflict) is not a *briefs.ConflictError")
	}
	if generic.Reason != nil {
		t.Errorf("the plain conflict carries reason %q, which would make it indistinguishable from the A/B refusal", *generic.Reason)
	}
}

// abPreflightHarness is an approved email brief served by an orchestrator whose HubSpot
// dispatcher has the create pre-check, so CreateCampaigns can be driven end to end through the
// synchronous seam the guard lives at.
func abPreflightHarness(t *testing.T, stub *preflightStub) (*BriefService, *fakeJobRepo) {
	t.Helper()
	repo := newFakeBriefRepo()
	repo.briefs[briefKey("cncf", "b1")] = &model.CampaignBrief{
		ID: "b1", ProjectID: "cncf", EventSlug: "kubecon-eu-2026",
		DeliveryType: model.DeliveryEmail, Stage: "CFP Launch",
		Status: model.BriefApproved, Version: 1,
	}
	camps := &fakeCampaignRepo{}
	jobs := newFakeJobRepo()
	orch := NewOrchestrator(camps, jobs, map[model.Provider]PlatformDispatcher{model.ProviderHubSpot: stub})
	t.Cleanup(func() { _ = orch.Shutdown(context.Background(), time.Second) })
	return NewBriefService(repo, camps, jobs, orch), jobs
}

func createHubSpotCampaign(s *BriefService) (*briefs.JobCreateResponse, error) {
	return s.CreateCampaigns(context.Background(), &briefs.CreateCampaignsPayload{
		ProjectID: "cncf", BriefID: "b1",
		Input: &briefs.CampaignCreateInput{
			Platforms: []string{"hubspot"},
			Config:    map[string]any{"hubspotConfig": map[string]any{"sourceEmailId": "555", "abTestEnabled": true}},
		},
	})
}

// TestBriefService_CreateCampaigns_RefusesAnUnsatisfiableABTestBeforeAnyJobExists is the guard at
// the seam it was placed for. Dispatch runs after the 202 and reports every failure as one opaque
// job error, so a time-zone template with an A/B test could only ever surface as a silently
// single email. Refused here, the caller gets a typed 409 and -- the part that matters for a
// retry -- nothing was created: no job row, no dispatch.
func TestBriefService_CreateCampaigns_RefusesAnUnsatisfiableABTestBeforeAnyJobExists(t *testing.T) {
	stub := &preflightStub{err: ErrABTestUnsupportedSendType}
	s, jobs := abPreflightHarness(t, stub)

	_, err := createHubSpotCampaign(s)

	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("CreateCampaigns err = %v (%T), want *briefs.ConflictError", err, err)
	}
	if conflict.Reason == nil || *conflict.Reason != "ab_test_unsupported_send_type" {
		t.Errorf("reason = %v, want ab_test_unsupported_send_type", conflict.Reason)
	}
	if stub.calls != 1 {
		t.Errorf("pre-check calls = %d, want 1", stub.calls)
	}

	jobs.mu.Lock()
	created := len(jobs.jobs)
	jobs.mu.Unlock()
	if created != 0 {
		t.Errorf("a refused create left %d job row(s); the refusal must happen before anything exists", created)
	}
	if n := stub.dispatchCount(); n != 0 {
		t.Errorf("a refused create dispatched %d time(s), want 0", n)
	}
}

// The pre-check sees the brief the create is for, so a check that depends on it (X's tweet text
// composed with the brief's destination URL, #564) can refuse synchronously too.
func TestBriefService_CreateCampaigns_PreCheckSeesTheBrief(t *testing.T) {
	stub := &preflightStub{err: ErrABTestUnsupportedSendType}
	s, _ := abPreflightHarness(t, stub)

	_, _ = createHubSpotCampaign(s)

	if stub.gotBrief == nil || stub.gotBrief.ID != "b1" || stub.gotBrief.ProjectID != "cncf" {
		t.Fatalf("pre-check brief = %+v, want brief b1 of cncf", stub.gotBrief)
	}
}

// The other half of the contract: a pre-check that merely could not run must not stop the
// create, and it must have inspected the SAME config the dispatch then receives -- a pre-check
// reading different input than Dispatch would approve or refuse requests that were never made.
func TestBriefService_CreateCampaigns_APreCheckThatCannotRunDoesNotBlockTheCreate(t *testing.T) {
	stub := &preflightStub{err: errors.New("hubspot is unreachable")}
	s, jobs := abPreflightHarness(t, stub)

	res, err := createHubSpotCampaign(s)
	if err != nil {
		t.Fatalf("CreateCampaigns = %v, want the create to proceed when the pre-check could not run", err)
	}
	if res == nil || res.JobID == "" {
		t.Fatalf("CreateCampaigns returned %+v, want an accepted job", res)
	}
	if stub.calls != 1 {
		t.Errorf("pre-check calls = %d, want 1 (the failure must come from a real call, not a skip)", stub.calls)
	}

	waitForTerminal(t, jobs, res.JobID)

	if n := stub.dispatchCount(); n != 1 {
		t.Fatalf("dispatches = %d, want 1", n)
	}
	if string(stub.gotConfig) != string(stub.dispatchedWith()) {
		t.Errorf("the pre-check inspected config %s but Dispatch received %s", stub.gotConfig, stub.dispatchedWith())
	}
	if !strings.Contains(string(stub.gotConfig), `"abTestEnabled":true`) {
		t.Errorf("pre-check config %s does not carry the caller's A/B flag", stub.gotConfig)
	}
}

// TestBriefService_GetJob_LostClaimReconcileIsPolled is the poll-path half of the lost-claim
// contract. The id-less lost-claim message sends the caller to "the identifiers recorded in the
// stored job result", so GET .../jobs/{jobId} must return them: the job result is produced by a
// real dispatch (an id-less partial whose claim is lost) and read back through GetJob, which
// before this decoded only the original PlatformResult fields and dropped `reconcile`.
func TestBriefService_GetJob_LostClaimReconcileIsPolled(t *testing.T) {
	jobs := newFakeJobRepo()
	orch := NewOrchestrator(&lostClaimCampaignRepo{}, jobs, map[model.Provider]PlatformDispatcher{
		model.ProviderLinkedInAds: idLessPartialDispatcher{},
	})
	brief := &model.CampaignBrief{ID: "b1", ProjectID: "cncf"}
	id, _ := orch.Start(context.Background(), brief, brief.Version, []model.Provider{model.ProviderLinkedInAds}, nil)
	j := waitForTerminal(t, jobs, id)

	s := getJobTestService(&model.CampaignJob{ID: "j1", BriefID: "b1", Status: j.Status, Result: j.Result})
	resp, err := s.GetJob(context.Background(), &briefs.GetJobPayload{ProjectID: "cncf", JobID: "j1"})
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if len(resp.Result) != 1 {
		t.Fatalf("results = %d, want 1", len(resp.Result))
	}
	pr := resp.Result[0]
	if pr.CampaignID != nil {
		t.Errorf("campaign_id = %q, want none for an id-less partial", *pr.CampaignID)
	}
	got := map[string][]string{}
	var keys []string
	for _, r := range pr.Reconcile {
		got[r.Key] = r.Values
		keys = append(keys, r.Key)
	}
	for k, v := range map[string]string{
		"campaignGroupId": "grp-id-7", "campaignGroupName": "grp-name-7",
		"campaignName": "camp-name-7", "accountId": "acct-7",
	} {
		if vs := got[k]; len(vs) != 1 || vs[0] != v {
			t.Errorf("polled reconcile[%s] = %v, want [%s] (keys %v)", k, vs, v, keys)
		}
	}
	if _, ok := got["status"]; ok {
		t.Errorf("polled reconcile carries status; the list holds identifiers only (keys %v)", keys)
	}
	if !sort.StringsAreSorted(keys) {
		t.Errorf("polled reconcile keys %v are not sorted; two polls must render identically", keys)
	}
}

// The poll mapping keeps the stored shapes: a list stays a list, a keyed map stays entries, and a
// truncation flag folds into its identifier instead of becoming an entry of its own.
func TestReconcileIdentifiersMapsEveryStoredShape(t *testing.T) {
	stored := map[string]json.RawMessage{
		"campaignName":              json.RawMessage(`"n"`),
		"creativeAssetIds":          json.RawMessage(`["a1","a2"]`),
		"creativeAssetIdsTruncated": json.RawMessage(`true`),
		"imageUrns":                 json.RawMessage(`{"asset-1":"urn:li:image:1"}`),
		"unknownShape":              json.RawMessage(`42`),
	}
	got := reconcileIdentifiers(stored)
	if len(got) != 3 {
		t.Fatalf("identifiers = %d, want 3 (the flag folds in, the unknown shape is skipped): %+v", len(got), got)
	}
	byKey := map[string]*briefs.ReconcileIdentifier{}
	for _, r := range got {
		byKey[r.Key] = r
	}
	if r := byKey["creativeAssetIds"]; r == nil || len(r.Values) != 2 || r.Truncated == nil || !*r.Truncated {
		t.Errorf("creativeAssetIds = %+v, want both values and truncated=true", r)
	}
	if r := byKey["imageUrns"]; r == nil || r.Entries["asset-1"] != "urn:li:image:1" || r.Values != nil {
		t.Errorf("imageUrns = %+v, want entries only", r)
	}
	if r := byKey["campaignName"]; r == nil || len(r.Values) != 1 || r.Values[0] != "n" || r.Truncated != nil {
		t.Errorf("campaignName = %+v, want [n] and no truncated flag", r)
	}
}

// A capped reconcile list says so on the poll, so a caller never reads a prefix as the whole set.
func TestBriefService_GetJob_ReconcileTruncatedIsPolled(t *testing.T) {
	resultJSON, err := json.Marshal([]platformResult{{
		Platform: "meta-ads", Error: lostClaimNoIDResultError,
		Reconcile: map[string]any{"Ads[0].AdID": "ad-1"}, ReconcileTruncated: true,
	}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := getJobTestService(&model.CampaignJob{ID: "j1", BriefID: "b1", Status: model.JobFailed, Result: resultJSON})
	resp, err := s.GetJob(context.Background(), &briefs.GetJobPayload{ProjectID: "cncf", JobID: "j1"})
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	pr := resp.Result[0]
	if pr.ReconcileTruncated == nil || !*pr.ReconcileTruncated {
		t.Errorf("reconcile_truncated = %v, want true", pr.ReconcileTruncated)
	}
	if len(pr.Reconcile) != 1 || pr.Reconcile[0].Key != "Ads[0].AdID" {
		t.Errorf("reconcile = %+v, want the one stored identifier", pr.Reconcile)
	}
}

// conversion_value and roas are carried through the campaign-scoped route as the adapter's
// POINTERS. The case that matters most is a zero-spend window, where the adapter withholds
// roas while still reporting a MEASURED zero value: the response must keep those two states
// apart rather than flattening the absent roas into a 0 that reads as "earned nothing".
func TestBriefService_GetCampaignMetrics_ConversionValueAndRoasPassThrough(t *testing.T) {
	row := func(t *testing.T, value, roas *float64) *briefs.CampaignMetrics {
		t.Helper()
		camp := &model.Campaign{
			ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderGoogleAds,
			PlatformCampaignID: "ga-1", Status: model.CampaignStatusCreated, Version: 1,
		}
		disp := &metricsOnlyDispatcher{metrics: &model.CampaignMetrics{
			CampaignID: "ga-1", Window: model.MetricsWindowLast30Days,
			Impressions: 100, Clicks: 10, CostMicros: 25_000_000, Ctr: 0.1,
			// A reported total: since #175 value and roas ride only with one.
			Conversions:     func() *float64 { v := 1.0; return &v }(),
			ConversionValue: value, Roas: roas,
		}}
		res, err := newMetricsService(camp, disp).GetCampaignMetrics(context.Background(),
			&briefs.GetCampaignMetricsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"})
		if err != nil {
			t.Fatalf("GetCampaignMetrics: %v", err)
		}
		return res
	}

	value, roas := 60.0, 2.4
	if got := row(t, &value, &roas); got.ConversionValue == nil || *got.ConversionValue != 60 ||
		got.Roas == nil || *got.Roas != 2.4 {
		t.Errorf("conversion_value=%v roas=%v, want 60 and 2.4 carried through unchanged",
			got.ConversionValue, got.Roas)
	}

	zero := 0.0
	got := row(t, &zero, nil)
	if got.ConversionValue == nil || *got.ConversionValue != 0 {
		t.Errorf("conversion_value = %v, want a MEASURED 0, not an absence", got.ConversionValue)
	}
	if got.Roas != nil {
		t.Errorf("roas = %v for a withheld return; an undefined ratio became a measurement", *got.Roas)
	}

	if got := row(t, nil, nil); got.ConversionValue != nil || got.Roas != nil {
		t.Errorf("conversion_value=%v roas=%v for a platform that reports neither, want both absent",
			got.ConversionValue, got.Roas)
	}
}

// #175 on the campaign-scoped route, which maps CampaignMetrics separately from the brief-wide
// one: the status is reported, and a non-reported status never carries a total.
func TestBriefService_GetCampaignMetrics_ConversionsStatus(t *testing.T) {
	camp := &model.Campaign{
		ID: "c1", ProjectID: "cncf", BriefID: "b1", Platform: model.ProviderLinkedInAds,
		PlatformCampaignID: "li-1", Status: model.CampaignStatusCreated, Version: 1,
	}
	zero := 0.0
	for _, tc := range []struct {
		m          *model.CampaignMetrics
		wantStatus string
		wantTotal  bool
	}{
		{&model.CampaignMetrics{Clicks: 0, ConversionsStatus: model.ConversionsNoConversions}, "no_conversions", false},
		{&model.CampaignMetrics{Clicks: 80, Conversions: &zero, ConversionsStatus: model.ConversionsIncomplete}, "incomplete", false},
		{&model.CampaignMetrics{Clicks: 80, ConversionsStatus: model.ConversionsUnavailable}, "unavailable", false},
		{&model.CampaignMetrics{Clicks: 80, Conversions: &zero, ConversionsStatus: model.ConversionsReported}, "reported", true},
	} {
		res, err := newMetricsService(camp, &metricsOnlyDispatcher{metrics: tc.m}).GetCampaignMetrics(context.Background(),
			&briefs.GetCampaignMetricsPayload{ProjectID: "cncf", BriefID: "b1", CampaignID: "c1"})
		if err != nil {
			t.Fatalf("GetCampaignMetrics: %v", err)
		}
		if res.ConversionsStatus != tc.wantStatus {
			t.Errorf("conversions_status = %q, want %q", res.ConversionsStatus, tc.wantStatus)
		}
		if (res.Conversions != nil) != tc.wantTotal {
			t.Errorf("status %q: conversions = %v, want a total only with reported", tc.wantStatus, res.Conversions)
		}
	}
}
