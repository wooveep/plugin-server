package main

import (
	"strconv"
	"strings"
	"time"

	supplier "github.com/alibaba/higress/plugins/wasm-go/extensions/ai-proxy/provider"
	"github.com/higress-group/wasm-go/pkg/ai/bodybasis"
	"github.com/higress-group/wasm-go/pkg/ai/streamusage"
	"github.com/higress-group/wasm-go/pkg/ai/tokenestimate"
	"github.com/higress-group/wasm-go/pkg/log"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
)

const (
	// LogicalInputTokensFilterStateProperty publishes the pre-replacement logical
	// input token estimate when an independent cache resource replaces a prefix.
	// Matches streamusage.LogicalInputProperty coordinated with ai-token-ratelimit.
	LogicalInputTokensFilterStateProperty = streamusage.LogicalInputProperty

	geminiCachedContentsDefaultPath = "/v1beta/cachedContents"
)

type managedPromptCacheSettings struct {
	Enabled         *bool  `json:"enabled,omitempty"`
	Region          string `json:"region,omitempty"`
	Mechanism       string `json:"mechanism,omitempty"`
	MinPrefixTokens int64  `json:"min_prefix_tokens,omitempty"`
	TTLSeconds      int64  `json:"ttl_seconds,omitempty"`
}

type managedPromptCacheEntry = supplier.PromptCacheResourceEntry

type managedPromptCacheStore struct {
	store *supplier.PromptCacheResourceStore
}

var (
	globalManagedPromptCache = &managedPromptCacheStore{
		store: supplier.NewPromptCacheResourceStore(),
	}
	managedPromptCacheNow = time.Now
)

func (s *managedPromptCacheStore) get(key string, now time.Time) (managedPromptCacheEntry, bool) {
	return s.store.Get(key, now)
}

func (s *managedPromptCacheStore) put(key string, entry managedPromptCacheEntry, now time.Time) {
	s.store.Put(key, entry, now)
}

func (s *managedPromptCacheStore) reset() {
	s.store.Reset()
}

func managedPromptCacheRedisKey(scopeKey string) string {
	return supplier.PromptCacheRedisKeyPrefix + scopeKey
}

func encodeManagedPromptCacheEntry(entry managedPromptCacheEntry) ([]byte, error) {
	return supplier.EncodePromptCacheResourceEntry(entry)
}

func decodeManagedPromptCacheEntry(raw []byte, now time.Time) (managedPromptCacheEntry, bool) {
	return supplier.DecodePromptCacheResourceEntry(raw, now)
}

func getSharedPromptCacheEntry(scopeKey string, now time.Time) (managedPromptCacheEntry, bool) {
	return supplier.GetSharedPromptCacheResource(scopeKey, now)
}

func putSharedPromptCacheEntry(scopeKey string, entry managedPromptCacheEntry, now time.Time) {
	supplier.PutSharedPromptCacheResource(scopeKey, entry, now)
}

func putRedisPromptCacheEntry(managed *managedExecutionConfig, scopeKey string, entry managedPromptCacheEntry, now time.Time) {
	if managed == nil {
		return
	}
	client := managed.redis
	if client == nil {
		client = managed.referenceRedis
	}
	supplier.StoreGeminiCachedContent(scopeKey, entry, nil, client, now)
}

func managedPromptCacheAutoDisabled(managed *managedExecutionConfig) bool {
	return managed != nil && managed.settings.PromptCache != nil && managed.settings.PromptCache.Enabled != nil && !*managed.settings.PromptCache.Enabled
}

