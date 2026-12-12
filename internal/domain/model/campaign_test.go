// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"context"
	"go/ast"
	"go/doc"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

func TestJobStatus_Terminal(t *testing.T) {
	terminal := map[JobStatus]bool{
		JobQueued:    false,
		JobRunning:   false,
		JobSucceeded: true,
		JobPartial:   true,
		JobFailed:    true,
	}
	for s, want := range terminal {
		if got := s.Terminal(); got != want {
			t.Errorf("%s.Terminal() = %v, want %v", s, got, want)
		}
	}

	// This expectation table IS the classification, so it must cover the whole vocabulary.
	// Consumers derive their status lists from AllJobStatuses (the retention prune's
	// allow-list among them); a status added to that list without a line above would be
	// unclassified here while every consumer silently started iterating it.
	if len(terminal) != len(AllJobStatuses) {
		t.Errorf("the expectation table covers %d statuses but the vocabulary has %d: %v",
			len(terminal), len(AllJobStatuses), AllJobStatuses)
	}
	for _, s := range AllJobStatuses {
		if _, ok := terminal[s]; !ok {
			t.Errorf("%q is in AllJobStatuses but unclassified here: every status must be "+
				"deliberately declared terminal or non-terminal, because the retention "+
				"prune deletes on the answer", s)
		}
	}
}

// TestDeliveryType_Valid mirrors TestProgramType_Valid for the surface a brief was authored for.
//
// Worth pinning even though nothing in production branches on Valid() today: under 000030 the
// delivery type is part of a brief's unique key, so an accepted-but-wrong value does not merely
// mislabel a row -- it decides WHICH brief that row is. The empty string is explicitly invalid: it
// is the zero value a caller reaches by forgetting the field, and CreateBrief maps that to
// paid-marketing before the write rather than treating it as a surface in its own right.
func TestDeliveryType_Valid(t *testing.T) {
	for _, d := range []DeliveryType{DeliveryPaidMarketing, DeliveryEmail} {
		if !d.Valid() {
			t.Errorf("%s.Valid() = false, want true", d)
		}
	}
	for _, bad := range []DeliveryType{"", "e-mail", "Email", "paid", "paid_marketing"} {
		if bad.Valid() {
			t.Errorf("DeliveryType(%q).Valid() = true, want false", bad)
		}
	}
}

func TestProgramType_Valid(t *testing.T) {
	for _, p := range []ProgramType{ProgramEvents, ProgramEducation, ProgramMembership} {
		if !p.Valid() {
			t.Errorf("%s.Valid() = false, want true", p)
		}
	}
	if ProgramType("webinar").Valid() {
		t.Error(`ProgramType("webinar").Valid() = true, want false`)
	}
}

// TestCampaignStatusNeedsReconciliation pins this named-marker predicate over the WHOLE
// status vocabulary. It is no longer what the DELETE guard calls directly (see
// TestCampaignStatusDeletable below) but the two must stay complementary over every
// KNOWN status, so both are pinned.
func TestCampaignStatusNeedsReconciliation(t *testing.T) {
	needs := map[string]bool{
		// Unresolved — the row and the ad platform may disagree and this string is the
		// only record of how.
		CampaignStatusPending:      true,
		CampaignStatusGroupCreated: true,
		CampaignStatusUnconfirmed:  true,
		// Settled outcomes. created_degraded is deliberately deletable: the campaign WAS
		// fully created upstream, so the row is a complete record and retiring it loses
		// nothing. It is still not TOGGLEABLE — the two predicates differ here on purpose.
		CampaignStatusCreated:         false,
		CampaignStatusCreatedDegraded: false,
		CampaignStatusDeleted:         false,
		CampaignRunActive:             false,
		CampaignRunPaused:             false,
	}
	for status, want := range needs {
		if got := CampaignStatusNeedsReconciliation(status); got != want {
			t.Errorf("CampaignStatusNeedsReconciliation(%q) = %v, want %v", status, got, want)
		}
	}

	// This predicate itself still reads as "not a named unresolved marker" for an unknown
	// status — that is fine for NeedsReconciliation in isolation. It is exactly why the
	// DELETE guard does NOT call this function (or its negation) directly: see
	// TestCampaignStatusDeletable, which pins the opposite default for the same input.
	if CampaignStatusNeedsReconciliation("something_new") {
		t.Error(`CampaignStatusNeedsReconciliation("something_new") = true, want false`)
	}

	// created_degraded is the one status where the two predicates MUST disagree. If a
	// future edit collapses them into one helper, this catches it.
	if CampaignStatusToggleable(CampaignStatusCreatedDegraded) {
		t.Error("created_degraded must not be toggleable (a sub-step still needs reconciliation)")
	}
	if CampaignStatusNeedsReconciliation(CampaignStatusCreatedDegraded) {
		t.Error("created_degraded must be deletable: it was fully created upstream, so the row is a complete record")
	}
}

