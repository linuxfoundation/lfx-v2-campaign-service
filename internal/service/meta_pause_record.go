// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"encoding/json"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// metaPauseRecord is one intended change to a Meta campaign row's deliberate-pause record: the
// ad-set lever's (LFXV2-2665) or, since #550 gap 14, the per-ad lever's. The record writes and
// their reconciliation (writeMetaAdSetRecord and its helpers) are shared by both levers; only
// what is written, and how a row is recognised as carrying it, differ.
type metaPauseRecord struct {
	// apply returns result with the intended change made.
	apply func(result json.RawMessage) (json.RawMessage, error)
	// holds reports whether result already carries the intended change — the proof a reconciled
	// commit landed.
	holds func(result json.RawMessage) bool
	// actor is the UpdatedBy operation name of the write.
	actor string
}

// adSetPauseRecord sets the ad-set record to adSetID, or clears it when adSetID is "".
func adSetPauseRecord(adSetID string) metaPauseRecord {
	return metaPauseRecord{
		apply: func(r json.RawMessage) (json.RawMessage, error) { return model.WithMetaUserPausedAdSet(r, adSetID) },
		holds: func(r json.RawMessage) bool { return model.MetaUserPausedAdSetID(r) == adSetID },
		actor: "toggle meta ad set status",
	}
}

// adPauseRecord adds adID to the per-ad record (paused) or removes it (!paused).
func adPauseRecord(adID string, paused bool) metaPauseRecord {
	return metaPauseRecord{
		apply: func(r json.RawMessage) (json.RawMessage, error) { return model.WithMetaUserPausedAd(r, adID, paused) },
		holds: func(r json.RawMessage) bool { return model.MetaAdHeldPaused(r, adID) == paused },
		actor: "toggle meta ad status",
	}
}

// metaLeverNoun names the object a lever addresses in its fixed client messages: one ("ad set",
// "ad"), the read that lists them (many: "ad sets", "ads") and the platform that holds them
// ("Meta"; "Reddit" for the cs#900 levers, which share this record machinery).
//
// noListRead marks a lever whose recovery advice does not say "read the <many>" (Reddit's, cs#900).
// Reddit's levers keep the repeat-the-call advice on purpose even though list-reddit-campaign-entities
// (cs#911) now reports deliberately_paused: that read is gated and may be off, while the repeated
// call always is the read (its 200 reports the record, and it sends nothing when the object is
// already in the requested state); repeatCallAdvice names the list as the alternative. Meta's
// levers leave it false and keep their wording byte for byte.
type metaLeverNoun struct {
	one, many, platform string
	noListRead          bool
}

var (
	adSetLeverNoun     = metaLeverNoun{one: "ad set", many: "ad sets", platform: "Meta"}
	adLeverNoun        = metaLeverNoun{one: "ad", many: "ads", platform: "Meta"}
	redditAdGroupLever = metaLeverNoun{one: "ad group", many: "ad groups", platform: "Reddit", noListRead: true}
	redditAdLeverNoun  = metaLeverNoun{one: "ad", many: "ads", platform: "Reddit", noListRead: true}
)

// repeatCallAdvice is the recovery step of a noListRead lever: the call itself is the read, and
// list-reddit-campaign-entities (cs#911) reports the record too.
const repeatCallAdvice = "read the campaign for a fresh ETag and repeat this call: its 200 reports deliberately_paused (a call already in the requested state sends nothing); or read list-reddit-campaign-entities, which reports deliberately_paused with an ETag"
