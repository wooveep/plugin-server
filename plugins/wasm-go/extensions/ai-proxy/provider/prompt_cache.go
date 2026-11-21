package provider

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/ai/tokenestimate"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// PromptCacheMechanism classifies how a supplier exposes explicit prompt caching.
type PromptCacheMechanism string

const (
	PromptCacheNone                PromptCacheMechanism = ""
	PromptCacheInRequestBreakpoint PromptCacheMechanism = "in_request_breakpoint"
	PromptCacheIndependentResource PromptCacheMechanism = "independent_resource"
)

// PromptCacheTargetInput carries the frozen supplier, endpoint, region, model,
// and outbound protocol metadata needed to resolve explicit prompt-cache support.
type PromptCacheTargetInput struct {
	Supplier              string
	Authority             string
	Host                  string
	RegionEndpointRef     string
	Model                 string
	WireFormat            WireFormat
	UpstreamProtocol      string
	ExplicitRegion        string
	ExplicitMechanism     PromptCacheMechanism
	ExplicitMinPrefix     int64
	ExplicitTTL           time.Duration
}

// PromptCacheCapability describes a verified explicit prompt-cache configuration
// for one selected target attempt.
type PromptCacheCapability struct {
	Supported       bool
	Mechanism       PromptCacheMechanism
	MinPrefixTokens int64
	DefaultTTL      time.Duration
	Provider        string
	Region          string
	WireFormat      WireFormat
	Model           string
}

const (
	defaultPromptCacheTTL       = 5 * time.Minute
	defaultOpenAIPromptCacheTTL = 30 * time.Minute

	// Bounded SharedData shard table for cross-worker independent cache resources
	// (e.g. Gemini cachedContents). Keeps Envoy SharedData strictly bounded in
	// both key count and total entries while pruning expired entries on read/write.
	PromptCacheSharedShardCount     = 16
	PromptCacheSharedMaxPerShard    = 64
	PromptCacheSharedShardKeyPrefix = "modelfusion:prompt_cache:v1:shard:"
	PromptCacheRedisKeyPrefix       = "modelfusion:prompt_cache:v1:"
	promptCacheSharedCASRetries     = 4
	maxPromptCacheMemoryEntries     = 1024
)

// PromptCacheResourceEntry stores an independent supplier cache resource name and expiry.
type PromptCacheResourceEntry struct {
	ResourceName string
	ExpiresAt    time.Time
}

type promptCacheResourceWireEntry struct {
	ResourceName      string `json:"resource_name"`
	ExpiresAtUnixNano int64  `json:"expires_at_unix_nano"`
}

// PromptCacheResourceStore is a bounded per-worker in-memory cache for
// independent supplier prompt-cache resources.
type PromptCacheResourceStore struct {
	mu      sync.Mutex
	entries map[string]PromptCacheResourceEntry
}

// NewPromptCacheResourceStore creates a new bounded per-worker resource store.
func NewPromptCacheResourceStore() *PromptCacheResourceStore {
	return &PromptCacheResourceStore{
		entries: make(map[string]PromptCacheResourceEntry),
	}
}

func (s *PromptCacheResourceStore) Get(key string, now time.Time) (PromptCacheResourceEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[key]
	if !ok {
		return PromptCacheResourceEntry{}, false
	}
	if !now.Before(entry.ExpiresAt) {
		delete(s.entries, key)
		return PromptCacheResourceEntry{}, false
	}
	return entry, true
}

func (s *PromptCacheResourceStore) Put(key string, entry PromptCacheResourceEntry, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.entries) >= maxPromptCacheMemoryEntries {
		for k, v := range s.entries {
			if !now.Before(v.ExpiresAt) {
				delete(s.entries, k)
			}
		}
		if len(s.entries) >= maxPromptCacheMemoryEntries {
			var oldestKey string
			var oldestExp time.Time
			for k, v := range s.entries {
				if oldestKey == "" || v.ExpiresAt.Before(oldestExp) || (v.ExpiresAt.Equal(oldestExp) && k < oldestKey) {
					oldestKey = k
					oldestExp = v.ExpiresAt
				}
			}
			if oldestKey != "" {
				delete(s.entries, oldestKey)
			}
		}
	}
	s.entries[key] = entry
}

func (s *PromptCacheResourceStore) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = make(map[string]PromptCacheResourceEntry)
}

// EncodePromptCacheResourceEntry encodes a single cache resource entry for Redis storage.
func EncodePromptCacheResourceEntry(entry PromptCacheResourceEntry) ([]byte, error) {
	return json.Marshal(promptCacheResourceWireEntry{
		ResourceName:      entry.ResourceName,
		ExpiresAtUnixNano: entry.ExpiresAt.UTC().UnixNano(),
	})
}

// DecodePromptCacheResourceEntry decodes a single cache resource entry and validates expiry.
func DecodePromptCacheResourceEntry(raw []byte, now time.Time) (PromptCacheResourceEntry, bool) {
	if len(raw) == 0 {
		return PromptCacheResourceEntry{}, false
	}
	var wire promptCacheResourceWireEntry
	if err := json.Unmarshal(raw, &wire); err != nil {
		return PromptCacheResourceEntry{}, false
	}
	name := strings.TrimSpace(wire.ResourceName)
	if name == "" || wire.ExpiresAtUnixNano <= 0 {
		return PromptCacheResourceEntry{}, false
	}
	expiresAt := time.Unix(0, wire.ExpiresAtUnixNano).UTC()
	if !now.Before(expiresAt) {
		return PromptCacheResourceEntry{}, false
	}
	return PromptCacheResourceEntry{
		ResourceName: name,
		ExpiresAt:    expiresAt,
	}, true
}

// PromptCacheSharedShardKey maps a scopeKey onto a fixed bounded shard key in Envoy SharedData.
func PromptCacheSharedShardKey(scopeKey string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(scopeKey))
	return PromptCacheSharedShardKeyPrefix + strconv.Itoa(int(h.Sum32()%PromptCacheSharedShardCount))
}

func pruneExpiredSharedShard(shard map[string]promptCacheResourceWireEntry, now time.Time) bool {
	removed := false
	for k, v := range shard {
		if strings.TrimSpace(v.ResourceName) == "" || v.ExpiresAtUnixNano <= 0 || !now.Before(time.Unix(0, v.ExpiresAtUnixNano).UTC()) {
			delete(shard, k)
			removed = true
		}
	}
	return removed
}