// TestCampaignStatusDeletable pins the predicate the DELETE guard actually calls
// (internal/infrastructure/postgres/campaign_repo.go), over the WHOLE status vocabulary
// plus an unrecognized status.
//
// The bug this predicate fixed: the guard previously called
// CampaignStatusNeedsReconciliation and refused only the statuses that function names.
// campaigns.status is unconstrained TEXT, so any status this repo has never seen — a
// typo, a future addition, upstream drift — fell through NeedsReconciliation as false
// and was silently treated as deletable. CampaignStatusDeletable is instead an explicit
// WHITELIST of settled, complete states, so an unrecognized status fails CLOSED (not
// deletable) rather than open. That is the one assertion this test cannot skip.
func TestCampaignStatusDeletable(t *testing.T) {
	deletable := map[string]bool{
		// Unresolved reconciliation markers — never deletable. The 'pending' row in
		// particular is load-bearing beyond this guard: because a dispatch claim can
		// never be soft-deleted, a re-dispatch after a delete always finds the claim
		// INSERT — not the upsert's INSERT arm — stamping created_by. See
		// claimCampaignDispatchQuery and orchestrator.dispatchPlatform.
		CampaignStatusPending:      false,
		CampaignStatusGroupCreated: false,
		CampaignStatusUnconfirmed:  false,
		// Settled outcomes.
		CampaignStatusCreated:         true,
		CampaignStatusCreatedDegraded: true,
		CampaignRunActive:             true,
		CampaignRunPaused:             true,
		// 'deleted' is handled by an earlier, separate guard in the repo (a second DELETE
		// reads as 404) and is intentionally excluded from this whitelist: the repo never
		// reaches CampaignStatusDeletable for an already-deleted row, so it must not read
		// as re-deletable if that ordering ever changes.
		CampaignStatusDeleted: false,
	}
	for status, want := range deletable {
		if got := CampaignStatusDeletable(status); got != want {
			t.Errorf("CampaignStatusDeletable(%q) = %v, want %v", status, got, want)
		}
	}

	// The whole point of the whitelist: an unrecognized status must fail CLOSED.
	if CampaignStatusDeletable("something_new") {
		t.Error(`CampaignStatusDeletable("something_new") = true, want false — an unknown status must not be treated as deletable`)
	}
}

// TestCampaignAbandonable pins which rows abandon-campaign may retire (#774): only an unresolved
// row whose claiming job has finished, or was pruned (the retention sweep deletes terminal jobs
// only). Every job status is classified from AllJobStatuses, so a status added later fails here
// until it is placed deliberately.
func TestCampaignAbandonable(t *testing.T) {
	finished := map[JobStatus]bool{JobQueued: false, JobRunning: false, JobSucceeded: true, JobPartial: true, JobFailed: true}
	for _, js := range AllJobStatuses {
		want, ok := finished[js]
		if !ok {
			t.Fatalf("job status %q is not classified for abandoning", js)
		}
		for _, status := range []string{CampaignStatusPending, CampaignStatusGroupCreated, CampaignStatusUnconfirmed} {
			s := js
			if got := CampaignAbandonable(status, true, &s); got != want {
				t.Errorf("CampaignAbandonable(%q, job %q) = %v, want %v", status, js, got, want)
			}
		}
	}
	if !CampaignAbandonable(CampaignStatusPending, true, nil) {
		t.Error("a pending row whose job was pruned must be abandonable: only terminal jobs are pruned")
	}
	if CampaignAbandonable(CampaignStatusPending, false, nil) {
		t.Error("a pending row with no job id must not be abandonable: nothing proves no dispatch owns it")
	}
	failed := JobFailed
	for _, status := range []string{CampaignStatusCreated, CampaignStatusCreatedDegraded, CampaignRunActive, CampaignRunPaused, CampaignStatusDeleted, "something_new"} {
		if CampaignAbandonable(status, true, &failed) {
			t.Errorf("CampaignAbandonable(%q) = true, want false: only an unresolved row is abandoned; a settled one is deleted", status)
		}
	}
}

