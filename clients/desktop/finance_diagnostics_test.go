package main

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestDiagnosticsExcludeFinancialData(t *testing.T) {
	fields := map[string]any{"profit": 98126731, "cost": 98126731, "sale": 98126731, "recovered": 98126731}
	result, err := projectDiagnostic(map[string]any{"finance": fields, "lifecycle": fields, "background": fields, "cost": 98126731})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(result)
	if err != nil || bytes.Contains(raw, []byte("98126731")) {
		t.Fatal("finance in diagnostics", err)
	}
}
