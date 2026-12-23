// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// previewSecret stands in for the access-bearing part of a preview address.
const previewSecret = "PREVIEWSECRET"

const previewURL = "https://www.facebook.com/ads/api/preview_iframe.php?d=" + previewSecret + "&t=AQ1"

// previewServer answers every request with status and body, and records each path+query.
func previewServer(t *testing.T, status int, body string) (*Client, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return audienceClient(srv.URL), func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(seen) }
}

func previewBody(t *testing.T, markup string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"data": []any{map[string]any{"body": markup}}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func iframe(src string) string {
	return `<iframe src="` + html.EscapeString(src) + `" width="274" height="213" scrolling="yes" style="border: none;"></iframe>`
}

func assertNoPreviewText(t *testing.T, err error) {
	t.Helper()
	if s := err.Error(); strings.Contains(s, previewSecret) || strings.Contains(s, "iframe.php") {
		t.Fatalf("the error carries the preview address: %v", err)
	}
}

func TestGetAdPreview_ReturnsTheUnescapedAddressForEveryFormat(t *testing.T) {
	want := map[string]string{
		"facebook_feed": "MOBILE_FEED_STANDARD", "facebook_feed_desktop": "DESKTOP_FEED_STANDARD",
		"facebook_stories": "FACEBOOK_STORY_MOBILE", "facebook_reels": "FACEBOOK_REELS_MOBILE",
		"instagram_feed": "INSTAGRAM_STANDARD", "instagram_stories": "INSTAGRAM_STORY", "instagram_reels": "INSTAGRAM_REELS",
	}
	formats := model.MetaAdPreviewFormats()
	if len(formats) != len(want) {
		t.Fatalf("formats = %v, want the %d of this table", formats, len(want))
	}
	for _, format := range formats {
		t.Run(format, func(t *testing.T) {
			c, seen := previewServer(t, 200, previewBody(t, iframe(previewURL)))
			got, err := c.GetAdPreview(context.Background(), "901", format)
			if err != nil {
				t.Fatalf("GetAdPreview: %v", err)
			}
			if got.URL != previewURL || got.Width == nil || *got.Width != 274 || got.Height == nil || *got.Height != 213 {
				t.Fatalf("preview = %+v", got)
			}
			if reqs := seen(); len(reqs) != 1 || reqs[0] != "GET /901/previews?ad_format="+want[format] {
				t.Fatalf("requests = %v", reqs)
			}
		})
	}
}

// A size that is not a plain pixel count is left out; the preview is still returned.
func TestGetAdPreview_UnusableSizeIsAbsent(t *testing.T) {
	for _, attrs := range []string{``, ` width="100%" height="auto"`, ` width="0" height="-5"`, ` width="10001" height="99999999999999999999"`} {
		c, _ := previewServer(t, 200, previewBody(t, `<iframe src="`+html.EscapeString(previewURL)+`"`+attrs+`></iframe>`))
		got, err := c.GetAdPreview(context.Background(), "901", "facebook_feed")
		if err != nil || got.URL != previewURL || got.Width != nil || got.Height != nil {
			t.Fatalf("attrs %q: got %+v, %v", attrs, got, err)
		}
	}
}

func TestGetAdPreview_RefusesAnythingButOneIframeAtTheAllowedAddress(t *testing.T) {
	const tail = "/ads/api/preview_iframe.php?d=" + previewSecret
	ok := iframe(previewURL)
	for name, markup := range map[string]string{
		"http":                   iframe("http://www.facebook.com" + tail),
		"other host":             iframe("https://evil.example" + tail),
		"lookalike host":         iframe("https://www.facebook.com.evil.example" + tail),
		"other facebook host":    iframe("https://l.facebook.com" + tail),
		"userinfo":               iframe("https://user@www.facebook.com" + tail),
		"host as userinfo":       iframe("https://www.facebook.com@evil.example" + tail),
		"backslash host":         iframe(`https://www.facebook.com\@evil.example` + tail),
		"backslash in the path":  iframe(`https://www.facebook.com/\evil.example` + tail),
		"port":                   iframe("https://www.facebook.com:443" + tail),
		"scheme relative":        iframe("//www.facebook.com" + tail),
		"no slashes":             iframe("https:www.facebook.com" + tail),
		"javascript":             iframe("javascript:alert('" + previewSecret + "')"),
		"escaped javascript":     `<iframe src="&#106;avascript:alert('` + previewSecret + `')"></iframe>`,
		"line break in the URL":  iframe("https://www.facebook.com\n" + tail),
		"too long":               iframe(previewURL + strings.Repeat("a", maxAdPreviewURLBytes)),
		"no src":                 `<iframe width="1"></iframe>`,
		"two src, bad one first": `<iframe src="https://evil.example" src="` + previewURL + `"></iframe>`,
		"two iframes":            ok + ok,
		"script after":           ok + `<script>` + previewSecret + `</script>`,
		"script before":          `<script>` + previewSecret + `</script>` + ok,
		"text after":             ok + previewSecret,
		"wrapped":                `<div>` + ok + `</div>`,
		"content in the iframe":  strings.Replace(ok, `></iframe>`, `>`+previewSecret+`</iframe>`, 1),
		"no end tag":             strings.TrimSuffix(ok, `</iframe>`),
		"no iframe":              `<a href="` + previewURL + `">x</a>`,
		"only text":              previewSecret,
		"empty":                  "",
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := previewServer(t, 200, previewBody(t, markup))
			got, err := c.GetAdPreview(context.Background(), "901", "facebook_feed")
			if got != nil || !errors.Is(err, ErrAdPreviewUnusable) {
				t.Fatalf("got %+v, %v; want ErrAdPreviewUnusable", got, err)
			}
			assertNoPreviewText(t, err)
		})
	}
}