func resolveManagedUpstreamPromptCacheCapability(managed *managedExecutionConfig, streaming bool) (supplier.PromptCacheCapability, supplier.WireFormat) {
	if managed == nil || managed.settings.ProtocolMode == "passthrough" || managedOperation(managed) != "text_generate" {
		return supplier.PromptCacheCapability{}, ""
	}
	target := resolveManagedCanonicalTarget(managed, streaming)
	input := supplier.PromptCacheTargetInput{
		Supplier:          target.Supplier,
		Authority:         managed.settings.Authority,
		Host:              managed.release.Descriptor.Transport.Host,
		RegionEndpointRef: managed.release.Descriptor.RegionEndpointRef,
		Model:             managed.release.Descriptor.UpstreamModel,
		WireFormat:        target.WireFormat,
		UpstreamProtocol:  managed.profile.UpstreamProtocol,
	}
	if pc := managed.settings.PromptCache; pc != nil {
		input.ExplicitRegion = pc.Region
		input.ExplicitMechanism = supplier.PromptCacheMechanism(pc.Mechanism)
		input.ExplicitMinPrefix = pc.MinPrefixTokens
		if pc.TTLSeconds > 0 {
			input.ExplicitTTL = time.Duration(pc.TTLSeconds) * time.Second
		}
	}
	return supplier.ResolvePromptCacheCapability(input), target.WireFormat
}

func resolveManagedPromptCacheCapability(managed *managedExecutionConfig, streaming bool) supplier.PromptCacheCapability {
	if managedPromptCacheAutoDisabled(managed) {
		return supplier.PromptCacheCapability{}
	}
	cap, _ := resolveManagedUpstreamPromptCacheCapability(managed, streaming)
	return cap
}

// applyManagedInRequestPromptCache strips client-supplied explicit cache fields
// when the target upstream does not support explicit cache writes, honors the
// per-binding prompt_cache.enabled=false toggle to skip auto injection, and
// otherwise injects an explicit breakpoint into the current attempt's outbound
// request copy when the target supports in-request explicit prompt caching.
func applyManagedInRequestPromptCache(managed *managedExecutionConfig, request *managedProtocolRequest) {
	if managed == nil || request == nil || len(request.Body) == 0 || managed.settings.ProtocolMode == "passthrough" || managedOperation(managed) != "text_generate" {
		return
	}
	upstreamCap, wireFormat := resolveManagedUpstreamPromptCacheCapability(managed, request.Streaming)
	if !upstreamCap.Supported {
		if stripped, changed, err := supplier.StripExplicitPromptCacheFields(wireFormat, request.Body); err != nil {
			log.Warnf("ai-proxy explicit prompt cache strip skipped: %v", err)
		} else if changed {
			request.Body = stripped
		}
		return
	}
	if managedPromptCacheAutoDisabled(managed) || upstreamCap.Mechanism != supplier.PromptCacheInRequestBreakpoint {
		return
	}
	modified, applied, err := supplier.ApplyInRequestExplicitPromptCache(request.Body, upstreamCap)
	if err != nil {
		log.Warnf("ai-proxy explicit prompt cache skipped: %v", err)
		return
	}
	if applied {
		request.Body = modified
	}
}

func managedPromptCacheScopeKey(state *managedExecutionState, prefixDigest string) string {
	d := state.config.release.Descriptor
	tenantID := state.identity.TenantID
	principalID := state.identity.PrincipalID
	if state.internal != nil && tenantID == "" {
		tenantID = "internal:" + d.TargetID
	}
	account := supplier.GeminiPromptCacheAccountKey(
		d.ProviderAccountID,
		state.config.release.CredentialRef,
		state.config.settings.CredentialValue,
	)
	endpoint := strings.TrimSpace(d.Transport.Host)
	if endpoint == "" {
		endpoint = strings.TrimSpace(state.config.settings.Authority)
	}
	return supplier.BuildGeminiPromptCacheScopeKey(supplier.GeminiPromptCacheScope{
		TenantID:     tenantID,
		PrincipalID:  principalID,
		Account:      account,
		Endpoint:     endpoint,
		Model:        d.UpstreamModel,
		PrefixDigest: prefixDigest,
	})
}

func geminiCachedContentsPath(managed *managedExecutionConfig, upstreamPath string) string {
	apiVersion := "v1beta"
	if target := resolveManagedCanonicalTarget(managed, false); target.APIVersion != "" {
		apiVersion = target.APIVersion
	}
	if idx := strings.Index(upstreamPath, "/models/"); idx > 0 {
		prefix := strings.TrimRight(upstreamPath[:idx], "/")
		if prefix != "" {
			return prefix + "/cachedContents"
		}
	}
	return "/" + strings.Trim(apiVersion, "/") + "/cachedContents"
}

