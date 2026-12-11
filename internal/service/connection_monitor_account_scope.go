// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"os"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// monitorScopeAccount is the one value of the account monitors' scope attribute (#672).
const monitorScopeAccount = "account"

// accountMonitorAccountScopeEnabled reports whether ACCOUNT_MONITOR_ACCOUNT_SCOPE_ENABLED is
// exactly "true". Read per request, like the other deployment gates, so a test can flip it.
func accountMonitorAccountScopeEnabled() bool {
	return os.Getenv(constants.EnvAccountMonitorAccountScopeEnabled) == "true"
}

// admitAccountWideMonitor decides whether an account-monitor request reads account-wide (#672):
// every campaign on the account, each labeled with the project that recorded it. No scope keeps
// the project-scoped read (false, nil). scope=account is refused with 400 while the deployment
// flag is off, and otherwise admitted for any caller the gateway admitted on the project
// (campaign_manager, ruleset.yaml's project-api rule).
//
// It was limited to global_marketing_ops holders until #748: foundations and ad accounts do not
// map one-to-one, so self-serve's Monitor and Optimize tabs show every campaign on the ad account
// the operator picks, to everyone with campaign access on the project. ACCOUNT_MONITOR_ACCOUNT_SCOPE_ENABLED
// is the switch that turns this read off again.
func (s *ConnectionService) admitAccountWideMonitor(scope *string) (bool, error) {
	if scope == nil {
		return false, nil
	}
	if *scope != monitorScopeAccount {
		return false, &conn.BadRequestError{Code: "400", Message: "scope must be \"account\" when given"}
	}
	if !accountMonitorAccountScopeEnabled() {
		return false, &conn.BadRequestError{Code: "400", Message: "scope=account is not enabled on this deployment (" +
			constants.EnvAccountMonitorAccountScopeEnabled + "); omit scope to read this project's own campaigns"}
	}
	return true, nil
}