// GetSharedPromptCacheResource reads scopeKey from the bounded Envoy SharedData shard table
// and lazily prunes expired entries encountered in that shard.
func GetSharedPromptCacheResource(scopeKey string, now time.Time) (PromptCacheResourceEntry, bool) {
	shardKey := PromptCacheSharedShardKey(scopeKey)
	data, cas, err := proxywasm.GetSharedData(shardKey)
	if err != nil || len(data) == 0 {
		return PromptCacheResourceEntry{}, false
	}
	var shard map[string]promptCacheResourceWireEntry
	if err := json.Unmarshal(data, &shard); err != nil || len(shard) == 0 {
		return PromptCacheResourceEntry{}, false
	}
	wire, ok := shard[scopeKey]
	if !ok {
		return PromptCacheResourceEntry{}, false
	}
	name := strings.TrimSpace(wire.ResourceName)
	expiresAt := time.Unix(0, wire.ExpiresAtUnixNano).UTC()
	if name == "" || wire.ExpiresAtUnixNano <= 0 || !now.Before(expiresAt) {
		if pruneExpiredSharedShard(shard, now) {
			if updated, marshalErr := json.Marshal(shard); marshalErr == nil {
				_ = proxywasm.SetSharedData(shardKey, updated, cas)
			}
		}
		return PromptCacheResourceEntry{}, false
	}
	return PromptCacheResourceEntry{
		ResourceName: name,
		ExpiresAt:    expiresAt,
	}, true
}

// PutSharedPromptCacheResource writes scopeKey into the bounded Envoy SharedData shard table,
// pruning all expired entries in the shard and evicting soonest-to-expire entries when over capacity.
func PutSharedPromptCacheResource(scopeKey string, entry PromptCacheResourceEntry, now time.Time) {
	name := strings.TrimSpace(entry.ResourceName)
	if name == "" || !now.Before(entry.ExpiresAt) {
		return
	}
	shardKey := PromptCacheSharedShardKey(scopeKey)
	for range promptCacheSharedCASRetries {
		data, cas, getErr := proxywasm.GetSharedData(shardKey)
		if getErr != nil && !errors.Is(getErr, types.ErrorStatusNotFound) {
			return
		}
		shard := make(map[string]promptCacheResourceWireEntry)
		if len(data) > 0 {
			_ = json.Unmarshal(data, &shard)
		}
		pruneExpiredSharedShard(shard, now)
		delete(shard, scopeKey)
		for len(shard) >= PromptCacheSharedMaxPerShard {
			var oldestKey string
			var oldestExp int64
			for k, v := range shard {
				if oldestKey == "" || v.ExpiresAtUnixNano < oldestExp || (v.ExpiresAtUnixNano == oldestExp && k < oldestKey) {
					oldestKey = k
					oldestExp = v.ExpiresAtUnixNano
				}
			}
			if oldestKey == "" {
				break
			}
			delete(shard, oldestKey)
		}
		shard[scopeKey] = promptCacheResourceWireEntry{
			ResourceName:      name,
			ExpiresAtUnixNano: entry.ExpiresAt.UTC().UnixNano(),
		}
		payload, marshalErr := json.Marshal(shard)
		if marshalErr != nil {
			return
		}
		setErr := proxywasm.SetSharedData(shardKey, payload, cas)
		if setErr == nil || !errors.Is(setErr, types.ErrorStatusCasMismatch) {
			return
		}
	}
}

// ResolvePromptCacheCapability matches the actual provider, endpoint/region,
// model, and outbound protocol against the verified explicit-cache capability table.
// Unknown or implicit-only targets return Supported=false so callers fall back
// to normal generation.
func ResolvePromptCacheCapability(input PromptCacheTargetInput) PromptCacheCapability {
	supplier := strings.ToLower(strings.TrimSpace(input.Supplier))
	model := strings.TrimSpace(input.Model)
	modelLower := strings.ToLower(model)
	wireFormat := resolvePromptCacheWireFormat(input.WireFormat, input.UpstreamProtocol, supplier)
	if supplier == "" || modelLower == "" || !wireFormat.Valid() {
		return PromptCacheCapability{}
	}

	host := normalizeEndpointHost(input.Host)
	if host == "" {
		host = normalizeEndpointHost(input.Authority)
	}
	regionHint := strings.ToLower(strings.TrimSpace(input.ExplicitRegion))
	if regionHint == "" {
		regionHint = strings.ToLower(strings.TrimSpace(input.RegionEndpointRef))
	}

	// Bailian Responses uses x-dashscope-session-cache (Session cache, default off)
	// rather than input[].content[].cache_control. Until two-independent-request
	// prefix reuse is verified for Bailian Responses, fall back to normal generation.
	if supplier == providerTypeQwen && wireFormat == WireOpenAIResponses {
		return PromptCacheCapability{}
	}

	// Explicit verified capability propagated from Console takes precedence when
	// mechanism and minimum prefix threshold are explicitly provided.
	if input.ExplicitMechanism != PromptCacheNone && input.ExplicitMinPrefix > 0 {
		if input.ExplicitMechanism == PromptCacheInRequestBreakpoint && resolveInRequestMarkerFormat(supplier, wireFormat) == promptCacheMarkerNone {
			return PromptCacheCapability{}
		}
		ttl := input.ExplicitTTL
		if ttl <= 0 {
			if supplier == providerTypeOpenAI && (wireFormat == WireOpenAIResponses || wireFormat == WireChatCompletions) {
				ttl = defaultOpenAIPromptCacheTTL
			} else {
				ttl = defaultPromptCacheTTL
			}
		}
		return PromptCacheCapability{
			Supported:       true,
			Mechanism:       input.ExplicitMechanism,
			MinPrefixTokens: input.ExplicitMinPrefix,
			DefaultTTL:      ttl,
			Provider:        supplier,
			Region:          regionHint,
			WireFormat:      wireFormat,
			Model:           model,
		}
	}

	applyExplicitOverrides := func(cap PromptCacheCapability) PromptCacheCapability {
		if input.ExplicitMinPrefix > 0 {
			cap.MinPrefixTokens = input.ExplicitMinPrefix
		}
		if input.ExplicitTTL > 0 {
			cap.DefaultTTL = input.ExplicitTTL
		}
		return cap
	}

	switch supplier {
	case providerTypeOpenAI:
		if wireFormat != WireOpenAIResponses && wireFormat != WireChatCompletions {
			return PromptCacheCapability{}
		}
		if host != "" && host != defaultOpenaiDomain {
			return PromptCacheCapability{}
		}
		if !isVerifiedOpenAIExplicitCacheModel(modelLower) {
			return PromptCacheCapability{}
		}
		return applyExplicitOverrides(PromptCacheCapability{
			Supported:       true,
			Mechanism:       PromptCacheInRequestBreakpoint,
			MinPrefixTokens: 1024,
			DefaultTTL:      defaultOpenAIPromptCacheTTL,
			Provider:        providerTypeOpenAI,
			Region:          regionHint,
			WireFormat:      wireFormat,
			Model:           model,
		})

	case providerTypeQwen:
		switch wireFormat {
		case WireChatCompletions, WireAnthropicMessages, WireDashScopeText, WireDashScopeMultimodal:
		default:
			return PromptCacheCapability{}
		}
		if !isBailianBeijingRegion(host, regionHint) || !isVerifiedBailianCacheModel(modelLower) {
			return PromptCacheCapability{}
		}
		return applyExplicitOverrides(PromptCacheCapability{
			Supported:       true,
			Mechanism:       PromptCacheInRequestBreakpoint,
			MinPrefixTokens: 1024,
			DefaultTTL:      defaultPromptCacheTTL,
			Provider:        providerTypeQwen,
			Region:          "cn-beijing",
			WireFormat:      wireFormat,
			Model:           model,
		})

	case providerTypeClaude, "anthropic":
		if wireFormat != WireAnthropicMessages {
			return PromptCacheCapability{}
		}
		if host != "" && host != claudeDomain {
			return PromptCacheCapability{}
		}
		minTokens, ok := verifiedClaudeCacheMinTokens(modelLower)
		if !ok {
			return PromptCacheCapability{}
		}
		return applyExplicitOverrides(PromptCacheCapability{
			Supported:       true,
			Mechanism:       PromptCacheInRequestBreakpoint,
			MinPrefixTokens: minTokens,
			DefaultTTL:      defaultPromptCacheTTL,
			Provider:        providerTypeClaude,
			Region:          regionHint,
			WireFormat:      wireFormat,
			Model:           model,
		})

	case providerTypeGemini, "google":
		if wireFormat != WireGeminiGenerateContent {
			return PromptCacheCapability{}
		}
		if host != "" && host != geminiDomain {
			return PromptCacheCapability{}
		}
		minTokens, ok := verifiedGeminiCacheMinTokens(modelLower)
		if !ok {
			return PromptCacheCapability{}
		}
		return applyExplicitOverrides(PromptCacheCapability{
			Supported:       true,
			Mechanism:       PromptCacheIndependentResource,
			MinPrefixTokens: minTokens,
			DefaultTTL:      defaultPromptCacheTTL,
			Provider:        providerTypeGemini,
			Region:          regionHint,
			WireFormat:      wireFormat,
			Model:           model,
		})

	default:
		// DeepSeek, Azure, Moonshot, ZhipuAI, Generic, and unknown targets
		// are implicit-only or unverified and must fall back to normal generation.
		return PromptCacheCapability{}
	}
}

