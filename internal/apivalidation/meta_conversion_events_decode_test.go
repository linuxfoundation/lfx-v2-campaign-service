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
	goahttp "goa.design/goa/v3/http"
)

// decodeMetaConversions runs a real request through the generated HTTP decoder (#1211).
func decodeMetaConversions(t *testing.T, raw string) error {
	t.Helper()
	mux := goahttp.NewMuxer()
	decode := connserver.DecodeSendMetaAdsConversionEventsRequest(mux, middleware.ConnectionRequestDecoder)
	var routed *http.Request
	connserver.MountSendMetaAdsConversionEventsHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = r }))
	req := httptest.NewRequest(http.MethodPost, "/projects/cncf/meta-ads/conversion-events", strings.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(httptest.NewRecorder(), req)
	if routed == nil {
		t.Fatal("send-meta-ads-conversion-events was not routed")
	}
	_, err := decode(routed)
	return err
}

// A plain personal detail is refused by the decoder, under any key.
func TestMetaConversionEventsDecoder(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	body := func(event string) string {
		return `{"pixel_id":"55","consent_confirmed":true,"events":[{"event_name":"Lead","event_id":"1","event_time":"2026-12-29T10:15:00Z",` +
			`"event_source_url":"https://example.org/","client_user_agent":"UA"` + event + `}]}`
	}
	for _, ok := range []string{"", `,"hashed_emails":["` + hash + `"],"hashed_zip":"` + hash + `","value":0,"currency":"USD","client_ip_address":"8.8.8.8"`} {
		if err := decodeMetaConversions(t, body(ok)); err != nil {
			t.Errorf("%s: refused: %v", ok, err)
		}
	}
	for name, event := range map[string]string{
		"a plain email in the list": `,"hashed_emails":["a@example.org"]`,
		"a plain email key":         `,"email":"a@example.org"`,
		"Meta's own key":            `,"em":"` + hash + `"`,
		"a plain name":              `,"hashed_first_name":"ann"`,
		"a blank hash":              `,"hashed_city":""`,
		"a null":                    `,"limited_data_use":null`,
		"a small currency":          `,"value":1,"currency":"usd"`,
		"a negative value":          `,"value":-1,"currency":"USD"`,
		"not an address":            `,"client_ip_address":"x"`,
		"six hashes":                `,"hashed_phones":["` + strings.Repeat(hash+`","`, 5) + hash + `"]`,
	} {
		if err := decodeMetaConversions(t, body(event)); err == nil {
			t.Errorf("%s: the decoder accepted it", name)
		}
	}
	for _, raw := range []string{`{"pixel_id":"55","consent_confirmed":true,"events":[]}`, strings.Replace(body(""), `"consent_confirmed":true,`, "", 1)} {
		if err := decodeMetaConversions(t, raw); err == nil {
			t.Errorf("%s: the decoder accepted it", raw)
		}
	}
}
