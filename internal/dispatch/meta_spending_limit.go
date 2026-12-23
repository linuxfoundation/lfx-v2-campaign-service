// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"fmt"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.MetaSpendingLimitReader = (*MetaDispatcher)(nil)

// ReadMetaSpendingLimit implements service.MetaSpendingLimitReader (#1036). Credentials resolve as
// for a create, system fallback included, so the limit is that of the account the create runs on.
// called is false when nothing was sent to Meta.
func (d *MetaDispatcher) ReadMetaSpendingLimit(ctx context.Context, projectID string, platform model.Provider) (_ *model.MetaSpendingLimit, called bool, _ error) {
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
	client := d.cachedMetaClient(projectID, platform, res, creds)
	l, lerr := client.GetSpendingLimit(ctx, accountID)
	if lerr != nil {
		return nil, true, lerr
	}
	return &model.MetaSpendingLimit{AccountID: accountID, Currency: l.Currency, Limit: l.Limit, Spent: l.Spent, Remaining: l.Remaining}, true, nil
}
