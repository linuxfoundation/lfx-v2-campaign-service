// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package container

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/dispatch"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/postgres"
)

// bindXStatsJobLedger binds the shared ledger into the X dispatcher registerDispatchers builds;
// without a pool it binds nothing, and the X audience read stays fail-closed.
func TestBindXStatsJobLedger_BindsTheTwitterDispatcher(t *testing.T) {
	m := registerDispatchers(nil, nil, nil, nil, nil)
	td, ok := m[model.ProviderTwitterAds].(*dispatch.TwitterDispatcher)
	if !ok {
		t.Fatalf("registerDispatchers has no *dispatch.TwitterDispatcher for twitter: %T", m[model.ProviderTwitterAds])
	}
	// The production default, not the dispatch package's test binary's: container tests do not
	// replace it.
	if td.XStatsJobLedgerBound() {
		t.Fatal("a freshly built dispatcher already has a ledger bound")
	}
	bindXStatsJobLedger(m, nil)
	if td.XStatsJobLedgerBound() {
		t.Fatal("bindXStatsJobLedger bound a ledger with no pool")
	}
	bindXStatsJobLedger(m, &postgres.Pool{})
	if !td.XStatsJobLedgerBound() {
		t.Fatal("bindXStatsJobLedger did not bind the ledger into the X dispatcher")
	}
}

// Both live wiring paths call bindXStatsJobLedger. Neither can be booted in a unit test, and a
// path that skips the call fails every X audience read closed in production while every test
// stays green — so the call sites are pinned in the source.
func TestBothLiveWiringPathsBindTheXStatsJobLedger(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "container.go", nil, 0)
	if err != nil {
		t.Fatalf("parse container.go: %v", err)
	}
	want := map[string]bool{"wireLiveBackends": false, "retryDatabaseInit": false}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		if _, tracked := want[fn.Name.Name]; !tracked {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "bindXStatsJobLedger" {
					want[fn.Name.Name] = true
				}
			}
			return true
		})
	}
	for name, found := range want {
		if !found {
			t.Errorf("%s does not call bindXStatsJobLedger: that wiring path's X audience reads would all fail closed", name)
		}
	}
}
