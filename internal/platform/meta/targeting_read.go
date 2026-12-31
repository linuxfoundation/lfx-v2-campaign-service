// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"encoding/json"
	"errors"
	"slices"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// TargetingRef is something a targeting names by id, with the name Meta reports for it ("" when none).
type TargetingRef struct{ ID, Name string }

// HeldTargeting is an ad set's audience as Meta reports it, in TargetingUpdate's members (#1248).
type HeldTargeting struct {
	// AgeMin and AgeMax are Meta's defaults when it reports no bound.
	AgeMin, AgeMax int
	// Genders is empty when everyone is targeted.
	Genders                                  []string
	CustomAudiences, ExcludedCustomAudiences []TargetingRef
	// AdvantageAudience is nil when the ad set does not say.
	AdvantageAudience *bool
	Locales           []int
	// Interests, Behaviors and WorkPositions are those of every flexible_spec entry together.
	Interests, Behaviors, WorkPositions []TargetingRef
	Countries                           []string
	Regions, Cities                     []TargetingRef
	// Unreadable names the update's members Meta reports in a shape this service does not know; each is
	// left empty above.
	Unreadable []string
}

// Held reads the members an update can replace. It contacts nothing.
func (t *AdSetTargeting) Held() HeldTargeting {
	var h HeldTargeting
	bad := func(member string) { h.Unreadable = append(h.Unreadable, member) }

	var err error
	if h.AgeMin, h.AgeMax, err = ages(t.members); err != nil {
		h.AgeMin, h.AgeMax = MinTargetAge, MaxTargetAge
		bad("age_min")
		bad("age_max")
	}
	if h.Genders, err = heldGenders(t.members["genders"]); err != nil {
		bad("genders")
	}
	if raw, ok := t.members["locales"]; ok && json.Unmarshal(raw, &h.Locales) != nil {
		h.Locales = nil
		bad("locales")
	}
	if h.AdvantageAudience, err = heldAdvantage(t.members["targeting_automation"]); err != nil {
		bad("advantage_audience")
	}

	geo := map[string]json.RawMessage{}
	if raw, ok := t.members["geo_locations"]; ok && json.Unmarshal(raw, &geo) != nil {
		bad("countries")
		bad("regions")
		bad("cities")
	}
	if raw, ok := geo["countries"]; ok && json.Unmarshal(raw, &h.Countries) != nil {
		h.Countries = nil
		bad("countries")
	}

	// An entry held outside flexible_spec counts too: it narrows the audience, so it must show.
	detailed := []map[string]json.RawMessage{t.members}
	var specs []map[string]json.RawMessage
	if raw, ok := t.members["flexible_spec"]; ok && json.Unmarshal(raw, &specs) != nil {
		bad("interests")
		bad("behaviors")
		bad("work_positions")
	}
	detailed = append(detailed, specs...)

	for _, l := range []struct {
		member, idKey string
		in            []map[string]json.RawMessage
		dst           *[]TargetingRef
	}{
		{"custom_audiences", "id", detailed[:1], &h.CustomAudiences},
		{"excluded_custom_audiences", "id", detailed[:1], &h.ExcludedCustomAudiences},
		{"interests", "id", detailed, &h.Interests},
		{"behaviors", "id", detailed, &h.Behaviors},
		{"work_positions", "id", detailed, &h.WorkPositions},
		{"regions", "key", []map[string]json.RawMessage{geo}, &h.Regions},
		{"cities", "key", []map[string]json.RawMessage{geo}, &h.Cities},
	} {
		if *l.dst, err = heldRefs(l.in, l.member, l.idKey); err != nil {
			bad(l.member)
		}
	}
	return h
}

// Accepts returns nil when the ad set's targeting has a shape u can be merged into: ErrTargetingNarrowed,
// ErrTargetingOtherLocations or ErrTargetingUnreadable otherwise. A rule u's own values break is not
// judged, since other values might keep it.
func (t *AdSetTargeting) Accepts(u TargetingUpdate) error {
	_, err := PlanTargetingUpdate(t, u)
	var refusal *domain.PreflightRefusal
	if errors.As(err, &refusal) {
		return nil
	}
	return err
}

// heldRefs reads member from each of in, dropping an id already seen.
func heldRefs(in []map[string]json.RawMessage, member, idKey string) ([]TargetingRef, error) {
	var out []TargetingRef
	for _, m := range in {
		ids, objects, err := refList(m, member, idKey)
		if err != nil {
			return nil, err
		}
		for i, id := range ids {
			if slices.ContainsFunc(out, func(r TargetingRef) bool { return r.ID == id }) {
				continue
			}
			var named struct {
				Name string `json:"name"`
			}
			// A name that is not text is only missing: the id is what an update sends.
			if json.Unmarshal(objects[i], &named) != nil {
				named.Name = ""
			}
			out = append(out, TargetingRef{ID: id, Name: named.Name})
		}
	}
	return out, nil
}

// heldGenders names Meta's gender codes. Both genders are everyone, as in NormalizeTargetingUpdate.
func heldGenders(raw json.RawMessage) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	var codes []int
	if json.Unmarshal(raw, &codes) != nil {
		return nil, ErrTargetingUnreadable
	}
	var out []string
	for _, code := range codes {
		name := ""
		for n, c := range metaGenderCodes {
			if c == code {
				name = n
			}
		}
		if name == "" {
			return nil, ErrTargetingUnreadable
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	if len(out) == len(metaGenderCodes) {
		return nil, nil
	}
	return out, nil
}

// heldAdvantage reads targeting_automation.advantage_audience: 1 is on, 0 off, absent unsaid.
func heldAdvantage(raw json.RawMessage) (*bool, error) {
	if raw == nil {
		return nil, nil
	}
	var automation struct {
		AdvantageAudience *int `json:"advantage_audience"`
	}
	if json.Unmarshal(raw, &automation) != nil {
		return nil, ErrTargetingUnreadable
	}
	if automation.AdvantageAudience == nil {
		return nil, nil
	}
	on := *automation.AdvantageAudience == 1
	if !on && *automation.AdvantageAudience != 0 {
		return nil, ErrTargetingUnreadable
	}
	return &on, nil
}
