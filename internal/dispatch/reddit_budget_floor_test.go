// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

func TestRedditBudgetFloor_PreflightRefusesUnderTheDailyMinimum(t *testing.T) {
	t.Setenv(constants.EnvRedditDailyBudgetEnabled, "true")
	d := NewRedditDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, tc := range []struct{ name, cfg, want string }{
		{"lifetime over a long flight", `{"redditConfig":{"budgetUsd":100,"startDate":"2099-08-01","endDate":"2100-05-11","subreddits":["kubernetes"]}}`, "redditConfig.budgetUsd: lifetime budget $100.00 over a 283.0-day flight"},
		{"daily under $5", `{"redditConfig":{"budgetUsd":4,"budgetType":"daily","startDate":"2099-08-01","endDate":"2099-08-31","subreddits":["kubernetes"]}}`, "redditConfig.budgetUsd: daily budget $4.00 is below Reddit's minimum of $5 a day"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, []byte(tc.cfg))
			requireConversionEventRefusal(t, err, tc.want)
		})
	}
	// At the minimum, both pacings pass.
	for _, cfg := range []string{
		`{"redditConfig":{"budgetUsd":150,"startDate":"2099-08-01","endDate":"2099-08-31","subreddits":["kubernetes"]}}`,
		`{"redditConfig":{"budgetUsd":5,"budgetType":"daily","startDate":"2099-08-01","endDate":"2100-05-11","subreddits":["kubernetes"]}}`,
	} {
		if err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, []byte(cfg)); !errors.Is(err, domain.ErrPreflightNotApplicable) {
			t.Fatalf("%s: want admitted, got %v", cfg, err)
		}
	}
}
