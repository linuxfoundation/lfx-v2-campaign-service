// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"strings"
	"testing"
)

func TestResolveAttributionWindow(t *testing.T) {
	for _, tc := range []struct{ objective, window, want, err string }{
		{"", "", "", ""},
		{"traffic", "", "", ""}, // absent is never refused
		{"", "seven_day_clicks", "SEVEN_DAY_CLICKS", ""},
		{"conversions", " SEVEN_DAY_CLICKS_ONE_DAY_VIEW ", "SEVEN_DAY_CLICKS_ONE_DAY_VIEW", ""},
		{"conversions", "ONE_DAY_VIEW", "", "is not one of"},
		{"traffic", "SEVEN_DAY_CLICKS", "", "counts no conversions"},
		{"video_views", "SEVEN_DAY_CLICKS", "", "counts no conversions"},
		{"Conversions", "SEVEN_DAY_CLICKS", "", "unsupported Reddit objective"},
	} {
		got, err := ResolveAttributionWindow(tc.objective, tc.window)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("(%q, %q): want error containing %q, got %v", tc.objective, tc.window, tc.err, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("(%q, %q) = %q, %v; want %q", tc.objective, tc.window, got, err, tc.want)
		}
	}
}

// The objective's default must stay one of the accepted values, so omitting the field and
// spelling the default send the same thing.
func TestAttributionWindows_DefaultIsAccepted(t *testing.T) {
	def := redditObjectiveParams["conversions"].viewThroughConversionType
	if AttributionWindows()[0] != def {
		t.Fatalf("AttributionWindows()[0] = %q, want the conversions default %q", AttributionWindows()[0], def)
	}
}