func resolvePromptCacheWireFormat(wire WireFormat, upstreamProtocol, supplier string) WireFormat {
	if wire.Valid() {
		return wire
	}
	switch strings.ToLower(strings.TrimSpace(upstreamProtocol)) {
	case "openai_chat":
		if supplier == providerTypeGemini || supplier == "google" {
			return WireGeminiGenerateContent
		}
		return WireChatCompletions
	case "openai_responses":
		return WireOpenAIResponses
	case "anthropic_messages":
		return WireAnthropicMessages
	case "dashscope_text":
		return WireDashScopeText
	case "dashscope_multimodal":
		return WireDashScopeMultimodal
	case "gemini_generate_content":
		return WireGeminiGenerateContent
	default:
		return ""
	}
}

func normalizeEndpointHost(raw string) string {
	host := strings.ToLower(strings.TrimSpace(raw))
	if idx := strings.Index(host, "://"); idx >= 0 {
		host = host[idx+3:]
	}
	if idx := strings.IndexByte(host, '/'); idx >= 0 {
		host = host[:idx]
	}
	if idx := strings.IndexByte(host, ':'); idx >= 0 {
		host = host[:idx]
	}
	return strings.TrimSpace(host)
}

const bailianBeijingMaasDomain = "cn-beijing.maas.aliyuncs.com"

func isBailianBeijingRegion(host, regionHint string) bool {
	if host != "" {
		if host == qwenDefaultDomain || host == bailianBeijingMaasDomain {
			return true
		}
		if prefix, ok := strings.CutSuffix(host, "."+bailianBeijingMaasDomain); ok {
			return prefix != ""
		}
		if prefix, ok := strings.CutSuffix(host, "."+qwenDefaultDomain); ok {
			return prefix != "" && !strings.Contains(prefix, "-intl") && !strings.Contains(prefix, "-us")
		}
		return false
	}
	return strings.Contains(regionHint, "cn-beijing") || strings.Contains(regionHint, "beijing")
}

func isVerifiedOpenAIExplicitCacheModel(model string) bool {
	rest, ok := strings.CutPrefix(model, "gpt-")
	if !ok || rest == "" {
		return false
	}
	version := rest
	if dash := strings.IndexByte(version, '-'); dash >= 0 {
		version = version[:dash]
	}
	if version == "" {
		return false
	}
	majorStr, minorStr, hasDot := strings.Cut(version, ".")
	major, err := strconv.Atoi(majorStr)
	if err != nil {
		return false
	}
	if major >= 6 {
		return true
	}
	if major == 5 && hasDot {
		minor, err := strconv.Atoi(minorStr)
		return err == nil && minor >= 6
	}
	return false
}

func matchesPromptCacheModelFamily(model, family string) bool {
	return model == family || strings.HasPrefix(model, family+"-")
}

func isVerifiedBailianCacheModel(model string) bool {
	for _, family := range [...]string{
		"qwen-plus", "qwen-turbo", "qwen-flash", "qwen-long", "qwen-doc-turbo",
		"qwen-coder-plus", "qwen-coder-turbo",
		"qwen-vl-max", "qwen-vl-plus",
		"qwen3-max", "qwen3-plus", "qwen3-flash", "qwen3-coder-plus", "qwen3-coder-flash",
		"qwen3-vl-plus", "qwen3-vl-flash",
		"qwen3.5-plus", "qwen3.5-flash", "qwen3.6-plus", "qwen3.6-flash",
		"qwen3.7-max", "qwen3.7-plus", "qwen3.7-flash",
		"qwen3.8-max", "qwen3.8-plus", "qwen3.8-flash", "qwen3.8-omni-flash",
		"qwen4-max",
		"qwq-plus",
	} {
		if matchesPromptCacheModelFamily(model, family) {
			return true
		}
	}
	return false
}

func verifiedClaudeCacheMinTokens(model string) (int64, bool) {
	for _, family := range [...]string{"claude-opus-4-5", "claude-opus-4-6", "claude-haiku-4-5"} {
		if matchesPromptCacheModelFamily(model, family) {
			return 4096, true
		}
	}
	if matchesPromptCacheModelFamily(model, "claude-3-5-haiku") {
		return 2048, true
	}
	for _, family := range [...]string{
		"claude-sonnet-4", "claude-sonnet-4-5", "claude-sonnet-4-6",
		"claude-opus-4", "claude-opus-4-1",
		"claude-3-7-sonnet", "claude-3-5-sonnet", "claude-3-opus",
	} {
		if matchesPromptCacheModelFamily(model, family) {
			return 1024, true
		}
	}
	return 0, false
}

func isUnsupportedGeminiCacheModel(model string) bool {
	for _, prefix := range [...]string{"imagen", "veo", "embedding", "text-embedding"} {
		if strings.HasPrefix(model, prefix) {
			return true
		}
	}
	for _, marker := range [...]string{"-image", "-tts", "-audio", "-video", "-live"} {
		if strings.Contains(model, marker) {
			return true
		}
	}
	return false
}

func verifiedGeminiCacheMinTokens(model string) (int64, bool) {
	if isUnsupportedGeminiCacheModel(model) {
		return 0, false
	}
	if matchesPromptCacheModelFamily(model, "gemini-2.5-flash") || matchesPromptCacheModelFamily(model, "gemini-2.5-flash-lite") {
		return 1024, true
	}
	if matchesPromptCacheModelFamily(model, "gemini-2.5-pro") || strings.HasPrefix(model, "gemini-3") {
		return 2048, true
	}
	if matchesPromptCacheModelFamily(model, "gemini-2.0-flash") ||
		matchesPromptCacheModelFamily(model, "gemini-1.5-pro") ||
		matchesPromptCacheModelFamily(model, "gemini-1.5-flash") {
		return 4096, true
	}
	return 0, false
}

