// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// MetaPage is one Facebook Page a Meta ad account can advertise with (#1148). It never carries the
// Page's access token.
type MetaPage struct {
	ID   string
	Name string // empty when Meta sent none
	// IsPublished is nil when Meta did not report it: unknown, not false.
	IsPublished *bool
	// Connected reports that this is the resolved connection's Page (MetaPages.PageID).
	Connected bool
}

// MetaPages is the Page read: every Page Meta lists for AccountID (act_<digits>), the ad account a
// Meta create for the project uses. PageID is the connection's own Page, empty when it has none; no
// Connected row means Meta did not list that Page.
type MetaPages struct {
	AccountID string
	PageID    string
	Pages     []MetaPage
}
