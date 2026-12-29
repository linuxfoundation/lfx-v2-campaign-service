// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import "time"

// MetaLeadAnswer is one answer of a lead. The values are personal data: never logged or stored.
type MetaLeadAnswer struct {
	Name   string
	Values []string
}

// MetaLeadConsent is one consent box of a lead's form.
type MetaLeadConsent struct {
	Key     string
	Checked bool
}

// MetaLead is one submitted Instant Form (#1210).
type MetaLead struct {
	ID        string
	CreatedAt time.Time
	AdID      string
	FormID    string // "" when Meta gave none
	Answers   []MetaLeadAnswer
	Consents  []MetaLeadConsent
}