type promptCacheMarkerFormat int

const (
	promptCacheMarkerNone promptCacheMarkerFormat = iota
	promptCacheMarkerCacheControl
	promptCacheMarkerOpenAIBreakpoint
)

func resolveInRequestMarkerFormat(provider string, wireFormat WireFormat) promptCacheMarkerFormat {
	supplier := strings.ToLower(strings.TrimSpace(provider))
	switch wireFormat {
	case WireOpenAIResponses:
		if supplier == providerTypeOpenAI {
			return promptCacheMarkerOpenAIBreakpoint
		}
		return promptCacheMarkerNone
	case WireChatCompletions:
		if supplier == providerTypeOpenAI {
			return promptCacheMarkerOpenAIBreakpoint
		}
		return promptCacheMarkerCacheControl
	case WireDashScopeText, WireDashScopeMultimodal, WireAnthropicMessages:
		return promptCacheMarkerCacheControl
	default:
		return promptCacheMarkerNone
	}
}

func hasMessageCacheMarker(item gjson.Result, checkOpenAIBreakpoint bool) bool {
	if item.Get("cache_control.type").String() == "ephemeral" {
		return true
	}
	return checkOpenAIBreakpoint && item.Get("prompt_cache_breakpoint").IsObject()
}

// HasExplicitPromptCacheMarker reports whether body already specifies a valid
// client-supplied explicit cache breakpoint or independent cache resource reference.
func HasExplicitPromptCacheMarker(body []byte, wireFormat WireFormat) bool {
	return hasExplicitPromptCacheMarkerForFormat(body, wireFormat, wireFormat == WireOpenAIResponses || wireFormat == WireChatCompletions)
}

func hasExplicitPromptCacheMarkerForFormat(body []byte, wireFormat WireFormat, checkOpenAIBreakpoint bool) bool {
	parsed := gjson.ParseBytes(body)
	if !parsed.IsObject() {
		return false
	}
	if wireFormat == WireGeminiGenerateContent {
		return strings.TrimSpace(parsed.Get("cachedContent").String()) != ""
	}
	if strings.TrimSpace(parsed.Get("cachedContent").String()) != "" {
		return true
	}
	if wireFormat == WireAnthropicMessages {
		if parsed.Get("cache_control.type").String() == "ephemeral" {
			return true
		}
		for _, path := range [...]string{"system", "tools"} {
			for _, item := range parsed.Get(path).Array() {
				if item.Get("cache_control.type").String() == "ephemeral" {
					return true
				}
			}
		}
	}
	if wireFormat == WireOpenAIResponses {
		if parsed.Get("cache_control.type").String() == "ephemeral" {
			return true
		}
		if input := parsed.Get("input"); input.IsArray() {
			for _, item := range input.Array() {
				if hasMessageCacheMarker(item, checkOpenAIBreakpoint) {
					return true
				}
				if content := item.Get("content"); content.IsArray() {
					for _, block := range content.Array() {
						if hasMessageCacheMarker(block, checkOpenAIBreakpoint) {
							return true
						}
					}
				}
			}
		}
	}
	for _, path := range [...]string{"messages", "input.messages"} {
		for _, msg := range parsed.Get(path).Array() {
			if hasMessageCacheMarker(msg, checkOpenAIBreakpoint) {
				return true
			}
			for _, block := range msg.Get("content").Array() {
				if hasMessageCacheMarker(block, checkOpenAIBreakpoint) {
					return true
				}
				if wireFormat == WireAnthropicMessages {
					if nested := block.Get("content"); nested.IsArray() {
						for _, sub := range nested.Array() {
							if sub.Get("cache_control.type").String() == "ephemeral" {
								return true
							}
						}
					}
				}
			}
		}
	}
	return false
}

// StripExplicitPromptCacheFields removes client-supplied explicit prompt cache
// fields from an outbound request body when the target upstream does not support
// explicit cache writes.
//
// Copy-on-write: returns the original body slice with stripped=false when no
// explicit cache fields are present, and never mutates body in place.
func StripExplicitPromptCacheFields(wireFormat WireFormat, body []byte) ([]byte, bool, error) {
	if len(body) == 0 {
		return body, false, nil
	}
	parsed := gjson.ParseBytes(body)
	if !parsed.IsObject() {
		return body, false, nil
	}

	var paths []string
	appendIfExists := func(parent gjson.Result, path, key string) {
		if parent.Get(key).Exists() {
			paths = append(paths, path)
		}
	}

	switch wireFormat {
	case WireGeminiGenerateContent:
		appendIfExists(parsed, "cachedContent", "cachedContent")
		appendIfExists(parsed, "cached_content", "cached_content")

	case WireChatCompletions:
		appendIfExists(parsed, "cache_control", "cache_control")
		appendIfExists(parsed, "prompt_cache_breakpoint", "prompt_cache_breakpoint")
		appendIfExists(parsed, "prompt_cache_options", "prompt_cache_options")
		collectArrayFieldPaths(&paths, parsed, "tools", "cache_control")
		collectMessageCacheFieldPaths(&paths, parsed, "messages", true, false)

	case WireOpenAIResponses:
		appendIfExists(parsed, "cache_control", "cache_control")
		appendIfExists(parsed, "prompt_cache_breakpoint", "prompt_cache_breakpoint")
		appendIfExists(parsed, "prompt_cache_options", "prompt_cache_options")
		collectArrayFieldPaths(&paths, parsed, "tools", "cache_control")
		collectMessageCacheFieldPaths(&paths, parsed, "input", true, false)

	case WireAnthropicMessages:
		appendIfExists(parsed, "cache_control", "cache_control")
		collectArrayFieldPaths(&paths, parsed, "system", "cache_control")
		collectArrayFieldPaths(&paths, parsed, "tools", "cache_control")
		collectMessageCacheFieldPaths(&paths, parsed, "messages", false, true)

	case WireDashScopeText, WireDashScopeMultimodal:
		appendIfExists(parsed, "cache_control", "cache_control")
		collectArrayFieldPaths(&paths, parsed, "parameters.tools", "cache_control")
		collectMessageCacheFieldPaths(&paths, parsed, "input.messages", false, false)

	default:
		appendIfExists(parsed, "cachedContent", "cachedContent")
		appendIfExists(parsed, "cached_content", "cached_content")
		appendIfExists(parsed, "cache_control", "cache_control")
		appendIfExists(parsed, "prompt_cache_breakpoint", "prompt_cache_breakpoint")
		appendIfExists(parsed, "prompt_cache_options", "prompt_cache_options")
		collectArrayFieldPaths(&paths, parsed, "system", "cache_control")
		collectArrayFieldPaths(&paths, parsed, "tools", "cache_control")
		collectArrayFieldPaths(&paths, parsed, "parameters.tools", "cache_control")
		collectMessageCacheFieldPaths(&paths, parsed, "messages", true, true)
		collectMessageCacheFieldPaths(&paths, parsed, "input.messages", false, false)
		collectMessageCacheFieldPaths(&paths, parsed, "input", true, false)
	}

	if len(paths) == 0 {
		return body, false, nil
	}
	out := bytes.Clone(body)
	var err error
	for _, p := range paths {
		out, err = sjson.DeleteBytes(out, p)
		if err != nil {
			return body, false, err
		}
	}
	return out, true, nil
}

