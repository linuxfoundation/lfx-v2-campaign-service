// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// Sending website conversions with Meta's Conversions API (#1211), POST /{pixel_id}/events. From Meta's
// Conversions API guides (using the API, server event, customer information and deduplication, read
// 2026-12-29); never run live. A person's contact details are accepted only as SHA-256 hashes, no error
// here holds a value from an event, and nothing is stored.

// Limits. ConversionEventNameMax and ConversionEventMaxAge are Meta's; the others are this service's caps
// (Meta takes 1,000 events a request).
const (
	ConversionEventsMax         = 200
	ConversionEventNameMax      = 50
	ConversionEventIDMax        = 200
	ConversionSourceURLMax      = 2000
	ConversionUserAgentMax      = 1000
	ConversionClickIDMax        = 500
	ConversionHashesMax         = 5
	ConversionTestEventCodeMax  = 50
	ConversionEventMaxAge       = 7 * 24 * time.Hour
	conversionPurchase          = "Purchase"
	conversionEventClockSkew    = time.Minute
	conversionPixelCheckTimeout = 10 * time.Second
)

// ConversionHashPattern is a SHA-256 hash as Meta's examples show it: 64 lower-case hex characters.
const ConversionHashPattern = `^[0-9a-f]{64}$`

var (
	conversionHashRE     = regexp.MustCompile(ConversionHashPattern)
	conversionClickIDRE  = regexp.MustCompile(`^fb\.[0-9]+\.[0-9]+\.[A-Za-z0-9_.-]+$`)
	conversionCurrencyRE = regexp.MustCompile(`^[A-Z]{3}$`)
	conversionTestCodeRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	conversionEmptyHash  = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

// ConversionEvent is one website conversion. Every Hashed field is a SHA-256 hash the caller made.
type ConversionEvent struct {
	Name, ID  string
	Time      time.Time
	SourceURL string

	HashedEmails, HashedPhones, HashedExternalIDs []string
	HashedFirstName, HashedLastName               string
	HashedCity, HashedState, HashedZip            string
	HashedCountry                                 string
	ClientIPAddress, ClientUserAgent, FBC, FBP    string

	Value    *float64
	Currency string
	// LimitedDataUse asks Meta to apply Limited Data Use, with the place taken from ClientIPAddress.
	LimitedDataUse bool
}

// ConversionEventsSpec is one request: the events for one pixel. TestEventCode, when set, shows them in Events
// Manager's test tool; Meta still uses them for targeting and measurement.
type ConversionEventsSpec struct {
	PixelID       string
	TestEventCode string
	Events        []ConversionEvent
}

// ErrConversionEventsInvalid marks events the rules refuse. Its text names a field and a rule, never a value.
var ErrConversionEventsInvalid = errors.New("invalid meta conversion events")

func conversionInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrConversionEventsInvalid}, args...)...)
}

// NormalizeConversionEvents checks in against every rule and returns it trimmed. now is the time the age of an
// event is measured from.
func NormalizeConversionEvents(in ConversionEventsSpec, now time.Time) (ConversionEventsSpec, error) {
	out := ConversionEventsSpec{PixelID: strings.TrimSpace(in.PixelID), TestEventCode: strings.TrimSpace(in.TestEventCode)}
	if !numericIDRE.MatchString(out.PixelID) || len(out.PixelID) > maxMetaIDDigits {
		return out, conversionInvalid("pixel_id must be a numeric Meta id")
	}
	if out.TestEventCode != "" && (len(out.TestEventCode) > ConversionTestEventCodeMax || !conversionTestCodeRE.MatchString(out.TestEventCode)) {
		return out, conversionInvalid("test_event_code must be up to %d letters, digits, hyphens or underscores", ConversionTestEventCodeMax)
	}
	if n := len(in.Events); n < 1 || n > ConversionEventsMax {
		return out, conversionInvalid("events must hold 1 to %d events", ConversionEventsMax)
	}
	seen := make(map[[2]string]bool, len(in.Events))
	for i, raw := range in.Events {
		ev, err := normalizeConversionEvent(raw, now)
		if err != nil {
			return out, conversionInvalid("events[%d].%s", i, err.Error())
		}
		key := [2]string{ev.Name, ev.ID}
		if seen[key] {
			return out, conversionInvalid("events[%d].event_id repeats an earlier event of the same name", i)
		}
		seen[key] = true
		out.Events = append(out.Events, ev)
	}
	return out, nil
}

