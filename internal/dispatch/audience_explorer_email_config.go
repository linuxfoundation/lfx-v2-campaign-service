// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import "github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"

// The email configuration reads the mandatory suppression set through the strict standard-
// suppression read, and service.AudienceExploreService.EmailConfigExplorer returns nil (so the
// email-config routes answer 503) for an explorer without it. This makes losing that method a
// build error rather than a silent outage.
var _ service.EmailConfigExplorer = (*AudienceExplorer)(nil)