// TestCompareSettingsField_AbsentIsNeverAMatch is the rule the whole readback rests on: a
// verdict of `match` requires BOTH sides to have been read. Absence on either side is
// `unknown`, because agreement asserted from an observation nobody made is a fabricated
// "they match" — the exact failure this capability exists to prevent.
func TestCompareSettingsField_AbsentIsNeverAMatch(t *testing.T) {
	v := "500.00"
	cases := []struct {
		name     string
		recorded *string
		upstream *string
		want     SettingsComparison
	}{
		{"both absent", nil, nil, SettingsUnknown},
		{"recorded only", &v, nil, SettingsUnknown},
		{"upstream only", nil, &v, SettingsUnknown},
		{"both present and equal", &v, &v, SettingsMatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := CompareSettingsField("budget_amount", tc.recorded, tc.upstream)
			if got.Comparison != tc.want {
				t.Errorf("Comparison = %q, want %q", got.Comparison, tc.want)
			}
		})
	}
}

// TestCompareSettingsField_DifferentValuesDiverge pins the positive case: two values that
// were both read and differ is the finding an operator acts on.
func TestCompareSettingsField_DifferentValuesDiverge(t *testing.T) {
	a, b := "500.00", "750.00"
	got := CompareSettingsField("budget_amount", &a, &b)
	if got.Comparison != SettingsDiverged {
		t.Errorf("Comparison = %q, want %q", got.Comparison, SettingsDiverged)
	}
	// Both sides must survive into the field: a report that says "diverged" without showing
	// what differs is not actionable.
	if got.Recorded == nil || *got.Recorded != a || got.Upstream == nil || *got.Upstream != b {
		t.Errorf("field = %+v, want both sides preserved", got)
	}
}

// TestSummariseSettings_UnknownIsNotCountedAsDivergedOrMatched pins that the two counts
// stay separate. Folding `unknown` into either would report a number an operator would
// act on as if it had been observed.
func TestSummariseSettings_UnknownIsNotCountedAsDivergedOrMatched(t *testing.T) {
	a, b := "500.00", "750.00"
	rb := &CampaignSettingsReadback{Fields: []CampaignSettingsField{
		CompareSettingsField("budget_amount", &a, &b),  // diverged
		CompareSettingsField("budget_type", &a, &a),    // match
		CompareSettingsField("campaign_name", &a, nil), // unknown
		CompareSettingsField("status", nil, &b),        // unknown
	}}
	rb.SummariseSettings()
	if rb.DivergedCount != 1 {
		t.Errorf("DivergedCount = %d, want 1", rb.DivergedCount)
	}
	if rb.UnknownCount != 2 {
		t.Errorf("UnknownCount = %d, want 2", rb.UnknownCount)
	}
}

// TestSummariseSettings_IsIdempotent: the counts are derived from Fields, so summarising
// twice must not double them. A caller cannot be expected to know it may only be called once.
func TestSummariseSettings_IsIdempotent(t *testing.T) {
	a, b := "1", "2"
	rb := &CampaignSettingsReadback{Fields: []CampaignSettingsField{
		CompareSettingsField("budget_amount", &a, &b),
		CompareSettingsField("campaign_name", nil, nil),
	}}
	rb.SummariseSettings()
	first := [2]int{rb.DivergedCount, rb.UnknownCount}
	rb.SummariseSettings()
	if second := [2]int{rb.DivergedCount, rb.UnknownCount}; first != second {
		t.Errorf("counts changed on a second call: %v then %v", first, second)
	}
}

