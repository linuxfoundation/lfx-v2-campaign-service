// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"fmt"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.RedditConversionEventSender = (*RedditDispatcher)(nil)

// SendRedditConversionEvents sends conversion events to a pixel of the ad account a Reddit create for the project
// uses (#1213). It resolves as the pixel list does, so the pixels it accepts are the ones that list shows. called is
// false for every local refusal.
func (d *RedditDispatcher) SendRedditConversionEvents(ctx context.Context, projectID string, platform model.Provider, in reddit.ConversionEventsSpec) (_ *model.RedditConversionEventsSent, called bool, _ error) {
	spec, err := reddit.NormalizeConversionEvents(in, time.Now())
	if err != nil {
		return nil, false, err
	}
	client, res, err := d.resolveRedditClientWithCreds(ctx, projectID, platform, d.creds.resolve)
	if err != nil {
		return nil, false, err
	}
	if verr := reddit.ValidateAccountID(client.AccountID()); verr != nil {
		return nil, false, res.systemScoped(fmt.Errorf("%w: %w: %w", domain.ErrConnectionNotUsable, domain.ErrProviderConfigInvalid, verr))
	}
	processed, err := client.SendConversionEvents(ctx, spec)
	if err != nil {
		return nil, true, res.systemScoped(err)
	}
	return &model.RedditConversionEventsSent{AccountID: client.AccountID(), PixelID: spec.PixelID, Sent: len(spec.Events), Processed: processed}, true, nil
}
