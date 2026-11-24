// Package bodybasis captures the original JSON request before gateway rewrites.
package bodybasis

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/higress-group/wasm-go/pkg/ai/mfjson"
)

const (
	DigestHeader      = "x-modelfusion-original-body-digest"
	PublicModelHeader = "x-modelfusion-original-public-model"
	MaxBodyBytes      = 32 << 20
)

// Snapshot holds values, not aliases of the body or a mutable header map.
// Its headers are trustworthy only when a gateway stage has cleared client
// values and captured the original body before any rewrite.
type Snapshot struct {
	digest      string
	publicModel string
}

// HeaderNames returns the reserved request headers.
func HeaderNames() [2]string {
	return [2]string{DigestHeader, PublicModelHeader}
}

// DigestBytes hashes the received bytes without parsing or reserializing them.
func DigestBytes(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ValidateModel checks the string can also be carried intact in a header.
func ValidateModel(model string) error {
	if !utf8.ValidString(model) || strings.TrimSpace(model) == "" {
		return errors.New("model must be a nonblank UTF-8 string")
	}
	for _, r := range model {
		if r < 0x20 || r == 0x7f {
			return errors.New("model contains a header control character")
		}
	}
	return nil
}

// Capture captures the original root model and body digest. Requests within
// mfjson.MaxInputBytes (1 MiB) use mf-json.v1 canonicalization; larger requests
// up to MaxBodyBytes (32 MiB) are validated via mfjson.ValidateRuntimeBody and
// digested over their raw bytes to avoid multi-megabyte re-encoding overhead.
func Capture(raw []byte) (Snapshot, error) {
	var (
		parseSource []byte
		digest      string
	)
	if len(raw) <= mfjson.MaxInputBytes {
		canonical, err := mfjson.Canonicalize(raw)
		if err != nil {
			return Snapshot{}, err
		}
		if canonical[0] != '{' {
			return Snapshot{}, errors.New("request must be a JSON object")
		}
		parseSource = canonical
		digest = DigestBytes(canonical)
	} else {
		if err := mfjson.ValidateRuntimeBody(raw, MaxBodyBytes); err != nil {
			return Snapshot{}, err
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return Snapshot{}, errors.New("request must be a JSON object")
		}
		parseSource = raw
		digest = DigestBytes(raw)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(parseSource, &object); err != nil {
		return Snapshot{}, errors.New("invalid JSON object")
	}
	var model string
	if err := json.Unmarshal(object["model"], &model); err != nil {
		return Snapshot{}, errors.New("model must be a string")
	}
	if err := ValidateModel(model); err != nil {
		return Snapshot{}, err
	}
	return Snapshot{digest: digest, publicModel: model}, nil
}

// Read validates exactly one occurrence of each reserved header. It does not
// authenticate their origin; the caller must enforce the gateway capture order.
func Read(headers [][2]string) (Snapshot, error) {
	var snapshot Snapshot
	var digests, models int
	for _, header := range headers {
		switch {
		case strings.EqualFold(header[0], DigestHeader):
			digests++
			snapshot.digest = header[1]
		case strings.EqualFold(header[0], PublicModelHeader):
			models++
			snapshot.publicModel = header[1]
		}
	}
	if digests != 1 || models != 1 {
		return Snapshot{}, errors.New("body basis requires exactly one digest and public model")
	}
	if err := snapshot.Validate(); err != nil {
		return Snapshot{}, err
	}
	return snapshot, nil
}

func (s Snapshot) Digest() string { return s.digest }

func (s Snapshot) PublicModel() string { return s.publicModel }

// Validate requires the canonical sha256 representation and a header-safe model.
func (s Snapshot) Validate() error {
	const prefix = "sha256:"
	if len(s.digest) != len(prefix)+sha256.Size*2 || !strings.HasPrefix(s.digest, prefix) {
		return errors.New("body digest must be canonical sha256")
	}
	for _, c := range s.digest[len(prefix):] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return errors.New("body digest must use lowercase hexadecimal")
		}
	}
	return ValidateModel(s.publicModel)
}

// Headers returns a new slice; mutating it cannot change the snapshot.
func (s Snapshot) Headers() [][2]string {
	return [][2]string{{DigestHeader, s.digest}, {PublicModelHeader, s.publicModel}}
}
