package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kairavsheth/money-agent/backend/taxview"
)

func TestTaxFlagOffHidesTax(t *testing.T) {
	t.Setenv("TAX_FEATURES", "")
	called := false
	h := taxOnly(func(http.ResponseWriter, *http.Request) { called = true })
	w := httptest.NewRecorder()
	h(w, httptest.NewRequest("GET", "/tax/rules", nil))
	if w.Code != http.StatusNotFound || called {
		t.Fatalf("flag off: code %d, called %v", w.Code, called)
	}
	t.Setenv("TAX_FEATURES", "on")
	w = httptest.NewRecorder()
	h(w, httptest.NewRequest("GET", "/tax/rules", nil))
	if !called {
		t.Fatal("flag on: handler not called")
	}

	tax := int64(500)
	o := &taxview.Overview{Gains: taxview.Gains{TotalTaxPaise: &tax}, Rules: taxview.RuleState{Drafts: 3}}
	o.AdvanceTax.Blocked = "x"
	o.HideTax()
	if o.Gains.TotalTaxPaise != nil || o.Rules.Drafts != 0 || o.AdvanceTax.Blocked != "" {
		t.Fatalf("HideTax left tax figures: %+v", o)
	}
}
