// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// MetaConversionEventsSent is the outcome of sending conversion events to Meta (#1211): the ad account and pixel
// they went to, how many were sent and how many Meta says it received.
type MetaConversionEventsSent struct {
	AccountID string
	PixelID   string
	Sent      int
	Received  int
}
