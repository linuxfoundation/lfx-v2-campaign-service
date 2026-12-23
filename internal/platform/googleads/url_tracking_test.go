// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestValidateURLTracking_Accepts(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   URLTracking
	}{
		{"zero", URLTracking{}},
		{"lpurl template", URLTracking{TrackingURLTemplate: "{lpurl}?src={_src}&kw={keyword}"}},
		{"redirect template", URLTracking{TrackingURLTemplate: "https://t.example.com/r?url={escapedlpurl}"}},
		{"value with ValueTrack", URLTracking{CustomParameters: []CustomParameter{{"kw", "{keyword}"}}}},
		{"suffix", URLTracking{FinalURLSuffix: "ref=lfx&utm_id={campaignid}"}},
		// An @ after the authority is a path or query character, not userinfo.
		{"redirect with @ in query", URLTracking{TrackingURLTemplate: "https://t.example.com/r?by=a@b&url={escapedlpurl}"}},
		{"unicode value", URLTracking{CustomParameters: []CustomParameter{{"city", "Zürich"}}}},
		{"eight parameters", URLTracking{CustomParameters: []CustomParameter{
			{"a", "1"}, {"b", "2"}, {"c", "3"}, {"d", "4"}, {"e", "5"}, {"f", "6"}, {"g", "7"}, {"Key0123456789abc", strings.Repeat("v", 200)},
		}}},
		// Google caps a value at 200 bytes, so 100 two-byte characters fit exactly.
		{"value 200 two-byte characters", URLTracking{CustomParameters: []CustomParameter{{"city", strings.Repeat("é", 100)}}}},
		// A ValueTrack or custom-parameter tag may stand in for the redirect host.
		{"redirect host tag", URLTracking{TrackingURLTemplate: "https://{_host}/r?url={escapedlpurl}"}},
		{"redirect host tag with a plain host value", URLTracking{TrackingURLTemplate: "https://{_host}/r?url={escapedlpurl}",
			CustomParameters: []CustomParameter{{"host", "t.example.com:8443"}}}},
		// A value with @ or / is fine where the template puts it after the authority (#962).
		{"path tag value with slash and @", URLTracking{TrackingURLTemplate: "https://t.example.com/{_p}?url={escapedlpurl}",
			CustomParameters: []CustomParameter{{"p", "a/b@c"}}}},
		{"lpurl template value with slash", URLTracking{TrackingURLTemplate: "{lpurl}?src={_src}", CustomParameters: []CustomParameter{{"src", "a/b"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := validateURLTracking(tc.in); err != nil {
				t.Fatalf("validateURLTracking: %v", err)
			}
		})
	}
}

func TestValidateURLTracking_Refuses(t *testing.T) {
	nine := make([]CustomParameter, 9)
	for i := range nine {
		nine[i] = CustomParameter{Key: string(rune('a' + i)), Value: "v"}
	}
	for _, tc := range []struct {
		name, want string
		in         URLTracking
	}{
		{"template without lpurl", "must contain {lpurl}", URLTracking{TrackingURLTemplate: "https://t.example.com/r"}},
		{"template bad start", "must start with", URLTracking{TrackingURLTemplate: "t.example.com/?u={lpurl}"}},
		{"template other tag first", "must start with", URLTracking{TrackingURLTemplate: "{keyword}{lpurl}"}},
		{"template space", "must not contain spaces", URLTracking{TrackingURLTemplate: "{lpurl}?a=b c"}},
		{"template too long", "longer than 2048", URLTracking{TrackingURLTemplate: "{lpurl}?a=" + strings.Repeat("x", 2048)}},
		{"template utm key", "must not set utm_campaign", URLTracking{TrackingURLTemplate: "{lpurl}?UTM_Campaign=x"}},
		{"template utm key after &", "must not set utm_source", URLTracking{TrackingURLTemplate: "{lpurl}&utm_source=x"}},
		{"plain http template", "must start with", URLTracking{TrackingURLTemplate: "http://t.example.com/r?url={escapedlpurl}"}},
		{"reserved key", "is reserved", URLTracking{CustomParameters: []CustomParameter{{"UtmCampaign", "x"}}}},
		{"value adds a key", "no spaces, &, =, ? or #", URLTracking{CustomParameters: []CustomParameter{{"src", "x&utm_source=y"}}}},
		{"suffix leading ?", "no leading ?", URLTracking{FinalURLSuffix: "?a=b"}},
		{"suffix fragment", "no #", URLTracking{FinalURLSuffix: "a=b#c"}},
		{"suffix no value", "key=value pairs", URLTracking{FinalURLSuffix: "a=b&c"}},
		{"suffix utm key", "must not set utm_term", URLTracking{FinalURLSuffix: "a=b&utm_term=x"}},
		// Percent-encoded names decode to an LFX key on the landing page.
		{"suffix encoded utm key", "must not set utm_source", URLTracking{FinalURLSuffix: "%75tm_source=x"}},
		{"suffix encoded underscore", "must not set utm_medium", URLTracking{FinalURLSuffix: "a=b&utm%5Fmedium=x"}},
		{"template encoded utm key", "must not set utm_campaign", URLTracking{TrackingURLTemplate: "{lpurl}?utm%5Fcampaign=x"}},
		{"suffix bad escape", "malformed percent-escape", URLTracking{FinalURLSuffix: "utm%zzsource=x"}},
		{"template bad escape", "malformed percent-escape", URLTracking{TrackingURLTemplate: "{lpurl}?a%G1=x"}},
		// A tag in a name becomes whatever Google substitutes, an LFX key included.
		{"template tag key", "{tag} in a parameter name", URLTracking{TrackingURLTemplate: "{lpurl}?{_k}=x"}},
		{"template partial tag key", "{tag} in a parameter name", URLTracking{TrackingURLTemplate: "{lpurl}&utm_{_k}=x"}},
		{"suffix tag key", "{tag} in a parameter name", URLTracking{FinalURLSuffix: "a=b&utm_{_k}=x"}},
		// Google rejects a final-URL tag or {ignore} in a suffix, on the campaign mutate after the budget.
		{"suffix lpurl", "must not use {lpurl}", URLTracking{FinalURLSuffix: "a={lpurl}"}},
		{"suffix lpurl+2", "must not use {lpurl}", URLTracking{FinalURLSuffix: "a=b&c={LPURL+2}"}},
		{"suffix lpurl+3", "must not use {lpurl}", URLTracking{FinalURLSuffix: "a={lpurl+3}"}},
		{"suffix escapedlpurl", "must not use {lpurl}", URLTracking{FinalURLSuffix: "a={escapedlpurl}"}},
		{"suffix unescapedlpurl", "must not use {lpurl}", URLTracking{FinalURLSuffix: "a={unescapedlpurl}"}},
		{"suffix ignore", "{ignore}", URLTracking{FinalURLSuffix: "a=b{ignore}"}},
		// The unescaped final URL brings its own ?utm_… query, wherever it is inserted.
		{"template leading unescapedlpurl", "must not use {unescapedlpurl}", URLTracking{TrackingURLTemplate: "{unescapedlpurl}?src=x"}},
		{"template nested unescapedlpurl", "must not use {unescapedlpurl}", URLTracking{TrackingURLTemplate: "{lpurl}?ref={UnescapedLPURL}"}},
		{"redirect unescapedlpurl", "must not use {unescapedlpurl}", URLTracking{TrackingURLTemplate: "https://t.example.com/r?url={unescapedlpurl}"}},
		{"value unescapedlpurl", "must not use {unescapedlpurl}", URLTracking{CustomParameters: []CustomParameter{{"u", "{unescapedlpurl}"}}}},
		// A credential in the redirect's authority would ride in every click URL.
		// Assembled at runtime so no user:pass@ literal sits in the source for secret scanners.
		{"template userinfo", "username or password", URLTracking{TrackingURLTemplate: "https://" + strings.Join([]string{"user", "pass"}, ":") + "@t.example.com/r?url={lpurl}"}},
		// A custom parameter substituted into the authority carries the userinfo or moves the
		// host, which the unexpanded template does not show (#962).
		{"host tag value userinfo", "must not hold @", URLTracking{TrackingURLTemplate: "https://{_host}/r?url={escapedlpurl}",
			CustomParameters: []CustomParameter{{"host", strings.Join([]string{"user", "pass"}, ":") + "@t.example.com"}}}},
		{"host tag value case-insensitive", "must not hold @", URLTracking{TrackingURLTemplate: "https://{_Host}.example.com/r?url={lpurl}",
			CustomParameters: []CustomParameter{{"HOST", "u@t"}}}},
		{"host tag value slash", "must not hold @", URLTracking{TrackingURLTemplate: "https://{_host}?url={lpurl}",
			CustomParameters: []CustomParameter{{"host", "evil.example/x"}}}},
		// A tag in the value would expand at click time into text the check never saw.
		{"host tag value nests another tag", "must not hold @", URLTracking{TrackingURLTemplate: "https://{_a}/r?url={escapedlpurl}",
			CustomParameters: []CustomParameter{{"a", "{_b}"}, {"b", "u@evil.example"}}}},
		{"host tag value ValueTrack tag", "must not hold @", URLTracking{TrackingURLTemplate: "https://{_a}/r?url={escapedlpurl}",
			CustomParameters: []CustomParameter{{"a", "{keyword}"}}}},
		{"port tag value userinfo", "must not hold @", URLTracking{TrackingURLTemplate: "https://t.example.com:{_port}/r?url={lpurl}",
			CustomParameters: []CustomParameter{{"port", "443@evil.example"}}}},
		{"host tag value backslash", "must not hold @", URLTracking{TrackingURLTemplate: "https://{_host}?url={lpurl}",
			CustomParameters: []CustomParameter{{"host", `evil.example\x`}}}},
		{"template user only", "username or password", URLTracking{TrackingURLTemplate: "https://user@t.example.com?url={lpurl}"}},
		// A redirect with no host sends every click nowhere.
		{"template no host before query", "must name a redirect host", URLTracking{TrackingURLTemplate: "https://?url={lpurl}"}},
		{"template no host before path", "must name a redirect host", URLTracking{TrackingURLTemplate: "https:///r?url={lpurl}"}},
		{"template port only", "must name a redirect host", URLTracking{TrackingURLTemplate: "https://:443/r?url={lpurl}"}},
		// json.Marshal would rewrite invalid bytes to U+FFFD after the checks passed.
		{"template invalid UTF-8", "valid UTF-8", URLTracking{TrackingURLTemplate: "{lpurl}?a=\xff"}},
		{"suffix invalid UTF-8", "valid UTF-8", URLTracking{FinalURLSuffix: "a=\xc3"}},
		{"value invalid UTF-8", "valid UTF-8", URLTracking{CustomParameters: []CustomParameter{{"a", "\xff"}}}},
		{"nine parameters", "at most 8", URLTracking{CustomParameters: nine}},
		{"key underscore", "letters or digits", URLTracking{CustomParameters: []CustomParameter{{"my_key", "v"}}}},
		{"key too long", "letters or digits", URLTracking{CustomParameters: []CustomParameter{{strings.Repeat("k", 17), "v"}}}},
		{"duplicate key", "repeats", URLTracking{CustomParameters: []CustomParameter{{"a", "1"}, {"a", "2"}}}},
		{"empty value", "1 to 200 bytes", URLTracking{CustomParameters: []CustomParameter{{"a", ""}}}},
		{"value space", "no spaces", URLTracking{CustomParameters: []CustomParameter{{"a", "b c"}}}},
		{"value too long", "1 to 200 bytes", URLTracking{CustomParameters: []CustomParameter{{"a", strings.Repeat("v", 201)}}}},
		{"value too many bytes", "1 to 200 bytes", URLTracking{CustomParameters: []CustomParameter{{"a", strings.Repeat("é", 101)}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateURLTracking(tc.in)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

// The zero value adds no key to the campaign payload, so a create without tracking is
// byte-identical to the one sent before G34.
func TestTrackingFields_ZeroIsOmitted(t *testing.T) {
	b, err := json.Marshal(campaignCreate{trackingFields: trackingFields{}})
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"trackingUrlTemplate", "finalUrlSuffix", "urlCustomParameters"} {
		if strings.Contains(string(b), k) {
			t.Errorf("payload %s carries %s", b, k)
		}
	}
}

// Tracking reaches every channel's campaign create (G34), riding the same cascades as the #828
// regression test in tracking_test.go.
func TestCampaignCreate_TrackingOnEveryChannel(t *testing.T) {
	for _, ch := range trackingChannels() {
		t.Run(ch.name, func(t *testing.T) {
			h, read := trackingCascade(t, ch.images(t))
			srv := demandGenTLSServer(t, h)
			c := demandGenClient(t, srv)

			in := ch.input(srv.URL)
			in.Tracking = URLTracking{
				TrackingURLTemplate: "{lpurl}?src={_src}",
				FinalURLSuffix:      "ref=lfx",
				CustomParameters:    []CustomParameter{{Key: "src", Value: "kubecon"}},
			}
			res, err := ch.create(c, context.Background(), in)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			create := campaignCreateBody(t, read())
			if create["trackingUrlTemplate"] != "{lpurl}?src={_src}" || create["finalUrlSuffix"] != "ref=lfx" {
				t.Errorf("campaign create = %#v, want the tracking template and final URL suffix", create)
			}
			if got, _ := json.Marshal(create["urlCustomParameters"]); string(got) != `[{"key":"src","value":"kubecon"}]` {
				t.Errorf("urlCustomParameters = %s, want the one custom parameter", got)
			}
			if !strings.Contains(strings.Join(res.Steps, "\n"), "Campaign tracking set: tracking template, final URL suffix, 1 custom parameter(s)") {
				t.Errorf("steps = %v, want the tracking step", res.Steps)
			}
		})
	}
}
