// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package audience

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// inList builds a membership filter. filterType is "IN_LIST" for BOTH directions
// — which is the trap ReferencedListIDs exists to avoid — so these cases set only
// the operator.
func inList(id, operator string) ListFilter {
	return ListFilter{FilterType: "IN_LIST", ListID: json.Number(id), Operator: operator}
}

// TestParseListRef_AcceptsWhatTheOperatorActuallyHas pins both URL spellings.
// `objectLists` is what the modern editor puts in the address bar; dropping it
// would send every pasted URL down the name-resolution path and then report a
// verdict for whichever list happened to match the URL text.
func TestParseListRef_AcceptsWhatTheOperatorActuallyHas(t *testing.T) {
	cases := []struct {
		ref      string
		wantID   string
		wantName bool
	}{
		{"https://app.hubspot.com/contacts/8112310/objectLists/30781/filters", "30781", false},
		{"https://app.hubspot.com/contacts/8112310/lists/30781", "30781", false},
		{" 30781 ", "30781", false},
		{"26Q1 - CNCF - KubeCon Europe - Master", "", true},
		{"   ", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.ref, func(t *testing.T) {
			id, isName := ParseListRef(tc.ref)
			assert.Equal(t, tc.wantID, id)
			assert.Equal(t, tc.wantName, isName)
		})
	}
}

// TestPickNameMatches_AmbiguityResolvesToNothing pins the refusal. Picking the
// first of several partial matches would run QA on a list the operator never
// meant and then report the verdict under the name they typed — a PASS for the
// wrong asset.
func TestPickNameMatches_AmbiguityResolvesToNothing(t *testing.T) {
	hits := []ListCandidate{
		{ListID: "1", Name: "26Q1 - CNCF - KubeCon Europe - Master"},
		{ListID: "2", Name: "26Q1 - CNCF - KubeCon Europe - Master - Combined Suppression"},
	}

	chosen, ambiguous := PickNameMatches("KubeCon Europe", hits)
	assert.Nil(t, chosen)
	assert.Len(t, ambiguous, 2, "several partial matches must be handed back for the operator to disambiguate")

	chosen, ambiguous = PickNameMatches("  26q1 - cncf - kubecon europe - master  ", hits)
	require.NotNil(t, chosen, "an exact case-insensitive match is unambiguous even when another list contains it")
	assert.Equal(t, "1", chosen.ListID)
	assert.Empty(t, ambiguous)

	chosen, ambiguous = PickNameMatches("nothing like this", nil)
	assert.Nil(t, chosen)
	assert.Empty(t, ambiguous, "no hits is 'not found', which is a different answer from 'ambiguous'")

	twoExact := []ListCandidate{
		{ListID: "3", Name: "26Q1 - CNCF - KubeCon Europe - Master"},
		{ListID: "4", Name: "26Q1 - CNCF - KubeCon Europe - Master"},
	}
	chosen, ambiguous = PickNameMatches("26Q1 - CNCF - KubeCon Europe - Master", twoExact)
	assert.Nil(t, chosen, "HubSpot does not enforce unique list names, so two exact matches must not resolve to either one")
	assert.Len(t, ambiguous, 2, "both exact matches must be handed back for the operator to disambiguate")
}

// TestReferencedListIDs_ReadsTheOperatorNotTheType pins the whole reason this
// helper exists. Both directions carry filterType IN_LIST, so a reader that keyed
// off the type would count every exclusion as an inclusion and turn the
// suppression check inside out — reporting suppression as applied on a list that
// includes the opt-out list.
func TestReferencedListIDs_ReadsTheOperatorNotTheType(t *testing.T) {
	filters := []ListFilter{
		inList("111", "IN_LIST"),
		inList("999", "NOT_IN_LIST"),
		inList("111", "IN_LIST"),
		inList("222", "IN_LIST"),
		{FilterType: "PROPERTY", Property: "country", Operator: "IN_LIST"},
	}

	assert.Equal(t, []string{"111", "222"}, ReferencedListIDs(filters, "IN_LIST"),
		"de-duplicated in first-seen order, and a PROPERTY filter is not a list reference")
	assert.Equal(t, []string{"999"}, ReferencedListIDs(filters, "NOT_IN_LIST"))
}

// TestCheckSignalMapping_DropsExclusionsBeforeJudging pins the subtraction the
// check's comment argues for. A geography-only list that also suppresses opt-outs
// must still FAIL: counting the exclusion's signature as evidence would rescue
// exactly the purchased-list-shaped audience this check exists to catch.
func TestCheckSignalMapping_DropsExclusionsBeforeJudging(t *testing.T) {
	names := map[string]string{"999": "LF Global Opt-Outs"}
	filters := []ListFilter{
		{FilterType: "PROPERTY", Property: "country"},
		inList("999", "NOT_IN_LIST"),
	}

	got := CheckSignalMapping(filters, names, nil)
	assert.Equal(t, VerdictFail, got.Verdict)
	require.Len(t, got.Findings, 1)
	assert.Equal(t, SeverityHigh, got.Findings[0].Severity)
	assert.NotEmpty(t, got.Findings[0].Fix, "a finding an operator cannot act on trains them to ignore the report")
}

// TestCheckSignalMapping_Outcomes covers the three remaining answers. The
// membership case is the one worth naming: "IN_LIST 12345" carries no signal at
// all, and only the referenced list's NAME makes it classifiable.
func TestCheckSignalMapping_Outcomes(t *testing.T) {
	// Both spellings of the same list, because the portal uses both and the hint is
	// a stem: "Registrants" is the commoner name, and a stem that only matched
	// "Registration" would report NEEDS VERIFY on the clearest possible PASS.
	for _, name := range []string{"KubeCon Europe 2026 Registrants", "KubeCon Europe 2026 Registration"} {
		t.Run("engagement via the referenced list name "+name, func(t *testing.T) {
			got := CheckSignalMapping(
				[]ListFilter{inList("111", "IN_LIST")},
				map[string]string{"111": name}, nil,
			)
			assert.Equal(t, VerdictPass, got.Verdict)
			assert.Empty(t, got.Findings)
		})
	}

	t.Run("a manual list has nothing to inspect", func(t *testing.T) {
		got := CheckSignalMapping(nil, nil, nil)
		assert.Equal(t, VerdictNeedsVerify, got.Verdict)
		require.Len(t, got.Findings, 1)
		assert.Equal(t, SeverityMedium, got.Findings[0].Severity)
		assert.Contains(t, got.Findings[0].Message, "static/manual")
	})

	t.Run("an unreadable filter is neither a pass nor a fail", func(t *testing.T) {
		got := CheckSignalMapping([]ListFilter{{FilterType: "SOMETHING_NEW"}, {FilterType: "PROPERTY", Property: "hs_lead_score"}}, nil, nil)
		assert.Equal(t, VerdictNeedsVerify, got.Verdict,
			"an unrecognised shape must not FAIL a good list, and must not PASS a bad one")
	})

	t.Run("an all-empty signature set does not pass", func(t *testing.T) {
		got := CheckSignalMapping([]ListFilter{{}, {}}, nil, nil)
		assert.Equal(t, VerdictFail, got.Verdict,
			"filters carrying none of the fields we read count as firmographic-or-unknown, never as engagement")
	})
}

