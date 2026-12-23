// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package middleware

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// TestDuplicateKeyReport_NamesPrincipalAfterHandler: the warning is written once, after the
// handler, with the principal's kind JWTAuth noted after the decode and the bounded User-Agent,
// and never the principal itself.
func TestDuplicateKeyReport_NamesPrincipalAfterHandler(t *testing.T) {
	t.Setenv(constants.EnvStrictJSONDuplicateKeysEnabled, "")
	buf := captureLog(t)
	h := DuplicateKeyReport(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var v map[string]any
		if err := DuplicateKeyRequestDecoder(r).Decode(&v); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if v["a"] != "2" {
			t.Errorf("a = %v, want the last value", v["a"])
		}
		NotePrincipalKind(r.Context(), "jdoe")
	}))
	req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"a":"1","a":"2"}`))
	req.Header.Set("User-Agent", "lfx-self-serve/1.0 "+strings.Repeat("x", 500))
	h.ServeHTTP(httptest.NewRecorder(), req)

	lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
	if len(lines) != 1 {
		t.Fatalf("want one warning, got %q", buf.String())
	}
	var rec map[string]any
	if err := json.Unmarshal(lines[0], &rec); err != nil {
		t.Fatal(err)
	}
	if rec["principal_kind"] != "user" || rec["route"] != "POST /x" || rec["refused"] != false {
		t.Errorf("warning = %v", rec)
	}
	if ua, _ := rec["user_agent"].(string); !strings.HasPrefix(ua, "lfx-self-serve/1.0 ") || len(ua) != maxLoggedUserAgentBytes {
		t.Errorf("user_agent = %q, want the client's, cut at %d bytes", ua, maxLoggedUserAgentBytes)
	}
	if _, ok := rec["principal"]; ok || bytes.Contains(lines[0], []byte("jdoe")) {
		t.Errorf("the warning carries the principal: %s", lines[0])
	}
}

// TestDuplicateKeyRequestDecoder_LogsWithoutReport: used without DuplicateKeyReport, the decoder
// logs at once rather than dropping the repeat.
func TestDuplicateKeyRequestDecoder_LogsWithoutReport(t *testing.T) {
	t.Setenv(constants.EnvStrictJSONDuplicateKeysEnabled, "")
	buf := captureLog(t)
	var v any
	r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"a":1,"a":2}`))
	if err := DuplicateKeyRequestDecoder(r).Decode(&v); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `"duplicate_key_paths":["a"]`) {
		t.Errorf("no warning: %q", buf.String())
	}
}

// TestDuplicateKeyRequestDecoder_SkipsNonJSON: only a body Goa decodes as JSON is walked.
func TestDuplicateKeyRequestDecoder_SkipsNonJSON(t *testing.T) {
	t.Setenv(constants.EnvStrictJSONDuplicateKeysEnabled, "true")
	buf := captureLog(t)
	r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"a":1,"a":2}`))
	r.Header.Set("Content-Type", "text/plain")
	if _, ok := DuplicateKeyRequestDecoder(r).(duplicateKeyDecoder); ok {
		t.Fatal("a text/plain body was given the JSON walk")
	}
	r.Header.Set("Content-Type", "application/json; charset=utf-8")
	if _, ok := DuplicateKeyRequestDecoder(r).(duplicateKeyDecoder); !ok {
		t.Fatal("an application/json body with parameters skipped the walk")
	}
	up := httptest.NewRequest(http.MethodPost, "/projects/p/briefs/b/creative-assets", strings.NewReader(`{"a":1,"a":2}`))
	if _, ok := DuplicateKeyRequestDecoder(up).(duplicateKeyDecoder); ok {
		t.Fatal("the creative-asset upload was given the JSON walk; its peak is priced without it")
	}
	if buf.Len() != 0 {
		t.Errorf("logged %q", buf.String())
	}
}

// TestDuplicateKeyRequestDecoder_StrictOnlyOnExactTrue: any value but "true" only logs.
func TestDuplicateKeyRequestDecoder_StrictOnlyOnExactTrue(t *testing.T) {
	captureLog(t)
	for val, refuse := range map[string]bool{"true": true, "TRUE": false, "1": false, "false": false} {
		t.Setenv(constants.EnvStrictJSONDuplicateKeysEnabled, val)
		var v any
		err := DuplicateKeyRequestDecoder(httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"b":{"c":1,"c":2}}`))).Decode(&v)
		if refuse != (err != nil) {
			t.Errorf("%s=%q: err = %v, want refused=%v", constants.EnvStrictJSONDuplicateKeysEnabled, val, err, refuse)
		}
		if err != nil && err.Error() != `request body declares the key "b.c" more than once; send each key once` {
			t.Errorf("message = %q", err)
		}
	}
}

// TestDuplicateKeyRequestDecoder_FirstValueOnly: the walk covers the value Goa decodes, so trailing
// bytes that the decode ignores neither hide a repeat in it nor are read past it.
func TestDuplicateKeyRequestDecoder_FirstValueOnly(t *testing.T) {
	t.Setenv(constants.EnvStrictJSONDuplicateKeysEnabled, "true")
	captureLog(t)
	var v any
	err := DuplicateKeyRequestDecoder(httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"a":1,"a":2} x`))).Decode(&v)
	if err == nil || !strings.Contains(err.Error(), `"a"`) {
		t.Errorf("a trailing byte hid the repeat: err = %v", err)
	}
	if err := DuplicateKeyRequestDecoder(httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"a":1} {"b":1,"b":2}`))).Decode(&v); err != nil {
		t.Errorf("a repeat after the decoded value was refused: %v", err)
	}
}

// TestDuplicateKeyRequestDecoder_DoesNotReadPastTheValue: a tail beyond the body cap that Goa's
// decoder never reads is not read here either, so it is not newly a 413.
func TestDuplicateKeyRequestDecoder_DoesNotReadPastTheValue(t *testing.T) {
	t.Setenv(constants.EnvStrictJSONDuplicateKeysEnabled, "")
	captureLog(t)
	body := `{"a":1}` + strings.Repeat(" ", 64<<10)
	r := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(body))
	r.Body = http.MaxBytesReader(httptest.NewRecorder(), r.Body, 1024)
	var v any
	if err := DuplicateKeyRequestDecoder(r).Decode(&v); err != nil {
		t.Errorf("decode read past the value into the cap: %v", err)
	}
}

// TestDuplicateKeyRequestDecoder_TypeErrorStillLogsTheRepeat: a value of the wrong type keeps its
// type error, and its repeat is still logged.
func TestDuplicateKeyRequestDecoder_TypeErrorStillLogsTheRepeat(t *testing.T) {
	t.Setenv(constants.EnvStrictJSONDuplicateKeysEnabled, "")
	buf := captureLog(t)
	var v struct {
		Platforms []string `json:"platforms"`
	}
	err := DuplicateKeyRequestDecoder(httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"platforms":42,"platforms":["linkedin-ads"]}`))).Decode(&v)
	var typeErr *json.UnmarshalTypeError
	if !errors.As(err, &typeErr) {
		t.Fatalf("err = %v, want the type error as before", err)
	}
	if !strings.Contains(buf.String(), `"duplicate_key_paths":["platforms"]`) {
		t.Errorf("no warning for the repeat: %q", buf.String())
	}
}

func TestPrincipalKind(t *testing.T) {
	for in, want := range map[string]string{"jdoe": "user", "abc123@clients": "system", "a@clients.example": "user"} {
		if got := principalKind(in); got != want {
			t.Errorf("principalKind(%q) = %q, want %q", in, got, want)
		}
	}
}
