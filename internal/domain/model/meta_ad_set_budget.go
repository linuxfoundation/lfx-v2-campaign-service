// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
)

// RecordMetaAdSetBudget records a confirmed new budget of one of the campaign's several ad sets (#1163):
// that ad set's Budget in Result.AdSets, and the sum of them as the row's budget. On an error c is
// unchanged.
func RecordMetaAdSetBudget(c *Campaign, adSetID string, amount float64) error {
	var fields map[string]json.RawMessage
	if json.Unmarshal(c.Result, &fields) != nil || fields == nil {
		return ErrMetaResultNotObject
	}
	key := foldedKey(fields, "AdSets")
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(fields[key], &entries); err != nil {
		return err
	}
	found, sum := false, 0.0
	for _, e := range entries {
		var id string
		if json.Unmarshal(e[foldedKey(e, "AdSetID")], &id) == nil && id == adSetID && !found {
			raw, err := json.Marshal(amount)
			if err != nil {
				return err
			}
			e[foldedKey(e, "Budget")] = raw
			found = true
		}
		var budget float64
		if err := json.Unmarshal(e[foldedKey(e, "Budget")], &budget); err != nil {
			return err
		}
		sum += budget
	}
	if !found {
		return errors.New("the campaign's result does not record the ad set")
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	fields[key] = raw
	result, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	// Cents, as the create records the sum.
	sum = math.Round(sum*100) / 100
	c.Result, c.BudgetAmount = result, &sum
	return nil
}

// foldedKey is the key of fields that matches name as encoding/json matches it, or name.
func foldedKey(fields map[string]json.RawMessage, name string) string {
	if _, ok := fields[name]; ok {
		return name
	}
	for k := range fields {
		if strings.EqualFold(k, name) {
			return k
		}
	}
	return name
}
