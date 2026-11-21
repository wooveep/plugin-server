// Package streamusage carries incremental upstream stream token observations and
// pre-replacement logical input baselines across request filters via FilterState.
package streamusage

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/wasm-go/pkg/ai/mfjson"
)

// StreamProperty carries incremental upstream stream token observations
// published before downstream pacing or terminal delivery.
const StreamProperty = "modelfusion.stream.usage.v1"

// LogicalInputProperty carries the pre-replacement logical input token estimate
// (canonical decimal non-negative integer string) so provider cache resource
// substitution (e.g. Gemini cachedContents) or retries never lose the logical input baseline.
const LogicalInputProperty = "modelfusion.logical_input_tokens.v1"

const maxBytes = 2048

// StreamObservation carries cumulative observed/estimated token counts for an
// active upstream stream along with the gateway arrival timestamp.
type StreamObservation struct {
	CallID       string
	Model        string
	Input        int64
	Output       int64
	ObservedAtMS int64
}

type wireStreamObservation struct {
	Version      string `json:"version"`
	CallID       string `json:"call_id"`
	Model        string `json:"model,omitempty"`
	Input        string `json:"input"`
	Output       string `json:"output"`
	ObservedAtMS int64  `json:"observed_at_ms"`
}

// ClearStream invalidates any earlier incremental stream observation.
func ClearStream() error { return proxywasm.SetProperty([]string{StreamProperty}, []byte("{}")) }

// PublishStream records cumulative incremental stream usage in request-local FilterState.
func PublishStream(obs StreamObservation) error {
	if obs.CallID == "" || len(obs.CallID) > 256 || len(obs.Model) > 256 ||
		obs.Input < 0 || obs.Output < 0 || obs.ObservedAtMS < 0 ||
		obs.Input > int64(^uint64(0)>>1)-obs.Output {
		return errors.New("stream usage observation is outside its bounded contract")
	}
	raw, err := json.Marshal(wireStreamObservation{
		Version:      "1",
		CallID:       obs.CallID,
		Model:        obs.Model,
		Input:        strconv.FormatInt(obs.Input, 10),
		Output:       strconv.FormatInt(obs.Output, 10),
		ObservedAtMS: obs.ObservedAtMS,
	})
	if err != nil || len(raw) > maxBytes {
		return errors.New("stream usage observation exceeds its bounded contract")
	}
	return proxywasm.SetProperty([]string{StreamProperty}, raw)
}

// ReadStream reads the latest incremental upstream stream observation from FilterState.
func ReadStream() (StreamObservation, bool) {
	raw, err := proxywasm.GetProperty([]string{StreamProperty})
	if err != nil || len(raw) == 0 || len(raw) > maxBytes {
		return StreamObservation{}, false
	}
	exact, err := mfjson.Canonicalize(raw)
	if err != nil {
		return StreamObservation{}, false
	}
	var w wireStreamObservation
	d := json.NewDecoder(bytes.NewReader(exact))
	d.DisallowUnknownFields()
	if d.Decode(&w) != nil {
		return StreamObservation{}, false
	}
	if w.Version != "1" || w.CallID == "" || len(w.CallID) > 256 || len(w.Model) > 256 || w.ObservedAtMS < 0 {
		return StreamObservation{}, false
	}
	parseNonNeg := func(v string) (int64, bool) {
		n, err := strconv.ParseInt(v, 10, 64)
		return n, err == nil && n >= 0 && strconv.FormatInt(n, 10) == v
	}
	in, ok := parseNonNeg(w.Input)
	if !ok {
		return StreamObservation{}, false
	}
	out, ok := parseNonNeg(w.Output)
	if !ok || in > int64(^uint64(0)>>1)-out {
		return StreamObservation{}, false
	}
	return StreamObservation{
		CallID:       w.CallID,
		Model:        w.Model,
		Input:        in,
		Output:       out,
		ObservedAtMS: w.ObservedAtMS,
	}, true
}

// ClearLogicalInput invalidates any earlier pre-replacement logical input estimate.
func ClearLogicalInput() error {
	return proxywasm.SetProperty([]string{LogicalInputProperty}, []byte("0"))
}

// PublishLogicalInput records a pre-replacement logical input token estimate in FilterState
// as a canonical decimal integer string.
func PublishLogicalInput(input int64) error {
	if input < 0 {
		return errors.New("logical input observation is outside its bounded contract")
	}
	return proxywasm.SetProperty([]string{LogicalInputProperty}, []byte(strconv.FormatInt(input, 10)))
}

// ReadLogicalInput reads a pre-replacement logical input token estimate from FilterState.
func ReadLogicalInput() (int64, bool) {
	raw, err := proxywasm.GetProperty([]string{LogicalInputProperty})
	if err != nil || len(raw) == 0 || len(raw) > 32 {
		return 0, false
	}
	s := string(raw)
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != s {
		return 0, false
	}
	return n, true
}
