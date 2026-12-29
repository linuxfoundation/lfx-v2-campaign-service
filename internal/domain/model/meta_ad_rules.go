// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package model

// MetaRuleCondition is one condition of a listed rule (#1209). Value is text: an amount is in whole
// currency units, or Meta's own minor units when Minor is true (a currency this service has no scale for).
type MetaRuleCondition struct {
	Metric   string
	Operator string
	Value    string
	Minor    bool
}

// MetaRule is one automated rule limited to one campaign (#1209). The words are the API's, or Meta's own
// where the API has none.
type MetaRule struct {
	ID         string
	Name       string
	Status     string
	Action     string
	Level      string
	Window     string
	Schedule   string
	Conditions []MetaRuleCondition
	MoreInMeta bool
}

// Outcomes of a rule write.
const (
	MetaRuleCreated        = "CREATED"
	MetaRuleApplied        = "APPLIED"
	MetaRuleAlreadyInState = "ALREADY_IN_STATE"
	MetaRuleDeleted        = "DELETED"
)

// MetaRuleWriteError is a rule write that was sent, or could not be, and did not succeed. Its text never
// holds Meta's own message.
type MetaRuleWriteError struct {
	// OutcomeUnknown says the write may have taken effect.
	OutcomeUnknown bool
	// Refused is Meta's definite refusal; Codes names its status and codes.
	Refused bool
	Codes   string
	// Conditions says Meta refused the rule's conditions for a rule that pauses.
	Conditions bool
	cause      error
}

// NewMetaRuleWriteError attaches the cause, which only the logs read.
func NewMetaRuleWriteError(e MetaRuleWriteError, cause error) *MetaRuleWriteError {
	e.cause = cause
	return &e
}

func (e *MetaRuleWriteError) Error() string {
	switch {
	case e.OutcomeUnknown:
		return "meta automated rule write unconfirmed"
	case e.Refused:
		return "meta refused the automated rule write (" + e.Codes + ")"
	}
	return "meta automated rule write was not sent"
}

func (e *MetaRuleWriteError) Unwrap() error { return e.cause }

// Unconfirmed reports whether the write may have taken effect.
func (e *MetaRuleWriteError) Unconfirmed() bool { return e.OutcomeUnknown }
