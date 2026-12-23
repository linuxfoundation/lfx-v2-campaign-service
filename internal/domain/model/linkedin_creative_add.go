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
	// ThumbnailAssetID optionally names a stored PNG or JPEG as the video's thumbnail (#1059).
	ThumbnailAssetID string
	// CaptionsAssetID optionally names a stored SRT file as the video's English captions (#1068).
	CaptionsAssetID string
	Activate        bool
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
// The upstream failure is unexported (NewLinkedInCreativeAddWriteError sets it) and reachable only
// through Unwrap: for logs, never returned to a client, and never walked by a reflecting logger.
type LinkedInCreativeAddWriteError struct {
	PostURN             string
	CreativeID          string
	CreativeUnconfirmed bool
	ActivateUnconfirmed bool
	err                 error
}

func (e *LinkedInCreativeAddWriteError) Error() string {
	switch {
	case e.CreativeID != "":
		return "the new linkedin creative " + e.CreativeID + " exists as a draft, but activating it failed: " + errText(e.err)
	case e.PostURN != "" && e.CreativeUnconfirmed:
		return "the dark post " + e.PostURN + " exists and the creative's outcome is unconfirmed: " + errText(e.err)
	case e.PostURN != "":
		return "the dark post " + e.PostURN + " exists, but linkedin refused the creative: " + errText(e.err)
	default:
		return "the new creative's dark post is unconfirmed (it may exist): " + errText(e.err)
	}
}

func (e *LinkedInCreativeAddWriteError) Unwrap() error { return e.err }

// NewLinkedInCreativeAddWriteError returns the write error with its upstream cause.
func NewLinkedInCreativeAddWriteError(postURN, creativeID string, creativeUnconfirmed, activateUnconfirmed bool, cause error) *LinkedInCreativeAddWriteError {
	return &LinkedInCreativeAddWriteError{PostURN: postURN, CreativeID: creativeID,
		CreativeUnconfirmed: creativeUnconfirmed, ActivateUnconfirmed: activateUnconfirmed, err: cause}
}