// Go binds a CONTIGUOUS comment block to whatever declaration it abuts, so inserting a type
// between an existing doc comment and its struct silently re-attaches the whole comment to the
// newcomer — and leaves the original undocumented. That is what happened here: LocalCampaignRef
// was inserted after ProjectCampaignScope's prose, so a security-relevant explanation of the
// shared-customer invariant became LocalCampaignRef's doc comment.
//
// Parsed with go/doc rather than grepped, because the defect is about ATTACHMENT: the text is
// present either way, and only the parser knows which declaration owns it.
func TestDocCommentsAreAttachedToTheirOwnTypes(t *testing.T) {
	fset := token.NewFileSet()

	// os.ReadDir + parser.ParseFile replaces the deprecated parser.ParseDir, and
	// doc.NewFromFiles replaces doc.New (which required the deprecated *ast.Package).
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read model package dir: %v", err)
	}
	var astFiles []*ast.File
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") {
			continue
		}
		f, parseErr := parser.ParseFile(fset, name, nil, parser.ParseComments)
		if parseErr != nil {
			t.Fatalf("parse %s: %v", name, parseErr)
		}
		astFiles = append(astFiles, f)
	}
	docPkg, err := doc.NewFromFiles(fset, astFiles, ".", doc.AllDecls)
	if err != nil {
		t.Fatalf("build doc package: %v", err)
	}

	// Each type's own name must appear in its own doc comment. Not a style rule — it is the
	// cheapest signal that the comment belongs to the declaration it sits above, which is
	// exactly what a misplaced insertion breaks.
	for _, want := range []string{"ProjectCampaignScope", "LocalCampaignRef", "PlatformCampaignRef"} {
		var found *doc.Type
		for _, typ := range docPkg.Types {
			if typ.Name == want {
				found = typ
				break
			}
		}
		if found == nil {
			t.Errorf("type %s not found — renamed or removed without updating this guard", want)
			continue
		}
		if strings.TrimSpace(found.Doc) == "" {
			t.Errorf("%s has NO doc comment; a type inserted above it may have absorbed one", want)
			continue
		}
		if !strings.Contains(found.Doc, want) {
			t.Errorf("%s's doc comment does not name it, so it probably belongs to another type:\n%s", want, found.Doc)
		}
	}
}

// Slot 1 must compose exactly the suffix every campaign had before slot versions existed:
// retries and name-based reconciliation of those campaigns match on it. Later slots extend it.
func TestSlotNameSuffix(t *testing.T) {
	for _, tc := range []struct {
		slot int
		want string
	}{
		{0, "brief-1"}, // unset normalizes to the first slot
		{FirstSlotVersion, "brief-1"},
		{2, "brief-1-2"},
		{10, "brief-1-10"},
	} {
		if got := SlotNameSuffix("brief-1", tc.slot); got != tc.want {
			t.Errorf("SlotNameSuffix(brief-1, %d) = %q, want %q", tc.slot, got, tc.want)
		}
	}
}

// A context without a slot version means the first slot — that is what every dispatch path
// that predates slot versions passes, and it must keep composing the names it always did.
func TestDispatchSlotVersionDefaultsToTheFirstSlot(t *testing.T) {
	if got := DispatchSlotVersion(context.Background()); got != FirstSlotVersion {
		t.Errorf("DispatchSlotVersion(empty ctx) = %d, want %d", got, FirstSlotVersion)
	}
	if got := DispatchSlotVersion(WithDispatchSlotVersion(context.Background(), 3)); got != 3 {
		t.Errorf("DispatchSlotVersion round trip = %d, want 3", got)
	}
	if got := DispatchSlotVersion(WithDispatchSlotVersion(context.Background(), 0)); got != FirstSlotVersion {
		t.Errorf("DispatchSlotVersion(0) = %d, want it normalized to %d", got, FirstSlotVersion)
	}
}

// TestUncomparableSettingsField_IsAlwaysUnknownWithBothSides pins that the companion constructor
// can never produce a verdict of its own: even two EQUAL sides are `unknown`, so it cannot be
// used to fabricate a match or a divergence, and both observed values are kept for the operator.
func TestUncomparableSettingsField_IsAlwaysUnknownWithBothSides(t *testing.T) {
	a, b := "2026-08-01", "2026-08-02"
	for _, pair := range [][2]*string{{&a, &b}, {&a, &a}, {nil, &b}, {&a, nil}} {
		f := UncomparableSettingsField("start_date", pair[0], pair[1])
		if f.Comparison != SettingsUnknown || f.Recorded != pair[0] || f.Upstream != pair[1] || f.Field != "start_date" {
			t.Fatalf("UncomparableSettingsField(%v, %v) = %+v", pair[0], pair[1], f)
		}
	}
}

