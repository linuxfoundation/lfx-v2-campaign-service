// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/conversiondata"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// Sending website conversions with Reddit's Conversions API (#1213), POST /pixels/{pixel_id}/conversion_events
// (operationId post_conversion_events, OAuth scope adsconversions) from Reddit's public v3 OpenAPI document
// (https://ads-api.reddit.com/api/v3/openapi.json, copy of 2026-12-29). Never run live. The document does not say
// that contact details may be hashed; Reddit's own Google Tag Manager template (reddit/reddit-ss-gtm-template) sends
// SHA-256 hashes in the same fields. A plain value is never accepted here, no error holds a value from an event, and
// nothing is stored.

// Limits. ConversionCustomNameMax is Reddit's; the others are this service's caps (Reddit takes 1,000 events a
// request, and its document names no age limit).
const (
	ConversionEventsMax         = 200
	ConversionCustomNameMax     = 64
	ConversionEventIDMax        = 200
	ConversionUserAgentMax      = 1000
	ConversionClickIDMax        = 500
	ConversionTestIDMax         = 100
	ConversionItemCountMax      = math.MaxInt32
	ConversionEventMaxAge       = 7 * 24 * time.Hour
	conversionTypeCustom        = "CUSTOM"
	conversionEventClockSkew    = time.Minute
	conversionPixelCheckTimeout = 10 * time.Second
)

