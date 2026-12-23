package main

// Task 39A (ADR-0029): the optional critical_threshold and critical_after of
// an alert rule, through the handlers.

import (
	"net/http"
	"strings"
	"testing"
)

func TestR39A_CreateCriticalSettings(t *testing.T) {
	e := newAPI(t)
	tok := e.iss.token(t, tenantA, "owner")
	psi := func(extra ...interface{}) map[string]interface{} {
		return with(map[string]interface{}{"feature_name": "age", "metric_type": "psi", "threshold": 0.2, "comparison": "gt"}, extra...)
	}
	a := e.createRule(t, tok, psi("critical_threshold", 0.4, "critical_after", 12))
	if a.CriticalThreshold == nil || *a.CriticalThreshold != 0.4 || a.CriticalAfter == nil || *a.CriticalAfter != 12 {
		t.Fatalf("stored %+v", a)
	}
	if a := e.createRule(t, tok, psi("critical_threshold", nil, "critical_after", nil)); a.CriticalThreshold != nil || a.CriticalAfter != nil {
		t.Fatalf("null settings: %+v", a)
	}
	if a := e.createRule(t, tok, psi()); a.CriticalThreshold != nil || a.CriticalAfter != nil {
		t.Fatalf("absent settings: %+v", a)
	}
	acc := map[string]interface{}{"feature_name": "is_fraud", "metric_type": "accuracy", "threshold": 0.8, "comparison": "lt"}
	e.createRule(t, tok, with(acc, "critical_threshold", 0.6))
	for name, c := range map[string]struct {
		body  map[string]interface{}
		field string
	}{
		"equal to threshold":     {psi("critical_threshold", 0.2), "critical_threshold"},
		"wrong side":             {psi("critical_threshold", 0.1), "critical_threshold"},
		"accuracy above":         {with(acc, "critical_threshold", 0.9), "critical_threshold"},
		"accuracy below domain":  {with(acc, "critical_threshold", -0.1), "critical_threshold"},
		"threshold not a number": {psi("critical_threshold", "0.4"), "critical_threshold"},
		"one in a row":           {psi("critical_after", 1), "critical_after"},
		"too many in a row":      {psi("critical_after", 10001), "critical_after"},
		"not whole":              {psi("critical_after", 2.5), "critical_after"},
	} {
		r := e.do(t, http.MethodPost, rulesPath(modelA, versionA), tok, c.body)
		if r.code != http.StatusBadRequest || !strings.Contains(r.body, `"field":"`+c.field+`"`) {
			t.Errorf("%s: %d %s", name, r.code, r.body)
		}
	}
}

func TestR39A_UpdateKeepsThePairValid(t *testing.T) {
	e := newAPI(t)
	tok := e.iss.token(t, tenantA, "owner")
	a := e.createRule(t, tok, map[string]interface{}{"feature_name": "age", "metric_type": "psi", "threshold": 0.2, "comparison": "gt", "critical_threshold": 0.4})
	path := rulePath(modelA, versionA, a.ID)
	for name, c := range map[string]struct {
		body string
		code int
	}{
		"threshold past critical":       {`{"threshold":0.5}`, 400},
		"comparison turned around":      {`{"comparison":"lt"}`, 400},
		"both moved":                    {`{"threshold":0.5,"critical_threshold":0.9}`, 200},
		"critical below the stored one": {`{"critical_threshold":0.4}`, 400},
		"bad count":                     {`{"critical_after":1}`, 400},
		"count as text":                 {`{"critical_after":"3"}`, 400},
		"unrelated change":              {`{"enabled":false}`, 200},
	} {
		// map order is random: restore the starting rule before each case
		if r := e.do(t, http.MethodPatch, path, tok, `{"threshold":0.2,"comparison":"gt","critical_threshold":0.4}`); r.code != 200 {
			t.Fatalf("restore: %d %s", r.code, r.body)
		}
		if name == "critical below the stored one" {
			if r := e.do(t, http.MethodPatch, path, tok, `{"threshold":0.45,"critical_threshold":0.6}`); r.code != 200 {
				t.Fatalf("prepare: %d %s", r.code, r.body)
			}
		}
		if r := e.do(t, http.MethodPatch, path, tok, c.body); r.code != c.code {
			t.Errorf("%s: %d %s", name, r.code, r.body)
		}
	}
	// Clearing with null frees the threshold and is audited as null.
	if r := e.do(t, http.MethodPatch, path, tok, `{"critical_threshold":null,"critical_after":5,"threshold":0.7}`); r.code != 200 {
		t.Fatalf("clear: %d %s", r.code, r.body)
	}
	calls := e.audit.Calls()
	last := calls[len(calls)-1].Event
	if string(last.After) != `{"threshold":0.7,"critical_threshold":null,"critical_after":5}` {
		t.Fatalf("audit after %s", last.After)
	}
}
