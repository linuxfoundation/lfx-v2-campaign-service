// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"fmt"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.MetaConversionEventSender = (*MetaDispatcher)(nil)

// SendMetaConversionEvents sends conversion events to a pixel of the ad account a Meta create for the project
// uses (#1211). It resolves as ListMetaPixels does, so the pixels it accepts are the ones that list shows. called
// is false for every local refusal.
func (d *MetaDispatcher) SendMetaConversionEvents(ctx context.Context, projectID string, platform model.Provider, in meta.ConversionEventsSpec) (_ *model.MetaConversionEventsSent, called bool, _ error) {
	spec, err := meta.NormalizeConversionEvents(in, time.Now())
	if err != nil {
		return nil, false, err
	}
	res, creds, err := d.resolveMetaCredentials(ctx, projectID, platform, d.creds.resolve)
	if err != nil {
		return nil, false, err
	}
	accountID, err := requireMetaAccountID(res, projectID)
	if err != nil {
		return nil, false, err
	}
	if verr := meta.ValidateAccountID(accountID); verr != nil {
		return nil, false, res.systemScoped(fmt.Errorf("%w: %w", domain.ErrConnectionNotUsable, verr))
	}
	client := meta.NewClient(meta.Credentials{AccessToken: creds.AccessToken},
		meta.AccountConfig{AccountID: accountID, Label: res.label}, d.opts...)
	received, err := client.SendConversionEvents(ctx, accountID, spec)
	if err != nil {
		return nil, true, err
	}
	return &model.MetaConversionEventsSent{AccountID: accountID, PixelID: spec.PixelID, Sent: len(spec.Events), Received: received}, true, nil
}