func collectArrayFieldPaths(paths *[]string, root gjson.Result, arrayPath, field string) {
	arr := root.Get(arrayPath)
	if !arr.IsArray() {
		return
	}
	for i, item := range arr.Array() {
		if item.IsObject() && item.Get(field).Exists() {
			*paths = append(*paths, arrayPath+"."+strconv.Itoa(i)+"."+field)
		}
	}
}

func collectMessageCacheFieldPaths(paths *[]string, root gjson.Result, arrayPath string, includeOpenAIBreakpoint, includeNestedContent bool) {
	arr := root.Get(arrayPath)
	if !arr.IsArray() {
		return
	}
	for i, msg := range arr.Array() {
		if !msg.IsObject() {
			continue
		}
		prefix := arrayPath + "." + strconv.Itoa(i)
		if msg.Get("cache_control").Exists() {
			*paths = append(*paths, prefix+".cache_control")
		}
		if includeOpenAIBreakpoint && msg.Get("prompt_cache_breakpoint").Exists() {
			*paths = append(*paths, prefix+".prompt_cache_breakpoint")
		}
		content := msg.Get("content")
		if !content.IsArray() {
			continue
		}
		for j, block := range content.Array() {
			if !block.IsObject() {
				continue
			}
			blockPrefix := prefix + ".content." + strconv.Itoa(j)
			if block.Get("cache_control").Exists() {
				*paths = append(*paths, blockPrefix+".cache_control")
			}
			if includeOpenAIBreakpoint && block.Get("prompt_cache_breakpoint").Exists() {
				*paths = append(*paths, blockPrefix+".prompt_cache_breakpoint")
			}
			if includeNestedContent {
				nested := block.Get("content")
				if nested.IsArray() {
					for k, sub := range nested.Array() {
						if sub.IsObject() && sub.Get("cache_control").Exists() {
							*paths = append(*paths, blockPrefix+".content."+strconv.Itoa(k)+".cache_control")
						}
					}
				}
			}
		}
	}
}

// ApplyInRequestExplicitPromptCache inspects an outbound wire body for an
// in-request breakpoint target and injects a single ephemeral breakpoint at the
// last qualified stable block before the current dynamic user turn.
//
// It never mutates body in place and preserves any client-specified valid
// breakpoints or TTLs untouched.
func ApplyInRequestExplicitPromptCache(body []byte, cap PromptCacheCapability) ([]byte, bool, error) {
	if !cap.Supported || cap.Mechanism != PromptCacheInRequestBreakpoint || len(body) == 0 {
		return body, false, nil
	}
	markerFormat := resolveInRequestMarkerFormat(cap.Provider, cap.WireFormat)
	if markerFormat == promptCacheMarkerNone {
		return body, false, nil
	}
	if hasExplicitPromptCacheMarkerForFormat(body, cap.WireFormat, markerFormat == promptCacheMarkerOpenAIBreakpoint) {
		return body, false, nil
	}
	switch cap.WireFormat {
	case WireChatCompletions:
		return applyChatLikeExplicitBreakpoint(body, cap, "messages", "tools", markerFormat)
	case WireDashScopeText, WireDashScopeMultimodal:
		return applyChatLikeExplicitBreakpoint(body, cap, "input.messages", "parameters.tools", markerFormat)
	case WireAnthropicMessages:
		return applyAnthropicExplicitBreakpoint(body, cap)
	case WireOpenAIResponses:
		return applyOpenAIResponsesExplicitBreakpoint(body, cap)
	default:
		return body, false, nil
	}
}

func estimatePrefixTokens(model string, parts []string) (int64, error) {
	if len(parts) == 0 {
		return 0, nil
	}
	return tokenestimate.Count(model, strings.Join(parts, "\n"))
}

func collectMessageText(msg gjson.Result) string {
	content := msg.Get("content")
	if content.Type == gjson.String {
		return content.String()
	}
	if !content.IsArray() {
		return ""
	}
	var texts []string
	for _, block := range content.Array() {
		if t := block.Get("text"); t.Type == gjson.String && t.String() != "" {
			texts = append(texts, t.String())
		}
	}
	return strings.Join(texts, "\n")
}

func lastUserMessageIndex(messages []gjson.Result) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if strings.EqualFold(messages[i].Get("role").String(), roleUser) {
			return i
		}
	}
	return -1
}

type promptCacheControl struct {
	Type string `json:"type"`
	TTL  string `json:"ttl,omitempty"`
}

type promptCacheTextBlock struct {
	Type         string             `json:"type"`
	Text         string             `json:"text"`
	CacheControl promptCacheControl `json:"cache_control"`
}

type openAIResponsesPromptCacheBreakpoint struct {
	Mode string `json:"mode"`
	TTL  string `json:"ttl,omitempty"`
}

type openAIResponsesTextBlock struct {
	Type                  string                               `json:"type"`
	Text                  string                               `json:"text"`
	PromptCacheBreakpoint openAIResponsesPromptCacheBreakpoint `json:"prompt_cache_breakpoint"`
}

func resolveOpenAIBreakpointTTL(parsed gjson.Result, defaultTTL time.Duration) string {
	if reqTTL := parsed.Get("prompt_cache_options.ttl"); reqTTL.Type == gjson.String {
		switch strings.ToLower(strings.TrimSpace(reqTTL.String())) {
		case "30m":
			return "30m"
		case "12h":
			return "12h"
		}
	}
	if defaultTTL >= 12*time.Hour {
		return "12h"
	}
	return ""
}

