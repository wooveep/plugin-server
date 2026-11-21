package streamusage

import (
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/proxytest"
)

func TestStreamObservationRoundTripAndValidation(t *testing.T) {
	host, reset := proxytest.NewHostEmulator(proxytest.NewEmulatorOption())
	defer reset()
	if _, ok := ReadStream(); ok {
		t.Fatal("empty property produced stream observation")
	}
	want := StreamObservation{
		CallID:       "call-stream-1",
		Model:        "gpt-4o",
		Input:        300,
		Output:       42,
		ObservedAtMS: 1700000000123,
	}
	if err := PublishStream(want); err != nil {
		t.Fatal(err)
	}
	got, ok := ReadStream()
	if !ok || got != want {
		t.Fatalf("got (%+v, %v), want (%+v, true)", got, ok, want)
	}
	if err := ClearStream(); err != nil {
		t.Fatal(err)
	}
	if _, ok := ReadStream(); ok {
		t.Fatal("cleared stream observation remained readable")
	}
	for _, bad := range []string{
		`{"version":"1","call_id":"","input":"1","output":"2","observed_at_ms":1}`,
		`{"version":"1","call_id":"x","input":"-1","output":"2","observed_at_ms":1}`,
		`{"version":"1","call_id":"x","input":"1","output":"2","observed_at_ms":-1}`,
		`{"version":"2","call_id":"x","input":"1","output":"2","observed_at_ms":1}`,
	} {
		_ = host.SetProperty([]string{StreamProperty}, []byte(bad))
		if _, ok := ReadStream(); ok {
			t.Fatalf("invalid stream observation accepted: %s", bad)
		}
	}
}

func TestLogicalInputRoundTripAndValidation(t *testing.T) {
	_, reset := proxytest.NewHostEmulator(proxytest.NewEmulatorOption())
	defer reset()
	if _, ok := ReadLogicalInput(); ok {
		t.Fatal("empty property produced logical input")
	}
	if err := PublishLogicalInput(2048); err != nil {
		t.Fatal(err)
	}
	got, ok := ReadLogicalInput()
	if !ok || got != 2048 {
		t.Fatalf("got (%d, %v), want (2048, true)", got, ok)
	}
	if err := ClearLogicalInput(); err != nil {
		t.Fatal(err)
	}
	if _, ok := ReadLogicalInput(); ok {
		t.Fatal("cleared logical input remained readable")
	}
}