func publishLogicalInputTokensFilterState(_ string, model, requestText string) {
	tokens, err := tokenestimate.Count(model, requestText)
	if err != nil || tokens <= 0 {
		return
	}
	_ = streamusage.PublishLogicalInput(tokens)
}

// prepareManagedIndependentPromptCache resolves or creates an independent
// supplier cache resource (e.g. Gemini POST /v1beta/cachedContents) before
// dispatching generation. It returns true when it has taken over the dispatch
// asynchronously (waiting for the creation HTTP callout).
func prepareManagedIndependentPromptCache(
	ctx wrapper.HttpContext,
	state *managedExecutionState,
	basis bodybasis.Snapshot,
	request managedProtocolRequest,
) (managedProtocolRequest, bool) {
	if state == nil || state.promptCacheResolved {
		return request, false
	}
	managed := state.config
	if managed == nil || managed.settings.ProtocolMode == "passthrough" || managedOperation(managed) != "text_generate" {
		state.promptCacheResolved = true
		return request, false
	}
	upstreamCap, wireFormat := resolveManagedUpstreamPromptCacheCapability(managed, request.Streaming)
	if !upstreamCap.Supported {
		if stripped, changed, err := supplier.StripExplicitPromptCacheFields(wireFormat, request.Body); err == nil && changed {
			request.Body = stripped
		}
		state.promptCacheResolved = true
		return request, false
	}
	if managedPromptCacheAutoDisabled(managed) || upstreamCap.Mechanism != supplier.PromptCacheIndependentResource {
		state.promptCacheResolved = true
		return request, false
	}
	cap := upstreamCap

	split, ok, err := supplier.ExtractGeminiCacheablePrefix(request.Body, cap)
	if err != nil || !ok {
		state.promptCacheResolved = true
		return request, false
	}

	// Preserve pre-replacement logical input text and token estimate so metering
	// and real-time TPM still count the cached prefix once.
	state.logicalRequestText = tokenestimate.RequestText(request.Body)
	publishLogicalInputTokensFilterState(state.callID, cap.Model, state.logicalRequestText)

	scopeKey := managedPromptCacheScopeKey(state, split.PrefixDigest)
	now := managedPromptCacheNow()
	applyReuse := func(entry managedPromptCacheEntry) (managedProtocolRequest, bool) {
		cachedBody, buildErr := supplier.BuildGeminiCachedGenerateBody(split, entry.ResourceName)
		if buildErr != nil || len(cachedBody) == 0 || uint64(len(cachedBody)) > uint64(defaultMaxBodyBytes) {
			return request, false
		}
		rewritten := request
		rewritten.Body = cachedBody
		state.promptCacheResolved = true
		state.promptCacheResourceName = entry.ResourceName
		state.promptCacheStatus = "reused"
		ctx.SetUserAttribute("managed_prompt_cache_status", "reused")
		ctx.SetUserAttribute("managed_prompt_cache_resource", entry.ResourceName)
		return rewritten, true
	}

	// Tier 1 (worker memory) + Tier 2 (Envoy Pod-wide bounded SharedData).
	if entry, hit := supplier.LookupGeminiCachedContentSync(scopeKey, globalManagedPromptCache.store, now); hit {
		if rewritten, ok := applyReuse(entry); ok {
			return rewritten, false
		}
	}

	storeRedis := managed.redis
	if storeRedis == nil {
		storeRedis = managed.referenceRedis
	}

	dispatchCreate := func() bool {
		// Cold or expired prefix: call Gemini POST /v1beta/cachedContents.
		createPath := geminiCachedContentsPath(managed, request.UpstreamPath)
		state.promptCacheInFlight = true
		callErr := supplier.DispatchGeminiCachedContentCreate(
			supplier.GeminiPromptCacheCreateRequest{
				Cluster:         managed.release.Descriptor.ClusterRef,
				Authority:       managed.settings.Authority,
				Path:            createPath,
				APIKey:          managed.settings.CredentialValue,
				Body:            split.CreateBody,
				TimeoutMS:       managed.settings.TimeoutMS,
				DefaultTTL:      cap.DefaultTTL,
				MaxResponseSize: uint64(defaultMaxBodyBytes),
				ScopeKey:        scopeKey,
				MemoryStore:     globalManagedPromptCache.store,
				Redis:           storeRedis,
				Now:             managedPromptCacheNow,
			},
			func(res supplier.GeminiPromptCacheCreateResult) {
				state.promptCacheInFlight = false
				state.promptCacheResolved = true
				if !res.RequestAlive {
					state.closed = true
					if state.text != nil {
						state.text.closed = true
					}
				}
				state.promptCacheAuxLatencyMS = res.LatencyMS
				state.promptCacheAuxStatus = res.Status

				if res.ResourceName != "" {
					state.promptCacheResourceName = res.ResourceName
					state.promptCacheAuxTokens = res.AuxTokens
					state.promptCacheStatus = "created"
				}

				if managedTextStopped(state) {
					return
				}

				if res.ResourceName != "" {
					ctx.SetUserAttribute("managed_prompt_cache_status", "created")
					ctx.SetUserAttribute("managed_prompt_cache_resource", res.ResourceName)
					ctx.SetUserAttribute("managed_prompt_cache_aux_status", strconv.Itoa(res.Status))
					ctx.SetUserAttribute("managed_prompt_cache_aux_latency_ms", strconv.FormatInt(res.LatencyMS, 10))
					if res.AuxTokens > 0 {
						ctx.SetUserAttribute("managed_prompt_cache_aux_tokens", strconv.FormatInt(res.AuxTokens, 10))
					}

					if cachedBody, buildErr := supplier.BuildGeminiCachedGenerateBody(split, res.ResourceName); buildErr == nil && len(cachedBody) > 0 && uint64(len(cachedBody)) <= uint64(defaultMaxBodyBytes) {
						rewritten := request
						rewritten.Body = cachedBody
						dispatchManagedPreparedRequest(ctx, state, basis, rewritten)
						return
					}
				}

				// Creation failed before generation started: fall back once to full-prompt generation.
				state.promptCacheStatus = "create_failed"
				ctx.SetUserAttribute("managed_prompt_cache_status", "create_failed")
				ctx.SetUserAttribute("managed_prompt_cache_aux_status", strconv.Itoa(res.Status))
				ctx.SetUserAttribute("managed_prompt_cache_aux_latency_ms", strconv.FormatInt(res.LatencyMS, 10))
				dispatchManagedPreparedRequest(ctx, state, basis, request)
			},
		)
		if callErr != nil {
			state.promptCacheInFlight = false
			state.promptCacheResolved = true
			state.promptCacheStatus = "create_failed"
			ctx.SetUserAttribute("managed_prompt_cache_status", "create_failed")
			return false
		}
		return true
	}

	// Tier 3: cross-Pod Redis lookup when configured.
	if managed.referenceRedis != nil {
		state.promptCacheInFlight = true
		if supplier.LookupGeminiCachedContentRedis(scopeKey, globalManagedPromptCache.store, managed.referenceRedis, managedPromptCacheNow, func(entry managedPromptCacheEntry, hit bool) {
			state.promptCacheInFlight = false
			if managedTextStopped(state) {
				return
			}
			if hit {
				if rewritten, reused := applyReuse(entry); reused {
					dispatchManagedPreparedRequest(ctx, state, basis, rewritten)
					return
				}
			}
			if !dispatchCreate() {
				dispatchManagedPreparedRequest(ctx, state, basis, request)
			}
		}) {
			return request, true
		}
		state.promptCacheInFlight = false
	}

	return request, dispatchCreate()
}

func hasManagedIndependentCacheResource(request gjson.Result) bool {
	return strings.TrimSpace(request.Get("cachedContent").String()) != ""
}
