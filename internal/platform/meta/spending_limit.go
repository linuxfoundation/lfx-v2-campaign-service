// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// The ad account's spending limit (#1036), read from the Ad Account node: spend_cap ("The maximum
// amount that can be spent by this Ad Account. When the amount is reached, all delivery stops"; 0 is
// no limit) and amount_spent ("Current amount spent by the account with respect to spend_cap. Or
// total amount in the absence of spend_cap"). Both come back as integers in the currency's minor
// unit. Read only: setting or resetting the limit would change every campaign on the account.

// SpendingLimit is an ad account's limit and spend, in whole units of Currency.
type SpendingLimit struct {
	Currency string
	// Limit is nil when the account has no spending limit.
	Limit *float64
	// Spent counts towards Limit; without one it is the account's total spend.
	Spent float64
	// Remaining is Limit less Spent, never negative. Nil without a limit.
	Remaining *float64
}

// GetSpendingLimit reads the spending limit of accountID (act_<digits>). An answer for another
// account, an amount that is missing or not a whole number of minor units, and a currency whose
// minor unit this service does not know are errors, never a guess. Errors do not echo a value.
func (c *Client) GetSpendingLimit(ctx context.Context, accountID string) (*SpendingLimit, error) {
	if err := ValidateAccountID(accountID); err != nil {
		return nil, err
	}
	path := "/" + accountID + "?fields=id,currency,spend_cap,amount_spent"
	raw, err := c.getChecked(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("read meta account spending limit: %w", err)
	}
	unusable := func(reason string) error {
		return fmt.Errorf("read meta account spending limit: %w", &transportError{Method: http.MethodGet, Path: path, Err: errors.New(reason)})
	}
	var w struct {
		ID       string `json:"id"`
		Currency string `json:"currency"`
		// graphID takes a decimal string or a JSON number.
		Cap   *graphID `json:"spend_cap"`
		Spent *graphID `json:"amount_spent"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, unusable("the account is not of the expected shape")
	}
	if w.ID != accountID {
		return nil, unusable("the answer names another account")
	}
	offset, known := currencyOffsetFor(w.Currency)
	if !known {
		return nil, unusable("the account's currency is missing or not one this service converts")
	}
	if w.Spent == nil {
		return nil, unusable("amount_spent is missing")
	}
	spent, ok := accountMinorUnits(string(*w.Spent))
	if !ok {
		return nil, unusable("amount_spent is not a whole number of minor units")
	}
	units := func(minor int64) float64 { return float64(minor) / float64(offset) }
	out := &SpendingLimit{Currency: strings.ToUpper(strings.TrimSpace(w.Currency)), Spent: units(spent)}
	if w.Cap == nil {
		return out, nil
	}
	limit, ok := accountMinorUnits(string(*w.Cap))
	if !ok {
		return nil, unusable("spend_cap is not a whole number of minor units")
	}
	if limit > 0 {
		l, r := units(limit), units(max(limit-spent, 0))
		out.Limit, out.Remaining = &l, &r
	}
	return out, nil
}

// accountMinorUnits parses a non-negative whole amount. Unlike parseMinorUnits it keeps zero, which
// is a real amount spent and, for the cap, Meta's "no limit".
func accountMinorUnits(s string) (int64, bool) {
	v, err := strconv.ParseInt(s, 10, 64)
	return v, err == nil && v >= 0
}
