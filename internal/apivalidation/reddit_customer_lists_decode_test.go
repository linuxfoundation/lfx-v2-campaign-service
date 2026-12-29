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

// decodeRedditCustomerList runs a real request through the generated HTTP decoders (#1214).
func decodeRedditCustomerList(t *testing.T, path, raw string) error {
	t.Helper()
	mux := goahttp.NewMuxer()
	create := connserver.DecodeCreateRedditAdsCustomerListRequest(mux, middleware.ConnectionRequestDecoder)
	change := connserver.DecodeChangeRedditAdsCustomerListRequest(mux, middleware.ConnectionRequestDecoder)
	var err error
	routed := false
	connserver.MountCreateRedditAdsCustomerListHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = true; _, err = create(r) }))
	connserver.MountChangeRedditAdsCustomerListHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = true; _, err = change(r) }))
	req := httptest.NewRequest(http.MethodPost, "/projects/cncf/reddit-ads/"+path, strings.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	mux.ServeHTTP(httptest.NewRecorder(), req)
	if !routed {
		t.Fatalf("%s was not routed", path)
	}
	return err
}

func TestRedditCustomerListDecoders(t *testing.T) {
	hash := `"` + strings.Repeat("ab", 32) + `"`
	const create, change = "customer-lists", "customer-list-changes"
	for name, tc := range map[string]struct {
		path, body string
		ok         bool
	}{
		"a name":               {create, `{"name":"KubeCon"}`, true},
		"no name":              {create, `{}`, false},
		"a short name":         {create, `{"name":"ab"}`, false},
		"people with a create": {create, `{"name":"KubeCon","hashed_emails":[` + hash + `]}`, false},
		"add":                  {change, `{"audience_id":"ca.5","action":"ADD","consent_confirmed":true,"hashed_emails":[` + hash + `]}`, true},
		"remove":               {change, `{"audience_id":"5","action":"REMOVE","hashed_emails":[` + hash + `]}`, true},
		"the most":             {change, `{"audience_id":"5","action":"REMOVE","hashed_emails":[` + strings.Repeat(hash+",", 2499) + hash + `]}`, true},
		"too many":             {change, `{"audience_id":"5","action":"REMOVE","hashed_emails":[` + strings.Repeat(hash+",", 2500) + hash + `]}`, false},
		"nobody":               {change, `{"audience_id":"5","action":"REMOVE","hashed_emails":[]}`, false},
		"no action":            {change, `{"audience_id":"5","hashed_emails":[` + hash + `]}`, false},
		"another action":       {change, `{"audience_id":"5","action":"remove","hashed_emails":[` + hash + `]}`, false},
		"a path":               {change, `{"audience_id":"a/b","action":"REMOVE","hashed_emails":[` + hash + `]}`, false},
		"a plain email":        {change, `{"audience_id":"5","action":"REMOVE","hashed_emails":["a@example.org"]}`, false},
		"a plain email key":    {change, `{"audience_id":"5","action":"REMOVE","hashed_emails":[` + hash + `],"emails":["a@example.org"]}`, false},
		"a null":               {change, `{"audience_id":"5","action":"REMOVE","consent_confirmed":null,"hashed_emails":[` + hash + `]}`, false},
	} {
		if err := decodeRedditCustomerList(t, tc.path, tc.body); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want accepted %v", name, err, tc.ok)
		}
	}
}