// TestCheckSuppression_EUWithoutGDPRIsTheOnlyFail pins the one CRITICAL in this
// service. It is the single condition that blocks rather than warns, so a
// severity downgrade here converts a compliance stop into a line of advice.
func TestCheckSuppression_EUWithoutGDPRIsTheOnlyFail(t *testing.T) {
	got := CheckSuppression([]string{"LF Global Opt-Outs"}, nil, true, false)
	assert.Equal(t, VerdictFail, got.Verdict)
	assert.False(t, got.AppliedGDPR)
	assert.True(t, got.AppliedOptOut)
	require.NotEmpty(t, got.Findings)
	assert.Equal(t, SeverityCritical, got.Findings[0].Severity)
	assert.Contains(t, got.Findings[0].Message, "GDPR")

	clean := CheckSuppression([]string{"LF Events GDPR Suppression", "LF Global Opt-Outs"}, nil, true, false)
	assert.Equal(t, VerdictPass, clean.Verdict)
	assert.True(t, clean.AppliedGDPR)
	assert.True(t, clean.AppliedOptOut)
	assert.Empty(t, clean.Findings)
}

// TestCheckSuppression_DoesNotDoublePenaliseOneCause pins the finding-count
// discipline the switch encodes. A list that excludes something non-GDPR-named
// gets ONE finding (the opt-out one); putting three findings on one cause buries
// the one that matters.
func TestCheckSuppression_DoesNotDoublePenaliseOneCause(t *testing.T) {
	withOther := CheckSuppression([]string{"Hard Bounces"}, nil, false, false)
	require.Len(t, withOther.Findings, 1)
	assert.Equal(t, SeverityHigh, withOther.Findings[0].Severity)
	assert.Contains(t, withOther.Findings[0].Message, "Opt-Out")

	withNothing := CheckSuppression(nil, nil, false, false)
	require.Len(t, withNothing.Findings, 2,
		"a list that excludes NOTHING is told about both the missing GDPR list and the missing opt-out list")
	assert.Equal(t, VerdictNeedsVerify, withNothing.Verdict,
		"neither of those is a CRITICAL, so the check warns rather than blocks")
}

// TestCheckSuppression_CanadaAsksForConfirmationNotForAList pins the deliberate
// oddity: this portal has no CASL suppression list under any name, so the check
// cannot ask for one to be applied. A remediation the operator cannot perform is
// worse than none.
func TestCheckSuppression_CanadaAsksForConfirmationNotForAList(t *testing.T) {
	got := CheckSuppression(nil, nil, false, true)
	var casl *Finding
	for i := range got.Findings {
		if assert.NotEmpty(t, got.Findings[i].Fix) && strings.Contains(got.Findings[i].Message, "Canada") {
			casl = &got.Findings[i]
		}
	}
	require.NotNil(t, casl, "targeting Canada with no suppression of any kind must be reported")
	assert.Equal(t, SeverityMedium, casl.Severity)
	assert.Contains(t, casl.Fix, "confirm")

	quiet := CheckSuppression([]string{"LF Master Exclusion", "LF Global Opt-Outs"}, nil, false, true)
	for _, f := range quiet.Findings {
		assert.NotContains(t, f.Message, "Canada",
			"a generic suppression exclusion satisfies the Canada check; repeating it would be noise")
	}
}

// An unreadable referenced name is missing evidence, not firmographic evidence: the
// check says which list it could not read rather than judging the list on what is
// left (#399). A 404'd list (genuinely "", not unreadable) keeps the generic answer.
func TestCheckSignalMapping_AnUnreadableNameIsNotVerifiedRatherThanFailed(t *testing.T) {
	filters := []ListFilter{{FilterType: "PROPERTY", Property: "country"}, inList("111", "IN_LIST")}
	names := map[string]string{"111": ""}

	got := CheckSignalMapping(filters, names, map[string]bool{"111": true})
	assert.Equal(t, VerdictNeedsVerify, got.Verdict, "an unread name must not produce the FAIL")
	require.Len(t, got.Findings, 1)
	assert.Contains(t, got.Findings[0].Message, "Could not read")
	assert.Contains(t, got.Findings[0].Message, "111", "the finding names the list it could not read")

	gone := CheckSignalMapping(filters, names, nil)
	assert.Equal(t, VerdictNeedsVerify, gone.Verdict)
	require.Len(t, gone.Findings, 1)
	assert.NotContains(t, gone.Findings[0].Message, "Could not read", "a list with no name is not an unread one")

	excluded := CheckSignalMapping([]ListFilter{{FilterType: "PROPERTY", Property: "country"}, inList("111", "NOT_IN_LIST")}, names, map[string]bool{"111": true})
	assert.Equal(t, VerdictFail, excluded.Verdict, "an unreadable EXCLUSION carries no inclusion signal either way")
}

// An unreadable exclusion name withholds every absence finding and says what it could
// not verify instead (#399). An EU audience whose GDPR suppression is unverified stays
// blocked (fail closed), but on an "unverified" finding, never "not found". What WAS read
// is still credited.
func TestCheckSuppression_AnUnreadableExclusionIsNotVerifiedRatherThanAbsent(t *testing.T) {
	got := CheckSuppression([]string{"LF Global Opt-Outs"}, []string{"601"}, true, true)
	assert.Equal(t, VerdictFail, got.Verdict, "an EU send with no verified GDPR suppression stays blocked")
	assert.False(t, got.AppliedGDPR)
	assert.True(t, got.AppliedOptOut, "a suppression that was read is still credited")
	assert.Equal(t, []string{"601"}, got.UnverifiedListIDs)
	require.Len(t, got.Findings, 1, "the unverified finding replaces the absence ones")
	assert.Equal(t, SeverityCritical, got.Findings[0].Severity)
	assert.Contains(t, got.Findings[0].Message, "Could not read excluded list(s) 601")
	assert.NotContains(t, got.Findings[0].Message, "No GDPR suppression list found", "unread is not absent")
	assert.NotContains(t, got.Findings[0].Message, "Opt-Out", "the opt-out was read and found")

	notEU := CheckSuppression([]string{"Hard Bounces"}, []string{"601"}, false, false)
	assert.Equal(t, VerdictNeedsVerify, notEU.Verdict)
	require.Len(t, notEU.Findings, 1)
	assert.Equal(t, SeverityHigh, notEU.Findings[0].Severity, "outside the EU an unverified suppression is a NEEDS VERIFY")
	assert.Contains(t, notEU.Findings[0].Message, "Global Opt-Out")

	nothingRead := CheckSuppression(nil, []string{"601", "601"}, false, false)
	assert.Equal(t, VerdictNeedsVerify, nothingRead.Verdict)
	require.Len(t, nothingRead.Findings, 1, "one finding for one cause, not the excludes-NOTHING pair")
	assert.Equal(t, []string{"601"}, nothingRead.UnverifiedListIDs)

	covered := CheckSuppression([]string{"LF Events GDPR Suppression", "LF Global Opt-Outs"}, []string{"601"}, true, false)
	assert.Equal(t, VerdictPass, covered.Verdict, "nothing left to verify once both were read")
	assert.Empty(t, covered.Findings)
	assert.Equal(t, []string{"601"}, covered.UnverifiedListIDs, "the unread id is still reported")
}

