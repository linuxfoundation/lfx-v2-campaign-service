// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrScheduleRefused marks an end date Meta itself refused: a definite invalid-parameter answer to
// the write, so the ad set is unchanged. Meta's text is never surfaced.
var ErrScheduleRefused = errors.New("meta refused the new end date")

// ErrInvalidEndDate marks an end date that is not a YYYY-MM-DD calendar date, refused before any
// request.
var ErrInvalidEndDate = errors.New("the end date is not a calendar date")

// adSetEndSuffix is the time of day every flight ends at, UTC: the create's end_time and the
// end-date update's are the same instant for the same date.
const adSetEndSuffix = "T23:59:59+0000"

// AdSetEndTime returns the instant an ad set's end_time names for endDate (YYYY-MM-DD), exactly as
// the create sends it.
func AdSetEndTime(endDate string) (time.Time, error) {
	if _, err := time.Parse(time.DateOnly, endDate); err != nil {
		return time.Time{}, ErrInvalidEndDate
	}
	t, err := time.Parse("2006-01-02T15:04:05-0700", endDate+adSetEndSuffix)
	if err != nil {
		return time.Time{}, ErrInvalidEndDate
	}
	return t.UTC(), nil
}

// UpdateAdSetEndDate moves an existing ad set's end_time to 23:59:59 UTC of endDate via
// POST /{ad_set_id} with {"end_time": ...} (#979). end_time ONLY: the start, budget, bid,
// targeting and status are never sent. The caller is responsible for having established that the
// ad set is this campaign's and may be moved.
//
// It is sent EXACTLY ONCE (a throttle is not retried in-call, for UpdateAdSetBid's reason) and is
// judged as strictly as the ad-set status write (postConfirmedOnce): only a 2xx that says
// success:true is applied. Classify the error with ClassifyAdSetWrite; every answer that is not
// Meta's own definite refusal is UNCONFIRMED. A definite refusal with Graph code 100 (invalid
// parameter) is also ErrScheduleRefused, except subcode 33, which says the ad set is missing or
// hidden from the token and nothing about the date. A token or permission refusal is REJECTED
// without it: the ad set unchanged, the date not at fault.
func (c *Client) UpdateAdSetEndDate(ctx context.Context, adSetID, endDate string) error {
	adSetID, err := validAdSetID(adSetID)
	if err != nil {
		return err
	}
	if _, err := AdSetEndTime(endDate); err != nil {
		return fmt.Errorf("meta: update ad set %s end_time: %w", adSetID, err)
	}
	err = c.postConfirmedOnce(ctx, "/"+adSetID, map[string]any{"end_time": endDate + adSetEndSuffix})
	if err == nil {
		return nil
	}
	werr := fmt.Errorf("meta: update ad set %s end_time: %w", adSetID, err)
	if refusedParameter(err) {
		return fmt.Errorf("%w: %w", ErrScheduleRefused, werr)
	}
	return werr
}

// refusedParameter reports Meta's definite refusal of the VALUE an ad set write sent: Graph code 100
// (invalid parameter), except subcode 33, which says the ad set is missing or hidden from the token.
func refusedParameter(err error) bool {
	var ae *APIError
	return ClassifyAdSetWrite(err) == AdSetWriteRejected && !graphObjectMissing(err) &&
		errors.As(err, &ae) && ae.Code == graphCodeInvalidParameter
}