func applyOpenAIResponsesExplicitBreakpoint(body []byte, cap PromptCacheCapability) ([]byte, bool, error) {
	parsed := gjson.ParseBytes(body)
	input := parsed.Get("input")
	if !input.IsArray() {
		return body, false, nil
	}
	items := input.Array()
	if len(items) == 0 {
		return body, false, nil
	}
	dynamicUserIdx := lastUserMessageIndex(items)
	if dynamicUserIdx < 0 {
		return body, false, nil
	}

	var prefixParts []string
	if instructions := parsed.Get("instructions"); instructions.Type == gjson.String && instructions.String() != "" {
		prefixParts = append(prefixParts, instructions.String())
	}
	if tools := parsed.Get("tools"); tools.Exists() && tools.IsArray() && len(tools.Array()) > 0 {
		prefixParts = append(prefixParts, tools.Raw)
	}

	targetItemIdx := -1
	targetBlockIdx := -1
	for i := 0; i < dynamicUserIdx; i++ {
		item := items[i]
		if text := collectMessageText(item); text != "" {
			prefixParts = append(prefixParts, text)
		}
		content := item.Get("content")
		if content.Type == gjson.String && content.String() != "" {
			targetItemIdx = i
			targetBlockIdx = -1
		} else if content.IsArray() {
			blocks := content.Array()
			for j := len(blocks) - 1; j >= 0; j-- {
				if isMarkableTextBlock(blocks[j]) {
					targetItemIdx = i
					targetBlockIdx = j
					break
				}
			}
		}
	}

	dynContent := items[dynamicUserIdx].Get("content")
	if dynContent.IsArray() {
		blocks := dynContent.Array()
		if lastTextIdx := lastMarkableTextBlockIndex(blocks); lastTextIdx > 0 {
			for j := 0; j < lastTextIdx; j++ {
				if t := blocks[j].Get("text"); t.Type == gjson.String && t.String() != "" {
					prefixParts = append(prefixParts, t.String())
				}
				if isMarkableTextBlock(blocks[j]) {
					targetItemIdx = dynamicUserIdx
					targetBlockIdx = j
				}
			}
		}
	}

	if targetItemIdx < 0 {
		return body, false, nil
	}

	tokens, err := estimatePrefixTokens(cap.Model, prefixParts)
	if err != nil || tokens < cap.MinPrefixTokens {
		return body, false, err
	}

	bp := openAIResponsesPromptCacheBreakpoint{
		Mode: "explicit",
		TTL:  resolveOpenAIBreakpointTTL(parsed, cap.DefaultTTL),
	}

	out := bytes.Clone(body)
	if targetBlockIdx < 0 {
		blockType := "input_text"
		if strings.EqualFold(items[targetItemIdx].Get("role").String(), roleAssistant) {
			blockType = "output_text"
		}
		replacement := []openAIResponsesTextBlock{
			{
				Type:                  blockType,
				Text:                  items[targetItemIdx].Get("content").String(),
				PromptCacheBreakpoint: bp,
			},
		}
		path := "input." + strconv.Itoa(targetItemIdx) + ".content"
		out, err = sjson.SetBytes(out, path, replacement)
		if err != nil {
			return body, false, err
		}
		return out, true, nil
	}

	path := "input." + strconv.Itoa(targetItemIdx) + ".content." + strconv.Itoa(targetBlockIdx) + ".prompt_cache_breakpoint"
	out, err = sjson.SetBytes(out, path, bp)
	if err != nil {
		return body, false, err
	}
	return out, true, nil
}

func applyChatLikeExplicitBreakpoint(body []byte, cap PromptCacheCapability, messagesPath, toolsPath string, markerFormat promptCacheMarkerFormat) ([]byte, bool, error) {
	parsed := gjson.ParseBytes(body)
	messages := parsed.Get(messagesPath).Array()
	if len(messages) == 0 {
		return body, false, nil
	}
	dynamicUserIdx := lastUserMessageIndex(messages)
	if dynamicUserIdx < 0 {
		return body, false, nil
	}

	var prefixParts []string
	if tools := parsed.Get(toolsPath); tools.Exists() && tools.IsArray() && len(tools.Array()) > 0 {
		prefixParts = append(prefixParts, tools.Raw)
	}

	// Candidate 1: last eligible block in messages strictly before dynamicUserIdx.
	// Candidate 2: if the dynamic user message itself has leading fixed document
	// blocks strictly before its final dynamic text block, mark the last such block.
	targetMsgIdx := -1
	targetBlockIdx := -1 // -1 means string content (will convert to 1-element text array)

	for i := 0; i < dynamicUserIdx; i++ {
		msg := messages[i]
		text := collectMessageText(msg)
		if text != "" {
			prefixParts = append(prefixParts, text)
		}
		content := msg.Get("content")
		if content.Type == gjson.String && content.String() != "" {
			targetMsgIdx = i
			targetBlockIdx = -1
		} else if content.IsArray() {
			blocks := content.Array()
			for j := len(blocks) - 1; j >= 0; j-- {
				if isMarkableTextBlock(blocks[j]) {
					targetMsgIdx = i
					targetBlockIdx = j
					break
				}
			}
		}
	}

	// Only treat blocks strictly before the final text block as fixed leading
	// documents; a lone text question followed by an image is dynamic, not stable.
	dynContent := messages[dynamicUserIdx].Get("content")
	if dynContent.IsArray() {
		blocks := dynContent.Array()
		if lastTextIdx := lastMarkableTextBlockIndex(blocks); lastTextIdx > 0 {
			for j := 0; j < lastTextIdx; j++ {
				if t := blocks[j].Get("text"); t.Type == gjson.String && t.String() != "" {
					prefixParts = append(prefixParts, t.String())
				}
				if isMarkableTextBlock(blocks[j]) {
					targetMsgIdx = dynamicUserIdx
					targetBlockIdx = j
				}
			}
		}
	}

	if targetMsgIdx < 0 {
		return body, false, nil
	}

	tokens, err := estimatePrefixTokens(cap.Model, prefixParts)
	if err != nil || tokens < cap.MinPrefixTokens {
		return body, false, err
	}

	out := bytes.Clone(body)
	if markerFormat == promptCacheMarkerOpenAIBreakpoint {
		bp := openAIResponsesPromptCacheBreakpoint{
			Mode: "explicit",
			TTL:  resolveOpenAIBreakpointTTL(parsed, cap.DefaultTTL),
		}
		if targetBlockIdx < 0 {
			text := messages[targetMsgIdx].Get("content").String()
			replacement := []openAIResponsesTextBlock{
				{
					Type:                  "text",
					Text:                  text,
					PromptCacheBreakpoint: bp,
				},
			}
			path := messagesPath + "." + strconv.Itoa(targetMsgIdx) + ".content"
			out, err = sjson.SetBytes(out, path, replacement)
			if err != nil {
				return body, false, err
			}
			return out, true, nil
		}
		path := messagesPath + "." + strconv.Itoa(targetMsgIdx) + ".content." + strconv.Itoa(targetBlockIdx) + ".prompt_cache_breakpoint"
		out, err = sjson.SetBytes(out, path, bp)
		if err != nil {
			return body, false, err
		}
		return out, true, nil
	}

	ephemeral := promptCacheControl{Type: "ephemeral"}
	if targetBlockIdx < 0 {
		text := messages[targetMsgIdx].Get("content").String()
		replacement := []promptCacheTextBlock{
			{
				Type:         "text",
				Text:         text,
				CacheControl: ephemeral,
			},
		}
		path := messagesPath + "." + strconv.Itoa(targetMsgIdx) + ".content"
		out, err = sjson.SetBytes(out, path, replacement)
		if err != nil {
			return body, false, err
		}
		return out, true, nil
	}

	path := messagesPath + "." + strconv.Itoa(targetMsgIdx) + ".content." + strconv.Itoa(targetBlockIdx) + ".cache_control"
	out, err = sjson.SetBytes(out, path, ephemeral)
	if err != nil {
		return body, false, err
	}
	return out, true, nil
}

func lastMarkableTextBlockIndex(blocks []gjson.Result) int {
	for j := len(blocks) - 1; j >= 0; j-- {
		if isMarkableTextBlock(blocks[j]) {
			return j
		}
	}
	return -1
}

