// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

const themeGroupRow = `{"campaign":{"id":"777"},"assetGroup":{"id":"55","name":"KubeCon","status":"ENABLED"}}`

func themeRow(crit, text string) string {
	return `{"assetGroupSignal":{"resourceName":"customers/1234567890/assetGroupSignals/55~` + crit +
		`","assetGroup":"customers/1234567890/assetGroups/55","searchTheme":{"text":"` + text + `"}}}`
}

// themeClient answers the asset group read (odd GAQL calls) with groups, the signal read (even
// ones) with signals, and the mutate with mutate.
func themeClient(t *testing.T, groups, signals, mutate string) (*Client, func() (string, string)) {
	t.Helper()
	var calls int
	return negativeKeywordServers(t, func(path string) string {
		if strings.HasSuffix(path, "assetGroupSignals:mutate") {
			return mutate
		}
		calls++
		if calls%2 == 1 {
			return `{"results":[` + groups + `]}`
		}
		return `{"results":[` + signals + `]}`
	})
}

func TestListSearchThemeAssetGroups_ReadsThemesAndCountsAudiences(t *testing.T) {
	audience := `{"assetGroupSignal":{"resourceName":"customers/1234567890/assetGroupSignals/55~9","assetGroup":"customers/1234567890/assetGroups/55","audience":{"audience":"customers/1234567890/audiences/3"}}}`
	c, last := themeClient(t, themeGroupRow, themeRow("11", "kubecon")+`,`+themeRow("12", "cloud native")+`,`+audience, "")
	groups, err := c.ListSearchThemeAssetGroups(context.Background(), "777")
	if err != nil {
		t.Fatalf("ListSearchThemeAssetGroups: %v", err)
	}
	if len(groups) != 1 || groups[0].ID != "55" || groups[0].AudienceSignals != 1 ||
		!reflect.DeepEqual(groups[0].ThemeTexts(), []string{"cloud native", "kubecon"}) {
		t.Fatalf("groups = %+v", groups)
	}
	_, body := last()
	if !strings.Contains(body, "FROM asset_group_signal") || !strings.Contains(body, "asset_group_signal.asset_group IN ('customers/1234567890/assetGroups/55')") {
		t.Errorf("signal query = %s", body)
	}
}

func TestListSearchThemeAssetGroups_NoGroupsSkipsTheSignalRead(t *testing.T) {
	c, last := themeClient(t, "", "", "")
	groups, err := c.ListSearchThemeAssetGroups(context.Background(), "777")
	if err != nil || len(groups) != 0 {
		t.Fatalf("groups = %+v err = %v", groups, err)
	}
	if _, body := last(); !strings.Contains(body, "FROM asset_group ") || !strings.Contains(body, "asset_group.status != 'REMOVED'") {
		t.Fatalf("last query = %s, want only the asset group read", body)
	}
}

func TestListSearchThemeAssetGroups_RefusesUntrustworthyRows(t *testing.T) {
	cases := map[string][2]string{
		"other campaign group": {`{"campaign":{"id":"778"},"assetGroup":{"id":"55","name":"x","status":"ENABLED"}}`, ""},
		"removed group":        {`{"campaign":{"id":"777"},"assetGroup":{"id":"55","name":"x","status":"REMOVED"}}`, ""},
		"bad group id":         {`{"campaign":{"id":"777"},"assetGroup":{"id":"x","name":"x","status":"ENABLED"}}`, ""},
		"repeat group":         {themeGroupRow + `,` + themeGroupRow, ""},
		"other group signal": {themeGroupRow, `{"assetGroupSignal":{"resourceName":"customers/1234567890/assetGroupSignals/55~1",` +
			`"assetGroup":"customers/1234567890/assetGroups/56","searchTheme":{"text":"k"}}}`},
		"signal name on another group": {themeGroupRow, `{"assetGroupSignal":{"resourceName":"customers/1234567890/assetGroupSignals/56~1",` +
			`"assetGroup":"customers/1234567890/assetGroups/55","searchTheme":{"text":"k"}}}`},
		"neither theme nor audience": {themeGroupRow, `{"assetGroupSignal":{"resourceName":"customers/1234567890/assetGroupSignals/55~1",` +
			`"assetGroup":"customers/1234567890/assetGroups/55"}}`},
		"empty theme":  {themeGroupRow, themeRow("1", " ")},
		"repeat theme": {themeGroupRow, themeRow("1", "k") + `,` + themeRow("2", "k")},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c, _ := themeClient(t, tc[0], tc[1], "")
			if _, err := c.ListSearchThemeAssetGroups(context.Background(), "777"); err == nil {
				t.Fatal("want an error for an untrustworthy row")
			}
		})
	}
}

func group55(themes ...SearchTheme) *SearchThemeAssetGroup {
	return &SearchThemeAssetGroup{ID: "55", Status: StatusEnabled, Themes: themes}
}

