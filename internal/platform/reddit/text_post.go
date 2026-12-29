// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// Reddit TEXT posts (#1215), which Reddit calls free-form ads: a headline and a body, with no media.
//
// One is authored on the same legacy POST /profiles/{account}/posts endpoint as the other posts, with "type":"TEXT",
// the plain text as body ("the content for text posts", at most 40,000 characters), is_richtext false, and one content
// entry ("image, video, and text posts support only 1 item") carrying the button and the destination but no media_url.
//
// The shape is from Reddit's public v3 OpenAPI document (copy of 2026-12-29) and has NOT been sent to a live account;
// REDDIT_TEXT_ADS_ENABLED keeps it off until a paused create confirms it.

const (
	// FieldTextBody is the config field the refusals name.
	FieldTextBody = "textBody"
	// MaxTextBodyRunes is body's maxLength in components_schema_post_creation.
	MaxTextBodyRunes = 40000

	postTypeText = "TEXT"
)

// NormalizeTextBody checks a text post's body and returns it trimmed. Line breaks and tabs are kept. A refusal never
// repeats the text.
func NormalizeTextBody(body string) (string, error) {
	out := strings.TrimSpace(body)
	if out == "" {
		return "", domain.PreflightRefusalf("%s must not be blank", FieldTextBody)
	}
	if !utf8.ValidString(out) {
		return "", domain.PreflightRefusalf("%s must be valid UTF-8 text", FieldTextBody)
	}
	if n := utf8.RuneCountInString(out); n > MaxTextBodyRunes {
		return "", domain.PreflightRefusalf("%s is %d characters (max %d)", FieldTextBody, n, MaxTextBodyRunes)
	}
	if strings.IndexFunc(out, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' }) >= 0 {
		return "", domain.PreflightRefusalf("%s must not contain control characters other than line breaks and tabs", FieldTextBody)
	}
	return out, nil
}

// validateTextInput applies the text post rules before any request: the body, that it is the only creative, and that
// the campaign is not one that buys video views.
func validateTextInput(in CampaignInput) (string, error) {
	if strings.TrimSpace(in.PostURL) != "" || strings.TrimSpace(in.ImageURL) != "" || in.ImageURLSource != nil ||
		in.VideoURLSource != nil || in.ThumbnailURLSource != nil || len(in.CarouselCards) > 0 {
		return "", domain.PreflightRefusalf("a Reddit text post cannot be combined with a post URL, an image, a video or a carousel")
	}
	if in.Objective == "video_views" {
		return "", domain.PreflightRefusalf("%s cannot be used with objective video_views, which needs a video", FieldTextBody)
	}
	return NormalizeTextBody(in.TextBody)
}
