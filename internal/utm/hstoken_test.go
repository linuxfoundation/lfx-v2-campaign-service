// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package utm

import (
	"net/url"
	"testing"
)

// Real tokens as self-serve sends them (prod's Plan tab): already percent-encoded.
const (
	hsTokenAIDev = "9324579-AI_dev%3A%20Open%20Source%20GenAI%20%26%20ML%20Summit%20Europe%202025"
	hsTokenOSSEU = "52245355-Open%20Source%20Summit%20Europe%202027"
)

// TestHSTokenQueryValue (#734): an encoded token is kept as sent; only bytes a query value
// cannot hold are escaped.
func TestHSTokenQueryValue(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{hsTokenAIDev, hsTokenAIDev},
		{hsTokenOSSEU, hsTokenOSSEU},
		{"  " + hsTokenOSSEU + " ", hsTokenOSSEU},
		{"KubeCon EU & More=1#x", "KubeCon%20EU%20%26%20More%3D1%23x"},
		{"a+b%zz%2", "a+b%25zz%252"},
		{"Café", "Caf%C3%A9"},
		{"   ", ""},
	} {
		if got := HSTokenQueryValue(tc.in); got != tc.want {
			t.Errorf("HSTokenQueryValue(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestEncodeQuery (#734): no token is exactly Encode; a token replaces utm_campaign in its sorted
// place and decodes once to the token decoded once; a token with nothing to escape is exactly
// what Encode gave before.
func TestEncodeQuery(t *testing.T) {
	q := func() url.Values {
		return url.Values{"utm_source": {"x"}, "utm_campaign": {"slug"}, "ref": {"Acme Corp"}}
	}
	if got, want := EncodeQuery(q(), " "), q().Encode(); got != want {
		t.Errorf("no token: %q, want %q", got, want)
	}
	for _, tok := range []string{hsTokenAIDev, hsTokenOSSEU} {
		got := EncodeQuery(q(), tok)
		if want := "ref=Acme+Corp&utm_campaign=" + tok + "&utm_source=x"; got != want {
			t.Errorf("EncodeQuery = %q, want %q", got, want)
		}
		parsed, err := url.ParseQuery(got)
		decoded, _ := url.QueryUnescape(tok)
		if err != nil || len(parsed["utm_campaign"]) != 1 || parsed.Get("utm_campaign") != decoded {
			t.Errorf("utm_campaign decodes to %q (err %v), want %q once", parsed["utm_campaign"], err, decoded)
		}
	}
	if got := EncodeQuery(url.Values{}, hsTokenOSSEU); got != "utm_campaign="+hsTokenOSSEU {
		t.Errorf("empty query: %q", got)
	}
	plain := q()
	plain.Set("utm_campaign", "hs1")
	if got, want := EncodeQuery(q(), "hs1"), plain.Encode(); got != want {
		t.Errorf("plain token: %q, want %q", got, want)
	}
}
