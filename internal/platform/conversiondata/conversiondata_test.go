// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package conversiondata

import (
	"strings"
	"testing"
)

func TestCheckHash(t *testing.T) {
	good := strings.Repeat("a1", 32)
	if err := CheckHash(good); err != nil {
		t.Errorf("refused a hash: %v", err)
	}
	for _, bad := range []string{"", "canary@example.org", strings.ToUpper(good), good[1:], good + "a", good + "\n", EmptyHash} {
		if err := CheckHash(bad); err == nil || strings.Contains(err.Error(), "canary") {
			t.Errorf("%q: err = %v, want a refusal without the value", bad, err)
		}
	}
}

func TestValidSourceURL(t *testing.T) {
	for s, want := range map[string]bool{
		"https://example.org/a/b": true, "http://example.org": true, "https://example.org/" + strings.Repeat("a", SourceURLMax): false,
		"": false, "/a": false, "ftp://example.org/": false, "https:///a": false, "https://u:p@example.org/": false,
		"https://example.org/?a=1": false, "https://example.org/#a": false, "https://example.org/a%40b": false, "https://example.org/%3Fa": false,
	} {
		if got := ValidSourceURL(s); got != want {
			t.Errorf("%.60q: %v, want %v", s, got, want)
		}
	}
}

func TestValidVisitorIP(t *testing.T) {
	for s, want := range map[string]bool{
		"8.8.8.8": true, "2001:4860:4860::8888": true,
		"": false, "x": false, "10.0.0.1": false, "127.0.0.1": false, "0.0.0.0": false, "fe80::1%eth0": false, "fd00::1": false,
	} {
		if got := ValidVisitorIP(s); got != want {
			t.Errorf("%q: %v, want %v", s, got, want)
		}
	}
}
