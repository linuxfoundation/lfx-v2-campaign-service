// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/net/html"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// adPreviewFormats maps this service's preview formats to Meta's ad_format values, from
// https://developers.facebook.com/docs/marketing-api/reference/adgroup/previews/.
var adPreviewFormats = map[string]string{
	model.MetaAdPreviewFacebookFeed:        "MOBILE_FEED_STANDARD",
	model.MetaAdPreviewFacebookFeedDesktop: "DESKTOP_FEED_STANDARD",
	model.MetaAdPreviewFacebookStories:     "FACEBOOK_STORY_MOBILE",
	model.MetaAdPreviewFacebookReels:       "FACEBOOK_REELS_MOBILE",
	model.MetaAdPreviewInstagramFeed:       "INSTAGRAM_STANDARD",
	model.MetaAdPreviewInstagramStories:    "INSTAGRAM_STORY",
	model.MetaAdPreviewInstagramReels:      "INSTAGRAM_REELS",
}

const (
	// adPreviewHost is the only host Meta's documented preview examples use, for Facebook and
	// Instagram formats alike.
	adPreviewHost        = "www.facebook.com"
	maxAdPreviewURLBytes = 16 << 10
	maxAdPreviewPixels   = 10000
)

var (
	// ErrInvalidAdPreviewFormat marks a format outside the allow-list. Refused before any request.
	ErrInvalidAdPreviewFormat = errors.New("meta: unknown ad preview format")

	// ErrAdPreviewUnusable marks a preview answer that is not one iframe at an allowed address. Its
	// text never carries any of the answer.
	ErrAdPreviewUnusable = errors.New("the preview is not a single iframe at an allowed Meta address")
)

// AdPreview is the iframe of one ad preview.
type AdPreview struct {
	// URL may grant access to the preview: never log it, put it in an error or persist it.
	URL string
	// Width and Height are nil unless Meta gave a plain pixel count from 1 to maxAdPreviewPixels.
	Width  *int
	Height *int
}

// GetAdPreview reads Meta's preview of adID in format (a model.MetaAdPreview* name): GET
// /{adID}/previews?ad_format=…, a pure read. The answer must hold exactly one row, whose body is
// exactly one iframe (parseAdPreview). The caller must already have proven whose ad it is.
//
// No error carries the preview's markup or address.
func (c *Client) GetAdPreview(ctx context.Context, adID, format string) (*AdPreview, error) {
	if err := ValidateAdID(adID); err != nil {
		return nil, err
	}
	adFormat, ok := adPreviewFormats[format]
	if !ok {
		return nil, ErrInvalidAdPreviewFormat
	}
	path := "/" + adID + "/previews?ad_format=" + adFormat
	fail := func(err error) (*AdPreview, error) {
		return nil, fmt.Errorf("read meta ad %s preview: %w", adID, err)
	}
	raw, err := c.getChecked(ctx, path)
	if err != nil {
		return fail(withoutPreviewText(err))
	}
	preview, err := adPreviewOf(raw, path)
	if err != nil {
		return fail(err)
	}
	return preview, nil
}

// adPreviewOf takes the one preview from a previews or generatepreviews answer. path is only named in
// errors.
func adPreviewOf(raw json.RawMessage, path string) (*AdPreview, error) {
	page, err := decodePage(raw, path)
	if err != nil {
		return nil, err
	}
	if n := len(*page.Data); n != 1 || page.Paging.Next != "" {
		return nil, &transportError{Method: http.MethodGet, Path: path, Err: fmt.Errorf("want exactly one preview, got %d row(s), more pages: %t", n, page.Paging.Next != "")}
	}
	var row struct {
		Body *string `json:"body"`
	}
	if json.Unmarshal((*page.Data)[0], &row) != nil || row.Body == nil {
		return nil, &transportError{Method: http.MethodGet, Path: path, Err: errors.New("the preview row has no body text")}
	}
	return parseAdPreview(*row.Body)
}

// withoutPreviewText drops each text of a refusal that APIError.Error prints (message, type, trace id)
// when it is not from a Graph error, or holds markup or an address: it could repeat a preview. The
// status and the Graph codes stay.
func withoutPreviewText(err error) error {
	var ae *APIError
	if !errors.As(err, &ae) {
		return err
	}
	clean := *ae
	for _, text := range []*string{&clean.Message, &clean.Type, &clean.FBTraceID} {
		if !ae.EnvelopeParsed || strings.Contains(*text, "<") || strings.Contains(*text, "//") {
			*text = ""
		}
	}
	return &clean
}

// parseAdPreview takes the address and size from a preview body. The body must be one iframe element
// with nothing in or around it but white space, and a src that adPreviewURLOK accepts. The tokenizer
// unescapes attribute values. Of a repeated attribute the first counts, as in a browser.
func parseAdPreview(body string) (*AdPreview, error) {
	z := html.NewTokenizer(strings.NewReader(strings.TrimSpace(body)))
	if z.Next() != html.StartTagToken {
		return nil, ErrAdPreviewUnusable
	}
	tag := z.Token()
	if tag.Data != "iframe" {
		return nil, ErrAdPreviewUnusable
	}
	next := z.Next()
	if next == html.TextToken && strings.TrimSpace(string(z.Text())) == "" {
		next = z.Next()
	}
	if next != html.EndTagToken || z.Token().Data != "iframe" {
		return nil, ErrAdPreviewUnusable
	}
	if z.Next() != html.ErrorToken || !errors.Is(z.Err(), io.EOF) {
		return nil, ErrAdPreviewUnusable
	}
	attrs := make(map[string]string, len(tag.Attr))
	for _, a := range tag.Attr {
		if _, repeated := attrs[a.Key]; !repeated {
			attrs[a.Key] = a.Val
		}
	}
	if !adPreviewURLOK(attrs["src"]) {
		return nil, ErrAdPreviewUnusable
	}
	return &AdPreview{URL: attrs["src"], Width: adPreviewPixels(attrs["width"]), Height: adPreviewPixels(attrs["height"])}, nil
}

// adPreviewURLOK reports whether raw is an https URL on adPreviewHost with no userinfo or port. A
// backslash or a byte outside printable ASCII is refused, since a browser may read it differently.
func adPreviewURLOK(raw string) bool {
	if raw == "" || len(raw) > maxAdPreviewURLBytes {
		return false
	}
	for i := range len(raw) {
		if raw[i] <= ' ' || raw[i] >= 0x7f || raw[i] == '\\' {
			return false
		}
	}
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.User == nil && u.Host == adPreviewHost
}

// adPreviewPixels reads a width or height attribute, nil unless it is a usable pixel count.
func adPreviewPixels(v string) *int {
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > maxAdPreviewPixels {
		return nil
	}
	return &n
}