func TestGetAdPreview_RefusesAnUntrustworthyAnswer(t *testing.T) {
	row := `{"body":` + string(mustJSON(iframe(previewURL))) + `}`
	for name, tc := range map[string]struct{ body, want string }{
		"malformed JSON": {`{"data":[` + row, "decode response"},
		"no data":        {`{"body":"` + previewSecret + `"}`, "no data field"},
		"no rows":        {`{"data":[]}`, "got 0 row(s)"},
		"two rows":       {`{"data":[` + row + `,` + row + `]}`, "got 2 row(s)"},
		"a next page":    {`{"data":[` + row + `],"paging":{"next":"https://x/` + previewSecret + `"}}`, "more pages: true"},
		"no body":        {`{"data":[{"id":"1"}]}`, "no body text"},
		"body no string": {`{"data":[{"body":["` + previewSecret + `"]}]}`, "no body text"},
		"repeated key":   {`{"data":[{"body":"x",` + row[1:] + `]}`, "declares the same key twice"},
		"oversized":      {`{"data":[{"body":"` + strings.Repeat("a", maxResponseBody) + `"}]}`, "response exceeds"},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := previewServer(t, 200, tc.body)
			got, err := c.GetAdPreview(context.Background(), "901", "facebook_feed")
			if got != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %+v, %v; want an error saying %q", got, err, tc.want)
			}
			assertNoPreviewText(t, err)
		})
	}
}

// A refusal keeps its status and Graph code; its message is dropped when it could repeat a preview.
func TestGetAdPreview_UpstreamRefusal(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"graph message":       {`{"error":{"message":"Unsupported ad format","type":"OAuthException","code":100}}`, "Unsupported ad format"},
		"graph message, URL":  {`{"error":{"message":"bad ` + previewURL + `","type":"OAuthException","code":100}}`, "code: 100"},
		"graph type, URL":     {`{"error":{"message":"Unsupported ad format","type":"` + previewURL + `","code":100}}`, "Unsupported ad format"},
		"graph trace id, URL": {`{"error":{"message":"Unsupported ad format","type":"OAuthException","code":100,"fbtrace_id":"` + previewURL + `"}}`, "type: OAuthException"},
		"body is not a Graph": {iframe(previewURL), "failed (400)"},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := previewServer(t, 400, tc.body)
			got, err := c.GetAdPreview(context.Background(), "901", "facebook_feed")
			var ae *APIError
			if got != nil || !errors.As(err, &ae) || ae.StatusCode != 400 || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %+v, %v; want a 400 APIError saying %q", got, err, tc.want)
			}
			assertNoPreviewText(t, err)
		})
	}
}

func TestGetAdPreview_RefusesBadInputBeforeAnyRequest(t *testing.T) {
	c, seen := previewServer(t, 200, previewBody(t, iframe(previewURL)))
	for _, tc := range []struct {
		ad, format string
		want       error
	}{
		{"0901", "facebook_feed", ErrInvalidAdID},
		{"901/x", "facebook_feed", ErrInvalidAdID},
		{"901", "", ErrInvalidAdPreviewFormat},
		{"901", "INSTAGRAM_STORY", ErrInvalidAdPreviewFormat},
	} {
		if got, err := c.GetAdPreview(context.Background(), tc.ad, tc.format); got != nil || !errors.Is(err, tc.want) {
			t.Errorf("ad %q format %q: got %+v, %v; want %v", tc.ad, tc.format, got, err, tc.want)
		}
	}
	if reqs := seen(); len(reqs) != 0 {
		t.Fatalf("requests = %v, want none", reqs)
	}
}