// TestCheckExclusionCompleteness_ZeroExclusionsFails pins the coarse check. Zero
// exclusions means no unsubscribe, no opt-out and no non-marketable filter, which
// is a send that should not go out whichever specific list is missing.
func TestCheckExclusionCompleteness_ZeroExclusionsFails(t *testing.T) {
	none := CheckExclusionCompleteness([]ListFilter{inList("111", "IN_LIST")}, 0, nil)
	assert.Equal(t, VerdictFail, none.Verdict)
	assert.Zero(t, none.ExclusionCount)
	require.Len(t, none.Findings, 1)
	assert.Equal(t, SeverityHigh, none.Findings[0].Severity)

	some := CheckExclusionCompleteness([]ListFilter{
		inList("111", "IN_LIST"),
		inList("999", "NOT_IN_LIST"),
		inList("998", "NOT_IN_LIST"),
	}, 0, nil)
	assert.Equal(t, VerdictPass, some.Verdict)
	assert.Equal(t, 2, some.ExclusionCount)
	assert.Empty(t, some.Findings)
}

// A send-time suppression that could not be read is never counted, but it means "zero
// exclusions" is not established either: NEEDS VERIFY naming it, not the FAIL (#399).
func TestCheckExclusionCompleteness_AnUnreadableSendTimeListIsNotVerified(t *testing.T) {
	got := CheckExclusionCompleteness([]ListFilter{inList("111", "IN_LIST")}, 0, []string{"601"})
	assert.Equal(t, VerdictNeedsVerify, got.Verdict)
	assert.Zero(t, got.ExclusionCount, "an unread list is not counted")
	require.Len(t, got.Findings, 1)
	assert.Contains(t, got.Findings[0].Message, "601")

	counted := CheckExclusionCompleteness([]ListFilter{inList("999", "NOT_IN_LIST")}, 0, []string{"601"})
	assert.Equal(t, VerdictPass, counted.Verdict, "a list with a real exclusion still passes")
}

// TestVerdictFromFindings_OnlyCriticalFails pins the mapping. A HIGH that failed
// the check would block sends on findings the operator is meant to look at, and
// operators route around a gate that blocks everything.
func TestVerdictFromFindings_OnlyCriticalFails(t *testing.T) {
	assert.Equal(t, VerdictPass, VerdictFromFindings(nil))
	assert.Equal(t, VerdictNeedsVerify, VerdictFromFindings([]Finding{{Severity: SeverityHigh}}))
	assert.Equal(t, VerdictNeedsVerify, VerdictFromFindings([]Finding{{Severity: SeverityMedium}}))
	assert.Equal(t, VerdictFail, VerdictFromFindings([]Finding{{Severity: SeverityMedium}, {Severity: SeverityCritical}}),
		"a CRITICAL anywhere in the set fails the check, not only as the first finding")
}

// TestCombineVerdicts_TakesTheWorst pins the roll-up. A list-level PASS is read as
// permission to send, so one failing check must not be averaged away.
func TestCombineVerdicts_TakesTheWorst(t *testing.T) {
	assert.Equal(t, VerdictPass, CombineVerdicts())
	assert.Equal(t, VerdictPass, CombineVerdicts(VerdictPass, VerdictPass))
	assert.Equal(t, VerdictNeedsVerify, CombineVerdicts(VerdictPass, VerdictNeedsVerify))
	assert.Equal(t, VerdictFail, CombineVerdicts(VerdictNeedsVerify, VerdictFail, VerdictPass))
}

// TestOrderFindings_SeverityFirstStableWithin pins that the order is part of the
// answer. The reader acts on the top of the report, so a CRITICAL missing-GDPR
// finding sitting below a MEDIUM "confirm this manually" is a compliance failure
// an operator can plausibly miss — while reordering WITHIN a severity would claim
// a priority the checks never expressed.
func TestOrderFindings_SeverityFirstStableWithin(t *testing.T) {
	in := []Finding{
		{Severity: SeverityMedium, Message: "medium first"},
		{Severity: SeverityHigh, Message: "high first"},
		{Severity: SeverityCritical, Message: "the critical"},
		{Severity: SeverityMedium, Message: "medium second"},
		{Severity: Severity("FUTURE"), Message: "unknown severity"},
		{Severity: SeverityHigh, Message: "high second"},
	}
	got := OrderFindings(in)

	assert.Equal(t, []string{
		"the critical", "high first", "high second", "medium first", "medium second", "unknown severity",
	}, messages(got))
	assert.Equal(t, "medium first", in[0].Message, "the input slice must not be reordered in place")
}

// messages is the findings' messages in order, which is what the ordering
// assertions actually read.
func messages(findings []Finding) []string {
	out := make([]string, 0, len(findings))
	for _, f := range findings {
		out = append(out, f.Message)
	}
	return out
}

// Two lists sharing an exact name must disambiguate, not silently pick one. Before this,
// `len(exact) > 0` suppressed the ambiguity branch, so `matches[0]` resolved to whichever
// order HubSpot happened to return -- QA would then audit an arbitrary list and report a
// verdict under the name the operator typed. Duplicate names are reachable in a real
// portal, especially after an ambiguous create leaves a second list behind.
func TestPickNameMatchesDisambiguatesDuplicateExactNames(t *testing.T) {
	hits := []ListCandidate{
		{ListID: "1", Name: "KubeCon NA 2026 - Registrants"},
		{ListID: "2", Name: "KubeCon NA 2026 - Registrants"},
	}

	chosen, ambiguous := PickNameMatches("KubeCon NA 2026 - Registrants", hits)

	if chosen != nil {
		t.Errorf("two lists share this exact name, so QA picked an arbitrary one (%s) instead of asking", chosen.ListID)
	}
	if len(ambiguous) != 2 {
		t.Fatalf("want both candidates offered for disambiguation, got %d", len(ambiguous))
	}
}