func isMarkableTextBlock(block gjson.Result) bool {
	if !block.IsObject() {
		return false
	}
	kind := block.Get("type").String()
	if kind != "" && kind != "text" && kind != "input_text" {
		return false
	}
	return block.Get("text").Type == gjson.String && block.Get("text").String() != ""
}

func applyAnthropicExplicitBreakpoint(body []byte, cap PromptCacheCapability) ([]byte, bool, error) {
	parsed := gjson.ParseBytes(body)
	messages := parsed.Get("messages").Array()
	if len(messages) == 0 {
		return body, false, nil
	}
	dynamicUserIdx := lastUserMessageIndex(messages)
	if dynamicUserIdx < 0 {
		return body, false, nil
	}

	var prefixParts []string

	// Anthropic prompt caching hierarchy: tools -> system -> messages.
	tools := parsed.Get("tools")
	hasTools := tools.IsArray() && len(tools.Array()) > 0
	if hasTools {
		prefixParts = append(prefixParts, tools.Raw)
	}

	sys := parsed.Get("system")
	hasSystemString := sys.Type == gjson.String && sys.String() != ""
	sysArray := sys.Array()
	lastSysBlockIdx := -1
	if hasSystemString {
		prefixParts = append(prefixParts, sys.String())
	} else if sys.IsArray() {
		for j, block := range sysArray {
			if t := block.Get("text"); t.Type == gjson.String && t.String() != "" {
				prefixParts = append(prefixParts, t.String())
			}
			if isMarkableTextBlock(block) {
				lastSysBlockIdx = j
			}
		}
	}

	// Stable messages before the current dynamic user turn.
	targetMsgIdx := -1
	targetBlockIdx := -1
	for i := 0; i < dynamicUserIdx; i++ {
		msg := messages[i]
		if text := collectMessageText(msg); text != "" {
			prefixParts = append(prefixParts, text)
		}
		content := msg.Get("content")
		if content.Type == gjson.String && content.String() != "" {
			targetMsgIdx = i
			targetBlockIdx = -1
		} else if content.IsArray() {
			blocks := content.Array()
			for j := len(blocks) - 1; j >= 0; j-- {
				if isMarkableTextBlock(blocks[j]) {
					targetMsgIdx = i
					targetBlockIdx = j
					break
				}
			}
		}
	}

	dynContent := messages[dynamicUserIdx].Get("content")
	if dynContent.IsArray() {
		blocks := dynContent.Array()
		if lastTextIdx := lastMarkableTextBlockIndex(blocks); lastTextIdx > 0 {
			for j := 0; j < lastTextIdx; j++ {
				if t := blocks[j].Get("text"); t.Type == gjson.String && t.String() != "" {
					prefixParts = append(prefixParts, t.String())
				}
				if isMarkableTextBlock(blocks[j]) {
					targetMsgIdx = dynamicUserIdx
					targetBlockIdx = j
				}
			}
		}
	}

	tokens, err := estimatePrefixTokens(cap.Model, prefixParts)
	if err != nil || tokens < cap.MinPrefixTokens {
		return body, false, err
	}

	out := bytes.Clone(body)
	ephemeral := promptCacheControl{Type: "ephemeral"}
	if cap.DefaultTTL >= time.Hour {
		ephemeral.TTL = "1h"
	}

	// Pick the last eligible stable block: messages -> system -> tools.
	if targetMsgIdx >= 0 {
		if targetBlockIdx < 0 {
			text := messages[targetMsgIdx].Get("content").String()
			replacement := []promptCacheTextBlock{
				{
					Type:         "text",
					Text:         text,
					CacheControl: ephemeral,
				},
			}
			path := "messages." + strconv.Itoa(targetMsgIdx) + ".content"
			out, err = sjson.SetBytes(out, path, replacement)
			return out, err == nil, err
		}
		path := "messages." + strconv.Itoa(targetMsgIdx) + ".content." + strconv.Itoa(targetBlockIdx) + ".cache_control"
		out, err = sjson.SetBytes(out, path, ephemeral)
		return out, err == nil, err
	}

	if hasSystemString {
		replacement := []promptCacheTextBlock{
			{
				Type:         "text",
				Text:         sys.String(),
				CacheControl: ephemeral,
			},
		}
		out, err = sjson.SetBytes(out, "system", replacement)
		return out, err == nil, err
	}

	if lastSysBlockIdx >= 0 {
		path := "system." + strconv.Itoa(lastSysBlockIdx) + ".cache_control"
		out, err = sjson.SetBytes(out, path, ephemeral)
		return out, err == nil, err
	}

	if hasTools {
		path := "tools." + strconv.Itoa(len(tools.Array())-1) + ".cache_control"
		out, err = sjson.SetBytes(out, path, ephemeral)
		return out, err == nil, err
	}

	return body, false, nil
}

// GeminiCacheSplit separates a Gemini generateContent request into the cacheable
// stable prefix payload (for POST /v1beta/cachedContents) and the uncached suffix
// needed to build the subsequent generateContent request referencing cachedContent.
type GeminiCacheSplit struct {
	CreateBody         []byte
	PrefixDigest       string
	PrefixTokens       int64
	SuffixContents     []json.RawMessage
	GenerationConfig   json.RawMessage
	SafetySettings     json.RawMessage
	OriginalRequest    []byte
}

type geminiCachedContentCreateRequest struct {
	Model             string            `json:"model"`
	SystemInstruction json.RawMessage   `json:"systemInstruction,omitempty"`
	Contents          []json.RawMessage `json:"contents,omitempty"`
	Tools             json.RawMessage   `json:"tools,omitempty"`
	ToolConfig        json.RawMessage   `json:"toolConfig,omitempty"`
	TTL               string            `json:"ttl"`
}

type geminiCachedGenerateRequest struct {
	CachedContent    string            `json:"cachedContent"`
	Contents         []json.RawMessage `json:"contents"`
	GenerationConfig json.RawMessage   `json:"generationConfig,omitempty"`
	SafetySettings   json.RawMessage   `json:"safetySettings,omitempty"`
}

func isGeminiTextPart(part gjson.Result) bool {
	return part.IsObject() && part.Get("text").Type == gjson.String && part.Get("text").String() != ""
}

func lastGeminiTextPartIndex(parts []gjson.Result) int {
	for j := len(parts) - 1; j >= 0; j-- {
		if isGeminiTextPart(parts[j]) {
			return j
		}
	}
	return -1
}