// normalizeConversionEvent checks one event. Its error starts with the field's name.
func normalizeConversionEvent(ev ConversionEvent, now time.Time) (ConversionEvent, error) {
	for _, f := range []struct {
		field string
		v     *string
		max   int
	}{
		{"event_name", &ev.Name, ConversionEventNameMax},
		{"event_id", &ev.ID, ConversionEventIDMax},
		{"client_user_agent", &ev.ClientUserAgent, ConversionUserAgentMax},
	} {
		*f.v = strings.TrimSpace(*f.v)
		if n := utf8.RuneCountInString(*f.v); n < 1 || n > f.max {
			return ev, fmt.Errorf("%s must be 1 to %d characters after trimming", f.field, f.max)
		}
		if strings.IndexFunc(*f.v, unicode.IsControl) >= 0 {
			return ev, fmt.Errorf("%s must not contain control characters", f.field)
		}
		if f.field != "client_user_agent" && strings.Contains(*f.v, "@") {
			return ev, fmt.Errorf("%s must not contain an @, since it must not hold an email address", f.field)
		}
	}
	// Meta refuses the whole request over one event that is too old, so an event this close to the limit is
	// refused here first.
	if ev.Time.Before(now.Add(-ConversionEventMaxAge + conversionEventClockSkew)) {
		return ev, errors.New("event_time must be less than 7 days ago")
	}
	if ev.Time.After(now.Add(conversionEventClockSkew)) {
		return ev, errors.New("event_time must not be in the future")
	}
	ev.SourceURL = strings.TrimSpace(ev.SourceURL)
	if !validConversionSourceURL(ev.SourceURL) {
		return ev, fmt.Errorf("event_source_url must be an http or https address of up to %d characters, without a query, a fragment, a login or an @", ConversionSourceURLMax)
	}
	if err := normalizeConversionPerson(&ev); err != nil {
		return ev, err
	}
	if (ev.Value == nil) != (ev.Currency == "") {
		return ev, errors.New("value and currency must be given together")
	}
	if ev.Value == nil && ev.Name == conversionPurchase {
		return ev, errors.New("value and currency are required for a Purchase")
	}
	if ev.Value != nil && (*ev.Value < 0 || math.IsNaN(*ev.Value) || math.IsInf(*ev.Value, 0)) {
		return ev, errors.New("value must be 0 or more")
	}
	if ev.Currency != "" && !conversionCurrencyRE.MatchString(ev.Currency) {
		return ev, errors.New("currency must be a three-letter ISO 4217 code in capitals")
	}
	return ev, nil
}

// validConversionSourceURL accepts a plain page address. A query or fragment is refused because it can carry an
// email address or a token; a click id belongs in fbc. The decoded path is checked for the same, encoded.
func validConversionSourceURL(s string) bool {
	if s == "" || utf8.RuneCountInString(s) > ConversionSourceURLMax || strings.ContainsAny(s, "?#") {
		return false
	}
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" && u.User == nil && !strings.ContainsAny(u.Path, "@?#")
}

