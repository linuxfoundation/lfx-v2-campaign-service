// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

import (
	"encoding/json"
	"errors"
	"time"
)

// ErrIndexMessageRejected marks a delivery the indexer rejected as invalid ("ERROR: rejected:
// ..."), which fails the same way on every retry. The outbox moves such a row to failed rather
// than retrying it. It lives here so the postgres package can recognise it without importing
// the indexer package (the dependency runs the other way).
var ErrIndexMessageRejected = errors.New("index message rejected by the indexer")

// ErrIndexDeliveryAbandoned marks a request this service stopped waiting for before its wait
// ran out (a shutdown cancelled it, or its connection closed). The indexer may still apply it,
// so the outbox records the attempt but keeps the row's lease rather than letting a peer resend
// it.
var ErrIndexDeliveryAbandoned = errors.New("index request abandoned before its wait ran out")

// ErrIndexDeliveryNotSent marks a claimed row given up before its request was sent (an X-Sync
// wait that ended, or had too little left to send). Nothing reached the indexer, so the outbox
// releases the lease without counting an attempt.
var ErrIndexDeliveryNotSent = errors.New("index request not sent")

// ErrIndexAckTimeout marks a delivery whose whole wait ran out with no reply from the indexer.
// The indexer may still have applied it (it replies only after its refresh), so the outbox keeps
// the row pending and retries it after the backoff, like any other unconfirmed delivery; the
// sentinel exists so the failure is named in the row's last_error and in the log rather than
// read as a generic error (#776).
var ErrIndexAckTimeout = errors.New("no reply from the indexer within the wait")

// OutboxMessage is a pending Query Service index message.
//
// It carries the fully-marshalled Payload rather than the resource, so the relay never
// re-derives it: a message enqueued under one contract publishes exactly as it was written, and
// a later contract change cannot retroactively alter what a pending row means.
type OutboxMessage struct {
	ID         int64
	ObjectType string
	ObjectID   string
	Payload    json.RawMessage
	Attempts   int
	// SyncRequested is set when the write that queued the row was sent with X-Sync: true. A
	// request/reply delivery then asks the indexer to refresh before replying. It is never part
	// of Payload: the legacy subject rejects a sync field.
	SyncRequested bool
}

// OutboxRowState is where one outbox row stands.
type OutboxRowState int

const (
	// OutboxRowPending is neither published nor failed; a relay or an X-Sync handler may still
	// send it. A superseded row reports the state of the row that replaced it.
	OutboxRowPending OutboxRowState = iota
	// OutboxRowPublished is confirmed: the indexer replied OK (or, on the legacy path, acked).
	OutboxRowPublished
	// OutboxRowFailed is terminal: the indexer rejected it.
	OutboxRowFailed
)

// StaleOutboxMessage is a pending outbox row older than the stale threshold: one the relay has
// not managed to deliver, reported so a stuck resource is visible (#776).
type StaleOutboxMessage struct {
	ID            int64
	ObjectType    string
	ObjectID      string
	Attempts      int
	LastError     string
	CreatedAt     time.Time
	LastAttemptAt *time.Time
}
