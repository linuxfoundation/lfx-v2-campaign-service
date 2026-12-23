// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// TestCreateCampaign_NarrowIsAFurtherFlexibleSpecEntry: a group's ids join the one validation read,
// each distinct id once, and the group is a second entry, which Meta ANDs with the first.
func TestCreateCampaign_NarrowIsAFurtherFlexibleSpecEntry(t *testing.T) {
	vs := newValidationServer(t, `{"data":[{"id":"11","type":"behaviors","valid":true},{"id":"12","type":"behaviors","valid":true},{"id":"21","type":"work_positions","valid":true}]}`)
	defer vs.Close()
	in := metaFieldInput()
	in.Targeting = &AudienceTargeting{Behaviors: []string{"11"}, Narrow: []DetailedTargetingGroup{{Behaviors: []string{"12", "11", "12"}, WorkPositions: []string{"21"}}}}
	if _, err := biddingClient(vs.URL, 100).CreateCampaign(context.Background(), in); err != nil {
		t.Fatalf("CreateCampaign: %v", err)
	}
	lists, _, targeting := vs.snapshot()
	if want := []string{`[{"type":"behaviors","id":11},{"type":"behaviors","id":12},{"type":"work_positions","id":21}]`}; !reflect.DeepEqual(lists, want) {
		t.Errorf("validation reads = %v, want %v", lists, want)
	}
	ref := func(id string) any { return map[string]any{"id": id} }
	want := []any{
		map[string]any{"behaviors": []any{ref("11")}},
		map[string]any{"behaviors": []any{ref("12"), ref("11")}, "work_positions": []any{ref("21")}},
	}
	if !reflect.DeepEqual(targeting["flexible_spec"], want) {
		t.Errorf("flexible_spec = %#v, want %#v", targeting["flexible_spec"], want)
	}
}

// TestCreateCampaign_RetiredNarrowIDCreatesNothing: an id only a group names is checked too.
func TestCreateCampaign_RetiredNarrowIDCreatesNothing(t *testing.T) {
	vs := newValidationServer(t, `{"data":[{"id":"11","type":"behaviors","valid":true},{"id":"12","type":"behaviors","valid":false}]}`)
	defer vs.Close()
	in := metaFieldInput()
	in.Targeting = &AudienceTargeting{Behaviors: []string{"11"}, Narrow: []DetailedTargetingGroup{{Behaviors: []string{"12"}}}}
	_, err := biddingClient(vs.URL, 100).CreateCampaign(context.Background(), in)
	var refusal *domain.PreflightRefusal
	if _, posts, _ := vs.snapshot(); !errors.As(err, &refusal) || len(posts) != 0 {
		t.Fatalf("err = %v after POSTs %v, want a refusal and none", err, posts)
	}
}

// TestAllDetailed_InterestsOfEveryGroup: the interest validation read gets each distinct interest
// once, and collecting them leaves the targeting's own lists alone.
func TestAllDetailed_InterestsOfEveryGroup(t *testing.T) {
	base := append(make([]string, 0, 8), "1", "2")
	tg := &AudienceTargeting{Interests: base, Narrow: []DetailedTargetingGroup{{Interests: []string{"2", "3"}}, {Interests: []string{"4", "3"}}}}
	if got, want := tg.allDetailed().Interests, []string{"1", "2", "3", "4"}; !reflect.DeepEqual(got, want) {
		t.Errorf("interests = %v, want %v", got, want)
	}
	if base[:3][2] != "" {
		t.Errorf("the caller's array was written to: %v", base[:3])
	}
}

func TestNormalizeNarrow_Refusals(t *testing.T) {
	group := DetailedTargetingGroup{Interests: []string{"3"}}
	for _, tc := range []struct {
		name string
		t    AudienceTargeting
		want string
	}{
		{"nothing to narrow", AudienceTargeting{Narrow: []DetailedTargetingGroup{group}}, "narrow needs at least one entry"},
		{"an empty group", AudienceTargeting{Interests: []string{"1"}, Narrow: []DetailedTargetingGroup{group, {}}}, "narrow[1] is empty"},
		{"too many groups", AudienceTargeting{Interests: []string{"1"}, Narrow: []DetailedTargetingGroup{group, group, group, group}}, "narrow names 4 groups; at most 3"},
		{"a bad id", AudienceTargeting{Interests: []string{"1"}, Narrow: []DetailedTargetingGroup{{Behaviors: []string{"golang"}}}}, `narrow[0].behaviors entry "golang" is not a Meta behavior id`},
	} {
		_, err := NormalizeAudienceTargeting(&tc.t)
		var refusal *domain.PreflightRefusal
		if !errors.As(err, &refusal) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want a refusal containing %q", tc.name, err, tc.want)
		}
	}
}

// TestCreateCampaign_NarrowInterestIsValidated: the interest validation read asks for a group's
// interest too, and one Meta no longer offers creates nothing.
func TestCreateCampaign_NarrowInterestIsValidated(t *testing.T) {
	is := newInterestServer(t, `{"data":[{"id":"6003","valid":true},{"id":"6004","valid":false}]}`)
	defer is.Close()
	in := metaFieldInput()
	in.Targeting = &AudienceTargeting{Interests: []string{"6003"}, Narrow: []DetailedTargetingGroup{{Interests: []string{"6004"}}}}
	_, err := biddingClient(is.URL, 100).CreateCampaign(context.Background(), in)
	queries, posts, _ := is.snapshot()
	if want := []string{`adinterestvalid ["6003","6004"]`}; !reflect.DeepEqual(queries, want) {
		t.Errorf("validation reads = %v, want %v", queries, want)
	}
	var refusal *domain.PreflightRefusal
	if !errors.As(err, &refusal) || !strings.Contains(err.Error(), `interest "6004"`) || len(posts) != 0 {
		t.Fatalf("err = %v after POSTs %v, want a refusal of 6004 and none", err, posts)
	}
}

// TestNormalizeNarrow_CapCoversTheMainListAndTheGroups: the per-list cap counts different ids once.
func TestNormalizeNarrow_CapCoversTheMainListAndTheGroups(t *testing.T) {
	ids := func(from, n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = strconv.Itoa(from + i)
		}
		return out
	}
	if _, err := NormalizeAudienceTargeting(&AudienceTargeting{Interests: ids(100, 20), Narrow: []DetailedTargetingGroup{{Interests: ids(110, 15)}}}); err != nil {
		t.Errorf("25 different ids refused: %v", err)
	}
	_, err := NormalizeAudienceTargeting(&AudienceTargeting{Interests: ids(100, 20), Narrow: []DetailedTargetingGroup{{Interests: ids(110, 16)}}})
	if err == nil || !strings.Contains(err.Error(), "name 26 different ids together; at most 25") {
		t.Errorf("26 different ids: %v, want a refusal", err)
	}
}
