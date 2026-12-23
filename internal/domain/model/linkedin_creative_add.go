// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// LinkedInCreativeAdd is the new creative add-linkedin-creative asks for (cs#1035), as the caller
// sent it. At most one of ImageAssetID and VideoAssetID is set; Activate asks for one intendedStatus
// ACTIVE write after the DRAFT create.
type LinkedInCreativeAdd struct {
	IntroText    string
	Headline     string
	Description  string
	CallToAction string
	Name         string
	ImageAssetID string
	VideoAssetID string
	Activate     bool
	// ReplacesCreativeID is the creative the caller will pause once the new one is ACTIVE; the
	// dispatcher only READS it, before anything is created, to refuse one that is not this
	// campaign's.
	ReplacesCreativeID string
}

// LinkedInCreativeAddResult is a creative LinkedIn confirmed. IntendedStatus is "DRAFT", or
// "ACTIVE" when Activate was asked and the ACTIVE write was confirmed.
type LinkedInCreativeAddResult struct {
	CreativeID     string
	PostURN        string
	IntendedStatus string
}

// LinkedInCreativeAddWriteError is an add that failed at or after its first write, so something
// may exist the caller must be told about (cs#1035):
//
//   - CreativeID set: the creative EXISTS (DRAFT); its ACTIVE write failed (ActivateUnconfirmed:
//     the write may have applied).
//   - PostURN set, CreativeID empty: the dark post exists; the creative was refused
//     (CreativeUnconfirmed false) or its outcome is unknown (true).
//   - both empty: the dark post's own outcome is unknown.
//
// Err is the upstream failure, for logs only: never returned to a client.
type LinkedInCreativeAddWriteError struct {
	PostURN             string
	CreativeID          string
	CreativeUnconfirmed bool
	ActivateUnconfirmed bool
	Err                 error
}

func (e *LinkedInCreativeAddWriteError) Error() string {
	switch {
	case e.CreativeID != "":
		return "the new linkedin creative " + e.CreativeID + " exists as a draft, but activating it failed: " + errText(e.Err)
	case e.PostURN != "" && e.CreativeUnconfirmed:
		return "the dark post " + e.PostURN + " exists and the creative's outcome is unconfirmed: " + errText(e.Err)
	case e.PostURN != "":
		return "the dark post " + e.PostURN + " exists, but linkedin refused the creative: " + errText(e.Err)
	default:
		return "the new creative's dark post is unconfirmed (it may exist): " + errText(e.Err)
	}
}

func (e *LinkedInCreativeAddWriteError) Unwrap() error { return e.Err }
