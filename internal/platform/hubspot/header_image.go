// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package hubspot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// HeaderImage is the image a drag-and-drop email opens with: its source, alt text and link.
type HeaderImage struct {
	Src  string
	Alt  string
	Link string
}

// LeadingHeaderImage returns the image module that sits ABOVE an email draft's first rich-text
// block, in the layout's reading order, and whether there is one. Read-only.
//
// It exists for the newsletter surface. RebuildEmailContent replaces the whole widget tree, so a
// clone keeps a header only when the caller supplies a hero image; a newsletter brief has none,
// and the brand's logo header -- the one part of the previous issue that is not stale -- was
// dropped. The caller re-uses this image as the hero. Only an image BEFORE the first text block
// counts: an image further down is part of last issue's content, not the brand's header.
func (c *Client) LeadingHeaderImage(ctx context.Context, id string) (HeaderImage, bool, error) {
	if id = strings.TrimSpace(id); id == "" {
		return HeaderImage{}, false, fmt.Errorf("hubspot: LeadingHeaderImage requires a non-empty id")
	}
	raw, err := c.doRequest(ctx, http.MethodGet, emailsPath+"/"+url.PathEscape(id)+"/draft", nil, true)
	if err != nil {
		return HeaderImage{}, false, err
	}
	var doc rawEmailContent
	if uerr := json.Unmarshal(raw, &doc); uerr != nil {
		return HeaderImage{}, false, fmt.Errorf("hubspot: decode email %s draft content: %w", id, uerr)
	}
	img, ok := draftHeaderImage(doc.Content)
	return img, ok, nil
}

// draftHeaderImage is the header image a draft opens with, by the WRITER's boundary: the
// image headerEndIndex reports for the sections above the footer run (all of them when there is
// none). One rule for both sides, so what the picker offers as "last issue's header" is exactly
// what ReplaceEmailBodyKeepingChrome keeps as the header: a slot image, an image sharing its
// section with text, a two-column row and a second image are content, never header.
func draftHeaderImage(content map[string]json.RawMessage) (HeaderImage, bool) {
	layout, err := decodeChromeLayout(content)
	if err != nil {
		return HeaderImage{}, false
	}
	end := footerStartIndex(layout.sections, layout.widgets)
	if end < 0 {
		end = len(layout.sections)
	}
	_, img := headerEndIndex(layout.sections[:end], layout.widgets)
	if img == nil || img.Src == "" {
		return HeaderImage{}, false
	}
	return *img, true
}

// NewsletterIssue is what one read of a brand's sent issue tells the newsletter surface.
type NewsletterIssue struct {
	// Blocks are the draft's rich-text blocks, for the source site their links name.
	Blocks []EmailHTMLBlock
	// Header is the leading header image, for the "keep last issue's header" default; HasHeader
	// is false when the issue opens with text.
	Header    HeaderImage
	HasHeader bool
	// BodyImages are the image modules between the header and footer, in reading order: the
	// next issue's image slots (content_images.go). nil when the draft has no footer this
	// client recognises, since a slot then has no place to be kept.
	BodyImages []ContentImage
}

// NewsletterIssueHints reads an email draft ONCE and returns what the newsletter surface wants from
// an issue the next one may be cloned from: its rich-text blocks, its leading header image and its body images.
// Read-only.
//
// One GET instead of GetEmailHTMLWidgets plus LeadingHeaderImage: both decode the same draft,
// and brand-newsletters sits on the user's critical path.
func (c *Client) NewsletterIssueHints(ctx context.Context, id string) (NewsletterIssue, error) {
	if id = strings.TrimSpace(id); id == "" {
		return NewsletterIssue{}, fmt.Errorf("hubspot: NewsletterIssueHints requires a non-empty id")
	}
	raw, err := c.doRequest(ctx, http.MethodGet, emailsPath+"/"+url.PathEscape(id)+"/draft", nil, true)
	if err != nil {
		return NewsletterIssue{}, err
	}
	var ec emailContent
	if uerr := json.Unmarshal(raw, &ec); uerr != nil {
		return NewsletterIssue{}, fmt.Errorf("hubspot: decode email %s draft content: %w", id, uerr)
	}
	var doc rawEmailContent
	_ = json.Unmarshal(raw, &doc)
	out := NewsletterIssue{Blocks: ec.htmlBlocks(), BodyImages: contentImageHints(doc.Content)}
	out.Header, out.HasHeader = draftHeaderImage(doc.Content)
	return out, nil
}
