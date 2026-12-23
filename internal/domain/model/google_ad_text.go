// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// GoogleAdTextLine is one headline or description of a Google ad (C17 step 2, #1101). PinnedField
// is set only on a responsive search ad; empty means unpinned.
type GoogleAdTextLine struct {
	Text        string
	PinnedField string
}

// GoogleAdText is one Google ad's status and text as Google reports it.
type GoogleAdText struct {
	AdGroupID     string
	AdID          string
	AdType        string
	Status        string
	AdGroupStatus string
	// Editable reports whether the ad text change accepts this ad; EditableFields names the
	// request fields its type takes (empty when it takes none).
	Editable       bool
	EditableFields []string
	Headlines      []GoogleAdTextLine
	Descriptions   []GoogleAdTextLine
	LongHeadline   string
	BusinessName   string
	Path1          string
	Path2          string
	// UpdatedFields are, after a change, the request fields that were sent; empty when the ad
	// already read as asked and nothing was sent.
	UpdatedFields []string
}

// GoogleAdTextChange is a requested text change. A nil list or pointer leaves the field as it
// is; a list that is sent replaces the whole list; an empty Path1 or Path2 clears it.
type GoogleAdTextChange struct {
	AdGroupID    string
	AdID         string
	Headlines    []GoogleAdTextLine
	Descriptions []GoogleAdTextLine
	LongHeadline *string
	BusinessName *string
	Path1        *string
	Path2        *string
}
