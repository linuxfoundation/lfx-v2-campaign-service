// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// MetaAudienceEstimate is Meta's estimated audience size of the ad set a create would send (#1128).
type MetaAudienceEstimate struct {
	AccountID string
	// Status is available, not_ready or unavailable (meta.AudienceEstimateStatus).
	Status string
	// Lower and Upper are nil unless Status is available.
	Lower, Upper *int64
	// Countries are the whole countries counted, after the create's own filtering.
	Countries []string
}
