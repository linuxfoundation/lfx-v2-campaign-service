// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import "time"

// MetaPixel is one pixel of a Meta ad account, as the metaConfig.pixelId picker lists it (#834).
// LastFiredTime is nil when Meta reported none.
type MetaPixel struct {
	ID            string
	Name          string
	LastFiredTime *time.Time
}

// MetaPixels is the pixel read: every pixel of AccountID (act_<digits>), the account a Meta create
// for the project uses.
type MetaPixels struct {
	AccountID string
	Pixels    []MetaPixel
}
