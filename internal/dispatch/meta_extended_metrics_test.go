// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// The extended read (#987) fills each field it can read, leaves out each it cannot, and never fails
// for one. "-" is an absent field.
func TestMeta_ReadMetrics_Extended(t *testing.T) {
	row := func(extra string) string {
		return `{"data":[{"impressions":"1000","clicks":"40","spend":"25.00"` + extra + `}]}`
	}
	const actions = `,"actions":[{"action_type":"lead","value":"9"},{"action_type":"onsite_conversion.lead_grouped","value":"4"},{"action_type":"landing_page_view","value":"31"}]`
	const form = `{"CampaignID":"777","LeadFormID":"55"}`
	for _, tc := range []struct {
		name, flag, result, body string
		want                     string // reach frequency landing_page_views leads
	}{
		{"all", "true", form, row(`,"reach":"400","frequency":"2.5"` + actions), "400 2.5 31 4"},
		{"no instant form", "true", `{"CampaignID":"777"}`, row(`,"reach":"400","frequency":"2.5"` + actions), "400 2.5 31 -"},
		{"nothing listed", "true", form, row(`,"reach":"400","frequency":"2.5"`), "400 2.5 - 0"},
		{"unreadable values", "true", form, row(`,"reach":"x","frequency":"NaN","actions":{}`), "- - - -"},
		{"null values", "true", form, row(`,"reach":null,"frequency":null,"actions":null`), "- - - -"},
		{"a fractional count is no count", "true", form, row(`,"reach":"400","frequency":"2.5","actions":[{"action_type":"onsite_conversion.lead_grouped","value":"1.5"}]`), "400 2.5 - -"},
		{"no delivery", "true", form, `{"data":[]}`, "- - - -"},
		{"a zero-delivery row", "true", form, `{"data":[{"impressions":"0","clicks":"0","spend":"0","reach":"0","frequency":"0"}]}`, "- - - -"},
		{"flag off", "TRUE", form, row(`,"reach":"400","frequency":"2.5"` + actions), "- - - -"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvMetaExtendedMetricsEnabled, tc.flag)
			d, queries := metaInsightsServer(t, tc.body)
			camp := metaCampaignWithEvent("")
			// The snapshot always names a form: only the create result may decide.
			camp.ConfigSnapshot, camp.Result = json.RawMessage(`{"leadFormId":"55"}`), json.RawMessage(tc.result)
			m, err := d.ReadMetrics(context.Background(), "proj", model.ProviderMetaAds, camp, model.MetricsWindowLast30Days)
			if err != nil {
				t.Fatalf("ReadMetrics: %v", err)
			}
			show := func(v any) string {
				b, _ := json.Marshal(v)
				return strings.Replace(string(b), "null", "-", 1)
			}
			got := strings.Join([]string{show(m.Reach), show(m.Frequency), show(m.LandingPageViews), show(m.Leads)}, " ")
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
			if m.ConversionsStatus != model.ConversionsUnavailable || m.Conversions != nil {
				t.Errorf("conversions = %v %q, want unavailable", m.Conversions, m.ConversionsStatus)
			}
			q := queries()
			if asked := strings.Contains(q[0], "spend,reach,frequency,actions"); len(q) != 1 || asked != (tc.flag == "true") {
				t.Errorf("queries = %v", q)
			}
		})
	}
}

// ThruPlays (#1201) come from a list whose action type Meta does not name, so only a list of exactly one
// readable entry is reported. "-" is absent.
func TestMeta_ReadMetrics_ThruPlays(t *testing.T) {
	entry := func(v string) string { return `{"action_type":"video_view","value":` + v + `}` }
	for _, tc := range []struct{ name, flag, field, want string }{
		{"one entry", "true", `[` + entry(`"22"`) + `]`, "22"},
		{"a zero entry", "true", `[` + entry(`"0"`) + `]`, "0"},
		{"two types", "true", `[` + entry(`"22"`) + `,{"action_type":"other","value":"5"}]`, "-"},
		{"empty list", "true", `[]`, "-"},
		{"null", "true", `null`, "-"},
		{"not a list", "true", `"22"`, "-"},
		{"a null entry", "true", `[null]`, "-"},
		{"no action type", "true", `[{"value":"22"}]`, "-"},
		{"fractional", "true", `[` + entry(`"1.5"`) + `]`, "-"},
		{"negative", "true", `[` + entry(`"-1"`) + `]`, "-"},
		{"a number, not a string", "true", `[` + entry(`22`) + `]`, "-"},
		{"flag off", "false", `[` + entry(`"22"`) + `]`, "-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvMetaExtendedMetricsEnabled, tc.flag)
			d, queries := metaInsightsServer(t, `{"data":[{"impressions":"1000","clicks":"40","spend":"25.00","reach":"400","video_thruplay_watched_actions":`+tc.field+`}]}`)
			m, err := d.ReadMetrics(context.Background(), "proj", model.ProviderMetaAds, metaCampaignWithEvent(""), model.MetricsWindowLast30Days)
			if err != nil {
				t.Fatalf("ReadMetrics: %v", err)
			}
			b, _ := json.Marshal(m.ThruPlays)
			if got := strings.Replace(string(b), "null", "-", 1); got != tc.want {
				t.Errorf("thruplays = %s, want %s", got, tc.want)
			}
			if tc.flag == "true" && (m.Reach == nil || *m.Reach != 400) {
				t.Errorf("reach = %v, want 400: an unreadable ThruPlay list must not cost the rest", m.Reach)
			}
			q := queries()
			if len(q) != 1 || strings.Contains(q[0], "video_thruplay_watched_actions") != (tc.flag == "true") {
				t.Errorf("queries = %v", q)
			}
		})
	}
}

// A repeated key is refused, not resolved last-wins: it could publish a measured 0 leads.
func TestMeta_ReadMetrics_ExtendedRefusesARepeatedKey(t *testing.T) {
	t.Setenv(constants.EnvMetaExtendedMetricsEnabled, "true")
	d, _ := metaInsightsServer(t, `{"data":[{"impressions":"1000","clicks":"40","spend":"25.00","actions":[{"action_type":"onsite_conversion.lead_grouped","value":"4","value":"0"}]}]}`)
	camp := &model.Campaign{PlatformCampaignID: "777", Result: []byte(`{"CampaignID":"777","LeadFormID":"55"}`)}
	if m, err := d.ReadMetrics(context.Background(), "proj", model.ProviderMetaAds, camp, model.MetricsWindowLast30Days); err == nil {
		t.Fatalf("ReadMetrics = %+v, want an error", m)
	}
}

// Both additions come from one request, and conversions keep their own strict rules.
func TestMeta_ReadMetrics_ExtendedWithConversions(t *testing.T) {
	t.Setenv(constants.EnvMetaExtendedMetricsEnabled, "true")
	t.Setenv(constants.EnvMetaConversionsMetricsEnabled, "true")
	d, queries := metaInsightsServer(t, metaInsightsWithActions)
	m, err := d.ReadMetrics(context.Background(), "proj", model.ProviderMetaAds, metaCampaignWithEvent("PURCHASE"), model.MetricsWindowLast30Days)
	if err != nil || m.Conversions == nil || *m.Conversions != 12 || m.ConversionsStatus != model.ConversionsReported || len(queries()) != 1 {
		t.Fatalf("metrics = %+v, %v after %d request(s)", m, err, len(queries()))
	}
}
