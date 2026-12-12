// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package creative

import (
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// landscape/square/portrait are the three Google shapes, written as a test asset.
func asset(id string, w, h int, ordinal int) Asset {
	return Asset{ID: id, Width: w, Height: h, ByteSize: 100, Ordinal: ordinal}
}

func landscapeSlot() SlotSpec {
	return SlotSpec{
		Platform: "google-ads", Channel: "DEMAND_GEN", Slot: "marketingImages",
		Label:  "Demand Gen marketing image",
		Shapes: []ShapeRule{{RatioW: 191, RatioH: 100, RatioTolerance: 0.01, MinWidth: 600, MinHeight: 314}},
		// A single-image slot: required, and the platform takes at most one.
		MinCount: 1, MaxCount: 1,
	}
}

func squareSlot() SlotSpec {
	return SlotSpec{
		Platform: "google-ads", Channel: "DEMAND_GEN", Slot: "squareMarketingImages",
		Label:    "Demand Gen square marketing image",
		Shapes:   []ShapeRule{{RatioW: 1, RatioH: 1, RatioTolerance: 0.01, MinWidth: 300, MinHeight: 300}},
		MinCount: 0,
	}
}

func assignedTo(p Plan, key string) []string {
	for _, a := range p.Assignments {
		if a.Slot.Key() == key {
			return a.AssetIDs
		}
	}
	return nil
}

func gapFor(p Plan, label string) *Gap {
	for i := range p.Gaps {
		if p.Gaps[i].Label == label {
			return &p.Gaps[i]
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// eligibility
// ---------------------------------------------------------------------------

// The ratio gate is the platform's own tolerance, and it has to hold on BOTH sides of
// the target: an image a percent too wide is refused exactly as one a percent too narrow
// is. A one-sided comparison is the classic way this goes wrong, and it would place an
// asset Google then rejects at the ad mutate.
func TestEligible_RatioToleranceIsTwoSided(t *testing.T) {
	slot := landscapeSlot()
	cases := []struct {
		name string
		w, h int
		want bool
	}{
		{"exactly 1.91:1", 1910, 1000, true},
		{"just inside, wide", 1927, 1000, true},   // +0.89%
		{"just inside, narrow", 1893, 1000, true}, // -0.89%
		{"just outside, wide", 1940, 1000, false}, // +1.57%
		{"just outside, narrow", 1880, 1000, false},
		{"square", 1000, 1000, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ok, _ := slot.Eligible(asset("a", c.w, c.h, 0))
			if ok != c.want {
				t.Errorf("%dx%d: eligible=%v, want %v", c.w, c.h, ok, c.want)
			}
		})
	}
}

// The tolerance boundary is INCLUDED and decided exactly. 303x300 is exactly 1% off 1:1 and
// Google accepts it as an AD_IMAGE (validateOnly, 2026-11-06, #538), while 304x300 is refused
// by both; the earlier float division drifted 303x300 to 0.010000000000000009 and refused it.
// On 1.91:1, 1188x628 (-0.96%) is in and 1218x628 (+1.5%) is out, again as Google answered.
func TestAspectWithin_BoundaryIsExactAndIncluded(t *testing.T) {
	cases := []struct {
		name                 string
		w, h, ratioW, ratioH int
		want                 bool
	}{
		{"1:1 exact", 300, 300, 1, 1, true},
		{"1:1 exactly +1%", 303, 300, 1, 1, true},
		{"1:1 exactly -1%", 297, 300, 1, 1, true},
		{"1:1 +1.33%", 304, 300, 1, 1, false},
		{"1:1 exactly +1% at 100", 101, 100, 1, 1, true},
		{"1:1 +1.56%", 130, 128, 1, 1, false},
		{"1.91:1 -0.96%", 1188, 628, 191, 100, true},
		{"1.91:1 +1.5%", 1218, 628, 191, 100, false},
		{"zero height", 300, 0, 1, 1, false},
		{"no ratio", 300, 300, 0, 1, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := AspectWithin(c.w, c.h, c.ratioW, c.ratioH, 0.01); got != c.want {
				t.Errorf("AspectWithin(%d, %d, %d:%d) = %v, want %v", c.w, c.h, c.ratioW, c.ratioH, got, c.want)
			}
		})
	}
	// The slot gate uses it, so the catalog places what the create path accepts.
	if ok, _ := squareSlot().Eligible(asset("a", 303, 300, 0)); !ok {
		t.Error("a 303x300 image is not eligible for a 1:1 slot; Google accepts it")
	}
}

// An asset whose dimensions were never recorded must be UNCLASSIFIED, never "wrong
// shape". Reading an unrecorded 0x0 as a real size fails every minimum in the catalog,
// which would tell an operator their entire pre-existing library is the wrong size — a
// false statement that a dimension backfill, not a designer, actually fixes.
func TestClassify_UnknownDimensionsAreUnclassifiedNotFailing(t *testing.T) {
	cat := Catalog{Slots: []SlotSpec{landscapeSlot()}}
	plan := Classify(cat, []Asset{{ID: "old", ByteSize: 100, Ordinal: 0}})

	if len(plan.Unclassified) != 1 || plan.Unclassified[0] != "old" {
		t.Fatalf("an asset with no recorded dimensions must be unclassified, got %v", plan.Unclassified)
	}
	if len(plan.Unused) != 0 {
		t.Errorf("an unclassified asset must not also be reported as unused, got %v", plan.Unused)
	}
	gap := gapFor(plan, "Demand Gen marketing image")
	if gap == nil {
		t.Fatal("the required slot is still unfilled, so it must still report a gap")
	}
	if strings.Contains(gap.Reason, "old") {
		t.Errorf("the gap must not blame the undimensioned asset: %q", gap.Reason)
	}
}

// The byte cap is part of eligibility, because an image the fetcher would refuse to
// download is not an image this slot can use.
func TestEligible_RespectsByteCap(t *testing.T) {
	slot := landscapeSlot()
	slot.MaxBytes = 1000
	if ok, _ := slot.Eligible(Asset{ID: "big", Width: 1910, Height: 1000, ByteSize: 1001}); ok {
		t.Error("an asset over the slot's byte cap must not be eligible")
	}
	if ok, _ := slot.Eligible(Asset{ID: "ok", Width: 1910, Height: 1000, ByteSize: 1000}); !ok {
		t.Error("an asset exactly at the cap must be eligible")
	}
}

// ---------------------------------------------------------------------------
// ranking
// ---------------------------------------------------------------------------

// Closest ratio wins, then larger area, then library order. The third tie-break is what
// makes the plan STABLE: an operator who reloads the page must see the same assignment,
// and two assets uploaded in one batch can share a created_at.
func TestClassify_RankingIsClosestThenLargerThenStable(t *testing.T) {
	slot := landscapeSlot()
	slot.MaxCount = 0

	t.Run("closest ratio wins over larger area", func(t *testing.T) {
		plan := Classify(Catalog{Slots: []SlotSpec{slot}}, []Asset{
			asset("huge-but-drifting", 3820, 2010, 0), // 1.9005:1, inside tolerance
			asset("small-but-exact", 1910, 1000, 1),   // exactly 1.91:1
		})
		if got := assignedTo(plan, slot.Key()); len(got) == 0 || got[0] != "small-but-exact" {
			t.Errorf("the closest ratio must rank first, got %v", got)
		}
	})

	t.Run("equal ratio falls back to area", func(t *testing.T) {
		plan := Classify(Catalog{Slots: []SlotSpec{slot}}, []Asset{
			asset("small", 1910, 1000, 0),
			asset("large", 3820, 2000, 1),
		})
		if got := assignedTo(plan, slot.Key()); len(got) == 0 || got[0] != "large" {
			t.Errorf("at an equal ratio the larger image must rank first, got %v", got)
		}
	})

	t.Run("identical assets fall back to library order", func(t *testing.T) {
		plan := Classify(Catalog{Slots: []SlotSpec{slot}}, []Asset{
			asset("second", 1910, 1000, 1),
			asset("first", 1910, 1000, 0),
		})
		if got := assignedTo(plan, slot.Key()); len(got) == 0 || got[0] != "first" {
			t.Errorf("identical assets must rank by library order, got %v", got)
		}
	})
}

// Classifying the same inputs twice must produce the same plan — the endpoint is a GET
// an operator may refresh, and a plan that reshuffled on reload would be unusable as the
// basis for an override.
func TestClassify_IsDeterministic(t *testing.T) {
	cat := Catalog{Slots: []SlotSpec{landscapeSlot(), squareSlot()}}
	assets := []Asset{
		asset("a", 1910, 1000, 0), asset("b", 1910, 1000, 1),
		asset("c", 400, 400, 2), asset("d", 400, 400, 3),
	}
	first := Classify(cat, assets)
	for i := 0; i < 5; i++ {
		again := Classify(cat, assets)
		for _, a := range first.Assignments {
			got := assignedTo(again, a.Slot.Key())
			if strings.Join(got, ",") != strings.Join(a.AssetIDs, ",") {
				t.Fatalf("run %d assigned %v to %s, first run assigned %v", i, got, a.Slot.Key(), a.AssetIDs)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// reuse
// ---------------------------------------------------------------------------

// One square image must be free to serve a square slot on every platform at once — a
// single library feeding every platform is the whole point of the feature — while never
// appearing twice inside one slot, which would ask a platform to attach an image to
// itself.
func TestClassify_ReusesAcrossSlotsButNeverWithinOne(t *testing.T) {
	google := squareSlot()
	google.MinCount = 1
	other := SlotSpec{
		Platform: "linkedin-ads", Slot: "image",
		Label:    "LinkedIn square image",
		Shapes:   []ShapeRule{{RatioW: 1, RatioH: 1, RatioTolerance: 0.01, MinWidth: 360, MinHeight: 360}},
		MinCount: 1,
	}
	// One asset, two platforms, and a slot that would take three images if it could.
	google.MaxCount = 3
	plan := Classify(Catalog{Slots: []SlotSpec{google, other}}, []Asset{asset("only", 400, 400, 0)})

	if got := assignedTo(plan, google.Key()); len(got) != 1 || got[0] != "only" {
		t.Errorf("google slot got %v, want the one asset exactly once", got)
	}
	if got := assignedTo(plan, other.Key()); len(got) != 1 || got[0] != "only" {
		t.Errorf("linkedin slot got %v, want the same asset reused across platforms", got)
	}
	if len(plan.Gaps) != 0 {
		t.Errorf("both requirements are met, so there must be no gaps: %+v", plan.Gaps)
	}
}

// ---------------------------------------------------------------------------
// filling and shared ceilings
// ---------------------------------------------------------------------------

// A slot fills to its minimum, not past it, so a plan does not silently consume a shared
// ceiling an operator wanted for another shape.
func TestClassify_FillsToTheMinimumOnly(t *testing.T) {
	slot := landscapeSlot()
	slot.MinCount = 2
	slot.MaxCount = 10
	plan := Classify(Catalog{Slots: []SlotSpec{slot}}, []Asset{
		asset("a", 1910, 1000, 0), asset("b", 1910, 1000, 1),
		asset("c", 1910, 1000, 2), asset("d", 1910, 1000, 3),
	})
	if got := assignedTo(plan, slot.Key()); len(got) != 2 {
		t.Errorf("a slot requiring 2 must take 2, got %v", got)
	}
	if len(plan.Unused) != 2 {
		t.Errorf("the two assets left over must be reported as unused, got %v", plan.Unused)
	}
}

// The shared ceiling is shared: the earlier slot in the table wins the last place, and
// the slot that loses it says so in a sentence naming the ceiling rather than claiming
// nothing fits.
func TestClassify_SharedCeilingIsSpentInCatalogOrder(t *testing.T) {
	first := landscapeSlot()
	first.Group, first.GroupMax, first.MinCount, first.MaxCount = "marketing image", 1, 1, 1
	second := squareSlot()
	second.Group, second.GroupMax, second.MinCount = "marketing image", 1, 1

	plan := Classify(Catalog{Slots: []SlotSpec{first, second}}, []Asset{
		asset("wide", 1910, 1000, 0),
		asset("sq", 400, 400, 1),
	})

	if got := assignedTo(plan, first.Key()); len(got) != 1 {
		t.Fatalf("the first slot must win the single place in the group, got %v", got)
	}
	if got := assignedTo(plan, second.Key()); len(got) != 0 {
		t.Errorf("the group ceiling is spent, so the second slot must get nothing, got %v", got)
	}
	gap := gapFor(plan, second.Label)
	if gap == nil {
		t.Fatal("the second slot is required and empty, so it must report a gap")
	}
	if !strings.Contains(gap.Reason, "combined ceiling") {
		t.Errorf("the gap must say the ceiling is why, not that nothing fits: %q", gap.Reason)
	}
	if len(plan.Unused) != 1 || plan.Unused[0] != "sq" {
		t.Errorf("the square that could not be placed must read as unused, got %v", plan.Unused)
	}
}

// Two channels' ceilings are independent even when the group carries the same name —
// Display's fifteen must never draw down Demand Gen's twenty.
func TestClassify_GroupCeilingsAreScopedPerChannel(t *testing.T) {
	demandGen := landscapeSlot()
	demandGen.Group, demandGen.GroupMax, demandGen.MinCount, demandGen.MaxCount = "marketing image", 1, 1, 1
	display := landscapeSlot()
	display.Channel = "DISPLAY"
	display.Label = "Display marketing image"
	display.Group, display.GroupMax, display.MinCount, display.MaxCount = "marketing image", 1, 1, 1

	plan := Classify(Catalog{Slots: []SlotSpec{demandGen, display}}, []Asset{asset("wide", 1910, 1000, 0)})

	if got := assignedTo(plan, demandGen.Key()); len(got) != 1 {
		t.Errorf("demand gen got %v, want the asset", got)
	}
	if got := assignedTo(plan, display.Key()); len(got) != 1 {
		t.Errorf("display got %v, want the same asset — its ceiling is its own", got)
	}
	if len(plan.Gaps) != 0 {
		t.Errorf("neither channel's ceiling is exhausted, so there must be no gaps: %+v", plan.Gaps)
	}
}

// ---------------------------------------------------------------------------
// gaps
// ---------------------------------------------------------------------------

// A gap is the sentence an operator takes to a designer, so it must state the shape and
// the floor. "No eligible asset" is not actionable; "1.91:1 (within 1%), at least
// 600x314" is.
func TestClassify_GapNamesTheShapeAndTheFloor(t *testing.T) {
	plan := Classify(Catalog{Slots: []SlotSpec{landscapeSlot()}}, []Asset{asset("square", 400, 400, 0)})

	gap := gapFor(plan, "Demand Gen marketing image")
	if gap == nil {
		t.Fatal("a required slot with nothing eligible must produce a gap")
	}
	if gap.Need != 1 {
		t.Errorf("Need = %d, want 1", gap.Need)
	}
	if gap.Platform != "google-ads" || gap.Channel != "DEMAND_GEN" {
		t.Errorf("the gap must carry its platform and channel, got %q/%q", gap.Platform, gap.Channel)
	}
	for _, want := range []string{"191:100", "within 1%", "at least 600x314"} {
		if !strings.Contains(gap.Reason, want) {
			t.Errorf("the gap must state %q, got: %q", want, gap.Reason)
		}
	}
}

// An OPTIONAL slot left empty is not a gap. Reporting one would bury the shortfalls that
// actually block a launch under a list of images nobody asked for.
func TestClassify_OptionalSlotsProduceNoGap(t *testing.T) {
	plan := Classify(Catalog{Slots: []SlotSpec{squareSlot()}}, nil)
	if len(plan.Gaps) != 0 {
		t.Errorf("an optional slot left empty must not be a gap, got %+v", plan.Gaps)
	}
}

// A slot can be blocked BOTH ways at once, and the gap has to say so. Naming only the
// spent ceiling would send the operator to free a place that still leaves the slot empty,
// because nothing in the library is that shape either.
func TestClassify_GapNamesBothBlockersWhenBothApply(t *testing.T) {
	landscape := landscapeSlot()
	landscape.Group, landscape.GroupMax, landscape.MinCount, landscape.MaxCount = "marketing image", 1, 1, 1
	square := squareSlot()
	square.Group, square.GroupMax, square.MinCount = "marketing image", 1, 1

	// Only a landscape image exists, so it takes the group's single place AND leaves the
	// square slot with nothing eligible.
	plan := Classify(Catalog{Slots: []SlotSpec{landscape, square}}, []Asset{asset("wide", 1910, 1000, 0)})

	gap := gapFor(plan, square.Label)
	if gap == nil {
		t.Fatalf("the square slot is required and empty, so it must report a gap: %+v", plan.Gaps)
	}
	if !strings.Contains(gap.Reason, "nothing in this brief's library qualifies") {
		t.Errorf("the gap must say nothing qualifies, since freeing a place would not fill it: %q", gap.Reason)
	}
	if !strings.Contains(gap.Reason, "combined ceiling") {
		t.Errorf("the gap must still name the spent ceiling, which is a second real blocker: %q", gap.Reason)
	}
}

// ---------------------------------------------------------------------------
// either-or requirements
// ---------------------------------------------------------------------------

// Google's reciprocal pair: either shape satisfies it, neither leaves a gap, and the gap
// names BOTH shapes — an operator told only about the landscape would make an image they
// did not need when the square they already had would have done.
func TestClassify_AnyOfRule(t *testing.T) {
	landscape, square := landscapeSlot(), squareSlot()
	landscape.MinCount = 0
	cat := Catalog{
		Slots: []SlotSpec{landscape, square},
		AnyOf: []AnyOfRule{{
			Slots: []string{landscape.Key(), square.Key()},
			Min:   1,
			Label: "Demand Gen marketing image, landscape or square",
		}},
	}

	t.Run("the landscape alone satisfies it", func(t *testing.T) {
		plan := Classify(cat, []Asset{asset("wide", 1910, 1000, 0)})
		if len(plan.Gaps) != 0 {
			t.Errorf("want no gaps, got %+v", plan.Gaps)
		}
	})

	t.Run("the square alone satisfies it", func(t *testing.T) {
		plan := Classify(cat, []Asset{asset("sq", 400, 400, 0)})
		if len(plan.Gaps) != 0 {
			t.Errorf("want no gaps, got %+v", plan.Gaps)
		}
	})

	t.Run("neither leaves one gap naming both shapes", func(t *testing.T) {
		plan := Classify(cat, []Asset{asset("tall", 480, 600, 0)})
		if len(plan.Gaps) != 1 {
			t.Fatalf("want exactly one gap for the pair, got %+v", plan.Gaps)
		}
		gap := plan.Gaps[0]
		if gap.SlotKey != "" {
			t.Errorf("a gap spanning several slots must not claim one slot key, got %q", gap.SlotKey)
		}
		for _, want := range []string{"191:100", "1:1", "at least 600x314", "at least 300x300"} {
			if !strings.Contains(gap.Reason, want) {
				t.Errorf("the gap must offer %q as a way to satisfy it, got: %q", want, gap.Reason)
			}
		}
	})
}

// A rule whose member slots are not in the catalog must stay silent. A caller asking for
// one channel's plan must never be told it is missing another channel's image.
func TestClassify_AnyOfRuleIgnoresSlotsNotInTheCatalog(t *testing.T) {
	plan := Classify(Catalog{
		Slots: []SlotSpec{landscapeSlot()},
		AnyOf: []AnyOfRule{{Slots: []string{"meta-ads/image"}, Min: 1, Label: "Meta image"}},
	}, []Asset{asset("wide", 1910, 1000, 0)})

	if gapFor(plan, "Meta image") != nil {
		t.Errorf("a rule over slots the catalog does not publish must produce no gap: %+v", plan.Gaps)
	}
}

// ---------------------------------------------------------------------------
// merge
// ---------------------------------------------------------------------------

// Merging preserves order and carries the cross-slot rules with their slots, so a
// registry assembled from several platforms cannot lose a requirement on the way in.
func TestMerge_KeepsOrderAndRules(t *testing.T) {
	a := Catalog{Slots: []SlotSpec{landscapeSlot()}, AnyOf: []AnyOfRule{{Label: "a", Min: 1}}}
	b := Catalog{Slots: []SlotSpec{squareSlot()}, AnyOf: []AnyOfRule{{Label: "b", Min: 1}}}

	got := Merge(a, b)
	if len(got.Slots) != 2 || got.Slots[0].Slot != "marketingImages" || got.Slots[1].Slot != "squareMarketingImages" {
		t.Errorf("merge must preserve slot order, got %+v", got.Slots)
	}
	if len(got.AnyOf) != 2 || got.AnyOf[0].Label != "a" || got.AnyOf[1].Label != "b" {
		t.Errorf("merge must carry every rule, got %+v", got.AnyOf)
	}
}

// ---------------------------------------------------------------------------
// roles (#716)
// ---------------------------------------------------------------------------

func logoSlot() SlotSpec {
	return SlotSpec{
		Platform: "google-ads", Channel: "DEMAND_GEN", Slot: "logoImages",
		Label:    "Demand Gen logo image",
		Shapes:   []ShapeRule{{RatioW: 1, RatioH: 1, RatioTolerance: 0.01, MinWidth: 128, MinHeight: 128}},
		MinCount: 1, MaxCount: 5,
		Logo: true,
	}
}

func withRole(a Asset, role string) Asset {
	a.Role = role
	return a
}

// A square fits the square ad-image slot and the square logo slot alike, so shape alone puts a
// logo in an ad-image slot (the bug #716 fixes). The role decides between them. An asset with no
// role fills the ad-image slot by shape but never the logo slot (#772): self-serve never applies
// one there, so a plan that did would call a logo covered that the create form still asks for.
func TestClassify_RoleKeepsLogosAndImagesApart(t *testing.T) {
	catalog := Catalog{Slots: []SlotSpec{squareSlot(), logoSlot()}}
	square, logo := squareSlot().Key(), logoSlot().Key()
	cases := []struct {
		name       string
		role       string
		wantSquare bool
		wantLogo   bool
	}{
		{"a logo-role square never lands in the square ad-image slot but does fill the logo slot", RoleLogo, false, true},
		{"an image-role square never fills the logo slot", RoleImage, true, false},
		{"no role fills the square ad-image slot by shape but never the logo slot", "", true, false},
		{"an unknown role is treated as unset", "banner", true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			plan := Classify(catalog, []Asset{withRole(asset("sq", 1200, 1200, 0), c.role)})
			if got := len(assignedTo(plan, square)) == 1; got != c.wantSquare {
				t.Errorf("in square ad-image slot = %v, want %v", got, c.wantSquare)
			}
			if got := len(assignedTo(plan, logo)) == 1; got != c.wantLogo {
				t.Errorf("in logo slot = %v, want %v", got, c.wantLogo)
			}
			if len(plan.Unused) != 0 {
				t.Errorf("the asset was placed somewhere, so it is not unused: %v", plan.Unused)
			}
		})
	}
}

// Role narrows eligibility, it never widens it: a logo-role landscape fits no logo slot here and
// is refused by the landscape ad-image slot, so it is Unused, exactly as an unplaceable asset
// always was. The logo slot's gap counts no qualifying asset.
func TestClassify_RoleRefusedAssetIsUnusedAndCountsForNothing(t *testing.T) {
	catalog := Catalog{Slots: []SlotSpec{landscapeSlot(), logoSlot()}}
	plan := Classify(catalog, []Asset{withRole(asset("wide", 1910, 1000, 0), RoleLogo)})

	if len(plan.Unused) != 1 || plan.Unused[0] != "wide" {
		t.Fatalf("unused = %v, want [wide]", plan.Unused)
	}
	if g := gapFor(plan, landscapeSlot().Label); g == nil || !strings.Contains(g.Reason, "nothing in this brief's library qualifies") {
		t.Errorf("landscape gap = %+v, want one saying nothing qualifies — a logo is not an ad image", g)
	}
	if g := gapFor(plan, logoSlot().Label); g == nil {
		t.Error("the logo slot is required and empty, so it must report a gap")
	}
}

// With a logo and an image of the same square shape, each goes only where its role sends it,
// so neither slot is filled with the other's asset even though both fit both by shape.
func TestClassify_RoleSplitsSameShapedAssets(t *testing.T) {
	catalog := Catalog{Slots: []SlotSpec{squareSlot(), logoSlot()}}
	plan := Classify(catalog, []Asset{
		withRole(asset("logo", 1200, 1200, 0), RoleLogo),
		withRole(asset("photo", 1200, 1200, 1), RoleImage),
	})
	if got := assignedTo(plan, squareSlot().Key()); len(got) != 1 || got[0] != "photo" {
		t.Errorf("square ad-image slot = %v, want [photo]", got)
	}
	if got := assignedTo(plan, logoSlot().Key()); len(got) != 1 || got[0] != "logo" {
		t.Errorf("logo slot = %v, want [logo]", got)
	}
}
