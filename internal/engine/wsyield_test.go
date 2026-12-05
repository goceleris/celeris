package engine

import "testing"

func TestParseWSYieldOnlyOneTurnsItOn(t *testing.T) {
	for v, want := range map[string]bool{
		"": false, "0": false, "1": true, "2": false, "true": false, "on": false,
		" 1": false, "1 ": false, "-1": false, "01": false,
	} {
		if got := ParseWSYield(v); got != want {
			t.Errorf("ParseWSYield(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestWSYieldFromEnvIsOffByDefault(t *testing.T) {
	t.Setenv(WSYieldEnv, "")
	if WSYieldFromEnv() {
		t.Fatal("unset CELERIS_WS_YIELD must mean off")
	}
	t.Setenv(WSYieldEnv, "0")
	if WSYieldFromEnv() {
		t.Fatal("CELERIS_WS_YIELD=0 must mean off")
	}
	t.Setenv(WSYieldEnv, "1")
	if !WSYieldFromEnv() {
		t.Fatal("CELERIS_WS_YIELD=1 must mean on")
	}
}