// The single-exact-match case must still resolve, or the fix above would make every
// lookup ambiguous and the QA panel unusable.
func TestPickNameMatchesStillResolvesASingleExactMatch(t *testing.T) {
	hits := []ListCandidate{
		{ListID: "1", Name: "KubeCon NA 2026 - Registrants"},
		{ListID: "2", Name: "KubeCon NA 2026 - Speakers"},
	}

	chosen, ambiguous := PickNameMatches("KubeCon NA 2026 - Registrants", hits)

	if chosen == nil || chosen.ListID != "1" {
		t.Fatalf("a single exact match must resolve; got %v", chosen)
	}
	if len(ambiguous) != 0 {
		t.Errorf("a single exact match must not be ambiguous; got %d candidates", len(ambiguous))
	}
}

// TestCheckCurrentRegistrants pins the A-02 gap: an event's own registration list offered as
// an INCLUDE, with all three existing checks passing.
//
// Verified on AGNTCon + MCPCon North America (2026-09-30): the edition's registration list,
// 1,346 contacts, was offered as an include, ticking it raised nothing, and QA passed. The
// other three checks read consent suppression and filter shape; none reads the audience's
// own intent.
//
// The table is the whole point. Two earlier versions of this predicate flagged lists that are
// CORRECT to include, and a check that cries wolf on the common case gets switched off:
//   - event tokens alone  -> flagged a PAST edition (the strongest evidence a first edition
//     has) and a SIBLING region (a different event).
//   - tokens + year       -> still flagged the sibling, which shares both.
//   - tokens + year + a full-token-set rule -> still wrong, and this is the version the
//     docblock here used to describe. Counting tokens cannot answer the region question: the
//     shipped code asks `isOtherEdition`/`editionRegions` whether the list names a DIFFERENT
//     region, and admits on `MatchLastSent`'s distinctive tier once that is settled separately.
//     See `builder_qa.go` -- "isOtherEdition is what separates a sibling region, not the token
//     count".
func TestCheckCurrentRegistrants(t *testing.T) {
	const eventName = "AGNTCon + MCPCon North America 2026"

	cases := []struct {
		name     string
		listName string
		wantFail bool
		why      string
	}{
		{
			name:     "this edition's own registration list",
			listName: "26Q2 AGNTCon + MCPCon North America 2026 Event Registration",
			wantFail: true,
			why:      "every invitation would go to someone who already registered",
		},
		{
			name:     "this edition's attendees, named differently",
			listName: "AGNTCon + MCPCon North America 2026 - Attendees",
			wantFail: true,
			why:      "attendee and registrant are the same population for a pre-event send",
		},
		{
			name:     "a PAST edition's registrants",
			listName: "25Q2 AGNTCon North America 2025 Event Registration",
			wantFail: false,
			why:      "the strongest evidence a first-edition send has; flagging it would be wrong far more often than right",
		},
		{
			// This past edition carries the IDENTICAL token set -- overlap=4, the same as the
			// current edition -- so nothing but the year separates it.
			//
			// It does NOT uniquely bind the year gate: measured against the real gate sequence,
			// the 2025 case above is rejected by the year gate too, not by a token rule. The
			// docblock here used to claim otherwise, reasoning from a full-token-set rule the
			// shipped code does not implement.
			name:     "a past edition with the identical token set",
			listName: "24Q2 AGNTCon + MCPCon North America 2024 Event Registration",
			wantFail: false,
			why:      "only the year separates this from the current edition",
		},
		{
			name:     "a sibling region's registrants",
			listName: "26Q1 AGNTCon + MCPCon Japan 2026 Event Registration",
			wantFail: false,
			why:      "same series and same year, different event",
		},
		{
			name:     "an unrelated event's registrants",
			listName: "26Q2 PyTorch Conference 2026 Event Registration",
			wantFail: false,
			why:      "a portfolio holds many registration lists",
		},
		{
			name:     "this event's web visitors",
			listName: "26Q2 - AGNTCon North America Web Visitors",
			wantFail: false,
			why:      "not a registration list at all",
		},
		{
			name:     "this event's speakers",
			listName: "26Q2 AGNTCon + MCPCon North America 2026 Speakers",
			wantFail: false,
			why:      "a speaker has not necessarily registered",
		},
		{
			name:     "a portfolio suppression list",
			listName: "LF Global Opt-Outs",
			wantFail: false,
			why:      "carries no registration signal and no event tokens",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := CheckCurrentRegistrants(eventName, []string{tc.listName})

			if tc.wantFail {
				if got.Verdict != VerdictFail {
					t.Fatalf("verdict = %q, want FAIL: %s", got.Verdict, tc.why)
				}
				if len(got.Findings) != 1 {
					t.Fatalf("findings = %d, want 1", len(got.Findings))
				}
				if got.Findings[0].Severity != SeverityCritical {
					t.Errorf("severity = %q, want CRITICAL; a send to people who already hold a ticket is not advisory", got.Findings[0].Severity)
				}
				if !strings.Contains(got.Findings[0].Message, tc.listName) {
					t.Errorf("message does not name the offending list, so the operator cannot act on it: %q", got.Findings[0].Message)
				}
				return
			}
			if got.Verdict != VerdictPass {
				t.Fatalf("verdict = %q, want PASS: %s", got.Verdict, tc.why)
			}
		})
	}
}

