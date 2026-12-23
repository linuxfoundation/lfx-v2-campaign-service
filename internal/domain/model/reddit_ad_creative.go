// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"strings"
)

// RedditResultVariantAdsKey is the reddit.CampaignResult key that records, on a one-ad-per-variant
// create, each variant's post and ad (reddit.VariantAd: variant, postId, adId, outcome).
const RedditResultVariantAdsKey = "variantAds"

// RedditAdCreativeChange is the new creative change-reddit-ad-creative asks for one ad (cs#945),
// as the caller sent it. Exactly one of ImageURL and ImageAssetID names the image; ClickURL empty
// keeps the ad's click URL; CallToAction empty is Reddit's default label.
type RedditAdCreativeChange struct {
	Headline     string
	CallToAction string
	ImageURL     string
	ImageAssetID string
	ClickURL     string
}

// RedditAdCreativeResult is a creative change Reddit confirmed: the ad now shows PostID.
// PreviousPostID is the post the pre-write read observed ("" when Reddit reported none);
// ClickURLChanged reports that a new click URL was sent with it.
type RedditAdCreativeResult struct {
	AdID            string
	PostID          string
	PreviousPostID  string
	ClickURLChanged bool
}

// RedditAdCreativeWriteError is a creative change that failed at or after its first write, so
// something may exist that the caller must be told about (cs#945):
//
//   - PostID set: the new promoted post WAS authored and pointing the ad at it failed. The post
//     exists, attached to no ad. AdUnconfirmed false: Reddit refused the PATCH, so the ad still
//     shows its old post. true: the PATCH's outcome is unknown, so the ad may show either.
//   - PostID empty: authoring the post had an unknown outcome, so a post may exist; the ad was not
//     touched.
//
// Err is the upstream failure, for logs only: never returned to a client.
type RedditAdCreativeWriteError struct {
	PostID        string
	AdUnconfirmed bool
	Err           error
}

func (e *RedditAdCreativeWriteError) Error() string {
	switch {
	case e.PostID != "" && e.AdUnconfirmed:
		return "the new reddit post " + e.PostID + " exists, but pointing the ad at it is unconfirmed: " + errText(e.Err)
	case e.PostID != "":
		return "the new reddit post " + e.PostID + " exists, but the ad still shows its old post: " + errText(e.Err)
	default:
		return "authoring the new reddit post is unconfirmed (a post may exist); the ad was not changed: " + errText(e.Err)
	}
}

func (e *RedditAdCreativeWriteError) Unwrap() error { return e.Err }

func errText(err error) string {
	if err == nil {
		return "unknown error"
	}
	return err.Error()
}

// RedditVariantAdPostID returns the postId the row's variantAds records for adID, and whether any
// entry records adID at all. Rows with no variantAds (every create but a one-ad-per-variant one)
// report false.
func RedditVariantAdPostID(result json.RawMessage, adID string) (string, bool) {
	entries, _, ok := decodeRedditVariantAds(result)
	if !ok {
		return "", false
	}
	for _, e := range entries {
		if variantAdField(e, "adId") == adID && adID != "" {
			return variantAdField(e, "postId"), true
		}
	}
	return "", false
}

// WithRedditVariantAdPost returns result with every variantAds entry recording adID now recording
// postID as its postId (cs#945), every other key and entry preserved. changed is false, and result
// is returned as it is, when no entry records adID or every one already records postID.
func WithRedditVariantAdPost(result json.RawMessage, adID, postID string) (out json.RawMessage, changed bool, err error) {
	if adID == "" || postID == "" {
		return result, false, nil
	}
	entries, fields, ok := decodeRedditVariantAds(result)
	if !ok {
		return result, false, nil
	}
	quoted, err := json.Marshal(postID)
	if err != nil {
		return nil, false, err
	}
	for _, e := range entries {
		if variantAdField(e, "adId") != adID || variantAdField(e, "postId") == postID {
			continue
		}
		e["postId"] = quoted
		changed = true
	}
	if !changed {
		return result, false, nil
	}
	list, err := json.Marshal(entries)
	if err != nil {
		return nil, false, err
	}
	fields[RedditResultVariantAdsKey] = list
	out, err = json.Marshal(fields)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

// decodeRedditVariantAds decodes result's top-level keys and its variantAds entries. ok is false
// when result is not an object or records no variantAds list.
func decodeRedditVariantAds(result json.RawMessage) (entries []map[string]json.RawMessage, fields map[string]json.RawMessage, ok bool) {
	if len(result) == 0 || json.Unmarshal(result, &fields) != nil || fields == nil {
		return nil, nil, false
	}
	raw, has := fields[RedditResultVariantAdsKey]
	if !has || json.Unmarshal(raw, &entries) != nil || len(entries) == 0 {
		return nil, nil, false
	}
	return entries, fields, true
}

func variantAdField(e map[string]json.RawMessage, key string) string {
	var s string
	if raw, ok := e[key]; !ok || json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return strings.TrimSpace(s)
}
