// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/conversiondata"
)

var conversionTestHash = strings.Repeat("a1", 32)

func conversionEvent(now time.Time) ConversionEvent {
	return ConversionEvent{TrackingType: "LEAD", ID: "r-1", Time: now.Add(-time.Hour), SourceURL: "https://example.org/thanks", ClickID: "3184742045291813272"}
}

func TestNormalizeConversionEvents(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	value := func(v float64) *float64 { return &v }
	count := func(v int) *int { return &v }
	for name, tc := range map[string]struct {
		mut  func(*ConversionEvent)
		want string // "" is accepted
	}{
		"only a click":            {mut: func(*ConversionEvent) {}},
		"only an IP address":      {mut: func(e *ConversionEvent) { e.ClickID, e.ClientIPAddress = "", "2001:4860:4860::8888" }},
		"only a hashed email":     {mut: func(e *ConversionEvent) { e.ClickID, e.HashedEmail = "", conversionTestHash }},
		"only a cookie":           {mut: func(e *ConversionEvent) { e.ClickID, e.UUID = "", "1684189007728.7c73f2ae-a433-4d7b-9838-f467da98f48e" }},
		"a cookie without a time": {mut: func(e *ConversionEvent) { e.UUID = "7c73f2ae-a433-4d7b-9838-f467da98f48e" }},
		"a custom event":          {mut: func(e *ConversionEvent) { e.TrackingType, e.CustomName = "CUSTOM", "Cfp Submitted" }},
		"a value of 0":            {mut: func(e *ConversionEvent) { e.Value, e.Currency, e.ItemCount = value(0), "USD", count(0) }},
		"limited use":             {mut: func(e *ConversionEvent) { e.LimitedDataUse = true }},
		"limited use, a place":    {mut: func(e *ConversionEvent) { e.LimitedDataUse, e.Country, e.Region = true, "US", "US-CA" }},
		"limited use, a region":   {mut: func(e *ConversionEvent) { e.LimitedDataUse, e.Country, e.Region = true, "US", "CA" }},
		"just under 7 days":       {mut: func(e *ConversionEvent) { e.Time = now.Add(-ConversionEventMaxAge + time.Minute) }},
		"over 7 days":             {func(e *ConversionEvent) { e.Time = now.Add(-ConversionEventMaxAge - time.Second) }, "events[0].event_time must be less than 7 days"},
		"the future":              {func(e *ConversionEvent) { e.Time = now.Add(2 * time.Minute) }, "event_time must not be in the future"},
		"no time":                 {func(e *ConversionEvent) { e.Time = time.Time{} }, "event_time must be"},
		"an unknown type":         {func(e *ConversionEvent) { e.TrackingType = "canary" }, "tracking_type must be one of PAGE_VISIT"},
		"a custom type, no name":  {func(e *ConversionEvent) { e.TrackingType = "CUSTOM" }, "custom_event_name is required for CUSTOM"},
		"a name, no custom type":  {func(e *ConversionEvent) { e.CustomName = "canary" }, "custom_event_name is required for CUSTOM and not"},
		"a blank name":            {func(e *ConversionEvent) { e.TrackingType, e.CustomName = "CUSTOM", " " }, "custom_event_name must be 1 to 64"},
		"a long name":             {func(e *ConversionEvent) { e.TrackingType, e.CustomName = "CUSTOM", strings.Repeat("n", 65) }, "custom_event_name must be 1 to 64"},
		"an email as the name":    {func(e *ConversionEvent) { e.TrackingType, e.CustomName = "CUSTOM", "canary@example.org" }, "custom_event_name must not contain an @"},
		"no id":                   {func(e *ConversionEvent) { e.ID = "" }, "event_id must be 1 to 200"},
		"an email as the id":      {func(e *ConversionEvent) { e.ID = "canary@example.org" }, "event_id must not contain an @"},
		"a control character":     {func(e *ConversionEvent) { e.ClientUserAgent = "a\nb" }, "client_user_agent must not contain control"},
		"a query":                 {func(e *ConversionEvent) { e.SourceURL += "?email=canary@example.org" }, "event_source_url must be"},
		"a plain email":           {func(e *ConversionEvent) { e.HashedEmail = "canary@example.org" }, "hashed_email must be a SHA-256 hash"},
		"a plain phone":           {func(e *ConversionEvent) { e.HashedPhone = "canary" }, "hashed_phone must be a SHA-256 hash"},
		"the hash of nothing":     {func(e *ConversionEvent) { e.HashedExternalID = conversiondata.EmptyHash }, "hashed_external_id is the hash of an empty text"},
		"a private address":       {func(e *ConversionEvent) { e.ClientIPAddress = "10.0.0.1" }, "client_ip_address must be the visitor's public"},
		"not a click":             {func(e *ConversionEvent) { e.ClickID = "canary/1" }, "click_id must be the rdt_cid"},
		"not a cookie":            {func(e *ConversionEvent) { e.UUID = "canary" }, "rdt_uuid must be the value of Reddit's"},
		"nothing to match":        {func(e *ConversionEvent) { e.ClickID, e.ClientUserAgent = "", "UA" }, "or Reddit cannot match the event"},
		"a place, no limited use": {func(e *ConversionEvent) { e.Country = "US" }, "need limited_data_use"},
		"a region alone":          {func(e *ConversionEvent) { e.LimitedDataUse, e.Region = true, "US-CA" }, "with data_use_country"},
		"another country":         {func(e *ConversionEvent) { e.LimitedDataUse, e.Country, e.Region = true, "CA", "US-CA" }, "data_use_region must be in data_use_country"},
		"a long country":          {func(e *ConversionEvent) { e.LimitedDataUse, e.Country = true, "USA" }, "data_use_country must be"},
		"value without currency":  {func(e *ConversionEvent) { e.Value = value(1) }, "value and currency must be given together"},
		"a negative value":        {func(e *ConversionEvent) { e.Value, e.Currency = value(-1), "USD" }, "value must be 0 or more"},
		"no number":               {func(e *ConversionEvent) { e.Value, e.Currency = value(math.NaN()), "USD" }, "value must be 0 or more"},
		"a small currency":        {func(e *ConversionEvent) { e.Value, e.Currency = value(1), "usd" }, "currency must be"},
		"a negative count":        {func(e *ConversionEvent) { e.ItemCount = count(-1) }, "item_count must be"},
	} {
		t.Run(name, func(t *testing.T) {
			ev := conversionEvent(now)
			tc.mut(&ev)
			_, err := NormalizeConversionEvents(ConversionEventsSpec{PixelID: "t2_5", Events: []ConversionEvent{ev}}, now)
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
	for name, tc := range map[string]struct {
		in   ConversionEventsSpec
		want string
	}{
		"the same id twice": {ConversionEventsSpec{PixelID: "t2_5", Events: []ConversionEvent{ev, ev}}, "events[1].event_id repeats"},
		"no events":         {ConversionEventsSpec{PixelID: "t2_5"}, "events must hold 1 to 200"},
		"too many":          {ConversionEventsSpec{PixelID: "t2_5", Events: make([]ConversionEvent, ConversionEventsMax+1)}, "events must hold 1 to 200"},
		"a pixel path":      {ConversionEventsSpec{PixelID: "a/b", Events: []ConversionEvent{ev}}, "pixel_id must be"},
		"a bad test id":     {ConversionEventsSpec{PixelID: "t2_5", TestID: "a b", Events: []ConversionEvent{ev}}, "test_id must be"},
	} {
		if _, err := NormalizeConversionEvents(tc.in, now); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

// conversionServer answers the pixel list with listStatus and pixels and the POST with status and reply, and records
// the POSTs.
func conversionServer(t *testing.T, listStatus int, pixels string, status int, reply string, opts ...Option) (*Client, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var posts []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v3/ad_accounts/t2_acct/pixels" {
			w.WriteHeader(listStatus)
			_, _ = io.WriteString(w, pixels)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		posts = append(posts, r.Method+" "+r.URL.RequestURI()+" "+string(raw))
		mu.Unlock()
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(api.Close)
	tok := httptest.NewServer(tokenHandlerReturning("tok"))
	t.Cleanup(tok.Close)
	return NewClient(testCreds, pixelAccount, append([]Option{WithBaseURL(api.URL + "/api/v3"), WithTokenURL(tok.URL), withRetryBaseDelay(tinyBackoff)}, opts...)...),
		func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), posts...) }
}

const (
	oneConversionPixel = `{"data":[{"id":"t2_5","name":"p"}],"pagination":{"next_url":null}}`
	oneProcessed       = `{"data":{"message":"Successfully processed 1 conversion events."}}`
)

// Every field goes to the member Reddit's document names for it, and an absent one is not sent.
func TestSendConversionEvents_Body(t *testing.T) {
	c, posts := conversionServer(t, 200, oneConversionPixel, 200, `{"data":{"message":"Successfully processed 2 conversion events."}}`)
	at := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	worth, items := 12.5, 2
	h := func(d string) string { return strings.Repeat(d, 64) }
	full := ConversionEvent{TrackingType: "CUSTOM", CustomName: "Cfp", ID: "o-1", Time: at, SourceURL: "https://example.org/t", HashedEmail: h("1"), HashedPhone: h("2"),
		HashedExternalID: h("3"), ClientIPAddress: "8.8.8.8", ClientUserAgent: "UA", ClickID: "31", UUID: "1.7c73f2ae-a433-4d7b-9838-f467da98f48e",
		Value: &worth, Currency: "EUR", ItemCount: &items, LimitedDataUse: true, Country: "US", Region: "US-CA"}
	bare := conversionEvent(at.Add(time.Hour))
	n, err := c.SendConversionEvents(context.Background(), ConversionEventsSpec{PixelID: "t2_5", TestID: "t2_test", Events: []ConversionEvent{full, bare}})
	if err != nil || n == nil || *n != 2 {
		t.Fatalf("processed %v, %v", n, err)
	}
	ms := at.UnixMilli()
	want := map[string]any{"data": map[string]any{"test_id": "t2_test", "events": []any{
		map[string]any{"event_at": ms, "action_source": "WEBSITE", "event_source_url": "https://example.org/t", "click_id": "31",
			"type":     map[string]any{"tracking_type": "CUSTOM", "custom_event_name": "Cfp"},
			"metadata": map[string]any{"conversion_id": "o-1", "value": 12.5, "currency": "EUR", "item_count": 2},
			"user": map[string]any{"email": h("1"), "phone_number": h("2"), "external_id": h("3"), "ip_address": "8.8.8.8", "user_agent": "UA",
				"uuid": "1.7c73f2ae-a433-4d7b-9838-f467da98f48e", "data_processing_options": map[string]any{"modes": []string{"LDU"}, "country": "US", "region": "US-CA"}}},
		map[string]any{"event_at": ms, "action_source": "WEBSITE", "event_source_url": "https://example.org/thanks", "click_id": "3184742045291813272",
			"type": map[string]any{"tracking_type": "LEAD"}, "metadata": map[string]any{"conversion_id": "r-1"}, "user": map[string]any{}},
	}}}
	got := posts()
	body, ok := strings.CutPrefix(strings.Join(got, "|"), "POST /api/v3/pixels/t2_5/conversion_events ")
	if len(got) != 1 || !ok {
		t.Fatalf("sent %v", got)
	}
	wantJSON, _ := json.Marshal(want)
	var a, b any
	if json.Unmarshal([]byte(body), &a) != nil || json.Unmarshal(wantJSON, &b) != nil || !reflect.DeepEqual(a, b) {
		t.Errorf("sent %s\nwant %s", body, wantJSON)
	}
}

// A pixel the ad account does not list, or a list that cannot be read, stops before any event is sent.
func TestSendConversionEvents_ChecksThePixel(t *testing.T) {
	for name, tc := range map[string]struct {
		status            int
		pixels            string
		refused, definite bool
	}{
		"another pixel": {200, `{"data":[{"id":"t2_6","name":"p"}],"pagination":{"next_url":null}}`, true, false},
		"no pixels":     {200, `{"data":[],"pagination":{"next_url":null}}`, true, false},
		"list refused":  {403, `{"error":{"message":"CANARY"}}`, false, true},
		"list failed":   {500, `{"error":{"message":"CANARY"}}`, false, false},
		"list limited":  {429, `{"error":{"message":"CANARY"}}`, false, false},
		"unusable list": {200, `{"data":[{"id":"CANARY/"}]}`, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			c, posts := conversionServer(t, tc.status, tc.pixels, 200, oneProcessed)
			_, err := c.SendConversionEvents(context.Background(), ConversionEventsSpec{PixelID: "t2_5", Events: []ConversionEvent{conversionEvent(time.Now())}})
			_, refused := domain.AsPreflightRefusal(err)
			var ns *ConversionEventsNotSentError
			if refused != tc.refused || errors.As(err, &ns) == tc.refused || ns != nil && ns.Definite != tc.definite || strings.Contains(err.Error(), "CANARY") {
				t.Errorf("err = %v", err)
			}
			if len(posts()) != 0 || IsOutcomeUnconfirmed(err) {
				t.Errorf("sent %v, err %v", posts(), err)
			}
		})
	}
}

// A refused token refresh is permanent, before the pixel check and between it and the send.
func TestSendConversionEvents_RefusedCredential(t *testing.T) {
	for name, tc := range map[string]struct {
		reply, want string
	}{
		"the credential": {`{"error":"invalid_grant"}`, "Reddit refused the connection's stored credential"},
		"the request":    {`{"error":"invalid_request"}`, "Reddit refused the token request this service made"},
	} {
		for _, lists := range []bool{false, true} {
			// The first token works only when lists is set, and it expires at once.
			var calls atomic.Int32
			tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if lists && calls.Add(1) == 1 {
					_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":1}`)
					return
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, tc.reply)
			}))
			t.Cleanup(tok.Close)
			c, posts := conversionServer(t, 200, oneConversionPixel, 200, oneProcessed, WithTokenURL(tok.URL))
			_, err := c.SendConversionEvents(context.Background(), ConversionEventsSpec{PixelID: "t2_5", Events: []ConversionEvent{conversionEvent(time.Now())}})
			var ns *ConversionEventsNotSentError
			if !errors.As(err, &ns) || !ns.Definite || !strings.Contains(err.Error(), tc.want) || len(posts()) != 0 {
				t.Errorf("%s, lists %v: err = %v, %d POSTs", name, lists, err, len(posts()))
			}
		}
	}
}

