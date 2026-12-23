// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestNormalizeTargetingUpdate(t *testing.T) {
	cases := []struct {
		name    string
		in      TargetingUpdateRequest
		want    TargetingUpdateRequest
		wantErr string
	}{
		{name: "nothing named", in: TargetingUpdateRequest{}, wantErr: "name at least one"},
		{name: "communities normalized", in: TargetingUpdateRequest{Communities: []string{" r/golang", "Golang", "kubernetes"}},
			want: TargetingUpdateRequest{Communities: []string{"golang", "kubernetes"}}},
		{name: "communities cannot be cleared", in: TargetingUpdateRequest{Communities: []string{}}, wantErr: "communities: at least one"},
		{name: "interests cleared", in: TargetingUpdateRequest{Interests: []string{}}, want: TargetingUpdateRequest{Interests: []string{}}},
		{name: "interest too long", in: TargetingUpdateRequest{Interests: []string{strings.Repeat("x", 101)}}, wantErr: "interests: entry 1 is 101 characters"},
		{name: "interest name accepted", in: TargetingUpdateRequest{Interests: []string{" Machine Learning ", "technology_v3"}}, want: TargetingUpdateRequest{Interests: []string{"Machine Learning", "technology_v3"}}},
		{name: "blank interest", in: TargetingUpdateRequest{Interests: []string{"a", " "}}, wantErr: "interests: entry 2 is blank"},
		{name: "geos upper-cased, countries first", in: TargetingUpdateRequest{Geolocations: []string{"us-ny", "ca", "CA"}},
			want: TargetingUpdateRequest{Geolocations: []string{"CA", "US-NY"}}},
		{name: "sub-country inside a targeted country", in: TargetingUpdateRequest{Geolocations: []string{"US", "US-CA"}}, wantErr: `is inside US, which geolocations already targets`},
		{name: "excluded country also targeted", in: TargetingUpdateRequest{Geolocations: []string{"US"}, ExcludedGeolocations: []string{"US"}}, wantErr: "excluded_geolocations:"},
		{name: "excluded alone checked for shape only", in: TargetingUpdateRequest{ExcludedGeolocations: []string{"fr", "US-CA"}},
			want: TargetingUpdateRequest{ExcludedGeolocations: []string{"FR", "US-CA"}}},
		{name: "excluded alone bad shape", in: TargetingUpdateRequest{ExcludedGeolocations: []string{"France"}}, wantErr: "excluded_geolocations:"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeTargetingUpdate(tc.in)
			if tc.wantErr != "" {
				var te *TargetingUpdateError
				if !errors.As(err, &te) || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want one containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("NormalizeTargetingUpdate = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func TestSameMemberValues(t *testing.T) {
	if !SameMemberValues(MemberCommunities, []string{"Golang", "kubernetes"}, []string{"kubernetes", "golang"}) {
		t.Error("communities should compare ignoring case and order")
	}
	if SameMemberValues(MemberInterests, []string{"Tech_v3"}, []string{"tech_v3"}) {
		t.Error("interest ids should compare exactly")
	}
	if !SameMemberValues(MemberExcludedGeolocations, []string{}, nil) {
		t.Error("an absent member equals a cleared one")
	}
}

// A 2xx echo that cannot be decoded without a silent substitution (a duplicated key, or two keys
// encoding/json would fold together) is unconfirmed, never read as confirming the write; a clean
// echo confirms it.
func TestReplaceAdGroupTargetingMembers_AmbiguousEchoIsUnconfirmed(t *testing.T) {
	rc, _ := budgetTestClient(t, http.StatusOK, richAdGroup(richTargeting))
	base, err := rc.GetAdGroupTargeting(context.Background(), "t5_ag")
	if err != nil {
		t.Fatalf("GetAdGroupTargeting: %v", err)
	}
	set := map[string][]string{MemberGeolocations: {"CA"}}
	for name, echo := range map[string]string{
		"duplicated id":         `{"data":{"id":"t5_other","id":"t5_ag"}}`,
		"case-folded collision": `{"data":{"ID":"t5_other","id":"t5_ag"}}`,
		"duplicated member":     `{"data":{"id":"t5_ag","targeting":{"geolocations":["US"],"geolocations":["CA"]}}}`,
		// #910: a duplicated envelope "data" is refused BEFORE the null-data fast path, so a
		// trailing null cannot hide a conflicting acknowledgement, nor a leading one precede it.
		"duplicated data, last null":  `{"data":{"id":"t5_ag","targeting":{"geolocations":["US"]}},"data":null}`,
		"duplicated data, first null": `{"data":null,"data":{"id":"t5_ag","targeting":{"geolocations":["CA"]}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := budgetTestClient(t, http.StatusOK, echo)
			err := c.ReplaceAdGroupTargetingMembers(context.Background(), "t5_ag", base, set)
			if err == nil || !IsOutcomeUnconfirmed(err) {
				t.Fatalf("want an unconfirmed outcome, got %v", err)
			}
		})
	}
	c, _ := budgetTestClient(t, http.StatusOK, `{"data":{"id":"t5_ag","targeting":{"geolocations":["CA"]}}}`)
	if err := c.ReplaceAdGroupTargetingMembers(context.Background(), "t5_ag", base, set); err != nil {
		t.Fatalf("clean echo: %v", err)
	}
	// A single null (or absent) data is a bare acknowledgement, left to the caller's re-read.
	for _, echo := range []string{`{"data":null}`, `{}`} {
		c, _ := budgetTestClient(t, http.StatusOK, echo)
		if err := c.ReplaceAdGroupTargetingMembers(context.Background(), "t5_ag", base, set); err != nil {
			t.Fatalf("null echo %s: %v", echo, err)
		}
	}
}
