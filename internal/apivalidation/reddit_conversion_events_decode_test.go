// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	connserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_connections/server"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/middleware"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	goahttp "goa.design/goa/v3/http"
)

// decodeRedditConversions runs a real request through the generated HTTP decoder (#1213).
func decodeRedditConversions(t *testing.T, raw string) error {
	t.Helper()
	mux := goahttp.NewMuxer()
	decode := connserver.DecodeSendRedditAdsConversionEventsRequest(mux, middleware.ConnectionRequestDecoder)
	var routed *http.Request
	connserver.MountSendRedditAdsConversionEventsHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = r }))
	req := httptest.NewRequest(http.MethodPost, "/projects/cncf/reddit-ads/conversion-events", strings.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(httptest.NewRecorder(), req)
	if routed == nil {
		t.Fatal("send-reddit-ads-conversion-events was not routed")
	}
	_, err := decode(routed)
	return err
}

// A plain personal detail is refused by the decoder, under any key, and every type the client takes is accepted.
func TestRedditConversionEventsDecoder(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	body := func(trackingType, event string) string {
		return `{"pixel_id":"t2_5","consent_confirmed":true,"events":[{"tracking_type":"` + trackingType + `","event_id":"1","event_time":"2026-12-29T10:15:00Z",` +
			`"event_source_url":"https://example.org/"` + event + `}]}`
	}
	for _, tt := range reddit.ConversionTrackingTypes() {
		if err := decodeRedditConversions(t, body(tt, "")); err != nil {
			t.Errorf("%s: refused: %v", tt, err)
		}
	}
	if err := decodeRedditConversions(t, body("PURCHASE", `,"hashed_email":"`+hash+`","value":0,"currency":"USD","item_count":0,"client_ip_address":"8.8.8.8",`+
		`"rdt_uuid":"1684189007728.7c73f2ae-a433-4d7b-9838-f467da98f48e","limited_data_use":true,"data_use_country":"US","data_use_region":"US-CA"`)); err != nil {
		t.Errorf("a full event: refused: %v", err)
	}
	for name, event := range map[string]string{
		"a plain email":     `,"hashed_email":"a@example.org"`,
		"a plain email key": `,"email":"a@example.org"`,
		"a blank hash":      `,"hashed_phone":""`,
		"a null":            `,"limited_data_use":null`,
		"a small currency":  `,"value":1,"currency":"usd"`,
		"a negative value":  `,"value":-1,"currency":"USD"`,
		"a negative count":  `,"item_count":-1`,
		"not an address":    `,"client_ip_address":"x"`,
		"not a cookie":      `,"rdt_uuid":"x"`,
		"a long name":       `,"custom_event_name":"` + strings.Repeat("n", 65) + `"`,
		"a long country":    `,"data_use_country":"USA"`,
	} {
		if err := decodeRedditConversions(t, body("LEAD", event)); err == nil {
			t.Errorf("%s: the decoder accepted it", name)
		}
	}
	for _, raw := range []string{body("Lead", ""), `{"pixel_id":"t2_5","consent_confirmed":true,"events":[]}`, strings.Replace(body("LEAD", ""), `"consent_confirmed":true,`, "", 1)} {
		if err := decodeRedditConversions(t, raw); err == nil {
			t.Errorf("%s: the decoder accepted it", raw)
		}
	}
}
