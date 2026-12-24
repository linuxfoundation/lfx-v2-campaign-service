// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"fmt"
	"slices"
)

// Narrowing (#1052), "narrow further" in Ads Manager. Meta ANDs the entries of `flexible_spec` and ORs
// what is inside one entry (Flexible Targeting reference). The top-level interests, behaviors and work
// positions are the first entry; each group here is one more, so a person must match at least one
// listed item of every entry.

// MaxNarrowGroups caps targeting.narrow. Meta allows 25 entries; each one shrinks the audience, and a
// longer list is more likely a client bug than a campaign.
const MaxNarrowGroups = 3

// DetailedTargetingGroup is one narrowing group: numeric Meta ids of the same kinds as the lists of the
// same names on AudienceTargeting. Each limit there covers the main list and every group together.
type DetailedTargetingGroup struct {
	Interests     []string `json:"interests"`
	Behaviors     []string `json:"behaviors"`
	WorkPositions []string `json:"workPositions"`
}

func (g DetailedTargetingGroup) isZero() bool {
	return len(g.Interests) == 0 && len(g.Behaviors) == 0 && len(g.WorkPositions) == 0
}

// flexibleSpecEntry renders g as one `flexible_spec` entry.
func (g DetailedTargetingGroup) flexibleSpecEntry() map[string]any {
	entry := map[string]any{}
	if len(g.Interests) > 0 {
		entry["interests"] = audienceRefs(g.Interests)
	}
	if len(g.Behaviors) > 0 {
		entry["behaviors"] = audienceRefs(g.Behaviors)
	}
	if len(g.WorkPositions) > 0 {
		entry["work_positions"] = audienceRefs(g.WorkPositions)
	}
	return entry
}

// normalizeDetailedGroup validates g's lists as NormalizeAudienceTargeting does the top-level ones.
// prefix names the group in a refusal.
func normalizeDetailedGroup(prefix string, g DetailedTargetingGroup) (DetailedTargetingGroup, error) {
	var out DetailedTargetingGroup
	var err error
	if out.Interests, err = normalizeNumericIDs(prefix+"interests", "Meta interest id", g.Interests, MaxInterests); err != nil {
		return out, err
	}
	if out.Behaviors, err = normalizeNumericIDs(prefix+"behaviors", "Meta behavior id", g.Behaviors, MaxBehaviors); err != nil {
		return out, err
	}
	out.WorkPositions, err = normalizeNumericIDs(prefix+"workPositions", "Meta work position id", g.WorkPositions, MaxWorkPositions)
	return out, err
}

// detailed returns t's top-level detailed targeting, the first flexible_spec entry.
func (t *AudienceTargeting) detailed() DetailedTargetingGroup {
	return DetailedTargetingGroup{Interests: t.Interests, Behaviors: t.Behaviors, WorkPositions: t.WorkPositions}
}

// normalizeNarrow validates groups against base, the normalized top-level lists. An empty group
// narrows nothing, and groups with nothing to narrow would silently become the main audience, so both
// are refused.
func normalizeNarrow(groups []DetailedTargetingGroup, base DetailedTargetingGroup) ([]DetailedTargetingGroup, error) {
	if len(groups) == 0 {
		return nil, nil
	}
	if len(groups) > MaxNarrowGroups {
		return nil, targetingInvalid("narrow names %d groups; at most %d are allowed", len(groups), MaxNarrowGroups)
	}
	if base.isZero() {
		return nil, targetingInvalid("narrow needs at least one entry in interests, behaviors or workPositions to narrow")
	}
	out := make([]DetailedTargetingGroup, len(groups))
	for i, g := range groups {
		var err error
		if out[i], err = normalizeDetailedGroup(narrowField(i), g); err != nil {
			return nil, err
		}
		if out[i].isZero() {
			return nil, targetingInvalid("narrow[%d] is empty; give it interests, behaviors or workPositions, or leave it out", i)
		}
	}
	// The validation reads send every distinct id in one request URL, so the per-list caps hold for the
	// main list and the groups together.
	all := (&AudienceTargeting{Interests: base.Interests, Behaviors: base.Behaviors, WorkPositions: base.WorkPositions, Narrow: out}).allDetailed()
	for _, l := range []struct {
		field    string
		n, limit int
	}{{"interests", len(all.Interests), MaxInterests}, {"behaviors", len(all.Behaviors), MaxBehaviors}, {"workPositions", len(all.WorkPositions), MaxWorkPositions}} {
		if l.n > l.limit {
			return nil, targetingInvalid("%s and the narrow groups name %d different ids together; at most %d are allowed", l.field, l.n, l.limit)
		}
	}
	return out, nil
}

// allDetailed returns every distinct id of the top-level lists and the narrowing groups, for the
// validation reads.
func (t *AudienceTargeting) allDetailed() DetailedTargetingGroup {
	if t == nil {
		return DetailedTargetingGroup{}
	}
	out := t.detailed()
	for _, g := range t.Narrow {
		out.Interests = appendDistinct(out.Interests, g.Interests)
		out.Behaviors = appendDistinct(out.Behaviors, g.Behaviors)
		out.WorkPositions = appendDistinct(out.WorkPositions, g.WorkPositions)
	}
	return out
}

func narrowField(i int) string { return fmt.Sprintf("narrow[%d].", i) }

// appendDistinct returns ids followed by the entries of more it lacks, never writing into ids' array.
func appendDistinct(ids, more []string) []string {
	out := slices.Clone(ids)
	for _, id := range more {
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}