// TestNamesRegistrants pins the predicate that replaced a `strings.Contains` hint scan.
//
// `strings.Contains(name, "registered")` could not tell this event's registrants from the people
// who have NOT registered, because "unregistered" contains "registered". Every name in the negated
// group below matched before this, so "KubeCon 2026 - Unregistered Prospects" -- the list a
// registration-push send most obviously SHOULD include -- failed QA as CRITICAL.
//
// Enumerated rather than sampled, in both directions. The plain group carries the names a first
// attempt broke: it looked for a negating word ANYWHERE in the name, which made "Registrants
// (De-duplicated)" and "Registration - No Discount" undecidable. The negation has to sit ON the
// registration term, which is a question about structure; "does any negating spelling appear" is a
// denylist, and a denylist over spellings does not converge.
func TestNamesRegistrants(t *testing.T) {
	negated := []string{
		"KubeCon 2026 - Unregistered Prospects",
		"Not Registered",
		"KubeCon NA 2026 - Non-Registered Leads",
		"Unregistered - KubeCon Europe 2026",
		"KubeCon 2026 - Never Attended",
		"KubeCon 2026 - Not Attendees",
		"KubeCon 2026 - Deregistered",
		"KubeCon 2026 - Pre-registration Interest",
		"KubeCon 2026 - Unattended Sessions",
		// A negation separated from the term by intervening words. The second version of this
		// predicate required ADJACENCY, so every one of these read as plain and produced the
		// false CRITICAL the first version was written to remove.
		"KubeCon 2026 - Not Yet Registered",
		"KubeCon 2026 - Not Currently Registered",
		"KubeCon 2026 - Have Not Registered",
		"KubeCon 2026 - Never Yet Registered",
		"KubeCon 2026 - Not Registered Yet",
		// A contraction, in both the spellings an operator types.
		"KubeCon 2026 - Haven't Registered",
		"KubeCon 2026 - Havent Registered",
		// A non-ASCII leading character. Go's `\b` is ASCII-only, so there is no boundary between
		// "Ü" and "n" and the `un` prefix never matched -- the unsafe direction, a false CRITICAL
		// on the list a registration push is FOR.
		"KubeCon 2026 Ünregistered",
		// A fused prefix that qualifies rather than negates: neither names THIS edition's own
		// registrant set, so neither may reach the CRITICAL finding.
		"KubeCon 2026 - Co-Registrants",
		"KubeCon 2026 - Anti-Registration",
		"KubeCon 2026 - Misregistered",
		"Reregistered",
	}
	plain := []string{
		"26Q1 KubeCon Europe 2026 Event Registration",
		"KubeCon NA 2026 - Registrants",
		"KubeCon NA 2026 - Attendees",
		"KubeCon NA 2026 - Attended",
		"KubeCon 2026 Registered Users",
		// Each of these carries a word a spelling denylist catches, negating something else.
		"KubeCon NA 2026 - Registrants (De-duplicated)",
		"Open Source Summit 2026 Registration - No Discount",
		"KubeCon 2026 Registration - Denver",
		"PyTorch Conference 2026 Registered - Nonprofit Rate",
		"KubeCon 2026 Attendees - Presenters",
		"KubeCon 2026 Registrants - Premium",
		"KubeCon EU 2026 - Event Registration (Unpaid)",
		"KubeCon 2026 Attendees - Denmark",
		// ANY un-negated occurrence decides it, not the first one.
		"Not Registered - Event Registration List",
		// A negating word in a DIFFERENT phrase negates something else. A negation reaches only
		// to the end of its own phrase, which is what keeps these plain.
		"KubeCon 2026 - Not Interested - Registration List",
		// A decorated capital that folds to a real term. Judging the raw string read this as NO
		// mention at all and missed a real registrant list -- the quiet direction of the same bug.
		"KubeCon 2026 - REGİSTRANTS",
	}
	// A term must be a whole token. An optional `\b?` in the second version could match empty, so
	// any word merely ENDING in a stem matched and reached the CRITICAL finding.
	none := []string{"KubeCon 2026 - Prospects", "KubeCon 2026", "LF Global Opt-Outs",
		"xregistrants", "bioregistration", "KubeCon 2026 - Preregistrationsomething"}

	for _, name := range negated {
		if got := namesRegistrants(name); got != registrantNamingNegated {
			t.Errorf("namesRegistrants(%q) = %v, want negated; the people who have NOT registered are who this send is FOR", name, got)
		}
	}
	for _, name := range plain {
		if got := namesRegistrants(name); got != registrantNamingPlain {
			t.Errorf("namesRegistrants(%q) = %v, want plain; a legitimate registrant list was made undecidable", name, got)
		}
	}
	for _, name := range none {
		if got := namesRegistrants(name); got != registrantNamingNone {
			t.Errorf("namesRegistrants(%q) = %v, want none", name, got)
		}
	}
}

// TestCheckCurrentRegistrants_UndecidableCauses pins the two NEEDS VERIFY causes separately, and
// the roll-up that reports both.
//
// Neither was driven by any test: the only reference to the "names no region" message was an
// assertion that it is ABSENT, so deleting `undecidable = true` broke nothing. It is a
// verdict-changing branch -- it turns PASS into NEEDS VERIFY -- and `make([]Finding, 0, 2)` exists
// solely to hold both causes at once.
//
// They are reported separately on purpose: the region cause and the naming cause send the operator
// to check different things, so one message standing in for both would misdirect.
func TestCheckCurrentRegistrants_UndecidableCauses(t *testing.T) {
	t.Run("the event names no region and the list does", func(t *testing.T) {
		// "KubeCon 2026" against "26Q1 KubeCon Europe 2026 Event Registration": the list may be
		// this event's regional edition or a sibling's, and the event name cannot decide it.
		got := CheckCurrentRegistrants("KubeCon 2026", []string{"26Q1 KubeCon Europe 2026 Event Registration"})

		if got.Verdict != VerdictNeedsVerify {
			t.Fatalf("verdict = %q, want NEEDS VERIFY; an undecidable region read as a pass", got.Verdict)
		}
		if len(got.Findings) != 1 {
			t.Fatalf("findings = %d, want 1", len(got.Findings))
		}
		if !strings.Contains(got.Findings[0].Message, "names no region") {
			t.Errorf("the region cause was not reported: %q", got.Findings[0].Message)
		}
	})

	t.Run("both causes in one audit", func(t *testing.T) {
		got := CheckCurrentRegistrants("KubeCon 2026", []string{
			"26Q1 KubeCon Europe 2026 Event Registration",
			"26Q1 KubeCon 2026 - Unregistered Prospects",
		})

		if got.Verdict != VerdictNeedsVerify {
			t.Fatalf("verdict = %q, want NEEDS VERIFY", got.Verdict)
		}
		if len(got.Findings) != 2 {
			t.Fatalf("findings = %d, want 2; the two causes send the operator to check different things", len(got.Findings))
		}
		joined := got.Findings[0].Message + "\n" + got.Findings[1].Message
		if !strings.Contains(joined, "names no region") {
			t.Errorf("the region cause is missing: %q", joined)
		}
		if !strings.Contains(joined, "negated form") {
			t.Errorf("the naming cause is missing: %q", joined)
		}
	})
}

