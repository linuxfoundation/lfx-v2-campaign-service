// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// SharedNegativeKeywordList is one enabled shared negative keyword list on an ad account (#714).
// ResourceName is the form the platform's campaign config accepts as a shared negative keyword
// list (googleAdsConfig.sharedNegativeKeywordLists).
type SharedNegativeKeywordList struct {
	ResourceName string
	ID           string
	Name         string
	// MemberCount is how many keywords the list holds, nil when the platform sent none.
	MemberCount *int64
	Status      string
}

// SharedNegativeKeywordLists is a shared negative keyword list read: the account it was read
// from, and its lists. Lists may hold one more entry than the service publishes, so the service
// can report truncation.
type SharedNegativeKeywordLists struct {
	AccountID string
	Lists     []SharedNegativeKeywordList
}
