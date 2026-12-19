// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	// The flight-date lever loads the ad account's IANA zone; embed the database so a static
	// image without /usr/share/zoneinfo can still resolve it.
	_ "time/tzdata"
)

// campaignDateTimeLayout is the Go layout of campaign.start_date_time / end_date_time:
// 'yyyy-MM-dd HH:mm:ss' in the ad account's time zone (Campaign, v23 reference).
const campaignDateTimeLayout = "2006-01-02 15:04:05"

// ErrScheduleRefused marks a campaigns:mutate of the flight dates that Google DEFINITELY refused
// as a bad request (a 400, not after a retried 429): nothing was changed. A 401, 403 or 404 is a
// connection or permission fault, and a 400 that is only CONCURRENT_MODIFICATION (its bounded
// retries exhausted) is contention: neither is a verdict on the dates, so neither is this. Its CampaignError codes (for example
// CANNOT_SET_DATE_TO_PAST, CANNOT_MODIFY_START_DATE_IF_ALREADY_STARTED) are not surfaced.
var ErrScheduleRefused = errors.New("google ads refused the campaign flight dates")

// ErrCustomerTimeZoneNotReported marks a customer.time_zone read that Google answered without a
// zone: a definite answer, unlike a transport failure, so retrying will not change it.
var ErrCustomerTimeZoneNotReported = errors.New("google ads did not report the account time zone")

// campaignScheduleUpdate is the update payload for campaigns:mutate when only the flight dates
// change. StartDateTime is omitted, and left out of the updateMask, when the start is unchanged.
type campaignScheduleUpdate struct {
	ResourceName  string `json:"resourceName"`
	StartDateTime string `json:"startDateTime,omitempty"`
	EndDateTime   string `json:"endDateTime"`
}

// Now is the client's clock (WithClock in tests): the instant the dispatcher holds a flight
// against, in the ad account's time zone.
func (c *Client) Now() time.Time { return c.now() }

// StartDateTime and EndDateTime render a YYYY-MM-DD calendar date into the boundaries the create
// path sends (validateFlightWindow): 00:00:00 for a start, 23:59:59 for an end.
func StartDateTime(date string) string { return date + " 00:00:00" }

// EndDateTime: see StartDateTime.
func EndDateTime(date string) string { return date + " 23:59:59" }

// ValidateCampaignDate reports whether date is a YYYY-MM-DD calendar date, as create requires.
func ValidateCampaignDate(date string) (time.Time, error) {
	if !campaignDateRE.MatchString(date) {
		return time.Time{}, fmt.Errorf("google-ads campaign date %q is not in YYYY-MM-DD format", capForError(date))
	}
	t, err := time.Parse(campaignDateOnlyLayout, date)
	if err != nil {
		return time.Time{}, fmt.Errorf("google-ads campaign date %q is not a valid calendar date: %w", capForError(date), err)
	}
	return t, nil
}

