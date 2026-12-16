// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"log/slog"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
)

// draftSenderNotSetWarning is told when the configured sender could not be written: the draft
// still carries its template's sender.
const draftSenderNotSetWarning = "The sender could not be set on the draft, so it still carries its template's from name and reply-to. Set them in the HubSpot editor before sending."

// applyDraftSender writes the configured from-name and reply-to onto the draft (STEP 2B) and
// returns a warning when HubSpot refused it. Nothing configured means nothing written: the
// clone keeps its source's sender, which is what every path except the email configuration
// wants. Best-effort for the reason the hero is: the draft is already cloned and addressed, and
// failing the dispatch here would strand it.
func applyDraftSender(ctx context.Context, client *hubspot.Client, emailID string, cfg hubspotConfig) string {
	var settings hubspot.EmailSettings
	if name := strings.TrimSpace(cfg.FromName); name != "" {
		settings.FromName = &name
	}
	if replyTo := strings.TrimSpace(cfg.ReplyTo); replyTo != "" {
		settings.FromEmail = &replyTo
	}
	if settings.FromName == nil && settings.FromEmail == nil {
		return ""
	}
	if _, err := client.PatchEmailSettings(ctx, emailID, settings); err != nil {
		// The address is never logged: it is personal data in an operator's mailbox.
		slog.WarnContext(ctx, "could not set the configured sender on the hubspot draft",
			"email_id", emailID, "error", err)
		return draftSenderNotSetWarning
	}
	return ""
}
