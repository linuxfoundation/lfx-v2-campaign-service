// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import "time"

// MetaCustomConversion is one custom conversion of a Meta ad account (#1138). A nil field is one
// Meta did not report: a nil Archived or Unavailable is unknown, not false. EventType is also nil
// when Meta's value is not an enum-shaped token.
type MetaCustomConversion struct {
	ID            string
	Name          string
	EventType     *string
	PixelID       *string
	LastFiredTime *time.Time
	Archived      *bool
	Unavailable   *bool
}

// MetaCustomConversions is the custom conversion read: every custom conversion of AccountID
// (act_<digits>), the account a Meta create for the project uses.
type MetaCustomConversions struct {
	AccountID         string
	CustomConversions []MetaCustomConversion
}
