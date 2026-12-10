// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// This package's tests build X dispatchers directly, with no database, and most are about other
// behaviour; against the production default — no ledger bound, so every audience read that would
// create stats jobs fails closed — they could not read at all. So the test binary's guards start
// bound to a fresh process-local ledger each, and twitter_stats_job_ledger_test.go exercises the
// unbound default and the shared ledger on purpose.
func init() {
	newTwitterStatsJobLedger = func() domain.XStatsJobLedger { return newLocalXStatsJobLedger(time.Now) }
}