// normalizeConversionPerson checks the details Meta matches a person by. At least one of them must identify a
// browser or a person on its own: Meta refuses an event with only a user agent and a rough place.
func normalizeConversionPerson(ev *ConversionEvent) error {
	for _, f := range []struct {
		field string
		v     []string
	}{
		{"hashed_emails", ev.HashedEmails}, {"hashed_phones", ev.HashedPhones}, {"hashed_external_ids", ev.HashedExternalIDs},
	} {
		if len(f.v) > ConversionHashesMax {
			return fmt.Errorf("%s must hold up to %d hashes", f.field, ConversionHashesMax)
		}
		for i, h := range f.v {
			if err := checkConversionHash(fmt.Sprintf("%s[%d]", f.field, i), h); err != nil {
				return err
			}
		}
	}
	for _, f := range [][2]string{
		{"hashed_first_name", ev.HashedFirstName}, {"hashed_last_name", ev.HashedLastName}, {"hashed_city", ev.HashedCity},
		{"hashed_state", ev.HashedState}, {"hashed_zip", ev.HashedZip}, {"hashed_country", ev.HashedCountry},
	} {
		if f[1] == "" {
			continue
		}
		if err := checkConversionHash(f[0], f[1]); err != nil {
			return err
		}
	}
	for _, f := range [][2]string{{"fbc", ev.FBC}, {"fbp", ev.FBP}} {
		if f[1] != "" && (len(f[1]) > ConversionClickIDMax || !conversionClickIDRE.MatchString(f[1])) {
			return fmt.Errorf("%s must be the value of Meta's _%s cookie", f[0], f[0])
		}
	}
	if ev.ClientIPAddress != "" {
		ip, err := netip.ParseAddr(ev.ClientIPAddress)
		if err != nil || ip.Zone() != "" || !ip.IsGlobalUnicast() || ip.IsPrivate() {
			return errors.New("client_ip_address must be the visitor's public IPv4 or IPv6 address")
		}
	}
	if ev.LimitedDataUse && ev.ClientIPAddress == "" {
		return errors.New("client_ip_address is required with limited_data_use, since Meta takes the visitor's state from it")
	}
	if len(ev.HashedEmails)+len(ev.HashedPhones)+len(ev.HashedExternalIDs) == 0 && ev.FBC == "" && ev.FBP == "" && ev.ClientIPAddress == "" {
		return errors.New("client_ip_address, fbc, fbp, hashed_emails, hashed_phones or hashed_external_ids is required, or Meta cannot match the event")
	}
	return nil
}

func checkConversionHash(field, h string) error {
	if !conversionHashRE.MatchString(h) {
		return fmt.Errorf("%s must be a SHA-256 hash of 64 lower-case hex characters; never send the plain value", field)
	}
	if h == conversionEmptyHash {
		return fmt.Errorf("%s is the hash of an empty text; omit it instead", field)
	}
	return nil
}

// conversionEventsBody is the POST body for a normalized spec.
func conversionEventsBody(s ConversionEventsSpec) map[string]any {
	data := make([]any, 0, len(s.Events))
	for _, ev := range s.Events {
		user := map[string]any{"client_user_agent": ev.ClientUserAgent}
		for key, v := range map[string][]string{"em": ev.HashedEmails, "ph": ev.HashedPhones, "external_id": ev.HashedExternalIDs} {
			if len(v) > 0 {
				user[key] = v
			}
		}
		for key, v := range map[string]string{
			"fn": ev.HashedFirstName, "ln": ev.HashedLastName, "ct": ev.HashedCity, "st": ev.HashedState, "zp": ev.HashedZip,
			"country": ev.HashedCountry, "client_ip_address": ev.ClientIPAddress, "fbc": ev.FBC, "fbp": ev.FBP,
		} {
			putNonEmpty(user, key, v)
		}
		row := map[string]any{
			"event_name": ev.Name, "event_id": ev.ID, "event_time": ev.Time.Unix(), "action_source": "website",
			"event_source_url": ev.SourceURL, "user_data": user,
		}
		if ev.Value != nil {
			row["custom_data"] = map[string]any{"value": *ev.Value, "currency": ev.Currency}
		}
		if ev.LimitedDataUse {
			// Country 0 and state 0 ask Meta to work the place out from the IP address.
			row["data_processing_options"], row["data_processing_options_country"], row["data_processing_options_state"] = []string{"LDU"}, 0, 0
		}
		data = append(data, row)
	}
	body := map[string]any{"data": data}
	putNonEmpty(body, "test_event_code", s.TestEventCode)
	return body
}

