// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// The levers share one body (#907), and the next step it names still follows how the lever's entity can be
// read: Meta's ad sets have a list read that shows the record, a Reddit ad group is read by repeating the
// call.
func TestRunPauseLever_AdviceFollowsTheLever(t *testing.T) {
	const repeat = "read the campaign for a fresh ETag and repeat this call: its 200 reports deliberately_paused (a call already in the requested state sends nothing); or read list-reddit-campaign-entities, which reports deliberately_paused with an ETag"
	for _, tc := range []struct {
		name         string
		status       string
		sent         bool // the platform applied the change; else it refused it
		replaceErrs  []error
		verifyErr    error
		code         int
		meta, reddit string
	}{
		{name: "the campaign changed before the pause", status: "PAUSED", sent: true, replaceErrs: []error{domain.ErrPreconditionFailed}, code: 409,
			meta:   "this campaign was modified or deleted by another request, so the ad set's pause was not sent — nothing was changed on Meta; read the campaign before retrying",
			reddit: "this campaign was modified or deleted by another request, so the ad group's pause was not sent — nothing was changed on Reddit; read the campaign for a fresh ETag before retrying"},
		{name: "a refused pause whose record stays", status: "PAUSED", replaceErrs: []error{nil, errors.New("db down")}, code: 503,
			meta:   "the ad set's pause was not applied on Meta, but the pause recorded on the campaign could not be withdrawn: it may be shown as deliberately paused while it is active — resume it here to clear the record",
			reddit: "the ad group's pause was not applied on Reddit, but the pause recorded on the campaign could not be withdrawn: it may be held as deliberately paused while it is active — resume it here to clear the record"},
		{name: "the campaign changed after a resume", status: "ACTIVE", sent: true, verifyErr: domain.ErrPreconditionFailed, code: 409,
			meta:   "the ad set's status was changed on Meta, but this campaign was modified or deleted by another request meanwhile; read the ad sets before retrying",
			reddit: "the ad group's status was changed on Reddit, but this campaign was modified or deleted by another request meanwhile; " + repeat},
		{name: "a resume that could not be verified", status: "ACTIVE", sent: true, verifyErr: errors.New("db down"), code: 503,
			meta:   "the ad set's status was changed on Meta, but verifying the campaign row failed; read the ad sets before retrying",
			reddit: "the ad group's status was changed on Reddit, but verifying the campaign row failed; " + repeat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvRedditEntityStatusEnabled, "true")
			meta, reddit := &adSetDispatcher{sends: true}, &redditEntityDispatcher{sends: true}
			if tc.sent {
				meta.toggle = &model.MetaAdSetStatusResult{Outcome: model.MetaAdSetApplied}
				reddit.toggle = &model.RedditEntityStatusResult{Outcome: model.MetaAdSetApplied}
			} else {
				meta.toggleErr, reddit.toggleErr = errors.New("refused"), errors.New("refused")
			}
			check := func(err error, want string) {
				t.Helper()
				if !isStatus(err, tc.code) || errMessage(err) != want {
					t.Errorf("err = %T %q, want %d %q", err, errMessage(err), tc.code, want)
				}
			}

			s, repo := adSetService(recordedMetaRow(), model.ProviderMetaAds, meta)
			repo.replaceErrs, repo.verifyErr = tc.replaceErrs, tc.verifyErr
			_, err := s.ToggleMetaAdSetStatus(context.Background(), togglePayload("3", "888", tc.status))
			check(err, tc.meta)

			s, repo = adSetService(redditEntityRow(), model.ProviderRedditAds, reddit)
			repo.replaceErrs, repo.verifyErr = tc.replaceErrs, tc.verifyErr
			_, err = s.ToggleRedditAdGroupStatus(context.Background(), redditAdGroupPayload(tc.status))
			check(err, tc.reddit)
		})
	}
}
