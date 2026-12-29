// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// PlatformAction is one sensitive action a person asks for on an ad platform (migration 000068). ActorUsername is
// the LFID username from the verified token.
type PlatformAction struct {
	ProjectID     string
	CampaignID    string // "" when the action is not on one campaign
	Platform      Provider
	Action        string
	TargetID      string // the platform's id of what is changed; "" until a create reports one
	ActorUsername string
}

// PlatformActionOutcome is how a recorded action ended. A row starts as "started".
type PlatformActionOutcome string

const (
	PlatformActionDone        PlatformActionOutcome = "done"
	PlatformActionFailed      PlatformActionOutcome = "failed"
	PlatformActionUnconfirmed PlatformActionOutcome = "unconfirmed"
)
