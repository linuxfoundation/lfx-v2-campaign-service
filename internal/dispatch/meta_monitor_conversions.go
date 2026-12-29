// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// metaConversionsReader is the part of meta.Client the monitor's conversions read uses.
type metaConversionsReader interface {
	ReadAccountConversions(ctx context.Context, accountID, since, until string) (map[string]float64, error)
}

// The conversions read shares the monitor call's deadline, bounded and reserved as the ad review
// read is (metaAdReviewTimeout). Vars so tests can shorten them.
var (
	metaMonitorConversionsTimeout = 6 * time.Second
	metaMonitorConversionsReserve = 2 * time.Second
)

// readMetaMonitorConversions reads each campaign's conversions over the days its spend covers when
// the deployment opts in (META_MONITOR_CONVERSIONS_ENABLED, exact "true"). nil means not read: the
// flag is off, too little of the call's deadline is left, or the read failed. Best-effort like the
// ad review read: a skip or failure is logged without upstream text and leaves conversions unknown.
func readMetaMonitorConversions(ctx context.Context, client metaConversionsReader, projectID, accountID, since, until string) map[string]float64 {
	if os.Getenv(constants.EnvMetaMonitorConversionsEnabled) != "true" {
		return nil
	}
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < metaMonitorConversionsTimeout+metaMonitorConversionsReserve {
		slog.WarnContext(ctx, "meta monitor: conversions were not read; campaigns report none",
			"project_id", projectID, "reason", "deadline_reserved")
		return nil
	}
	rctx, cancel := context.WithTimeout(ctx, metaMonitorConversionsTimeout)
	defer cancel()
	conversions, err := client.ReadAccountConversions(rctx, accountID, since, until)
	if err != nil {
		slog.WarnContext(ctx, "meta monitor: conversions were not read; campaigns report none",
			"project_id", projectID, "reason", adReviewFailureReason(ctx, rctx))
		return nil
	}
	return conversions
}
