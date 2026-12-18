// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// MetaPublisherBlockList is one Publisher Block List of a Meta ad account, as the
// metaConfig.brandSafety.excludedPublisherListIds picker lists it (#835).
type MetaPublisherBlockList struct {
	ID   string
	Name string
}

// MetaPublisherBlockLists is the block list read: every list of AccountID (act_<digits>), the
// account a Meta create for the project uses.
type MetaPublisherBlockLists struct {
	AccountID  string
	BlockLists []MetaPublisherBlockList
}
