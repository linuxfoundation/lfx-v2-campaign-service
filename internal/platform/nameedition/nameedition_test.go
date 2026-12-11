// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package nameedition

import "testing"

func TestEventName(t *testing.T) {
	for _, tc := range []struct{ event, year, want string }{
		{"KubeCon Europe", "2027", "KubeCon Europe 2027"},
		{"KubeCon Europe", " 2028 ", "KubeCon Europe 2028"},
		{"KubeCon Europe 2027", "2027", "KubeCon Europe 2027"},
		// A name that already names a year keeps it, even another one: the name is the operator's.
		{"KubeCon Europe 2026", "2027", "KubeCon Europe 2026"},
		{"2027 Open Source Summit", "2027", "2027 Open Source Summit"},
		{"KubeCon Europe", "", "KubeCon Europe"},
		{"KubeCon Europe", "27", "KubeCon Europe"},
		{"KubeCon Europe", "2027 | x", "KubeCon Europe"},
		{"KubeCon Europe", "3027", "KubeCon Europe"},
		// Digits that are not a whole year do not count as one.
		{"KubeCon 12027", "2027", "KubeCon 12027 2027"},
	} {
		if got := EventName(tc.event, tc.year); got != tc.want {
			t.Errorf("EventName(%q, %q) = %q, want %q", tc.event, tc.year, got, tc.want)
		}
	}
}
