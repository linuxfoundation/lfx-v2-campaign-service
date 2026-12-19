// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// TestAPIError_UpstreamReason (#886): the reason carries LinkedIn's codes and field paths only, and
// nothing from a body it cannot trust.
func TestAPIError_UpstreamReason(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"code, service code and input errors", 400,
			`{"status":400,"code":"INVALID_LEADGEN_CTA","serviceErrorCode":100,"message":"echo https://x.org/?q=secret","errorDetails":{"inputErrors":[{"code":"INVALID_VALUE_FOR_FIELD","input":{"inputPath":{"fieldPath":"/leadgenCallToAction/label"}}}],"conditionalInputErrors":[{"code":"FIELD_REQUIRED","input":{"inputPath":{"fieldPath":"/content/documentAd/gatedLeadgenPreviewPageCount"}}}]}}`,
			"linkedin error code INVALID_LEADGEN_CTA; serviceErrorCode 100; refused fields: leadgenCallToAction.label INVALID_VALUE_FOR_FIELD, content.documentAd.gatedLeadgenPreviewPageCount FIELD_REQUIRED"},
		{"message only", 400, `{"status":400,"message":"Field Value validation failed: /content/media/id"}`, ""},
		{"status disagrees", 400, `{"status":500,"code":"INVALID_LEADGEN_CTA"}`, ""},
		{"status missing", 400, `{"code":"INVALID_LEADGEN_CTA"}`, ""},
		{"status null", 400, `{"status":null,"code":"INVALID_LEADGEN_CTA"}`, ""},
		{"duplicate key", 400, `{"status":400,"code":"A_CODE","code":"B_CODE"}`, ""},
		{"not json", 400, `<html>bad gateway</html>`, ""},
		{"a field path with a URL is dropped", 400,
			`{"status":400,"errorDetails":{"inputErrors":[{"code":"BAD","input":{"inputPath":{"fieldPath":"https://x.org/a?b=c"}}}]}}`,
			"refused fields: BAD"},
		{"a lower-case code is dropped", 400, `{"status":400,"code":"not a code"}`, ""},
		{"2xx carries none", 201, `{"status":201,"code":"CREATED"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ae := &apiError{StatusCode: tc.status, Method: "POST", Path: "posts", raw: []byte(tc.body)}
			if got := ae.UpstreamReason(); got != tc.want {
				t.Fatalf("UpstreamReason() = %q, want %q", got, tc.want)
			}
			if tc.want == "" {
				return
			}
			if got, ok := domain.UpstreamReason(ae); !ok || got != tc.want {
				t.Errorf("domain.UpstreamReason = %q, %v; want the reason through its shape check", got, ok)
			}
		})
	}
}

// TestAPIError_UpstreamReasonStaysWithinTheCap: many long input errors are trimmed so the reason
// keeps its code and stays within what domain.UpstreamReason admits.
func TestAPIError_UpstreamReasonStaysWithinTheCap(t *testing.T) {
	var errs []string
	for i := 0; i < 12; i++ {
		errs = append(errs, `{"code":"FIELD_VALUE_TOO_LONG_`+strings.Repeat("X", 40)+`","input":{"inputPath":{"fieldPath":"/a`+strings.Repeat("b", 60)+string(rune('a'+i))+`"}}}`)
	}
	ae := &apiError{StatusCode: 400, raw: []byte(`{"status":400,"code":"TOP_CODE","errorDetails":{"inputErrors":[` + strings.Join(errs, ",") + `]}}`)}
	got := ae.UpstreamReason()
	if !strings.HasPrefix(got, "linkedin error code TOP_CODE; refused fields: ") || len(got) > upstreamReasonMaxLen {
		t.Fatalf("reason = %q (%d chars)", got, len(got))
	}
	if _, ok := domain.UpstreamReason(ae); !ok {
		t.Error("domain.UpstreamReason dropped the trimmed reason")
	}
}
