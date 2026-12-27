package main

import "testing"

func TestDecodeSetupDatabaseForwardProbeDTOIsExactAndRedacted(t *testing.T) {
	version, ok := decodeSetupDatabaseForwardProbeDTO([]byte("{\"version\":1,\"status\":\"completed\",\"schema_version\":46}\n"))
	if !ok || version != 46 {
		t.Fatalf("valid forward probe = %d, %v", version, ok)
	}
	for _, value := range [][]byte{
		[]byte("{\"version\":1,\"status\":\"completed\",\"schema_version\":46,\"error\":\"private\"}\n"),
		[]byte("{\"version\":1,\"status\":\"failed\",\"schema_version\":46}\n"),
		[]byte("{\"version\":1,\"status\":\"completed\",\"schema_version\":0}\n"),
		[]byte("{\"version\":1,\"status\":\"completed\",\"schema_version\":46}"),
	} {
		if _, ok := decodeSetupDatabaseForwardProbeDTO(value); ok {
			t.Fatalf("accepted non-closed probe output %q", value)
		}
	}
}