var (
	conversionClickIDRE  = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	conversionUUIDRE     = regexp.MustCompile(`^([0-9]{1,20}\.)?[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
	conversionCurrencyRE = regexp.MustCompile(`^[A-Z]{3}$`)
	conversionCountryRE  = regexp.MustCompile(`^[A-Z]{2}$`)
	conversionRegionRE   = regexp.MustCompile(`^([A-Z]{2}-)?[A-Z0-9]{1,3}$`)
	// conversionProcessedRE is the shape of Reddit's documented answer, "Successfully processed 3 conversion events."
	conversionProcessedRE = regexp.MustCompile(`^Successfully processed ([0-9]{1,4}) conversion events?\.?$`)
)

// ConversionTrackingTypes returns the document's standard_tracking_type enum. A new slice each call.
func ConversionTrackingTypes() []string {
	return append(RetargetingConversionEvents(), conversionTypeCustom)
}

// ConversionEvent is one website conversion. Every Hashed field is a SHA-256 hash the caller made.
type ConversionEvent struct {
	TrackingType, CustomName, ID string
	Time                         time.Time
	SourceURL                    string

	HashedEmail, HashedPhone, HashedExternalID string
	ClientIPAddress, ClientUserAgent           string
	// ClickID is the rdt_cid of the ad click; UUID the value of the pixel's _rdt_uuid cookie.
	ClickID, UUID string

	Value     *float64
	Currency  string
	ItemCount *int

	// LimitedDataUse asks Reddit to apply Limited Data Use, for the person's Country and Region when given.
	LimitedDataUse  bool
	Country, Region string
}

// ConversionEventsSpec is one request: the events for one pixel. TestID, when set, shows them on the Events Testing
// page of Reddit's Events Manager.
type ConversionEventsSpec struct {
	PixelID string
	TestID  string
	Events  []ConversionEvent
}

// ErrConversionEventsInvalid marks events the rules refuse. Its text names a field and a rule, never a value.
var ErrConversionEventsInvalid = errors.New("invalid reddit conversion events")

func conversionInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrConversionEventsInvalid}, args...)...)
}

// NormalizeConversionEvents checks in against every rule and returns it trimmed. now is the time the age of an
// event is measured from.
func NormalizeConversionEvents(in ConversionEventsSpec, now time.Time) (ConversionEventsSpec, error) {
	out := ConversionEventsSpec{PixelID: strings.TrimSpace(in.PixelID), TestID: strings.TrimSpace(in.TestID)}
	if !ValidPixelID(out.PixelID) {
		return out, conversionInvalid("pixel_id must be 1 to %d letters, digits or underscores", maxPixelIDLen)
	}
	if out.TestID != "" && (len(out.TestID) > ConversionTestIDMax || !conversionClickIDRE.MatchString(out.TestID)) {
		return out, conversionInvalid("test_id must be up to %d letters, digits, dots, hyphens or underscores", ConversionTestIDMax)
	}
	if n := len(in.Events); n < 1 || n > ConversionEventsMax {
		return out, conversionInvalid("events must hold 1 to %d events", ConversionEventsMax)
	}
	seen := make(map[string]bool, len(in.Events))
	for i, raw := range in.Events {
		ev, err := normalizeConversionEvent(raw, now)
		if err != nil {
			return out, conversionInvalid("events[%d].%s", i, err.Error())
		}
		if seen[ev.ID] {
			return out, conversionInvalid("events[%d].event_id repeats an earlier event's", i)
		}
		seen[ev.ID] = true
		out.Events = append(out.Events, ev)
	}
	return out, nil
}

// checkConversionText trims v and refuses an unusable one.
func checkConversionText(field string, v *string, maxLen int) error {
	*v = strings.TrimSpace(*v)
	if n := utf8.RuneCountInString(*v); n < 1 || n > maxLen || !utf8.ValidString(*v) {
		return fmt.Errorf("%s must be 1 to %d characters after trimming", field, maxLen)
	}
	if strings.IndexFunc(*v, unicode.IsControl) >= 0 {
		return fmt.Errorf("%s must not contain control characters", field)
	}
	return nil
}

// normalizeConversionEvent checks one event. Its error starts with the field's name.
func normalizeConversionEvent(ev ConversionEvent, now time.Time) (ConversionEvent, error) {
	if !slices.Contains(ConversionTrackingTypes(), ev.TrackingType) {
		return ev, fmt.Errorf("tracking_type must be one of %s", strings.Join(ConversionTrackingTypes(), ", "))
	}
	if (ev.TrackingType == conversionTypeCustom) != (ev.CustomName != "") {
		return ev, fmt.Errorf("custom_event_name is required for %s and not allowed otherwise", conversionTypeCustom)
	}
	if ev.CustomName != "" {
		if err := checkConversionText("custom_event_name", &ev.CustomName, ConversionCustomNameMax); err != nil {
			return ev, err
		}
	}
	if err := checkConversionText("event_id", &ev.ID, ConversionEventIDMax); err != nil {
		return ev, err
	}
	for _, f := range [][2]string{{"custom_event_name", ev.CustomName}, {"event_id", ev.ID}} {
		if strings.Contains(f[1], "@") {
			return ev, fmt.Errorf("%s must not contain an @, since it must not hold an email address", f[0])
		}
	}
	if ev.Time.Before(now.Add(-ConversionEventMaxAge)) {
		return ev, errors.New("event_time must be less than 7 days ago")
	}
	if ev.Time.After(now.Add(conversionEventClockSkew)) {
		return ev, errors.New("event_time must not be in the future")
	}
	ev.SourceURL = strings.TrimSpace(ev.SourceURL)
	if !conversiondata.ValidSourceURL(ev.SourceURL) {
		return ev, fmt.Errorf("event_source_url must be an http or https address of up to %d characters, without a query, a fragment, a login or an @", conversiondata.SourceURLMax)
	}
	if err := normalizeConversionPerson(&ev); err != nil {
		return ev, err
	}
	if (ev.Value == nil) != (ev.Currency == "") {
		return ev, errors.New("value and currency must be given together")
	}
	if ev.Value != nil && (*ev.Value < 0 || math.IsNaN(*ev.Value) || math.IsInf(*ev.Value, 0)) {
		return ev, errors.New("value must be 0 or more")
	}
	if ev.Currency != "" && !conversionCurrencyRE.MatchString(ev.Currency) {
		return ev, errors.New("currency must be a three-letter ISO 4217 code in capitals")
	}
	if ev.ItemCount != nil && (*ev.ItemCount < 0 || *ev.ItemCount > ConversionItemCountMax) {
		return ev, fmt.Errorf("item_count must be 0 to %d", ConversionItemCountMax)
	}
	return ev, nil
}

// normalizeConversionPerson checks the details Reddit matches a person by. At least one must identify a click, a
// browser or a person: an event with none of them cannot be matched.
func normalizeConversionPerson(ev *ConversionEvent) error {
	for _, f := range [][2]string{
		{"hashed_email", ev.HashedEmail}, {"hashed_phone", ev.HashedPhone}, {"hashed_external_id", ev.HashedExternalID},
	} {
		if f[1] == "" {
			continue
		}
		if err := conversiondata.CheckHash(f[1]); err != nil {
			return fmt.Errorf("%s %w", f[0], err)
		}
	}
	if ev.ClientUserAgent != "" {
		if err := checkConversionText("client_user_agent", &ev.ClientUserAgent, ConversionUserAgentMax); err != nil {
			return err
		}
	}
	if ev.ClickID != "" && (len(ev.ClickID) > ConversionClickIDMax || !conversionClickIDRE.MatchString(ev.ClickID)) {
		return fmt.Errorf("click_id must be the rdt_cid of the ad click, up to %d characters", ConversionClickIDMax)
	}
	if ev.UUID != "" && !conversionUUIDRE.MatchString(ev.UUID) {
		return errors.New("rdt_uuid must be the value of Reddit's _rdt_uuid cookie")
	}
	if ev.ClientIPAddress != "" && !conversiondata.ValidVisitorIP(ev.ClientIPAddress) {
		return errors.New("client_ip_address must be the visitor's public IPv4 or IPv6 address")
	}
	if !ev.LimitedDataUse && (ev.Country != "" || ev.Region != "") {
		return errors.New("data_use_country and data_use_region need limited_data_use")
	}
	if ev.Country != "" && !conversionCountryRE.MatchString(ev.Country) {
		return errors.New("data_use_country must be a two-letter ISO 3166-1 code in capitals")
	}
	if ev.Region != "" && (ev.Country == "" || !conversionRegionRE.MatchString(ev.Region)) {
		return errors.New("data_use_region must be an ISO 3166-2 code in capitals, such as US-CA or CA, with data_use_country")
	}
	if prefix, _, found := strings.Cut(ev.Region, "-"); found && prefix != ev.Country {
		return errors.New("data_use_region must be in data_use_country")
	}
	if ev.ClickID == "" && ev.UUID == "" && ev.ClientIPAddress == "" && ev.HashedEmail == "" && ev.HashedPhone == "" && ev.HashedExternalID == "" {
		return errors.New("click_id, rdt_uuid, client_ip_address, hashed_email, hashed_phone or hashed_external_id is required, or Reddit cannot match the event")
	}
	return nil
}

type conversionEventWire struct {
	ClickID        string `json:"click_id,omitempty"`
	EventAt        int64  `json:"event_at"`
	ActionSource   string `json:"action_source"`
	EventSourceURL string `json:"event_source_url"`
	Type           struct {
		TrackingType string `json:"tracking_type"`
		CustomName   string `json:"custom_event_name,omitempty"`
	} `json:"type"`
	Metadata struct {
		ConversionID string   `json:"conversion_id"`
		Currency     string   `json:"currency,omitempty"`
		ItemCount    *int     `json:"item_count,omitempty"`
		Value        *float64 `json:"value,omitempty"`
	} `json:"metadata"`
	User conversionUserWire `json:"user"`
}

type conversionUserWire struct {
	Email      string                 `json:"email,omitempty"`
	ExternalID string                 `json:"external_id,omitempty"`
	IPAddress  string                 `json:"ip_address,omitempty"`
	Phone      string                 `json:"phone_number,omitempty"`
	UserAgent  string                 `json:"user_agent,omitempty"`
	UUID       string                 `json:"uuid,omitempty"`
	DataUse    *conversionDataUseWire `json:"data_processing_options,omitempty"`
}

type conversionDataUseWire struct {
	Country string   `json:"country,omitempty"`
	Region  string   `json:"region,omitempty"`
	Modes   []string `json:"modes"`
}

// conversionEventsBody is the POST body for a normalized spec.
func conversionEventsBody(s ConversionEventsSpec) map[string]any {
	events := make([]conversionEventWire, 0, len(s.Events))
	for _, ev := range s.Events {
		w := conversionEventWire{ClickID: ev.ClickID, EventAt: ev.Time.UnixMilli(), ActionSource: "WEBSITE", EventSourceURL: ev.SourceURL}
		w.Type.TrackingType, w.Type.CustomName = ev.TrackingType, ev.CustomName
		w.Metadata.ConversionID, w.Metadata.Currency = ev.ID, ev.Currency
		w.Metadata.ItemCount, w.Metadata.Value = ev.ItemCount, ev.Value
		w.User = conversionUserWire{Email: ev.HashedEmail, ExternalID: ev.HashedExternalID, IPAddress: ev.ClientIPAddress,
			Phone: ev.HashedPhone, UserAgent: ev.ClientUserAgent, UUID: ev.UUID}
		if ev.LimitedDataUse {
			w.User.DataUse = &conversionDataUseWire{Country: ev.Country, Region: ev.Region, Modes: []string{"LDU"}}
		}
		events = append(events, w)
	}
	data := map[string]any{"events": events}
	if s.TestID != "" {
		data["test_id"] = s.TestID
	}
	return map[string]any{"data": data}
}

// tokenRefusal is the operator-safe sentence for a token refresh Reddit refused, or "" for any other error. Both are
// permanent: a retry re-sends the same refusal.
func tokenRefusal(err error) string {
	switch {
	case errors.Is(err, ErrCredentialRejected):
		return "Reddit refused the connection's stored credential; reconnect the reddit ads connection"
	case errors.Is(err, ErrTokenRequestRejected):
		return "Reddit refused the token request this service made; report it to the service's maintainers"
	}
	return ""
}

// ConversionEventsNotSentError reports a request that stopped before any event was sent. Definite is a failure a
// retry repeats; its text then names the remedy. It has no Unwrap, so a failed READ is never taken for events Reddit may hold.
type ConversionEventsNotSentError struct {
	Definite bool
	msg      string
}

func (e *ConversionEventsNotSentError) Error() string { return e.msg }

// conversionEventsUnconfirmedError marks sent events whose answer cannot be believed (IsOutcomeUnconfirmed).
type conversionEventsUnconfirmedError struct{}

func (conversionEventsUnconfirmedError) Error() string {
	return "reddit: the answer to the conversion events could not be read"
}
func (conversionEventsUnconfirmedError) Unconfirmed() bool { return true }

// checkConversionPixel proves that the connection's ad account lists the pixel, so events never go to a pixel of
// another account that the token can also reach.
func (c *Client) checkConversionPixel(ctx context.Context, pixelID string) error {
	readCtx, cancel := context.WithTimeout(ctx, conversionPixelCheckTimeout)
	defer cancel()
	pixels, truncated, err := c.ListPixels(readCtx)
	if err != nil {
		notSent := &ConversionEventsNotSentError{msg: "the ad account's pixels could not be read, so no event was sent"}
		if refused := tokenRefusal(err); refused != "" {
			return &ConversionEventsNotSentError{Definite: true, msg: "no event was sent: " + refused}
		}
		if status, ok := domain.UpstreamStatus(err); ok {
			notSent.msg += " (HTTP " + strconv.Itoa(status) + ")"
			if status >= 400 && status < 500 && status != http.StatusTooManyRequests && status != http.StatusRequestTimeout {
				notSent.Definite = true
				notSent.msg += "; check the connection's access to the ad account"
			}
		}
		return notSent
	}
	if slices.ContainsFunc(pixels, func(p Pixel) bool { return p.ID == pixelID }) {
		return nil
	}
	if truncated {
		return &ConversionEventsNotSentError{Definite: true, msg: "the ad account has too many pixels to check pixel_id, so no event was sent"}
	}
	return domain.PreflightRefusalf("pixel_id is not a pixel of the connected ad account, so no event was sent")
}

// SendConversionEvents sends the events to one pixel of the client's ad account. processed is how many Reddit says it
// processed, nil when its answer names no count this client can read. The POST is sent once. An unclear outcome
// satisfies IsOutcomeUnconfirmed. After that, or a refusal, sending the same events again is safe: Reddit does not
// process a conversion_id twice. A refusal or failure before the POST is a PreflightRefusal or a
// *ConversionEventsNotSentError.
func (c *Client) SendConversionEvents(ctx context.Context, spec ConversionEventsSpec) (processed *int, _ error) {
	s, err := NormalizeConversionEvents(spec, time.Now())
	if err != nil {
		return nil, err
	}
	if err := c.checkConversionPixel(ctx, s.PixelID); err != nil {
		return nil, err
	}
	resp, err := c.requestNoThrottleRetry(ctx, http.MethodPost, "/pixels/"+s.PixelID+"/conversion_events", conversionEventsBody(s))
	if err != nil {
		if refused := tokenRefusal(err); refused != "" {
			return nil, &ConversionEventsNotSentError{Definite: true, msg: "no event was sent: " + refused}
		}
		if _, answered := domain.UpstreamStatus(err); !answered && !IsOutcomeUnconfirmed(err) {
			return nil, &ConversionEventsNotSentError{msg: "the events could not be sent to Reddit"}
		}
		return nil, fmt.Errorf("send reddit conversion events: %w", err)
	}
	var data struct {
		Message *string `json:"message"`
	}
	if resp == nil || identityjson.Check(resp.raw) != nil || json.Unmarshal(resp.Data, &data) != nil || data.Message == nil {
		return nil, conversionEventsUnconfirmedError{}
	}
	if m := conversionProcessedRE.FindStringSubmatch(strings.TrimSpace(*data.Message)); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n <= len(s.Events) {
			return &n, nil
		}
	}
	return nil, nil
}