// TestCheckCurrentRegistrants_NegatedNamesAreScopedToThisEdition pins that the negation question
// is asked LAST, after every edition gate.
//
// Asked first -- as it was when the negated-naming fix was introduced -- an unrelated event's
// negated list downgraded the whole audit: "PyTorch 2025 - Unregistered Prospects" turned an
// AGNTCon 2026 audit into NEEDS VERIFY for a list this check is not scoped to at all. Check 4
// asks one question about ONE edition, so a name it would never judge must not change its verdict.
//
// Every gate is represented: an unrelated event, an unrelated event in the same year, a PAST
// edition of this series, and a SIBLING REGION of this edition.
func TestCheckCurrentRegistrants_NegatedNamesAreScopedToThisEdition(t *testing.T) {
	const eventName = "AGNTCon + MCPCon North America 2026"

	cases := []struct {
		name     string
		listName string
		want     Verdict
		why      string
	}{
		{
			// THIS year, deliberately. With a 2025 year it was rejected by the year gate -- the
			// same gate as the past-edition case below -- so it proved nothing about the
			// unrelated-event gate it is named for, and deleting `MatchLastSent` left it passing.
			name:     "an unrelated event's negated list",
			listName: "PyTorch 2026 - Unregistered Prospects",
			want:     VerdictPass,
			why:      "a portfolio holds many such lists; none of them is this edition's registrants",
		},
		{
			name:     "an unrelated event in the same year",
			listName: "26Q2 PyTorch Conference 2026 - Not Registered",
			want:     VerdictPass,
			why:      "sharing a year is not sharing an edition",
		},
		{
			name:     "a past edition's negated list",
			listName: "25Q2 AGNTCon North America 2025 - Unregistered Prospects",
			want:     VerdictPass,
			why:      "the year gate already settles this one",
		},
		{
			name:     "a sibling region's negated list",
			listName: "26Q1 AGNTCon + MCPCon Japan 2026 - Unregistered Prospects",
			want:     VerdictPass,
			why:      "a different region is a different event, however many tokens it shares",
		},
		{
			name:     "THIS edition's negated list",
			listName: "26Q2 AGNTCon + MCPCon North America 2026 - Unregistered Prospects",
			want:     VerdictNeedsVerify,
			why:      "the only one the check is scoped to, and the only one it cannot read",
		},
		{
			name:     "THIS edition's actual registration list",
			listName: "26Q2 AGNTCon + MCPCon North America 2026 Event Registration",
			want:     VerdictFail,
			why:      "the negation reordering must not weaken the finding the check exists for",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CheckCurrentRegistrants(eventName, []string{tc.listName}).Verdict; got != tc.want {
				t.Errorf("verdict = %q, want %q: %s", got, tc.want, tc.why)
			}
		})
	}
}

// TestCheckCurrentRegistrants_NegatedRegistrationNaming pins what the check REPORTS for a name it
// cannot read, which is neither a pass nor a CRITICAL.
//
// Flagging it CRITICAL fails QA for the right list; passing it silently hides the inclusion this
// check exists to catch. Undecidable is the honest answer, and it is already how this check reports
// a region it cannot resolve.
func TestCheckCurrentRegistrants_NegatedRegistrationNaming(t *testing.T) {
	const eventName = "AGNTCon + MCPCon North America 2026"

	got := CheckCurrentRegistrants(eventName, []string{"26Q2 AGNTCon + MCPCon North America 2026 - Unregistered Prospects"})

	if got.Verdict != VerdictNeedsVerify {
		t.Fatalf("verdict = %q, want NEEDS VERIFY; a registration-push send's own target list is not a QA failure", got.Verdict)
	}
	if len(got.Findings) != 1 {
		t.Fatalf("findings = %d, want 1", len(got.Findings))
	}
	if got.Findings[0].Severity != SeverityMedium {
		t.Errorf("severity = %q, want MEDIUM; an unreadable name is not the same as a confirmed inclusion", got.Findings[0].Severity)
	}
	if !strings.Contains(got.Findings[0].Message, "Unregistered Prospects") {
		t.Errorf("message does not name the list the operator has to check: %q", got.Findings[0].Message)
	}
	if strings.Contains(got.Findings[0].Message, "names no region") {
		t.Errorf("reported the REGION cause for a naming problem, so the operator would check the wrong thing: %q", got.Findings[0].Message)
	}
}

// TestCheckCurrentRegistrants_MatchesThisServicesOwnNamingConvention pins the false NEGATIVE
// that a raw year substring produced.
//
// `MasterListName` writes a two-digit QUARTER code, not a four-digit year --
// `builder_master_test.go` pins "26Q1 - CNCF - KubeCon Europe - Master". So a list this service
// created itself carries no "2026" anywhere, and the check PASSED on it. Measured before fixing:
// "26Q1 - CNCF - KubeCon Europe - Registrants" returned PASS while the same name with "2026"
// spliced in returned FAIL -- the check was keyed on an accident of one list's name.
//
// This is the dangerous direction. A false positive gets the check switched off; a false negative
// lets the send go out to people who already registered, which is the whole point of check 4.
func TestCheckCurrentRegistrants_MatchesThisServicesOwnNamingConvention(t *testing.T) {
	const eventName = "KubeCon Europe 2026"

	for _, listName := range []string{
		"26Q1 - CNCF - KubeCon Europe - Event Registration",
		"26Q1 - CNCF - KubeCon Europe - Registrants",
		"26Q1 - CNCF - KubeCon Europe 2026 - Registrants",
	} {
		t.Run(listName, func(t *testing.T) {
			if got := CheckCurrentRegistrants(eventName, []string{listName}); got.Verdict != VerdictFail {
				t.Fatalf("verdict = %q, want FAIL; this is a list this service names itself", got.Verdict)
			}
		})
	}

	// And the quarter code is compared on its YEAR digits, not by substring: a PRIOR edition
	// written in the same convention must still pass.
	prior := CheckCurrentRegistrants(eventName, []string{"25Q4 - CNCF - KubeCon Europe - Registrants"})
	if prior.Verdict == VerdictFail {
		t.Error("a prior edition in the same naming convention must not be FAILed")
	}
}

// TestCheckCurrentRegistrants_WithoutAnEventNameDoesNotRun pins the difference between a
// question nobody asked and one this check cannot answer.
//
// No event name means the caller did not ask. Returning NEEDS VERIFY there would flip EVERY
// existing audit's Overall -- today no caller supplies an event name, since the UI is not wired
// -- and append a finding to audits the check has nothing to say about. A check that cannot run
// must not make unrelated results look worse; that is how a check gets removed.
//
// The zero Check is what `currentRegistrantsResult` omits from the wire and what
// `CombineVerdicts` treats as inert.
func TestCheckCurrentRegistrants_WithoutAnEventNameDoesNotRun(t *testing.T) {
	got := CheckCurrentRegistrants("", []string{"26Q2 AGNTCon + MCPCon North America 2026 Event Registration"})

	if got.Verdict != "" {
		t.Fatalf("verdict = %q, want the zero Check; an absent event name is a question nobody asked", got.Verdict)
	}
	if len(got.Findings) != 0 {
		t.Fatalf("findings = %d, want 0; there is nothing to report about a check that did not run", len(got.Findings))
	}

	// And the consequence that made this blocking: an existing caller's roll-up is unchanged.
	if overall := CombineVerdicts(VerdictPass, VerdictPass, VerdictPass, got.Verdict); overall != VerdictPass {
		t.Errorf("Overall = %q, want PASS; check 4 must not change a verdict for callers that do not use it", overall)
	}
}