// ParseCampaignDateTime reads a campaign.start_date_time / end_date_time value in loc, the ad
// account's time zone. ok is false for any other shape.
func ParseCampaignDateTime(s string, loc *time.Location) (time.Time, bool) {
	t, err := time.ParseInLocation(campaignDateTimeLayout, strings.TrimSpace(s), loc)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// GetCustomerTimeZone reads customer.time_zone, the zone Google interprets a campaign's
// start_date_time and end_date_time in. A pure read. An absent or empty value is an error: a
// guessed zone would hold a flight against the wrong day.
func (c *Client) GetCustomerTimeZone(ctx context.Context) (string, error) {
	if err := c.validateAccountIDs(); err != nil {
		return "", err
	}
	rows, err := c.gaqlSearch(ctx, "SELECT customer.time_zone FROM customer")
	if err != nil {
		return "", fmt.Errorf("google-ads customer time zone: %w", err)
	}
	if len(rows) != 1 {
		return "", fmt.Errorf("google-ads customer time zone: got %d rows, want 1: %w", len(rows), ErrCustomerTimeZoneNotReported)
	}
	var row struct {
		Customer struct {
			TimeZone *string `json:"timeZone"`
		} `json:"customer"`
	}
	if err := json.Unmarshal(rows[0], &row); err != nil {
		return "", fmt.Errorf("google-ads customer time zone: decode: %w", err)
	}
	if row.Customer.TimeZone == nil || strings.TrimSpace(*row.Customer.TimeZone) == "" {
		return "", fmt.Errorf("google-ads customer time zone: %w", ErrCustomerTimeZoneNotReported)
	}
	return strings.TrimSpace(*row.Customer.TimeZone), nil
}

// UpdateCampaignSchedule sets an existing campaign's end_date_time, and its start_date_time when
// startDateTime is non-empty, in one campaigns:mutate. Both are 'yyyy-MM-dd HH:mm:ss' strings
// (StartDateTime / EndDateTime). Nothing else on the campaign is written.
//
// The caller has established, from a read on this connection, that the campaign is not REMOVED,
// that a new start is only sent for a campaign that has not started, and that the dates are not
// past; Google enforces the same (CampaignError CANNOT_MODIFY_START_DATE_IF_ALREADY_STARTED,
// CANNOT_SET_DATE_TO_PAST), and such a refusal is returned wrapping ErrScheduleRefused.
//
// Sent idempotent, as UpdateCampaignStatus is: re-applying the same dates converges. A failure
// after a 429 retry, a transport failure or an unusable 2xx is UNCONFIRMED (IsOutcomeUnconfirmed).
func (c *Client) UpdateCampaignSchedule(ctx context.Context, campaignID, startDateTime, endDateTime string) error {
	if err := c.validateAccountIDs(); err != nil {
		return err
	}
	id := strings.TrimSpace(campaignID)
	if err := ValidateCampaignID(id); err != nil {
		return err
	}
	if _, err := time.Parse(campaignDateTimeLayout, endDateTime); err != nil {
		return fmt.Errorf("google-ads: campaign end date time %q is not 'yyyy-MM-dd HH:mm:ss'", capForError(endDateTime))
	}
	mask := "end_date_time"
	if startDateTime != "" {
		if _, err := time.Parse(campaignDateTimeLayout, startDateTime); err != nil {
			return fmt.Errorf("google-ads: campaign start date time %q is not 'yyyy-MM-dd HH:mm:ss'", capForError(startDateTime))
		}
		mask = "start_date_time,end_date_time"
	}

	resource := "customers/" + c.account.CustomerID + "/campaigns/" + id
	req := mutateRequest{Operations: []mutateOperation{{
		Update:     campaignScheduleUpdate{ResourceName: resource, StartDateTime: startDateTime, EndDateTime: endDateTime},
		UpdateMask: mask,
	}}}
	body, retries, err := c.doRequestCounted(ctx, http.MethodPost, c.customerPath("campaigns:mutate"), req, true)
	if err != nil {
		err = retriedUnconfirmed("campaign flight dates update", retries,
			fmt.Errorf("google-ads campaign %s flight dates update failed: %w", id, err))
		var ae *apiError
		if !IsOutcomeUnconfirmed(err) && errors.As(err, &ae) && ae.StatusCode == http.StatusBadRequest &&
			!onlyConcurrentModification(ae.ErrorCodes) {
			return fmt.Errorf("%w: %w", ErrScheduleRefused, err)
		}
		return err
	}
	// A nil return means Google APPLIED the dates — the caller records them — so a 2xx with no
	// result, or one naming another resource, is unconfirmed, as for the budget mutate.
	// A key declared twice (or twice under encoding/json's case fold) lets the acknowledgement
	// name two resources while decoding as one; that contradiction is not a confirmation.
	if hasDuplicateKeys(body) {
		return &unconfirmedScheduleMutateError{err: fmt.Errorf("google-ads campaign %s flight dates update was acknowledged with a response that declares a key twice", id)}
	}
	// One operation was sent, so exactly one result confirms it; any other count is a response
	// that does not say what was applied.
	var mr mutateResponse
	if uErr := json.Unmarshal(body, &mr); uErr != nil || len(mr.Results) != 1 {
		return &unconfirmedScheduleMutateError{err: fmt.Errorf("google-ads campaign %s flight dates update was acknowledged with %d results for one operation", id, len(mr.Results))}
	}
	rn, rid, err := firstResourceName(body)
	if err != nil {
		return &unconfirmedScheduleMutateError{err: fmt.Errorf("google-ads campaign %s flight dates update returned an unusable response: %w", id, err)}
	}
	if vErr := c.validateResourceKind("campaigns", rn, true); vErr != nil {
		return &unconfirmedScheduleMutateError{err: fmt.Errorf("google-ads campaign %s flight dates update was acknowledged with an untrustworthy resource: %w", id, vErr)}
	}
	if rid != id {
		return &unconfirmedScheduleMutateError{err: fmt.Errorf("google-ads campaign %s flight dates update was acknowledged for a different resource %q", id, rn)}
	}
	return nil
}

// unconfirmedScheduleMutateError marks a flight-dates mutate Google accepted but did not
// acknowledge usably: the dates may have been applied.
type unconfirmedScheduleMutateError struct{ err error }

func (e *unconfirmedScheduleMutateError) Error() string     { return e.err.Error() }
func (e *unconfirmedScheduleMutateError) Unwrap() error     { return e.err }
func (e *unconfirmedScheduleMutateError) Unconfirmed() bool { return true }