// TestResolvedConversionsStatus pins the channel-wide #175 rules applied in one place: the
// fallback for an adapter that sets no status, the zero-click reclassification, the downgrade of
// a total-less `reported`, and that ReportedConversions publishes a total only with `reported`.
func TestResolvedConversionsStatus(t *testing.T) {
	zero, two := 0.0, 2.0
	cases := []struct {
		name  string
		m     *CampaignMetrics
		want  ConversionsStatus
		total bool
	}{
		{"nil metrics", nil, ConversionsUnavailable, false},
		{"no status, no total", &CampaignMetrics{Clicks: 80}, ConversionsUnavailable, false},
		{"no status, a total", &CampaignMetrics{Clicks: 80, Conversions: &zero}, ConversionsReported, true},
		{"no status, zero total, zero clicks (Google no-rows)", &CampaignMetrics{Conversions: &zero}, ConversionsNoConversions, false},
		{"reported, zero total, zero clicks", &CampaignMetrics{Conversions: &zero, ConversionsStatus: ConversionsReported}, ConversionsNoConversions, false},
		{"reported, conversion without clicks (view-through)", &CampaignMetrics{Conversions: &two, ConversionsStatus: ConversionsReported}, ConversionsReported, true},
		{"reported without a total", &CampaignMetrics{Clicks: 80, ConversionsStatus: ConversionsReported}, ConversionsUnavailable, false},
		{"incomplete with a stray total", &CampaignMetrics{Clicks: 80, Conversions: &zero, ConversionsStatus: ConversionsIncomplete}, ConversionsIncomplete, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.m.ResolvedConversionsStatus(); got != tc.want {
				t.Errorf("ResolvedConversionsStatus = %q, want %q", got, tc.want)
			}
			if got := tc.m.ReportedConversions(); (got != nil) != tc.total {
				t.Errorf("ReportedConversions = %v, want a total = %v", got, tc.total)
			}
		})
	}
}

// conversion_value and roas ride with the total (#175 review): beside a status that publishes no
// total — a Google no-rows window reclassified to no_conversions, an incomplete read — they are
// withheld too.
func TestReportedConversionValueAndRoasFollowTheStatus(t *testing.T) {
	zero, value, roas := 0.0, 120.0, 2.4
	quiet := &CampaignMetrics{Conversions: &zero, ConversionValue: &zero}
	if quiet.ReportedConversionValue() != nil || quiet.ReportedRoas() != nil {
		t.Error("a zero-click no_conversions window must not publish a conversion value or roas")
	}
	incomplete := &CampaignMetrics{Clicks: 80, Conversions: &zero, ConversionValue: &value, Roas: &roas, ConversionsStatus: ConversionsIncomplete}
	if incomplete.ReportedConversionValue() != nil || incomplete.ReportedRoas() != nil {
		t.Error("an incomplete read must not publish a conversion value or roas")
	}
	two := 2.0
	reported := &CampaignMetrics{Clicks: 80, Conversions: &two, ConversionValue: &value, Roas: &roas}
	if v := reported.ReportedConversionValue(); v == nil || *v != 120 {
		t.Errorf("ReportedConversionValue = %v, want 120", v)
	}
	if r := reported.ReportedRoas(); r == nil || *r != 2.4 {
		t.Errorf("ReportedRoas = %v, want 2.4", r)
	}
}

// The multi-campaign allowlists hold exactly the platforms whose upstream names are unique per
// slot version AND carry the stage: Microsoft (cs-1), Google (cs-2), Reddit and Meta (cs-3),
// LinkedIn and X (cs-4) — every ad platform. They move together — a platform allowed a second
// campaign but refused labels (or the reverse) would leave ss offering a create the service
// refuses — and HubSpot, which clones an email under the same name, stays out.
func TestMultiCampaignAllowlists(t *testing.T) {
	want := map[Provider]bool{
		ProviderMicrosoftAds: true, ProviderGoogleAds: true, ProviderRedditAds: true, ProviderMetaAds: true,
		ProviderLinkedInAds: true, ProviderTwitterAds: true,
	}
	for _, p := range AllProviders() {
		if got := ProviderSupportsSlotVersions(p); got != want[p] {
			t.Errorf("ProviderSupportsSlotVersions(%s) = %v, want %v", p, got, want[p])
		}
		if got := ProviderNamesByStage(p); got != want[p] {
			t.Errorf("ProviderNamesByStage(%s) = %v, want %v", p, got, want[p])
		}
	}
}

// SlotNameToken is "" for slot 1 and for every legacy or unset slot (0, negative), which is what
// keeps an existing Reddit or Meta campaign on its exact legacy name; "#<n>" from slot 2 on.
func TestSlotNameToken(t *testing.T) {
	for slot, want := range map[int]string{-1: "", 0: "", 1: "", 2: "#2", 3: "#3", 12: "#12"} {
		if got := SlotNameToken(slot); got != want {
			t.Errorf("SlotNameToken(%d) = %q, want %q", slot, got, want)
		}
	}
}
