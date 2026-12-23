// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// LinkedInResultArchivedAtKey is the key, in a LinkedIn campaign row's Result blob, that records
// that archive-linkedin-campaign (cs#1040) archived, or may have archived, the campaign (RFC 3339,
// UTC): it is written before the LinkedIn write, kept when the outcome is unknown, and withdrawn
// when LinkedIn definitely refused. It is this service's record, not LinkedIn's: un-archiving in
// Campaign Manager does not clear it, and a re-dispatch writes a fresh Result.
const LinkedInResultArchivedAtKey = "linkedInArchivedAt"

// LinkedInCampaignArchiveResult is an archive that is not a definite failure. Outcome is
// MetaAdSetApplied ("APPLIED") or MetaAdSetAlreadyInState ("ALREADY_IN_STATE"); PreviousStatus is
// LinkedIn's status as the pre-write read observed it. An unknown outcome travels as an error.
type LinkedInCampaignArchiveResult struct {
	PreviousStatus string
	Outcome        string
}

// LinkedInArchivedAt returns the recorded archive time, "" when none is recorded or the blob is not
// an object.
func LinkedInArchivedAt(result json.RawMessage) string {
	var fields map[string]json.RawMessage
	if len(result) == 0 || json.Unmarshal(result, &fields) != nil {
		return ""
	}
	var at string
	if json.Unmarshal(fields[LinkedInResultArchivedAtKey], &at) != nil {
		return ""
	}
	return strings.TrimSpace(at)
}

// WithoutLinkedInArchivedAt returns result without the archive record, every other key kept; a
// blob that is not an object, or holds no record, is returned unchanged.
func WithoutLinkedInArchivedAt(result json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	if len(result) == 0 || json.Unmarshal(result, &fields) != nil || fields == nil {
		return result
	}
	if _, ok := fields[LinkedInResultArchivedAtKey]; !ok {
		return result
	}
	delete(fields, LinkedInResultArchivedAtKey)
	out, err := json.Marshal(fields)
	if err != nil {
		return result
	}
	return out
}

// WithLinkedInArchivedAt returns result with the archive time set to at (UTC, RFC 3339), every
// other key kept. An empty result starts a new object; one that is not an object is an error, so a
// record is never written over a blob this service cannot read.
func WithLinkedInArchivedAt(result json.RawMessage, at time.Time) (json.RawMessage, error) {
	fields := map[string]json.RawMessage{}
	if len(strings.TrimSpace(string(result))) > 0 {
		if err := json.Unmarshal(result, &fields); err != nil || fields == nil {
			return nil, fmt.Errorf("the campaign result is not a JSON object, so the archive cannot be recorded on it")
		}
	}
	v, err := json.Marshal(at.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	fields[LinkedInResultArchivedAtKey] = v
	return json.Marshal(fields)
}