// ExtractGeminiCacheablePrefix splits a Gemini generateContent wire body into
// a cacheable stable prefix and an uncached suffix when the prefix meets cap.MinPrefixTokens.
func ExtractGeminiCacheablePrefix(body []byte, cap PromptCacheCapability) (GeminiCacheSplit, bool, error) {
	if !cap.Supported || cap.Mechanism != PromptCacheIndependentResource || cap.WireFormat != WireGeminiGenerateContent || len(body) == 0 {
		return GeminiCacheSplit{}, false, nil
	}
	if HasExplicitPromptCacheMarker(body, WireGeminiGenerateContent) {
		return GeminiCacheSplit{}, false, nil
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return GeminiCacheSplit{}, false, nil
	}
	var allContents []json.RawMessage
	if rawContents, ok := raw["contents"]; ok && len(bytes.TrimSpace(rawContents)) > 0 {
		if err := json.Unmarshal(rawContents, &allContents); err != nil {
			return GeminiCacheSplit{}, false, nil
		}
	}
	if len(allContents) == 0 {
		return GeminiCacheSplit{}, false, nil
	}

	// Locate the final dynamic user content turn.
	dynamicIdx := -1
	for i := len(allContents) - 1; i >= 0; i-- {
		role := strings.ToLower(strings.TrimSpace(gjson.GetBytes(allContents[i], "role").String()))
		if role == "" || role == roleUser {
			dynamicIdx = i
			break
		}
	}
	if dynamicIdx < 0 {
		return GeminiCacheSplit{}, false, nil
	}

	var prefixParts []string
	var sysInst json.RawMessage
	if rawSys, ok := raw["systemInstruction"]; ok && !isNullOrEmptyJSON(rawSys) {
		sysInst = rawSys
		appendGeminiContentText(&prefixParts, gjson.ParseBytes(rawSys))
	} else if rawSys, ok := raw["system_instruction"]; ok && !isNullOrEmptyJSON(rawSys) {
		sysInst = rawSys
		appendGeminiContentText(&prefixParts, gjson.ParseBytes(rawSys))
	}
	var toolsRaw json.RawMessage
	if rawTools, ok := raw["tools"]; ok && !isNullOrEmptyJSON(rawTools) {
		toolsRaw = rawTools
		prefixParts = append(prefixParts, string(rawTools))
	}
	var toolCfgRaw json.RawMessage
	if rawToolCfg, ok := raw["toolConfig"]; ok && !isNullOrEmptyJSON(rawToolCfg) {
		toolCfgRaw = rawToolCfg
	}

	var prefixContents []json.RawMessage
	for i := 0; i < dynamicIdx; i++ {
		prefixContents = append(prefixContents, allContents[i])
		appendGeminiContentText(&prefixParts, gjson.ParseBytes(allContents[i]))
	}

	var suffixContents []json.RawMessage
	// Only treat parts strictly before the final text part as fixed leading
	// documents when at least one leading text part exists; a lone dynamic
	// question accompanied by an image has no stable document boundary.
	dynParsed := gjson.ParseBytes(allContents[dynamicIdx])
	dynParts := dynParsed.Get("parts").Array()
	lastTextIdx := lastGeminiTextPartIndex(dynParts)
	hasLeadingText := false
	for j := 0; j < lastTextIdx; j++ {
		if isGeminiTextPart(dynParts[j]) {
			hasLeadingText = true
			break
		}
	}
	if lastTextIdx > 0 && hasLeadingText {
		leading := make([]json.RawMessage, 0, lastTextIdx)
		for j := 0; j < lastTextIdx; j++ {
			leading = append(leading, json.RawMessage(dynParts[j].Raw))
			if t := dynParts[j].Get("text"); t.Type == gjson.String && t.String() != "" {
				prefixParts = append(prefixParts, t.String())
			}
		}
		trailing := make([]json.RawMessage, 0, len(dynParts)-lastTextIdx)
		for j := lastTextIdx; j < len(dynParts); j++ {
			trailing = append(trailing, json.RawMessage(dynParts[j].Raw))
		}
		role := dynParsed.Get("role").String()
		if role == "" {
			role = roleUser
		}
		prefixTurn, err := json.Marshal(struct {
			Role  string            `json:"role"`
			Parts []json.RawMessage `json:"parts"`
		}{Role: role, Parts: leading})
		if err != nil {
			return GeminiCacheSplit{}, false, err
		}
		suffixTurn, err := json.Marshal(struct {
			Role  string            `json:"role"`
			Parts []json.RawMessage `json:"parts"`
		}{Role: role, Parts: trailing})
		if err != nil {
			return GeminiCacheSplit{}, false, err
		}
		prefixContents = append(prefixContents, prefixTurn)
		suffixContents = append(suffixContents, suffixTurn)
		suffixContents = append(suffixContents, allContents[dynamicIdx+1:]...)
	} else {
		suffixContents = append(suffixContents, allContents[dynamicIdx:]...)
	}

	if len(sysInst) == 0 && len(toolsRaw) == 0 && len(prefixContents) == 0 {
		return GeminiCacheSplit{}, false, nil
	}
	if len(suffixContents) == 0 {
		return GeminiCacheSplit{}, false, nil
	}

	prefixTokens, err := estimatePrefixTokens(cap.Model, prefixParts)
	if err != nil || prefixTokens < cap.MinPrefixTokens {
		return GeminiCacheSplit{}, false, err
	}

	ttlSeconds := int64(cap.DefaultTTL / time.Second)
	if ttlSeconds <= 0 {
		ttlSeconds = int64(defaultPromptCacheTTL / time.Second)
	}
	modelName := cap.Model
	if !strings.HasPrefix(modelName, "models/") {
		modelName = "models/" + modelName
	}

	createReq := geminiCachedContentCreateRequest{
		Model:             modelName,
		SystemInstruction: sysInst,
		Contents:          prefixContents,
		Tools:             toolsRaw,
		ToolConfig:        toolCfgRaw,
		TTL:               fmt.Sprintf("%ds", ttlSeconds),
	}
	createBody, err := json.Marshal(createReq)
	if err != nil {
		return GeminiCacheSplit{}, false, err
	}

	// Hash the stable prefix payload without TTL so identical prefixes share a key.
	hashReq := createReq
	hashReq.TTL = ""
	hashPayload, err := json.Marshal(hashReq)
	if err != nil {
		return GeminiCacheSplit{}, false, err
	}
	sum := sha256.Sum256(hashPayload)

	return GeminiCacheSplit{
		CreateBody:       createBody,
		PrefixDigest:     hex.EncodeToString(sum[:]),
		PrefixTokens:     prefixTokens,
		SuffixContents:   suffixContents,
		GenerationConfig: raw["generationConfig"],
		SafetySettings:   raw["safetySettings"],
		OriginalRequest:  bytes.Clone(body),
	}, true, nil
}

// BuildGeminiCachedGenerateBody constructs a Gemini generateContent body that
// references resourceName via cachedContent and sends only the uncached suffix.
func BuildGeminiCachedGenerateBody(split GeminiCacheSplit, resourceName string) ([]byte, error) {
	if strings.TrimSpace(resourceName) == "" {
		return nil, fmt.Errorf("empty cachedContent resource name")
	}
	req := geminiCachedGenerateRequest{
		CachedContent:    resourceName,
		Contents:         split.SuffixContents,
		GenerationConfig: split.GenerationConfig,
		SafetySettings:   split.SafetySettings,
	}
	return json.Marshal(req)
}

func isNullOrEmptyJSON(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func appendGeminiContentText(parts *[]string, content gjson.Result) {
	for _, part := range content.Get("parts").Array() {
		if t := part.Get("text"); t.Type == gjson.String && t.String() != "" {
			*parts = append(*parts, t.String())
		}
	}
}
