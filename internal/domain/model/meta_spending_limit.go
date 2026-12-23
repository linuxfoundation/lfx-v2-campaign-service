// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// MetaSpendingLimit is a Meta ad account's spending limit (#1036), in whole units of Currency.
type MetaSpendingLimit struct {
	AccountID string
	Currency  string
	// Limit and Remaining are nil when the account has no spending limit.
	Limit     *float64
	Spent     float64
	Remaining *float64
}
