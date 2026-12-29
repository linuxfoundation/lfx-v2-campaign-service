// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// RedditConversionEventsSent is the outcome of sending conversion events to Reddit (#1213): the ad account and pixel
// they went to, how many were sent, and how many Reddit says it processed (nil when its answer gave no count).
type RedditConversionEventsSent struct {
	AccountID string
	PixelID   string
	Sent      int
	Processed *int
}
