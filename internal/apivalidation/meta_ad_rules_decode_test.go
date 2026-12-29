// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	briefsrv "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	goahttp "goa.design/goa/v3/http"
)

const metaRulesPath = "/projects/cncf/briefs/6f9619ff-8b86-d011-b42d-00c04fc964ff/campaigns/6f9619ff-8b86-d011-b42d-00c04fc964ff/meta-rules"

// The design's enums are exactly the words the meta package takes (#1209).
func TestCreateMetaRuleRoute_EnumsMatchThePlatform(t *testing.T) {
	mux := goahttp.NewMuxer()
	decode := briefsrv.DecodeCreateMetaRuleRequest(mux, goahttp.RequestDecoder)
	var routed *http.Request
	briefsrv.MountCreateMetaRuleHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { routed = r }))
	send := func(set map[string]string, conditions string) error {
		v := map[string]string{"level": "ad", "window": "today", "schedule": "daily", "metric": "spend", "operator": "greater_than"}
		for k, s := range set {
			v[k] = s
		}
		if conditions == "" {
			conditions = fmt.Sprintf(`[{"metric":%q,"operator":%q,"value":1.5}]`, v["metric"], v["operator"])
		}
		routed = nil
		req := httptest.NewRequest(http.MethodPost, metaRulesPath, strings.NewReader(fmt.Sprintf(
			`{"name":"n","level":%q,"window":%q,"schedule":%q,"conditions":%s}`, v["level"], v["window"], v["schedule"], conditions)))
		req.Header.Set("Content-Type", "application/json")
		mux.ServeHTTP(httptest.NewRecorder(), req)
		if routed == nil {
			t.Fatal("create-meta-rule was not routed")
		}
		_, err := decode(routed)
		return err
	}
	for field, words := range map[string][]string{"level": meta.RuleLevels(), "window": meta.RuleWindows(), "schedule": meta.RuleSchedules(),
		"metric": meta.RuleMetrics(), "operator": meta.RuleOperators()} {
		for _, w := range words {
			if err := send(map[string]string{field: w}, ""); err != nil {
				t.Errorf("the decoder refuses %s %s: %v", field, w, err)
			}
		}
		if send(map[string]string{field: "ctr"}, "") == nil {
			t.Errorf("the decoder accepts an unknown %s", field)
		}
	}
	for _, conditions := range []string{`[]`, `[{"metric":"spend","operator":"less_than"}]`,
		`[{"metric":"spend","operator":"greater_than","value":0}]`, `[{"metric":"spend","operator":"greater_than","value":-1}]`,
		fmt.Sprintf(`[{"metric":"spend","operator":"greater_than","value":%d}]`, int64(meta.MaxExactMinorUnits)+1)} {
		if send(nil, conditions) == nil {
			t.Errorf("the decoder accepts conditions %s", conditions)
		}
	}
}

// Both rule_id patterns accept exactly the ids meta.ValidateRuleID accepts: the id goes into a Graph path.
func TestMetaRuleIDPattern_MatchesPlatformValidator(t *testing.T) {
	mux := goahttp.NewMuxer()
	var err error
	setStatus, del := briefsrv.DecodeSetMetaRuleStatusRequest(mux, goahttp.RequestDecoder), briefsrv.DecodeDeleteMetaRuleRequest(mux, goahttp.RequestDecoder)
	briefsrv.MountSetMetaRuleStatusHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { _, err = setStatus(r) }))
	briefsrv.MountDeleteMetaRuleHandler(mux, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { _, err = del(r) }))
	for _, id := range []string{"120211601088930006", "1", "0", "01", "12a", "act_1", strings.Repeat("9", 32), strings.Repeat("9", 33)} {
		for _, r := range []*http.Request{
			httptest.NewRequest(http.MethodPost, metaRulesPath+"/"+id+"/status", strings.NewReader(`{"status":"DISABLED"}`)),
			httptest.NewRequest(http.MethodDelete, metaRulesPath+"/"+id, nil),
		} {
			r.Header.Set("Content-Type", "application/json")
			err = fmt.Errorf("not routed")
			mux.ServeHTTP(httptest.NewRecorder(), r)
			if (err == nil) != (meta.ValidateRuleID(id) == nil) {
				t.Errorf("%s %s: design %v, platform %v", r.Method, id, err, meta.ValidateRuleID(id))
			}
		}
	}
}