func TestPlanSearchThemeChange_DiffsAgainstCurrent(t *testing.T) {
	cur := group55(SearchTheme{"11", "kubecon"}, SearchTheme{"12", "cloud native"}, SearchTheme{"13", "k8s"})
	// Keep kubecon, drop cloud native and k8s, change the case of nothing, add two.
	plan, err := PlanSearchThemeChange(cur, []string{" kubecon ", "service mesh", "K8S"})
	if err != nil {
		t.Fatalf("PlanSearchThemeChange: %v", err)
	}
	if !reflect.DeepEqual(plan.remove, []string{"12", "13"}) || !reflect.DeepEqual(plan.add, []string{"service mesh", "K8S"}) {
		t.Fatalf("plan = %+v (a change of case is a remove and a create)", plan)
	}
	if !reflect.DeepEqual(plan.Want(), []string{"K8S", "kubecon", "service mesh"}) {
		t.Fatalf("want = %v", plan.Want())
	}
	// Unchanged is empty and matches the read.
	plan, err = PlanSearchThemeChange(cur, []string{"k8s", "kubecon", "cloud native"})
	if err != nil || !plan.Empty() || !plan.Matches(cur) {
		t.Fatalf("unchanged: plan = %+v err = %v", plan, err)
	}
	// An empty list removes every theme.
	plan, err = PlanSearchThemeChange(cur, []string{})
	if err != nil || plan.Removed() != 3 || plan.Added() != 0 {
		t.Fatalf("clear: plan = %+v err = %v", plan, err)
	}
}

func TestPlanSearchThemeChange_EnforcesTheCreateRules(t *testing.T) {
	fifty := make([]string, 0, maxSearchThemes+1)
	for i := 0; i <= maxSearchThemes; i++ {
		fifty = append(fifty, fmt.Sprintf("theme %d", i))
	}
	for name, tc := range map[string]struct {
		themes []string
		want   string
	}{
		"over the cap": {fifty, "at most 50 search themes"},
		"empty":        {[]string{"a", " "}, "is empty"},
		"too long":     {[]string{strings.Repeat("k", 81)}, "exceeding the 80 limit"},
		"repeat":       {[]string{"KubeCon", "kubecon"}, "more than once"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := PlanSearchThemeChange(group55(), tc.themes); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
	// Exactly the cap is accepted, even when the group already holds 50: removes run first.
	full := group55()
	for i := 0; i < maxSearchThemes; i++ {
		full.Themes = append(full.Themes, SearchTheme{fmt.Sprint(100 + i), fmt.Sprintf("old %d", i)})
	}
	if plan, err := PlanSearchThemeChange(full, fifty[:maxSearchThemes]); err != nil || plan.Removed() != 50 || plan.Added() != 50 {
		t.Fatalf("at the cap: plan removed %d added %d err %v", plan.Removed(), plan.Added(), err)
	}
}

func TestUpdateSearchThemes_SendsRemovesThenCreatesInOneBatch(t *testing.T) {
	c, last := themeClient(t, "", "", `{"results":[{"resourceName":"customers/1234567890/assetGroupSignals/55~12"},`+
		`{"resourceName":"customers/1234567890/assetGroupSignals/55~901"}]}`)
	plan, err := PlanSearchThemeChange(group55(SearchTheme{"11", "kubecon"}, SearchTheme{"12", "k8s"}), []string{"kubecon", "service mesh"})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if err := c.UpdateSearchThemes(context.Background(), "777", plan); err != nil {
		t.Fatalf("UpdateSearchThemes: %v", err)
	}
	path, body := last()
	if !strings.HasSuffix(path, "assetGroupSignals:mutate") {
		t.Errorf("path = %s", path)
	}
	want := `{"operations":[{"remove":"customers/1234567890/assetGroupSignals/55~12"},` +
		`{"create":{"assetGroup":"customers/1234567890/assetGroups/55","searchTheme":{"text":"service mesh"}}}]}`
	if body != want {
		t.Errorf("body =\n%s\nwant\n%s", body, want)
	}
}

func TestUpdateSearchThemes_MismatchedAcknowledgementIsUnconfirmed(t *testing.T) {
	for name, resp := range map[string]string{
		"short":           `{"results":[{"resourceName":"customers/1234567890/assetGroupSignals/55~12"}]}`,
		"other group":     `{"results":[{"resourceName":"customers/1234567890/assetGroupSignals/55~12"},{"resourceName":"customers/1234567890/assetGroupSignals/56~901"},{"resourceName":"customers/1234567890/assetGroupSignals/55~902"}]}`,
		"wrong remove":    `{"results":[{"resourceName":"customers/1234567890/assetGroupSignals/55~1"},{"resourceName":"customers/1234567890/assetGroupSignals/55~901"},{"resourceName":"customers/1234567890/assetGroupSignals/55~902"}]}`,
		"repeated create": `{"results":[{"resourceName":"customers/1234567890/assetGroupSignals/55~12"},{"resourceName":"customers/1234567890/assetGroupSignals/55~901"},{"resourceName":"customers/1234567890/assetGroupSignals/55~901"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := themeClient(t, "", "", resp)
			plan, _ := PlanSearchThemeChange(group55(SearchTheme{"12", "k8s"}), []string{"service mesh", "cloud native"})
			if err := c.UpdateSearchThemes(context.Background(), "777", plan); !IsOutcomeUnconfirmed(err) {
				t.Fatalf("err = %v, want unconfirmed", err)
			}
		})
	}
}

func TestUpdateSearchThemes_DefiniteRefusalIsRefused(t *testing.T) {
	c := newRefusingClient(t)
	plan, _ := PlanSearchThemeChange(group55(SearchTheme{"12", "k8s"}), []string{"service mesh"})
	err := c.UpdateSearchThemes(context.Background(), "777", plan)
	if !errors.Is(err, ErrSearchThemesRefused) || IsOutcomeUnconfirmed(err) {
		t.Fatalf("err = %v, want ErrSearchThemesRefused", err)
	}
}
