// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package audience

import (
	"slices"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Brand master lists
//
// A brand's STANDING master list ("26Q2 - The Linux Foundation - Master-list") is
// the mailability gate of the custom builder's location branches. Read from the
// portal on 2026-12-30, every brand's is the same union of member lists: the
// brand's opt-in list ("26Q1 - Opt-In Contacts For LF newsletter or LF Events or
// <Brand>"), plus, where the brand uses them, the portfolio's education enrollees
// ("All Education Enrolled volume") and every event registration ("(Segment)
// 26Q1-All Event Registrations"). A brand with no master of its own gets one built
// the same way, from the member lists that exist for it.
// ---------------------------------------------------------------------------

// BrandMasterRole names what a member list contributes to a brand master.
type BrandMasterRole string

const (
	// BrandMasterOptIn is the brand's opt-in list: contacts opted in to its email
	// subscriptions. Required, since without it the master is not the brand's.
	BrandMasterOptIn BrandMasterRole = "opt-in"
	// BrandMasterEducation is the portfolio's education enrollees.
	BrandMasterEducation BrandMasterRole = "education"
	// BrandMasterRegistrations is every event registration in the portfolio.
	BrandMasterRegistrations BrandMasterRole = "registrations"
)

// BrandMasterComponent is one member list a brand master is built from: how to find
// it in the portal, and whether the master can be built without it.
type BrandMasterComponent struct {
	Role     BrandMasterRole
	Required bool
	// Probes are the list searches that find it, most specific first.
	Probes []string
	// Accept says whether a search hit is the member list.
	Accept func(name string) bool
}

// BrandMasterComponents are the member lists of brand's master, in the order the
// master's filter lists them.
func BrandMasterComponents(brand string) []BrandMasterComponent {
	brand = strings.TrimSpace(brand)
	return []BrandMasterComponent{
		{Role: BrandMasterOptIn, Required: true, Probes: brandOptInProbes(brand), Accept: func(name string) bool { return MatchesBrandOptIn(name, brand) }},
		{Role: BrandMasterEducation, Probes: []string{"All Education Enrolled"}, Accept: matchesEducationEnrolled},
		{Role: BrandMasterRegistrations, Probes: []string{"All Event Registrations"}, Accept: matchesAllRegistrations},
	}
}

// BrandMasterComponentRow is a component after the portal was searched for it.
type BrandMasterComponentRow struct {
	Role     BrandMasterRole
	Required bool
	// Probe is the first search the portal was asked, shown so a missing list can be
	// created under a name the next search finds.
	Probe string
	// List is the member list found, or nil.
	List *ListRow
}

// BrandMasterPlan is what a brand's master would be built from. Existing is set
// when the brand already has a master: nothing is created while it does.
type BrandMasterPlan struct {
	Brand      string
	Name       string
	Existing   *ListRow
	Components []BrandMasterComponentRow
}

// Ready reports whether the master can be created: no master exists yet, every
// required member list was found, and so was at least one list to build from.
func (p BrandMasterPlan) Ready() bool {
	if p.Existing != nil {
		return false
	}
	found := 0
	for _, c := range p.Components {
		if c.List != nil {
			found++
		} else if c.Required {
			return false
		}
	}
	return found > 0
}

// ComponentIDs are the member lists found, in component order.
func (p BrandMasterPlan) ComponentIDs() []string {
	ids := make([]string, 0, len(p.Components))
	for _, c := range p.Components {
		if c.List != nil {
			ids = append(ids, c.List.ListID)
		}
	}
	return ids
}

// Missing names the required member lists not found, by the name to create them under.
func (p BrandMasterPlan) Missing() []string {
	var missing []string
	for _, c := range p.Components {
		if c.Required && c.List == nil {
			missing = append(missing, c.Probe)
		}
	}
	return missing
}

// BrandMasterOutcome is a created (or already existing) brand master.
type BrandMasterOutcome struct {
	List    ListRow
	Created bool
	Plan    BrandMasterPlan
}

// BrandMasterListName is the name a brand's master is created under this quarter,
// the shape MatchesBrandMaster finds: "26Q2 - CNCF - Master-list".
func BrandMasterListName(brand string, now time.Time) string {
	return QuarterCode(now) + " - " + strings.TrimSpace(brand) + " - Master-list"
}

// IsStandingMasterList reports whether a list is SOME brand's standing master list:
// the choice offered when the brand's own was not found. A per-event "... - Master"
// is not one, and neither is a master exclusion or test list.
func IsStandingMasterList(name string) bool {
	lower := strings.ToLower(name)
	if !strings.Contains(lower, "master-list") && !strings.Contains(lower, "master list") && !strings.Contains(lower, "masterlist") {
		return false
	}
	return !hasSuppressionHint(name) && !TestOrStaffList(name)
}

// optInPrefix is what every brand opt-in list is named after.
const optInPrefix = "Opt-In Contacts For LF newsletter"

// brandOptInProbes are the searches for a brand's opt-in list. Both spellings the
// portal uses: "... or LF Events or <Brand>" and "... or <Brand>".
func brandOptInProbes(brand string) []string {
	if brand == "" {
		return nil
	}
	probes := []string{optInPrefix + " or LF Events or " + brand, optInPrefix + " or " + brand}
	for _, alias := range brandAliasesOf(strings.ToLower(brand)) {
		probes = append(probes, optInPrefix+" or LF Events or "+alias)
	}
	return probes
}

// brandGenericWords are the words of a brand's name, and of an opt-in list's brand slot, that
// name no brand: "PyTorch Foundation" is PyTorch's and "LF Events" is LF's own. Set aside on
// BOTH sides of a match (brandTokens), so the brand as the operator spells it and the brand as
// the portal files it meet.
var brandGenericWords = map[string]bool{"foundation": true, "events": true, "newsletter": true, "the": true}

// brandTokens is the canonical form of a brand, or of a list's brand slot: trimmed, lower-cased,
// split into alphanumeric tokens with the generic words set aside, so "The Linux Foundation" is
// {linux}, "PyTorch Foundation" is {pytorch} and "LF AI & Data" is {lf ai data}. Empty when the
// brand names nothing.
func brandTokens(brand string) []string {
	var out []string
	for _, w := range nameTokens(brand) {
		if !brandGenericWords[w] {
			out = append(out, w)
		}
	}
	return out
}

// containsTokenSequence reports whether seq occurs whole and in order within tokens: a
// multiword brand is matched as its sequence, never as its words scattered through the name.
func containsTokenSequence(tokens, seq []string) bool {
	if len(seq) == 0 {
		return false
	}
	for i := 0; i+len(seq) <= len(tokens); i++ {
		if slices.Equal(tokens[i:i+len(seq)], seq) {
			return true
		}
	}
	return false
}

// MatchesBrandOptIn reports whether name is brand's opt-in list. The brand is the
// LAST "or" segment: "... or LF Events or CNCF" is CNCF's, and "... or LF Events"
// is LF's own. The brand matches only as the whole of that slot, both sides read as
// brandTokens, so "... or PyTorch Foundation" is "PyTorch Foundation"'s as much as
// "PyTorch"'s, and "AAIF or AI_Data OR Events" is nobody's.
func MatchesBrandOptIn(name, brand string) bool {
	lower := strings.ToLower(name)
	if !strings.Contains(lower, "opt-in contacts") && !strings.Contains(lower, "opt in contacts") {
		return false
	}
	if hasSuppressionHint(name) || TestOrStaffList(name) {
		return false
	}
	brand = strings.ToLower(strings.TrimSpace(brand))
	if brand == "" {
		return false
	}
	slot := lower
	if i := strings.LastIndex(lower, " or "); i >= 0 {
		slot = lower[i+4:]
	}
	slot = strings.TrimSpace(slot)
	named := brandTokens(slot)
	if len(named) == 0 {
		return false
	}
	if slices.Equal(named, brandTokens(brand)) {
		return true
	}
	for _, alias := range brandAliasesOf(brand) {
		if slot == alias || slices.Equal(named, brandTokens(alias)) {
			return true
		}
	}
	return false
}

// nameTokens splits a name into lower-case alphanumeric tokens.
func nameTokens(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
}

func matchesEducationEnrolled(name string) bool {
	lower := strings.ToLower(name)
	return strings.Contains(lower, "education enrolled") && !hasSuppressionHint(name) && !TestOrStaffList(name)
}

func matchesAllRegistrations(name string) bool {
	lower := strings.ToLower(name)
	return strings.Contains(lower, "all event registrations") && !hasSuppressionHint(name) && !TestOrStaffList(name)
}
