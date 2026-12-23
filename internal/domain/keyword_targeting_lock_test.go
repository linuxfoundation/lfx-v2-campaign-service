// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package domain

import (
	"slices"
	"testing"
)

// LockAll's order is fixed: sorted, blanks and duplicates dropped, the input untouched.
func TestSortedLockScopes(t *testing.T) {
	in := []string{"reddit/a/ad_groups/t5_k", "", "reddit/a/ad_groups/t5_c", "reddit/a/ad_groups/t5_k"}
	got := SortedLockScopes(in)
	if want := []string{"reddit/a/ad_groups/t5_c", "reddit/a/ad_groups/t5_k"}; !slices.Equal(got, want) {
		t.Fatalf("SortedLockScopes = %v, want %v", got, want)
	}
	if in[0] != "reddit/a/ad_groups/t5_k" {
		t.Error("the input was reordered")
	}
	if len(SortedLockScopes(nil)) != 0 {
		t.Error("nil scopes must give none")
	}
}