// TestCheckCurrentRegistrants_AnAllGenericEventNameIsNotAPass pins the case no token rule can
// decide.
//
// "Open Source Summit" is entirely portfolio-common words, so its distinctive tier is EMPTY and
// the event name carries no region of its own. Measured: the edition's own registration list and
// "Open Source Summit Japan 2026" BOTH score overlap=3 against the same three generic tokens.
// Nothing separates them.
//
// Flagging would hit a sibling's list, which is correct to include. Passing would miss this
// edition's own, which is the defect the check exists for. Neither is defensible, so it reports
// NEEDS VERIFY and names what the operator has to confirm.
func TestCheckCurrentRegistrants_AnAllGenericEventNameIsNotAPass(t *testing.T) {
	got := CheckCurrentRegistrants("Open Source Summit 2026", []string{"26Q2 Open Source Summit 2026 Event Registration"})

	if got.Verdict != VerdictNeedsVerify {
		t.Fatalf("verdict = %q, want NEEDS VERIFY", got.Verdict)
	}
	if len(got.Findings) == 0 {
		t.Fatal("a NEEDS VERIFY with no finding tells the operator nothing to do")
	}

	// And the sibling that motivated it: the same name must not be FAILed either.
	sibling := CheckCurrentRegistrants("Open Source Summit 2026", []string{"26Q2 Open Source Summit Japan 2026 Event Registration"})
	if sibling.Verdict == VerdictFail {
		t.Error("a sibling region's list must never be FAILed; including it is a legitimate choice")
	}
}

// TestCheckCurrentRegistrants_AnEventNameWithNoYearIsNotAPass is the same reasoning one step
// in: with no year in the event name, this edition cannot be told from an earlier one, and
// substituting the current year would flag a list the operator may have chosen on purpose.
func TestCheckCurrentRegistrants_AnEventNameWithNoYearIsNotAPass(t *testing.T) {
	got := CheckCurrentRegistrants("AGNTCon + MCPCon North America", []string{"26Q2 AGNTCon + MCPCon North America 2026 Event Registration"})

	if got.Verdict != VerdictNeedsVerify {
		t.Fatalf("verdict = %q, want NEEDS VERIFY", got.Verdict)
	}
}

