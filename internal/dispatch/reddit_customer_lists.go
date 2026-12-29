// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"fmt"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.RedditCustomerListManager = (*RedditDispatcher)(nil)

// redditCustomerListClient resolves the client a Reddit create for the project uses, with an ad account id that can
// address a request.
func (d *RedditDispatcher) redditCustomerListClient(ctx context.Context, projectID string, platform model.Provider) (*reddit.Client, *resolved, error) {
	client, res, err := d.resolveRedditClientWithCreds(ctx, projectID, platform, d.creds.resolve)
	if err != nil {
		return nil, nil, err
	}
	if verr := reddit.ValidateAccountID(client.AccountID()); verr != nil {
		return nil, nil, res.systemScoped(fmt.Errorf("%w: %w: %w", domain.ErrConnectionNotUsable, domain.ErrProviderConfigInvalid, verr))
	}
	return client, res, nil
}

// CreateRedditCustomerList makes an empty customer list on the ad account a Reddit create for the project uses
// (#1214). called is false for every local refusal.
func (d *RedditDispatcher) CreateRedditCustomerList(ctx context.Context, projectID string, platform model.Provider, name string) (_ *model.RedditRetargetingAudience, called bool, _ error) {
	name, err := reddit.NormalizeCustomerListName(name)
	if err != nil {
		return nil, false, err
	}
	client, res, err := d.redditCustomerListClient(ctx, projectID, platform)
	if err != nil {
		return nil, false, err
	}
	created, err := client.CreateCustomerList(ctx, name)
	if err != nil {
		return nil, true, res.systemScoped(err)
	}
	return &model.RedditRetargetingAudience{AccountID: client.AccountID(), ID: created.ID, Name: created.Name, Type: created.Type, Status: created.Status}, true, nil
}

// ChangeRedditCustomerList adds people to a customer list of that ad account, or removes them, and returns the
// account's id. called is false for every local refusal.
func (d *RedditDispatcher) ChangeRedditCustomerList(ctx context.Context, projectID string, platform model.Provider, change reddit.CustomerListChange) (accountID string, called bool, _ error) {
	if err := reddit.CheckCustomerListChange(change); err != nil {
		return "", false, err
	}
	client, res, err := d.redditCustomerListClient(ctx, projectID, platform)
	if err != nil {
		return "", false, err
	}
	if err := client.ChangeCustomerList(ctx, change); err != nil {
		return "", true, res.systemScoped(err)
	}
	return client.AccountID(), true, nil
}
