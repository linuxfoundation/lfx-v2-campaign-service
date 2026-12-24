// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// MetaInstagramAccount is one Instagram account of a Meta ad account, as the
// metaConfig.instagramUserId picker lists it (#1130).
type MetaInstagramAccount struct {
	ID       string
	Username string
}

// MetaInstagramAccounts is the Instagram account read: every account Meta lists for AccountID
// (act_<digits>), the ad account a Meta create for the project uses.
type MetaInstagramAccounts struct {
	AccountID string
	Accounts  []MetaInstagramAccount
}