// TestCombineVerdicts_AnEmptyVerdictIsInertAndAnUnknownOneIsNot pins both arms added for
// check 4.
//
// Empty is a check that did NOT RUN -- routine now, since check 4 is skipped whenever no event
// name reaches the audit. It must neither pass nor fail the roll-up, or every existing caller's
// overall verdict would shift.
//
// An UNKNOWN verdict is the opposite: this roll-up feeds a send decision, so a value nobody
// recognises must not resolve to the permissive answer. `severityRank` applies the same rule one
// level down.
func TestCombineVerdicts_AnEmptyVerdictIsInertAndAnUnknownOneIsNot(t *testing.T) {
	cases := []struct {
		name string
		in   []Verdict
		want Verdict
	}{
		{"empty beside passes", []Verdict{VerdictPass, VerdictPass, VerdictPass, ""}, VerdictPass},
		{"empty does not mask a needs-verify", []Verdict{VerdictPass, VerdictNeedsVerify, ""}, VerdictNeedsVerify},
		{"empty does not mask a fail", []Verdict{VerdictPass, VerdictFail, ""}, VerdictFail},
		{"empty alone", []Verdict{""}, VerdictPass},
		{"an unknown verdict is not a pass", []Verdict{VerdictPass, Verdict("WARN")}, VerdictNeedsVerify},
		{"an unknown verdict cannot outrank a fail", []Verdict{VerdictFail, Verdict("WARN")}, VerdictFail},
		// #244: a check set aside for the send's stage is inert like one that did not run --
		// and, unlike an unknown verdict, must NOT turn a clean audit into NEEDS VERIFY.
		{"not applicable beside passes", []Verdict{VerdictPass, VerdictPass, VerdictPass, VerdictNotApplicable}, VerdictPass},
		{"not applicable does not mask a fail", []Verdict{VerdictFail, VerdictNotApplicable}, VerdictFail},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CombineVerdicts(tc.in...); got != tc.want {
				t.Fatalf("CombineVerdicts(%v) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestCheckExclusionCompleteness_CountsSendTimeSuppression covers the builder's
// custom lists: no exclusion on the list, suppression applied at send time.
func TestCheckExclusionCompleteness_CountsSendTimeSuppression(t *testing.T) {
	got := CheckExclusionCompleteness(nil, 3, nil)
	assert.Equal(t, VerdictPass, got.Verdict)
	assert.Equal(t, 3, got.ExclusionCount)
	assert.Equal(t, 3, got.SendTimeCount)

	none := CheckExclusionCompleteness(nil, 0, nil)
	assert.Equal(t, VerdictFail, none.Verdict, "nothing on the list and nothing at send time is still a FAIL")
}

// A list is required only when every path through the tree is inside it.
func TestRequiredInListIDs(t *testing.T) {
	in := func(id string) string {
		return `{"filterType":"IN_LIST","operator":"IN_LIST","listId":` + id + `}`
	}
	and := func(filters ...string) string {
		return `{"filterBranchType":"AND","filterBranches":[],"filters":[` + strings.Join(filters, ",") + `]}`
	}
	or := func(branches ...string) string {
		return `{"filterBranchType":"OR","filters":[],"filterBranches":[` + strings.Join(branches, ",") + `]}`
	}
	cases := []struct {
		name string
		raw  string
		want []string
	}{
		{"one branch", or(and(in("1"), in("2"))), []string{"1", "2"}},
		{"a list in only one OR branch", or(and(in("1")), and(in("2"))), []string{}},
		{"a list in every OR branch", or(and(in("1"), in("2")), and(in("1"))), []string{"1"}},
		{"an exclusion is no membership", or(and(`{"filterType":"IN_LIST","operator":"NOT_IN_LIST","listId":9}`)), []string{}},
		{"unreadable", `{`, nil},
	}
	for _, tc := range cases {
		got := RequiredInListIDs(json.RawMessage(tc.raw))
		if tc.want == nil {
			assert.Nil(t, got, tc.name)
			continue
		}
		assert.Equal(t, tc.want, got, tc.name)
	}
}

// A list is covered only when membership of it alone puts a contact in the tree.
func TestCoveredListIDs(t *testing.T) {
	in := func(id string) string { return `{"filterType":"IN_LIST","operator":"IN_LIST","listId":` + id + `}` }
	and := func(f ...string) string {
		return `{"filterBranchType":"AND","filterBranches":[],"filters":[` + strings.Join(f, ",") + `]}`
	}
	or := func(b ...string) string {
		return `{"filterBranchType":"OR","filters":[],"filterBranches":[` + strings.Join(b, ",") + `]}`
	}
	assert.Equal(t, []string{"1", "2"}, CoveredListIDs(json.RawMessage(or(and(in("1")), and(in("2"))))), "a union covers each member")
	assert.Equal(t, []string{}, CoveredListIDs(json.RawMessage(or(and(in("1"), in("2"))))), "an intersection covers neither")
	assert.Equal(t, []string{"3"}, CoveredListIDs(json.RawMessage(or(and(in("3")), and(in("1"), in("2"))))))
	assert.Nil(t, CoveredListIDs(json.RawMessage(`{`)))
}

func TestTreeCoveredBy(t *testing.T) {
	in := func(id string) string { return `{"filterType":"IN_LIST","operator":"IN_LIST","listId":` + id + `}` }
	and := func(f ...string) string {
		return `{"filterBranchType":"AND","filterBranches":[],"filters":[` + strings.Join(f, ",") + `]}`
	}
	or := func(b ...string) string {
		return `{"filterBranchType":"OR","filters":[],"filterBranches":[` + strings.Join(b, ",") + `]}`
	}
	tree := json.RawMessage(or(and(in("1"), in("9")), and(in("2"))))
	assert.True(t, TreeCoveredBy(tree, []string{"1", "2"}), "every alternative needs a covered list")
	assert.True(t, TreeCoveredBy(tree, []string{"9", "2"}), "one condition of an AND branch is enough")
	assert.False(t, TreeCoveredBy(tree, []string{"1"}), "the second alternative remains")
	assert.False(t, TreeCoveredBy(json.RawMessage(`{`), []string{"1"}))
	assert.False(t, TreeCoveredBy(tree, nil))
}

// Conditions inside one registration branch all hold, so two event_name equalities
// allow only the editions both name.
func TestCoveredEditions_IntersectsConditionsInOneBranch(t *testing.T) {
	name := func(values ...string) string {
		return `{"filterType":"PROPERTY","property":"event_name","operation":{"operationType":"MULTISTRING","operator":"IS_ANY_OF","values":["` + strings.Join(values, `","`) + `"]}}`
	}
	branch := `{"filterBranchType":"OR","filters":[],"filterBranches":[{"filterBranchType":"AND","filters":[],"filterBranches":[` +
		`{"filterBranchType":"UNIFIED_EVENTS","eventTypeId":"6-48984571","operator":"HAS_COMPLETED","filterBranches":[],"filters":[` +
		name("KubeCon 2025", "KubeCon 2026") + `,` + name("KubeCon 2025") + `]}]}]}`
	assert.Equal(t, []string{"KubeCon 2025"}, CoveredEditions(json.RawMessage(branch)), "only 2025 satisfies both conditions")
	assert.Equal(t, []string{"KubeCon 2025"}, RegisteredEditions(json.RawMessage(branch)))
}

// Only a list every path excludes applies to the whole list.
func TestExcludedOnEveryPathIDs(t *testing.T) {
	f := func(op, id string) string {
		return `{"filterType":"IN_LIST","operator":"` + op + `","listId":` + id + `}`
	}
	and := func(fs ...string) string {
		return `{"filterBranchType":"AND","filterBranches":[],"filters":[` + strings.Join(fs, ",") + `]}`
	}
	or := func(b ...string) string {
		return `{"filterBranchType":"OR","filters":[],"filterBranches":[` + strings.Join(b, ",") + `]}`
	}
	assert.Equal(t, []string{"9"}, ExcludedOnEveryPathIDs(json.RawMessage(or(and(f("IN_LIST", "1"), f("NOT_IN_LIST", "9")), and(f("IN_LIST", "2"), f("NOT_IN_LIST", "9"))))))
	assert.Equal(t, []string{}, ExcludedOnEveryPathIDs(json.RawMessage(or(and(f("IN_LIST", "1"), f("NOT_IN_LIST", "9")), and(f("IN_LIST", "2"))))), "a branch-local exclusion is not global")
	assert.Equal(t, []string{"1"}, RequiredInListIDs(json.RawMessage(or(and(f("IN_LIST", "1"), f("NOT_IN_LIST", "9"))))), "IN_LIST requirement unchanged")
}

// TestCheckCurrentRegistrantsForStage_PostEventIsNotApplicable pins #244 at the check's own
// level: on a Post-Event send this edition's own registration list is the intended audience, so
// check 4 is reported NOT APPLICABLE (with a note, no findings) instead of the CRITICAL it raises
// for every other stage. Absent and every other stage are unchanged.
func TestCheckCurrentRegistrantsForStage_PostEventIsNotApplicable(t *testing.T) {
	const event = "AGNTCon + MCPCon North America 2026"
	included := []string{"26Q2 AGNTCon + MCPCon North America 2026 Event Registration"}

	post := CheckCurrentRegistrantsForStage(event, "Post-Event", included)
	assert.Equal(t, VerdictNotApplicable, post.Verdict)
	assert.Empty(t, post.Findings)
	assert.Contains(t, post.Note, "Post-Event")

	for _, stage := range []string{"", "Registration Push", "Final Countdown", "Survey Promo"} {
		got := CheckCurrentRegistrantsForStage(event, stage, included)
		assert.Equal(t, CheckCurrentRegistrants(event, included), got, "stage %q must run check 4 unchanged", stage)
		assert.Equal(t, VerdictFail, got.Verdict, "stage %q", stage)
	}

	assert.Equal(t, Check{}, CheckCurrentRegistrantsForStage("", "Post-Event", included),
		"no event name is still \"did not run\", whatever the stage")
}

// A name-and-year CONTAINS list also holds every co-located event recorded under one combined
// event_name, so the edition it names is evidence but not the list's whole membership: its
// display name stays in play beside it, and an equality list stays exclusive.
func TestRegistrationEvidence_AContainsMatchIsNotExclusive(t *testing.T) {
	contains, err := CurrentRegistrantsFilter("Open Source Summit Japan 2026")
	require.NoError(t, err)
	editions, exclusive := RegistrationEvidence(contains)
	assert.Equal(t, []string{"Open Source Summit Japan 2026"}, editions)
	assert.False(t, exclusive, "Embedded Linux Conference Asia's co-located registrants match it too")
	assert.Nil(t, RegisteredEditions(contains))
	assert.Equal(t, []string{"Open Source Summit Japan 2026"}, CoveredEditions(contains),
		"as a suppression it still excludes the whole edition")
	assert.True(t, RegistrantsListMatches(contains, "Open Source Summit Japan 2026"),
		"and the service still recognises its own list")

	equality := legacyRegistrantsFilter("IS_EQUAL_TO", "Open Source Summit Japan 2026")
	editions, exclusive = RegistrationEvidence(equality)
	assert.Equal(t, []string{"Open Source Summit Japan 2026"}, editions)
	assert.True(t, exclusive)
}
