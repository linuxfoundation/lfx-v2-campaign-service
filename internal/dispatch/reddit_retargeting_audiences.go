// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// redditAudienceCreateEnabled reports whether this deployment opted in to the retargeting audience
// create (#947). Read per call, like REDDIT_PIXEL_LIST_ENABLED, so it flips without a rebuild. See
// constants.EnvRedditAudienceCreateEnabled for why it is off.
func redditAudienceCreateEnabled() bool {
	return os.Getenv(constants.EnvRedditAudienceCreateEnabled) == "true"
}

// CreateRedditRetargetingAudience creates one PIXEL_RETARGETING or ENGAGEMENT_RETARGETING custom
// audience on the ad account a Reddit create for the project uses (#947). Credentials resolve as
// for a create (d.creds.resolve: the project's own connection, or the LF system account when the
// deployment forces it), so the audience lands where a create for this project can target it.
//
// Every local check runs before Reddit is contacted, and called is false for each of them: the
// deployment gate, the input rules (reddit.NormalizeRetargetingAudience), no or an unusable
// connection, an ad account id that cannot address a request, and, for a pixel audience, a
// connection with no usable conversion_pixel_id (reddit.ErrConnectionPixelMissing). The pixel is
// always the connection's. When the credential is the LF system row's, a connection defect carries
// domain.ErrSystemConnectionNotUsable (resolved.systemScoped), so the caller is never told to
// repair a project connection the create does not use.
func (d *RedditDispatcher) CreateRedditRetargetingAudience(ctx context.Context, projectID string, platform model.Provider, in model.RedditRetargetingAudienceRequest) (_ *model.RedditRetargetingAudience, called bool, _ error) {
	if !redditAudienceCreateEnabled() {
		return nil, false, fmt.Errorf("the reddit audience create is disabled (%s is not \"true\") until the shape is exercised against a live ad account: %w",
			constants.EnvRedditAudienceCreateEnabled, domain.ErrTargetingLookupUnsupported)
	}
	spec, err := reddit.NormalizeRetargetingAudience(reddit.RetargetingAudience{
		Name: in.Name, Type: in.Type, LookbackWindowDays: in.LookbackWindowDays,
		ConversionEvents: in.ConversionEvents, TrackingTypes: in.TrackingTypes, CampaignIDs: in.CampaignIDs,
	})
	if err != nil {
		return nil, false, err
	}
	client, res, err := d.resolveRedditClientWithCreds(ctx, projectID, platform, d.creds.resolve)
	if err != nil {
		return nil, false, err
	}
	// The client refuses an unaddressable account id itself, but only from inside the call, which
	// would count a POST that was never sent. Checked here, on the exact value the client sends, so
	// called stays false for it.
	if verr := reddit.ValidateAccountID(client.AccountID()); verr != nil {
		return nil, false, res.systemScoped(fmt.Errorf("%w: %w: create reddit retargeting audience: the connection's ad account id cannot address a reddit request: %w",
			domain.ErrConnectionNotUsable, domain.ErrProviderConfigInvalid, verr))
	}
	if spec.Type == reddit.RetargetingTypePixel && !reddit.ValidPixelID(strings.TrimSpace(client.ConversionPixelID())) {
		if res.isFromSystem() {
			// The pixel is the LF system row's, not the project's: only an operator can set it, so
			// the defect is the system connection's (ErrSystemConnectionNotUsable), never a 400
			// sending the caller to repair a project connection this create does not use.
			return nil, false, systemOrigin(res.systemScoped(fmt.Errorf("%w: %w: %w",
				domain.ErrConnectionNotUsable, domain.ErrProviderConfigInvalid, reddit.ErrConnectionPixelMissing)))
		}
		return nil, false, reddit.ErrConnectionPixelMissing
	}
	created, cerr := client.CreateRetargetingAudience(ctx, spec)
	if cerr != nil {
		return nil, true, res.systemScoped(cerr)
	}
	return &model.RedditRetargetingAudience{
		AccountID: client.AccountID(), ID: created.ID, Name: created.Name, Type: created.Type, Status: created.Status,
	}, true, nil
}