// The events are sent once whatever the answer, and Reddit's text is never in the error.
func TestSendConversionEvents_Outcomes(t *testing.T) {
	const unread = -1
	for name, tc := range map[string]struct {
		status      int
		reply       string
		processed   int
		ok          bool
		unconfirmed bool
	}{
		"processed":        {200, oneProcessed, 1, true, false},
		"one event":        {200, `{"data":{"message":"Successfully processed 1 conversion event."}}`, 1, true, false},
		"none":             {200, `{"data":{"message":"Successfully processed 0 conversion events."}}`, 0, true, false},
		"another sentence": {200, `{"data":{"message":"ok"}}`, unread, true, false},
		"too many":         {200, `{"data":{"message":"Successfully processed 9 conversion events."}}`, unread, true, false},
		"no message":       {200, `{"data":{}}`, 0, false, true},
		"no data":          {200, `{}`, 0, false, true},
		"a repeated key":   {200, `{"data":{"message":"a","message":"CANARY"}}`, 0, false, true},
		"not JSON":         {200, `CANARY`, 0, false, true},
		"limited":          {429, `{"error":{"message":"CANARY"}}`, 0, false, true},
		"failed":           {500, `{"error":{"message":"CANARY"}}`, 0, false, true},
		"refused":          {400, `{"error":{"code":400,"message":"CANARY x","fields":[{"field":"data.events[0].type","message":"CANARY x"}]}}`, 0, false, false},
		"no permission":    {403, `{"error":{"message":"CANARY"}}`, 0, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			c, posts := conversionServer(t, 200, oneConversionPixel, tc.status, tc.reply)
			n, err := c.SendConversionEvents(context.Background(), ConversionEventsSpec{PixelID: "t2_5", Events: []ConversionEvent{conversionEvent(time.Now())}})
			if len(posts()) != 1 {
				t.Errorf("%d POSTs, want 1", len(posts()))
			}
			if tc.ok {
				if err != nil || (n == nil) != (tc.processed == unread) || n != nil && *n != tc.processed {
					t.Errorf("processed %v, %v", n, err)
				}
				return
			}
			if err == nil || IsOutcomeUnconfirmed(err) != tc.unconfirmed || strings.Contains(err.Error(), "CANARY") {
				t.Errorf("err = %v, unconfirmed %v", err, IsOutcomeUnconfirmed(err))
			}
			if status, ok := domain.UpstreamStatus(err); !tc.unconfirmed && (!ok || status != tc.status) {
				t.Errorf("status %d, %v", status, ok)
			}
		})
	}
}
