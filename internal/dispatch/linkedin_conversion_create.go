// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.LinkedInConversionRuleCreator = (*LinkedInDispatcher)(nil)

// CreateLinkedInConversionRule creates one conversion rule on the ad account a LinkedIn create for
// the project uses (#1073, LinkedIn brief item LC13). It resolves as the conversion picker does
// (createLookupClient, honouring the request's account_id), so the new rule is one
// linkedInConfig.conversions accepts on that account.
//
// The rule is checked first (linkedin.NormalizeConversionRuleDraft), and called is false for it and
// for every credential or account refusal, since nothing was sent. Once the client runs, called is
// true: a valued rule reads the account's currency first, so LinkedIn was contacted even when the
// currency refuses the rule. Those two refusals are returned as they are. The POST is sent once; its error is returned unwrapped by any sentinel but the
// connection's, for the service to classify with linkedin.IsOutcomeUnconfirmed first.
func (d *LinkedInDispatcher) CreateLinkedInConversionRule(ctx context.Context, projectID string, platform model.Provider, draft linkedin.ConversionRuleDraft) (_ *model.LinkedInConversionRuleCreated, called bool, _ error) {
	norm, err := linkedin.NormalizeConversionRuleDraft(draft)
	if err != nil {
		return nil, false, err
	}
	res, client, accountID, err := d.createLookupClient(ctx, projectID, platform)
	if err != nil {
		return nil, false, err
	}
	created, err := client.CreateConversionRule(ctx, norm)
	if err != nil {
		if errors.Is(err, linkedin.ErrConversionRuleInvalid) || errors.Is(err, linkedin.ErrConversionCurrencyUnknown) {
			return nil, true, err
		}
		if linkedin.IsOutcomeUnconfirmed(err) {
			return nil, true, err
		}
		return nil, true, linkedInLookupError("create linkedin conversion rule", res, err)
	}
	rule := linkedin.ConversionRule{ID: created.ID}
	return &model.LinkedInConversionRuleCreated{
		AccountID: accountID, ID: created.ID, URN: rule.URN(), Name: created.Name, Type: created.Type, Enabled: created.Enabled,
	}, true, nil
}
