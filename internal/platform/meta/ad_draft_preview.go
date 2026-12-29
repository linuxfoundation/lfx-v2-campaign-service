// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// PreviewDraftAd reads Meta's preview, in format (a model.MetaAdPreview* name), of an ad that does not
// exist (#1185). The creative is what the create would send for v as its first variant. Everything is
// checked before the first request; a refusal is a domain.PreflightRefusal.
//
// No campaign, creative or ad is created. A stored image (v.ImageBytes) is uploaded to the ad account's
// image library first, because a creative can only name an image by its hash; the same bytes always get
// the same hash. Then GET /act_<id>/generatepreviews, whose answer is read as GetAdPreview's.
//
// The creative travels in the request's address, so no error carries that address, nor the ad's text
// or landing page (withoutDraft).
func (c *Client) PreviewDraftAd(ctx context.Context, in CampaignInput, v AdVariant, format string) (*AdPreview, error) {
	adFormat, ok := adPreviewFormats[format]
	if !ok {
		return nil, ErrInvalidAdPreviewFormat
	}
	in, err := NormalizeAdAddCampaign(in)
	if err != nil {
		return nil, err
	}
	if err := ValidateAdAddVariant(v, 1, in.EventName); err != nil {
		return nil, err
	}
	for _, verr := range []error{ValidateAccountID(c.account.AccountID), ValidatePageID(c.account.PageID)} {
		if verr != nil {
			return nil, fmt.Errorf("preview meta ad draft: %w", verr)
		}
	}
	imageHash := ""
	if len(v.ImageBytes) > 0 {
		if imageHash, err = c.uploadImage(ctx, v.ImageBytes, v.ImageMIME); err != nil {
			return nil, fmt.Errorf("preview meta ad draft: upload the image: %w", err)
		}
	}
	landing := buildUTMURL(in, 0)
	creative, err := json.Marshal(map[string]any{
		"object_story_spec": objectStorySpec(c.account.PageID, landing, v, imageHash, in.CallToAction),
	})
	if err != nil {
		return nil, errors.New("preview meta ad draft: the creative could not be encoded")
	}
	edge := "/" + c.account.AccountID + "/generatepreviews"
	raw, err := c.getChecked(ctx, edge+"?"+url.Values{"ad_format": {adFormat}, "creative": {string(creative)}}.Encode())
	if err != nil {
		return nil, fmt.Errorf("preview meta ad draft: %w", withoutDraft(err, edge, v.PrimaryText, v.Headline, v.Description))
	}
	preview, err := adPreviewOf(raw, edge)
	if err != nil {
		return nil, fmt.Errorf("preview meta ad draft: %w", err)
	}
	return preview, nil
}

// withoutDraft rebuilds a failed generatepreviews call's error with edge in place of the request's
// address. Meta's own message is dropped when it repeats one of texts or may hold an address.
func withoutDraft(err error, edge string, texts ...string) error {
	var ae *APIError
	if errors.As(withoutPreviewText(err), &ae) {
		clean := *ae
		clean.Path = edge
		for _, field := range []*string{&clean.Message, &clean.Type, &clean.FBTraceID} {
			if strings.Contains(strings.ToLower(*field), "%2f") {
				*field = ""
			}
			for _, text := range texts {
				if text = strings.TrimSpace(text); text != "" && strings.Contains(*field, text) {
					*field = ""
				}
			}
		}
		return &clean
	}
	cause := err
	var te *transportError
	sent := errors.As(err, &te)
	if sent {
		cause = te.Err
	}
	// net/http prints the whole address in a url.Error.
	var ue *url.Error
	addressed := errors.As(cause, &ue)
	if addressed {
		cause = ue.Err
	}
	switch {
	case sent:
		return &transportError{Method: http.MethodGet, Path: edge, Err: cause}
	case addressed:
		return fmt.Errorf("meta API GET %s: %w", edge, cause)
	}
	return err
}