// ConversionEventsNotSentError reports a request that stopped before any event was sent. Definite is a failure a
// retry repeats. It has no Unwrap, so a failed READ is never taken for events Meta may hold.
type ConversionEventsNotSentError struct {
	Definite bool
	msg      string
}

func (e *ConversionEventsNotSentError) Error() string { return e.msg }

// conversionEventsUnconfirmedError marks sent events whose outcome is unknown (IsOutcomeUnconfirmed).
type conversionEventsUnconfirmedError struct{ err error }

func (e *conversionEventsUnconfirmedError) Error() string     { return e.err.Error() }
func (e *conversionEventsUnconfirmedError) Unwrap() error     { return e.err }
func (e *conversionEventsUnconfirmedError) Unconfirmed() bool { return true }

// checkConversionPixel proves that accountID lists the pixel, so events never go to a pixel of another
// business that the token can also reach.
func (c *Client) checkConversionPixel(ctx context.Context, accountID, pixelID string) error {
	readCtx, cancel := context.WithTimeout(ctx, conversionPixelCheckTimeout)
	defer cancel()
	pixels, err := c.ListPixels(readCtx, accountID)
	if err != nil {
		notSent := &ConversionEventsNotSentError{msg: "the ad account's pixels could not be read, so no event was sent"}
		var ae *APIError
		switch {
		case errors.Is(err, ErrPixelListTooLarge):
			notSent.msg, notSent.Definite = "the ad account has too many pixels to check pixel_id, so no event was sent", true
		case errors.As(err, &ae):
			notSent.msg += " (" + ae.RefusalCodes() + ")"
			if classifyLeadFormCall(err) == AdSetWriteRejected {
				notSent.Definite = true
				notSent.msg += "; check the connection's access to the ad account"
			}
		}
		return notSent
	}
	for _, p := range pixels {
		if p.ID == pixelID {
			return nil
		}
	}
	return domain.PreflightRefusalf("pixel_id is not a pixel of the connected ad account, so no event was sent")
}

// SendConversionEvents sends the events to one pixel of accountID (act_<digits>) and returns how many Meta says
// it received. The POST is sent once. An unclear outcome satisfies IsOutcomeUnconfirmed, and a definite refusal
// is an *APIError without Meta's text, which may quote an event. After either, sending the same events again is
// safe: Meta keeps the first copy of an event_name and event_id. A refusal or failure before the POST is a
// PreflightRefusal or a *ConversionEventsNotSentError.
func (c *Client) SendConversionEvents(ctx context.Context, accountID string, spec ConversionEventsSpec) (received int, _ error) {
	s, err := NormalizeConversionEvents(spec, time.Now())
	if err != nil {
		return 0, err
	}
	if err := ValidateAccountID(accountID); err != nil {
		return 0, fmt.Errorf("send meta conversion events: %w", err)
	}
	if err := c.checkConversionPixel(ctx, accountID, s.PixelID); err != nil {
		return 0, err
	}
	path := "/" + s.PixelID + "/events"
	var answer rawBody
	if err := c.doCreate(ctx, path, conversionEventsBody(s), &answer); err != nil {
		switch classifyLeadFormCall(err) {
		case AdSetWriteUnconfirmed:
			return 0, &conversionEventsUnconfirmedError{err: withholdUpstreamText(err)}
		case AdSetWriteNotSent:
			return 0, &ConversionEventsNotSentError{msg: "the events could not be sent to Meta"}
		}
		return 0, withholdUpstreamText(err)
	}
	var got struct {
		Received *int `json:"events_received"`
	}
	if identityjson.Check(answer.b) != nil || json.Unmarshal(answer.b, &got) != nil || got.Received == nil || *got.Received < 0 || *got.Received > len(s.Events) {
		return 0, &conversionEventsUnconfirmedError{err: &transportError{Method: http.MethodPost, Path: path,
			Err: errors.New("the answer to the conversion events held no usable count")}}
	}
	return *got.Received, nil
}
