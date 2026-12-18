// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// RedditTargetingQuery is a Reddit targeting search (#870): the kind (location or interest), the
// country a location search is in, the text to match against names ("" for none) and the most
// options to return. Country, Query and Limit are nil when the caller sent none; a nil Limit is the
// default (reddit.DefaultTargetingSearchLimit).
type RedditTargetingQuery struct {
	Kind    string
	Country *string
	Query   *string
	Limit   *int
}

// RedditTargetingOption is one option a Reddit targeting search matched. ID is exactly what the
// create takes. Kind (country, region, dma or city) and Country are set on location answers only;
// Region and DMA are Reddit's own fields, empty and nil when it sent none.
type RedditTargetingOption struct {
	ID      string
	Name    string
	Kind    string
	Country string
	Region  string
	DMA     *int64
}

// RedditTargetingOptions is the search's answer. Truncated reports that more options matched than
// the limit, or that Reddit still had pages when the read stopped at its cap.
type RedditTargetingOptions struct {
	Options   []RedditTargetingOption
	Truncated bool
}
