// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// MetaAdAdd is the new ad add-meta-ad asks for (#1105), as the caller sent it. With VideoAssetID the
// image is the video's thumbnail, as at create. Activate asks for one status ACTIVE write after the
// PAUSED create.
type MetaAdAdd struct {
	// AdSetID names the ad set the ad goes into (#1163); "" is the campaign's only one.
	AdSetID      string
	PrimaryText  string
	Headline     string
	Description  string
	ImageAssetID string
	VideoAssetID string
	Activate     bool
	// ReplacesAdID is the ad the caller will pause once the new one is ACTIVE; the dispatcher only
	// READS it, before anything is created, to refuse one that is not this campaign's.
	ReplacesAdID string
}

// MetaAdAddResult is an ad Meta confirmed. Status is "PAUSED", or "ACTIVE" when Activate was asked and
// the ACTIVE write was confirmed. VideoID is the uploaded video, "" without one.
type MetaAdAddResult struct {
	AdSetID    string
	AdID       string
	CreativeID string
	VideoID    string
	Status     string
}

// MetaAdAddStage is the write a MetaAdAddWriteError stopped at.
type MetaAdAddStage string

const (
	// MetaAdAddMedia: uploading or preparing the image or video. No creative or ad was sent.
	MetaAdAddMedia MetaAdAddStage = "media"
	// MetaAdAddCreative: creating the creative. No ad was sent.
	MetaAdAddCreative MetaAdAddStage = "creative"
	// MetaAdAddAd: creating the ad, after its creative.
	MetaAdAddAd MetaAdAddStage = "ad"
	// MetaAdAddActivate: setting the new ad, which exists PAUSED, to ACTIVE.
	MetaAdAddActivate MetaAdAddStage = "activate"
)

// MetaAdAddWriteError is an add that failed at or after its first write, so something may exist the
// caller must be told about (#1105). Unconfirmed is true when the write of Stage may have been
// applied. VideoID, ImageUploaded, CreativeID and AdID are what is known to exist.
//
// The upstream failure is unexported (NewMetaAdAddWriteError sets it) and reachable only through
// Unwrap: for logs, never returned to a client.
type MetaAdAddWriteError struct {
	Stage         MetaAdAddStage
	Unconfirmed   bool
	VideoID       string
	ImageUploaded bool
	CreativeID    string
	AdID          string
	err           error
}

func (e *MetaAdAddWriteError) Error() string {
	outcome := "failed"
	if e.Unconfirmed {
		outcome = "is unconfirmed"
	}
	return "adding the meta ad: the " + string(e.Stage) + " step " + outcome + ": " + errText(e.err)
}

func (e *MetaAdAddWriteError) Unwrap() error { return e.err }

// NewMetaAdAddWriteError returns e with its upstream cause.
func NewMetaAdAddWriteError(e MetaAdAddWriteError, cause error) *MetaAdAddWriteError {
	e.err = cause
	return &e
}
