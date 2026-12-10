// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
	"golang.org/x/sync/errgroup"
)

// hubspotFanout is how many per-email reads run side by side against one portal. Four keeps a
// listing well inside HubSpot's private-app burst allowance (100 requests per 10 s) while the
// client's own 429 back-off (client.go) still covers a portal under other load.
const hubspotFanout = 4

// readSendDates reads each shortlisted candidate's send lists, and with them its authoritative
// send date, side by side. The result keeps the candidates' order, minus the rows the
// authoritative date proves are booked for the future (a scheduled send is not precedent). A
// failed read keeps its row and marks it unread, exactly as the sequential loop did; onError is
// told once per failure.
func readSendDates(ctx context.Context, client *hubspot.Client, candidates []ranked, now time.Time, onError func(id string, err error)) []sendDateRead {
	results := make([]*sendDateRead, len(candidates))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(hubspotFanout)
	for i, c := range candidates {
		g.Go(func() error {
			r := sendDateRead{row: c}
			sendLists, err := client.GetEmailSendLists(gctx, c.email.ID)
			if err != nil {
				onError(c.email.ID, err)
				r.unread = true
			} else {
				r.lists = sendLists
				if authoritative := hubspot.ParseEmailTime(sendLists.PublishDate); !authoritative.IsZero() {
					if authoritative.After(now) {
						return nil
					}
					r.row.sentAt = authoritative
				}
			}
			results[i] = &r
			return nil
		})
	}
	_ = g.Wait()
	out := make([]sendDateRead, 0, len(candidates))
	for _, r := range results {
		if r != nil {
			out = append(out, *r)
		}
	}
	return out
}
