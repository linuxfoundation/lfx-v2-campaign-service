// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/conversiondata"
)

var testHash = strings.Repeat("a1", 32)

func conversionEvent(now time.Time) ConversionEvent {
	return ConversionEvent{Name: "Lead", ID: "r-1", Time: now.Add(-time.Hour), SourceURL: "https://example.org/thanks",
		ClientUserAgent: "Mozilla/5.0", HashedEmails: []string{testHash}}
}

func TestNormalizeConversionEvents(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	value := func(v float64) *float64 { return &v }
	for name, tc := range map[string]struct {
		mut  func(*ConversionEvent)
		want string // "" is accepted
	}{
		"a hashed email":         {mut: func(*ConversionEvent) {}},
		"only an IP address":     {mut: func(e *ConversionEvent) { e.HashedEmails, e.ClientIPAddress = nil, "2001:4860:4860::8888" }},
		"only a click":           {mut: func(e *ConversionEvent) { e.HashedEmails, e.FBC = nil, "fb.1.1554763741205.AbC-d_E" }},
		"a value of 0":           {mut: func(e *ConversionEvent) { e.Value, e.Currency = value(0), "USD" }},
		"just under 7 days":      {mut: func(e *ConversionEvent) { e.Time = now.Add(-ConversionEventMaxAge + 2*time.Minute) }},
		"7 days":                 {func(e *ConversionEvent) { e.Time = now.Add(-ConversionEventMaxAge) }, "events[0].event_time must be less than 7 days"},
		"the future":             {func(e *ConversionEvent) { e.Time = now.Add(2 * time.Minute) }, "event_time must not be in the future"},
		"no time":                {func(e *ConversionEvent) { e.Time = time.Time{} }, "event_time must be"},
		"no name":                {func(e *ConversionEvent) { e.Name = " " }, "event_name must be 1 to 50"},
		"a long name":            {func(e *ConversionEvent) { e.Name = strings.Repeat("n", 51) }, "event_name must be 1 to 50"},
		"no id":                  {func(e *ConversionEvent) { e.ID = "" }, "event_id must be"},
		"no user agent":          {func(e *ConversionEvent) { e.ClientUserAgent = "" }, "client_user_agent must be"},
		"a control character":    {func(e *ConversionEvent) { e.ClientUserAgent = "a\nb" }, "client_user_agent must not contain control"},
		"a query":                {func(e *ConversionEvent) { e.SourceURL += "?email=canary@example.org" }, "event_source_url must be"},
		"a fragment":             {func(e *ConversionEvent) { e.SourceURL += "#x" }, "event_source_url must be"},
		"a login":                {func(e *ConversionEvent) { e.SourceURL = "https://canary:x@example.org/" }, "event_source_url must be"},
		"an email in the path":   {func(e *ConversionEvent) { e.SourceURL += "/canary%40example.org" }, "event_source_url must be"},
		"an encoded query":       {func(e *ConversionEvent) { e.SourceURL += "%3Femail=canary" }, "event_source_url must be"},
		"an email as the id":     {func(e *ConversionEvent) { e.ID = "canary@example.org" }, "event_id must not contain an @"},
		"an email as the name":   {func(e *ConversionEvent) { e.Name = "canary@example.org" }, "event_name must not contain an @"},
		"an @ in the user agent": {mut: func(e *ConversionEvent) { e.ClientUserAgent = "UA (+x@y)" }},
		"not a web address":      {func(e *ConversionEvent) { e.SourceURL = "ftp://example.org/" }, "event_source_url must be"},
		"a plain email":          {func(e *ConversionEvent) { e.HashedEmails = []string{"canary@example.org"} }, "hashed_emails[0] must be a SHA-256 hash"},
		"a capital hash":         {func(e *ConversionEvent) { e.HashedPhones = []string{strings.ToUpper(testHash)} }, "hashed_phones[0] must be a SHA-256"},
		"a plain name":           {func(e *ConversionEvent) { e.HashedFirstName = "canary" }, "hashed_first_name must be a SHA-256"},
		"the hash of nothing":    {func(e *ConversionEvent) { e.HashedEmails = []string{conversiondata.EmptyHash} }, "hashed_emails[0] is the hash of an empty text"},
		"six hashes": {func(e *ConversionEvent) {
			e.HashedExternalIDs = strings.Split(strings.Repeat(testHash+" ", 5)+testHash, " ")
		}, "up to 5 hashes"},
		"a private address":       {func(e *ConversionEvent) { e.ClientIPAddress = "10.0.0.1" }, "client_ip_address must be the visitor's public"},
		"not an address":          {func(e *ConversionEvent) { e.ClientIPAddress = "canary" }, "client_ip_address must be"},
		"not a cookie":            {func(e *ConversionEvent) { e.FBP = "canary" }, "fbp must be the value of Meta's _fbp"},
		"only a place":            {func(e *ConversionEvent) { e.HashedEmails, e.HashedCity = nil, testHash }, "or Meta cannot match the event"},
		"limited use, no address": {func(e *ConversionEvent) { e.LimitedDataUse = true }, "client_ip_address is required with limited_data_use"},
		"value without currency":  {func(e *ConversionEvent) { e.Value = value(1) }, "value and currency must be given together"},
		"currency without value":  {func(e *ConversionEvent) { e.Currency = "USD" }, "value and currency must be given together"},
		"a bare Purchase":         {func(e *ConversionEvent) { e.Name = "Purchase" }, "required for a Purchase"},
		"a negative value":        {func(e *ConversionEvent) { e.Value, e.Currency = value(-1), "USD" }, "value must be 0 or more"},
		"no number":               {func(e *ConversionEvent) { e.Value, e.Currency = value(math.NaN()), "USD" }, "value must be 0 or more"},
		"a small currency":        {func(e *ConversionEvent) { e.Value, e.Currency = value(1), "usd" }, "currency must be"},
	} {
		t.Run(name, func(t *testing.T) {
			ev := conversionEvent(now)
			tc.mut(&ev)
			_, err := NormalizeConversionEvents(ConversionEventsSpec{PixelID: "55", Events: []ConversionEvent{ev}}, now)
			if tc.want == "" {
				if err != nil {
					t.Errorf("refused: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrConversionEventsInvalid) || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "canary") {
				t.Errorf("err = %v, want %q and no value", err, tc.want)
			}
		})
	}
	ev := conversionEvent(now)
	other := ev
	other.Name = "Purchase2"
	many := make([]ConversionEvent, ConversionEventsMax+1)
	for name, tc := range map[string]struct {
		in   ConversionEventsSpec
		want string
	}{
		"same id, another name": {ConversionEventsSpec{PixelID: "55", Events: []ConversionEvent{ev, other}}, ""},
		"the same event twice":  {ConversionEventsSpec{PixelID: "55", Events: []ConversionEvent{ev, ev}}, "events[1].event_id repeats"},
		"no events":             {ConversionEventsSpec{PixelID: "55"}, "events must hold 1 to 200"},
		"too many":              {ConversionEventsSpec{PixelID: "55", Events: many}, "events must hold 1 to 200"},
		"pixel path":            {ConversionEventsSpec{PixelID: "1/2", Events: []ConversionEvent{ev}}, "pixel_id must be"},
		"test code":             {ConversionEventsSpec{PixelID: "55", TestEventCode: "a b", Events: []ConversionEvent{ev}}, "test_event_code must be"},
	} {
		if _, err := NormalizeConversionEvents(tc.in, now); (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

// conversionServer answers the pixel list with pixels and the POST with status and reply, and records the POSTs.
func conversionServer(t *testing.T, pixels string, status int, reply string) (*Client, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var posts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if !strings.HasPrefix(pixels, "{\"data\"") {
				w.WriteHeader(http.StatusBadRequest)
			}
			_, _ = io.WriteString(w, pixels)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		posts = append(posts, r.URL.RequestURI()+" "+string(raw))
		mu.Unlock()
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return NewClient(Credentials{AccessToken: "tok"}, AccountConfig{AccountID: "act_1"}, WithBaseURL(srv.URL), withRetryBaseDelay(time.Millisecond)),
		func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), posts...) }
}

const onePixel = `{"data":[{"id":"55","name":"p"}]}`

// Every field goes to the parameter Meta documents for it, and an absent one is not sent.
func TestSendConversionEvents_Body(t *testing.T) {
	c, posts := conversionServer(t, onePixel, 200, `{"events_received":2,"messages":[],"fbtrace_id":"x"}`)
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	worth := 12.5
	h := func(d string) string { return strings.Repeat(d, 64) }
	full := ConversionEvent{Name: "Purchase", ID: "o-1", Time: at, SourceURL: "https://example.org/t", HashedEmails: []string{h("1")}, HashedPhones: []string{h("2")},
		HashedExternalIDs: []string{h("3")}, HashedFirstName: h("4"), HashedLastName: h("5"), HashedCity: h("6"), HashedState: h("7"), HashedZip: h("8"),
		HashedCountry: h("9"), ClientIPAddress: "8.8.8.8", ClientUserAgent: "UA", FBC: "fb.1.1.a", FBP: "fb.1.1.2", Value: &worth, Currency: "EUR", LimitedDataUse: true}
	bare := ConversionEvent{Name: "Lead", ID: "o-2", Time: at, SourceURL: "https://example.org/t", ClientUserAgent: "UA", FBP: "fb.1.1.2"}
	n, err := c.SendConversionEvents(context.Background(), "act_1", ConversionEventsSpec{PixelID: "55", TestEventCode: "TEST1", Events: []ConversionEvent{full, bare}})
	if err != nil || n != 2 {
		t.Fatalf("received %d, %v", n, err)
	}
	ts := at.Unix()
	want := map[string]any{"test_event_code": "TEST1", "data": []any{
		map[string]any{"event_name": "Purchase", "event_id": "o-1", "event_time": ts, "action_source": "website", "event_source_url": "https://example.org/t",
			"user_data": map[string]any{"em": []string{h("1")}, "ph": []string{h("2")}, "external_id": []string{h("3")}, "fn": h("4"), "ln": h("5"), "ct": h("6"), "st": h("7"),
				"zp": h("8"), "country": h("9"), "client_ip_address": "8.8.8.8", "client_user_agent": "UA", "fbc": "fb.1.1.a", "fbp": "fb.1.1.2"},
			"custom_data":             map[string]any{"value": 12.5, "currency": "EUR"},
			"data_processing_options": []string{"LDU"}, "data_processing_options_country": 0, "data_processing_options_state": 0},
		map[string]any{"event_name": "Lead", "event_id": "o-2", "event_time": ts, "action_source": "website", "event_source_url": "https://example.org/t",
			"user_data": map[string]any{"client_user_agent": "UA", "fbp": "fb.1.1.2"}},
	}}
	if got := posts(); len(got) != 1 || got[0] != "/55/events "+string(mustJSON(want)) {
		t.Errorf("sent %v\nwant %s", got, string(mustJSON(want)))
	}
}

// A pixel the ad account does not list, or a list that cannot be read, stops before any event is sent.
func TestSendConversionEvents_ChecksThePixel(t *testing.T) {
	tooMany := make([]string, pixelListPageSize*pixelListMaxPages+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf(`{"id":"%d","name":"p"}`, 1000+i)
	}
	for name, tc := range map[string]struct {
		pixels            string
		refused, definite bool
	}{
		"another pixel": {`{"data":[{"id":"56","name":"p"}]}`, true, false},
		"no pixels":     {`{"data":[]}`, true, false},
		"list refused":  {`{"error":{"message":"CANARY","code":200}}`, false, true},
		"list limited":  {`{"error":{"message":"CANARY","code":80004}}`, false, false},
		"unusable list": {`{"data":[{"id":"CANARY"}]}`, false, false},
		"list too long": {`{"data":[` + strings.Join(tooMany, ",") + `]}`, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			c, posts := conversionServer(t, tc.pixels, 200, `{"events_received":1}`)
			_, err := c.SendConversionEvents(context.Background(), "act_1", ConversionEventsSpec{PixelID: "55", Events: []ConversionEvent{conversionEvent(time.Now())}})
			_, refused := domain.AsPreflightRefusal(err)
			var ns *ConversionEventsNotSentError
			if refused != tc.refused || errors.As(err, &ns) == tc.refused || ns != nil && ns.Definite != tc.definite || strings.Contains(err.Error(), "CANARY") {
				t.Errorf("err = %v", err)
			}
			if advice := strings.Contains(err.Error(), "check the connection's access"); advice != (name == "list refused") {
				t.Errorf("err = %v; the access advice is for a refused read only", err)
			}
			if len(posts()) != 0 || IsOutcomeUnconfirmed(err) {
				t.Errorf("sent %v, err %v", posts(), err)
			}
		})
	}
}

// The events are sent once whatever the answer, and Meta's text is never in the error.
func TestSendConversionEvents_Outcomes(t *testing.T) {
	for name, tc := range map[string]struct {
		status      int
		reply       string
		unconfirmed bool
	}{
		"refused":           {400, `{"error":{"message":"CANARY","code":100}}`, false},
		"too many requests": {429, `{"error":{"message":"CANARY","code":4}}`, true},
		"server error":      {500, `CANARY`, true},
		"no count":          {200, `{"messages":["CANARY"]}`, true},
		"too high a count":  {200, `{"events_received":2}`, true},
		"two counts":        {200, `{"events_received":1,"events_received":0}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			c, posts := conversionServer(t, onePixel, tc.status, tc.reply)
			_, err := c.SendConversionEvents(context.Background(), "act_1", ConversionEventsSpec{PixelID: "55", Events: []ConversionEvent{conversionEvent(time.Now())}})
			if err == nil || IsOutcomeUnconfirmed(err) != tc.unconfirmed || strings.Contains(err.Error(), "CANARY") || len(posts()) != 1 {
				t.Errorf("err = %v after %d POSTs, want unconfirmed %v", err, len(posts()), tc.unconfirmed)
			}
		})
	}
}
