package provider

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/alibaba/higress/plugins/wasm-go/extensions/ai-proxy/util"
	"github.com/google/uuid"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/ai/balanceidentity"
	"github.com/higress-group/wasm-go/pkg/ai/serviceidentity"
	"github.com/higress-group/wasm-go/pkg/ai/streamusage"
	"github.com/higress-group/wasm-go/pkg/ai/tokenestimate"
	"github.com/higress-group/wasm-go/pkg/log"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/resp"
)

// geminiProvider is the provider for google gemini/gemini flash service.

const (
	geminiApiKeyHeader             = "x-goog-api-key"
	geminiDefaultApiVersion        = "v1beta" // 可选: v1, v1beta
	geminiDomain                   = "generativelanguage.googleapis.com"
	geminiChatCompletionPath       = "generateContent"
	geminiChatCompletionStreamPath = "streamGenerateContent?alt=sse"
	geminiEmbeddingPath            = "batchEmbedContents"
	geminiModelsPath               = "models"
	geminiImageGenerationPath      = "predict"

	ctxKeyPromptCacheTenantID    = "promptCacheTenantID"
	ctxKeyPromptCachePrincipalID = "promptCachePrincipalID"

	defaultGeminiPromptCacheMaxResponseBytes uint64 = 100 * 1024 * 1024
)

var geminiThinkingModels = map[string]bool{
	"gemini-2.5-pro":        true,
	"gemini-2.5-flash":      true,
	"gemini-2.5-flash-lite": true,
}

var (
	globalUnmanagedGeminiPromptCache = NewPromptCacheResourceStore()
	unmanagedGeminiPromptCacheNow    = time.Now
)

// PromptCacheRedisClient is the minimal Redis command interface used for
// cross-Pod Gemini cachedContents reuse.
type PromptCacheRedisClient interface {
	Command([]interface{}, wrapper.RedisResponseCallback) error
}

// GeminiPromptCacheScope identifies the isolation boundary for a Gemini
// cachedContents resource.
type GeminiPromptCacheScope struct {
	TenantID     string
	PrincipalID  string
	Account      string
	Endpoint     string
	Model        string
	PrefixDigest string
}

// GeminiPromptCacheAccountKey normalizes the supplier account or credential
// discriminator so distinct accounts/credentials never share a cachedContent.
func GeminiPromptCacheAccountKey(providerAccountID, credentialRef, credentialValue string) string {
	if account := strings.TrimSpace(providerAccountID); account != "" {
		return account
	}
	if ref := strings.TrimSpace(credentialRef); ref != "" {
		return "credential:" + ref
	}
	if secret := strings.TrimSpace(credentialValue); secret != "" {
		secretHash := sha256.Sum256([]byte(secret))
		return "credential_sha256:" + hex.EncodeToString(secretHash[:])
	}
	return ""
}

// BuildGeminiPromptCacheScopeKey computes the shared scope key used across
// worker memory, Envoy SharedData, and cross-Pod Redis.
func BuildGeminiPromptCacheScopeKey(scope GeminiPromptCacheScope) string {
	parts := []string{
		strings.TrimSpace(scope.TenantID),
		strings.TrimSpace(scope.PrincipalID),
		strings.TrimSpace(scope.Account),
		strings.ToLower(strings.TrimSpace(scope.Endpoint)),
		strings.TrimSpace(scope.Model),
		strings.TrimSpace(scope.PrefixDigest),
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// LookupGeminiCachedContentSync checks Tier 1 (worker memory) and Tier 2
// (bounded Envoy SharedData) for an unexpired Gemini cachedContents mapping.
func LookupGeminiCachedContentSync(scopeKey string, store *PromptCacheResourceStore, now time.Time) (PromptCacheResourceEntry, bool) {
	if scopeKey == "" {
		return PromptCacheResourceEntry{}, false
	}
	if store != nil {
		if entry, hit := store.Get(scopeKey, now); hit {
			return entry, true
		}
	}
	if entry, hit := GetSharedPromptCacheResource(scopeKey, now); hit {
		if store != nil {
			store.Put(scopeKey, entry, now)
		}
		return entry, true
	}
	return PromptCacheResourceEntry{}, false
}

// StoreGeminiCachedContent persists an unexpired Gemini cachedContents mapping
// into Tier 1 (worker memory), Tier 2 (SharedData), and Tier 3 (Redis, if configured).
// When scopeKey is empty (missing trusted identity), nothing is stored or shared.
func StoreGeminiCachedContent(scopeKey string, entry PromptCacheResourceEntry, store *PromptCacheResourceStore, redis PromptCacheRedisClient, now time.Time) {
	if scopeKey == "" {
		return
	}
	if store != nil {
		store.Put(scopeKey, entry, now)
	}
	PutSharedPromptCacheResource(scopeKey, entry, now)
	if redis == nil {
		return
	}
	ttlMS := entry.ExpiresAt.Sub(now).Milliseconds()
	if ttlMS <= 0 {
		return
	}
	payload, err := EncodePromptCacheResourceEntry(entry)
	if err != nil {
		return
	}
	_ = redis.Command([]interface{}{"SET", PromptCacheRedisKeyPrefix + scopeKey, string(payload), "PX", ttlMS}, func(resp.Value) {})
}

// LookupGeminiCachedContentRedis performs an async Tier 3 cross-Pod Redis lookup.
// It returns true when the Redis callout was dispatched.
func LookupGeminiCachedContentRedis(
	scopeKey string,
	store *PromptCacheResourceStore,
	redis PromptCacheRedisClient,
	nowFn func() time.Time,
	onResult func(entry PromptCacheResourceEntry, hit bool),
) bool {
	if scopeKey == "" || redis == nil {
		return false
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	err := redis.Command([]interface{}{"GET", PromptCacheRedisKeyPrefix + scopeKey}, func(response resp.Value) {
		if !response.IsNull() && response.Error() == nil {
			lookupNow := nowFn()
			if entry, ok := DecodePromptCacheResourceEntry(response.Bytes(), lookupNow); ok {
				if store != nil {
					store.Put(scopeKey, entry, lookupNow)
				}
				PutSharedPromptCacheResource(scopeKey, entry, lookupNow)
				onResult(entry, true)
				return
			}
		}
		onResult(PromptCacheResourceEntry{}, false)
	})
	return err == nil
}

// GeminiPromptCacheCreateRequest describes a Gemini POST /cachedContents callout.
type GeminiPromptCacheCreateRequest struct {
	Cluster         string
	Authority       string
	Path            string
	APIKey          string
	Body            []byte
	TimeoutMS       uint32
	DefaultTTL      time.Duration
	MaxResponseSize uint64
	ScopeKey        string
	MemoryStore     *PromptCacheResourceStore
	Redis           PromptCacheRedisClient
	Now             func() time.Time
}

// GeminiPromptCacheCreateResult reports the outcome of a Gemini cachedContents creation.
type GeminiPromptCacheCreateResult struct {
	ResourceName  string
	ExpiresAt     time.Time
	AuxTokens     int64
	Status        int
	LatencyMS     int64
	ErrorCategory string
	RequestAlive  bool
}

// DispatchGeminiCachedContentCreate dispatches POST /cachedContents via
// DispatchHttpCallWithCompletion without logging credentials, headers, request
// prefix, or response body. On a valid 2xx response it persists the resource
// (when ScopeKey != "") BEFORE passing RequestAlive to onComplete.
func DispatchGeminiCachedContentCreate(
	req GeminiPromptCacheCreateRequest,
	onComplete func(GeminiPromptCacheCreateResult),
) error {
	nowFn := req.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	maxRespBytes := req.MaxResponseSize
	if maxRespBytes == 0 {
		maxRespBytes = defaultGeminiPromptCacheMaxResponseBytes
	}
	createHeaders := [][2]string{
		{":method", "POST"},
		{":path", req.Path},
		{":authority", req.Authority},
		{"content-type", "application/json"},
		{"accept", "application/json"},
		{geminiApiKeyHeader, req.APIKey},
	}

	startedAt := nowFn()
	_, callErr := proxywasm.DispatchHttpCallWithCompletion(
		req.Cluster,
		createHeaders,
		req.Body,
		nil,
		req.TimeoutMS,
		func(numHeaders, bodySize, numTrailers int, requestAlive bool) {
			elapsedMS := nowFn().Sub(startedAt).Milliseconds()
			if elapsedMS < 0 {
				elapsedMS = 0
			}

			respHeaders, headerErr := proxywasm.GetHttpCallResponseHeaders()
			var respBody []byte
			var bodyErr error
			if bodySize > 0 && uint64(bodySize) <= maxRespBytes {
				respBody, bodyErr = proxywasm.GetHttpCallResponseBody(0, bodySize)
			}

			status := 0
			if headerErr == nil {
				for _, h := range respHeaders {
					if strings.EqualFold(h[0], ":status") {
						if parsed, err := strconv.Atoi(strings.TrimSpace(h[1])); err == nil {
							status = parsed
						}
						break
					}
				}
			}

			if headerErr == nil && bodyErr == nil && status >= 200 && status < 300 {
				var created struct {
					Name          string `json:"name"`
					ExpireTime    string `json:"expireTime"`
					UsageMetadata struct {
						TotalTokenCount int64 `json:"totalTokenCount"`
					} `json:"usageMetadata"`
				}
				if json.Unmarshal(respBody, &created) == nil && strings.TrimSpace(created.Name) != "" {
					createdNow := nowFn()
					expiresAt := createdNow.Add(req.DefaultTTL)
					if created.ExpireTime != "" {
						if parsedExpiry, parseErr := time.Parse(time.RFC3339Nano, created.ExpireTime); parseErr == nil {
							expiresAt = parsedExpiry
						}
					}
					resourceName := strings.TrimSpace(created.Name)
					entry := PromptCacheResourceEntry{
						ResourceName: resourceName,
						ExpiresAt:    expiresAt,
					}
					// Always persist a successfully created supplier resource before checking
					// whether the originating request was cancelled so subsequent requests reuse it.
					StoreGeminiCachedContent(req.ScopeKey, entry, req.MemoryStore, req.Redis, createdNow)
					log.Debugf("ai-proxy gemini prompt cache creation succeeded (status=%d, latency_ms=%d)", status, elapsedMS)
					onComplete(GeminiPromptCacheCreateResult{
						ResourceName: resourceName,
						ExpiresAt:    expiresAt,
						AuxTokens:    created.UsageMetadata.TotalTokenCount,
						Status:       status,
						LatencyMS:    elapsedMS,
						RequestAlive: requestAlive,
					})
					return
				}
			}

			errorCategory := "invalid_response_payload"
			switch {
			case headerErr != nil:
				errorCategory = "response_header_error"
			case bodyErr != nil:
				errorCategory = "response_body_error"
			case status < 200 || status >= 300:
				errorCategory = "http_status_error"
			}
			log.Warnf("ai-proxy gemini prompt cache creation failed (status=%d, latency_ms=%d, error_category=%s), falling back to full-prompt generation", status, elapsedMS, errorCategory)
			onComplete(GeminiPromptCacheCreateResult{
				Status:        status,
				LatencyMS:     elapsedMS,
				ErrorCategory: errorCategory,
				RequestAlive:  requestAlive,
			})
		},
	)
	if callErr != nil {
		log.Warnf("ai-proxy gemini prompt cache dispatch failed (error_category=dispatch_error), falling back to full-prompt generation")
		return callErr
	}
	return nil
}

type geminiProviderInitializer struct{}

func (g *geminiProviderInitializer) ValidateConfig(config *ProviderConfig) error {
	if len(config.apiTokens) == 0 {
		return errors.New("no apiToken found in provider config")
	}
	return nil
}

func (g *geminiProviderInitializer) DefaultCapabilities() map[string]string {
	return map[string]string{
		string(ApiNameChatCompletion):              "",
		string(ApiNameEmbeddings):                  "",
		string(ApiNameModels):                      "",
		string(ApiNameImageGeneration):             "",
		string(ApiNameGeminiGenerateContent):       "",
		string(ApiNameGeminiStreamGenerateContent): "",
	}
}

func (g *geminiProviderInitializer) CreateProvider(config ProviderConfig) (Provider, error) {
	config.setDefaultCapabilities(g.DefaultCapabilities())
	var promptCacheRedisLookup PromptCacheRedisClient
	var promptCacheRedisWrite PromptCacheRedisClient
	if config.promptCacheRedis != nil {
		client := wrapper.NewRedisEventClient(wrapper.FQDNCluster{
			FQDN: config.promptCacheRedis.serviceName,
			Port: config.promptCacheRedis.servicePort,
		}, proxywasm.DispatchRedisCallInBackground)
		if err := client.Init(
			config.promptCacheRedis.username,
			config.promptCacheRedis.password,
			config.promptCacheRedis.timeout,
			wrapper.WithDataBase(config.promptCacheRedis.database),
		); err != nil {
			return nil, fmt.Errorf("failed to initialize gemini prompt cache redis client: %w", err)
		}
		// Request-scoped lookups use RedisClusterClient to resume the HTTP request;
		// writes use RedisEventClient (background root context) so cancelled Q1
		// creation responses still persist the created resource to Redis.
		promptCacheRedisLookup = client.RedisClusterClient
		promptCacheRedisWrite = client
	}
	return &geminiProvider{
		config:       config,
		contextCache: createContextCache(&config),
		client: wrapper.NewClusterClient(wrapper.RouteCluster{
			Host: geminiDomain,
		}),
		promptCacheRedisLookup: promptCacheRedisLookup,
		promptCacheRedisWrite:  promptCacheRedisWrite,
	}, nil
}

type geminiProvider struct {
	config       ProviderConfig
	contextCache *contextCache

	client                 wrapper.HttpClient
	promptCacheRedisLookup PromptCacheRedisClient
	promptCacheRedisWrite  PromptCacheRedisClient
}

func (g *geminiProvider) GetProviderType() string {
	return providerTypeGemini
}

func (g *geminiProvider) OnRequestHeaders(ctx wrapper.HttpContext, apiName ApiName) error {
	if headers, err := proxywasm.GetHttpRequestHeaders(); err == nil {
		if tenantID, principalID, ok := extractTrustedPromptCacheIdentityFromHeaders(headers); ok {
			ctx.SetContext(ctxKeyPromptCacheTenantID, tenantID)
			ctx.SetContext(ctxKeyPromptCachePrincipalID, principalID)
		}
	}
	g.config.handleRequestHeaders(g, ctx, apiName)
	// Delay the header processing to allow changing streaming mode in OnRequestBody
	return nil
}

func (g *geminiProvider) TransformRequestHeaders(ctx wrapper.HttpContext, apiName ApiName, headers http.Header) {
	util.OverwriteRequestHostHeader(headers, geminiDomain)
	headers.Set(geminiApiKeyHeader, g.config.GetApiTokenInUse(ctx))
	util.OverwriteRequestAuthorizationHeader(headers, "")
}

// to support the multimodal for gemini, we can't reuse the config's handleRequestBody
func (g *geminiProvider) OnRequestBody(ctx wrapper.HttpContext, apiName ApiName, body []byte) (types.Action, error) {
	if !g.config.isSupportedAPI(apiName) {
		return types.ActionContinue, errUnsupportedApiName
	}

	if g.config.firstByteTimeout != 0 && g.config.isStreamingAPI(apiName, body) {
		err := proxywasm.ReplaceHttpRequestHeader("x-envoy-upstream-rq-first-byte-timeout-ms",
			strconv.FormatUint(uint64(g.config.firstByteTimeout), 10))
		if err != nil {
			log.Errorf("failed to set timeout header: %v", err)
		}
	}

	if g.config.IsOriginal() {
		return types.ActionContinue, nil
	}

	headers := util.GetRequestHeaders()
	request, err := g.TransformRequestBodyHeaders(ctx, apiName, body, headers)
	if err != nil {
		return types.ActionContinue, err
	}
	util.ReplaceRequestHeaders(headers)

	if apiName == ApiNameChatCompletion {
		if g.config.context != nil {
			err = g.contextCache.GetContextFromFile(ctx, g, body)
			if err == nil {
				return types.ActionPause, nil
			}
		}

		return g.processImageURL(ctx, request)
	}
	return types.ActionContinue, replaceGeminiRequestBody(request)
}

func replaceGeminiRequestBody(body []byte) error {
	if err := proxywasm.ReplaceHttpRequestBody(body); err != nil {
		return fmt.Errorf("unable to replace the original request body: %v", err)
	}
	return nil
}

// hasAuthenticatedKeyAuthFilterState verifies that the preceding key-auth filter
// ran on this request and sanitized all client-supplied x-modelfusion-* headers
// by setting serviceidentity.Property to "{}". Without this FilterState marker,
// raw x-modelfusion-* request headers cannot be trusted for cross-request sharing.
func hasAuthenticatedKeyAuthFilterState() bool {
	raw, err := proxywasm.GetProperty([]string{serviceidentity.Property})
	return err == nil && string(bytes.TrimSpace(raw)) == "{}"
}

func extractTrustedPromptCacheIdentityFromHeaders(headers [][2]string) (tenantID, principalID string, ok bool) {
	if svc, err := serviceidentity.Read(headers); err == nil && svc.TenantID != "" && svc.PrincipalID != "" {
		return svc.TenantID, svc.QualifiedPrincipal(), true
	}
	if !hasAuthenticatedKeyAuthFilterState() {
		return "", "", false
	}
	if bal, err := balanceidentity.Read(headers); err == nil && bal.TenantID != "" && bal.PrincipalID != "" {
		return bal.TenantID, bal.PrincipalID, true
	}
	return "", "", false
}

func resolveTrustedPromptCacheIdentity(ctx wrapper.HttpContext) (tenantID, principalID string, ok bool) {
	if ctx != nil {
		if t := ctx.GetStringContext(ctxKeyPromptCacheTenantID, ""); t != "" {
			if p := ctx.GetStringContext(ctxKeyPromptCachePrincipalID, ""); p != "" {
				return t, p, true
			}
		}
	}
	headers, err := proxywasm.GetHttpRequestHeaders()
	if err != nil {
		return "", "", false
	}
	return extractTrustedPromptCacheIdentityFromHeaders(headers)
}

func (g *geminiProvider) finalizeGeminiChatRequest(ctx wrapper.HttpContext, request []byte, resumeOnSync bool) (types.Action, error) {
	if !g.config.managedRequest && !g.config.IsOriginal() {
		return g.applyUnmanagedGeminiPromptCache(ctx, request, resumeOnSync)
	}
	if err := replaceGeminiRequestBody(request); err != nil {
		return types.ActionContinue, err
	}
	if resumeOnSync {
		_ = proxywasm.ResumeHttpRequest()
	}
	return types.ActionContinue, nil
}

func (g *geminiProvider) applyUnmanagedGeminiPromptCache(ctx wrapper.HttpContext, request []byte, resumeOnSync bool) (types.Action, error) {
	finishSync := func(body []byte) (types.Action, error) {
		if err := replaceGeminiRequestBody(body); err != nil {
			return types.ActionContinue, err
		}
		if resumeOnSync {
			_ = proxywasm.ResumeHttpRequest()
		}
		return types.ActionContinue, nil
	}

	model := strings.TrimSpace(ctx.GetStringContext(ctxKeyFinalRequestModel, ""))
	cap := ResolvePromptCacheCapability(PromptCacheTargetInput{
		Supplier:   providerTypeGemini,
		Host:       geminiDomain,
		Model:      model,
		WireFormat: WireGeminiGenerateContent,
	})
	if !cap.Supported {
		if stripped, changed, stripErr := StripExplicitPromptCacheFields(WireGeminiGenerateContent, request); stripErr == nil && changed {
			request = stripped
		}
		return finishSync(request)
	}
	if cap.Mechanism != PromptCacheIndependentResource {
		return finishSync(request)
	}
	split, ok, err := ExtractGeminiCacheablePrefix(request, cap)
	if err != nil || !ok {
		return finishSync(request)
	}

	// Preserve pre-replacement logical input token estimate for downstream metering/TPM.
	if tokens, countErr := tokenestimate.Count(cap.Model, tokenestimate.RequestText(request)); countErr == nil && tokens > 0 {
		_ = streamusage.PublishLogicalInput(tokens)
	}

	apiKey := strings.TrimSpace(g.config.GetApiTokenInUse(ctx))
	if apiKey == "" {
		apiKey = strings.TrimSpace(g.config.GetOrSetTokenWithContext(ctx))
	}
	apiVersion := strings.Trim(g.config.apiVersion, "/")
	if apiVersion == "" {
		apiVersion = geminiDefaultApiVersion
	}
	endpoint := geminiDomain
	if apiVersion != geminiDefaultApiVersion {
		endpoint = geminiDomain + "/" + apiVersion
	}

	var scopeKey string
	if tenantID, principalID, hasIdentity := resolveTrustedPromptCacheIdentity(ctx); hasIdentity {
		scopeKey = BuildGeminiPromptCacheScopeKey(GeminiPromptCacheScope{
			TenantID:     tenantID,
			PrincipalID:  principalID,
			Account:      GeminiPromptCacheAccountKey("", "", apiKey),
			Endpoint:     endpoint,
			Model:        model,
			PrefixDigest: split.PrefixDigest,
		})
	}

	now := unmanagedGeminiPromptCacheNow()
	if scopeKey != "" {
		if entry, hit := LookupGeminiCachedContentSync(scopeKey, globalUnmanagedGeminiPromptCache, now); hit {
			if cachedBody, buildErr := BuildGeminiCachedGenerateBody(split, entry.ResourceName); buildErr == nil && len(cachedBody) > 0 {
				return finishSync(cachedBody)
			}
		}
	}

	if g.client == nil {
		return finishSync(request)
	}

	redisLookup := g.promptCacheRedisLookup
	redisWrite := g.promptCacheRedisWrite

	createPath := fmt.Sprintf("/%s/cachedContents", apiVersion)
	timeout := g.config.timeout
	if timeout == 0 {
		timeout = 30000
	}
	clusterName := g.client.ClusterName()

	dispatchCreate := func() bool {
		callErr := DispatchGeminiCachedContentCreate(
			GeminiPromptCacheCreateRequest{
				Cluster:         clusterName,
				Authority:       geminiDomain,
				Path:            createPath,
				APIKey:          apiKey,
				Body:            split.CreateBody,
				TimeoutMS:       timeout,
				DefaultTTL:      cap.DefaultTTL,
				MaxResponseSize: defaultGeminiPromptCacheMaxResponseBytes,
				ScopeKey:        scopeKey,
				MemoryStore:     globalUnmanagedGeminiPromptCache,
				Redis:           redisWrite,
				Now:             unmanagedGeminiPromptCacheNow,
			},
			func(res GeminiPromptCacheCreateResult) {
				// StoreGeminiCachedContent has already persisted the resource (if scopeKey != "").
				// Never touch the HTTP request or resume if Q1 was cancelled while creation was in flight.
				if !res.RequestAlive {
					return
				}
				defer func() {
					_ = proxywasm.ResumeHttpRequest()
				}()
				if res.ResourceName != "" {
					if cachedBody, buildErr := BuildGeminiCachedGenerateBody(split, res.ResourceName); buildErr == nil && len(cachedBody) > 0 {
						_ = replaceGeminiRequestBody(cachedBody)
						return
					}
				}
				_ = replaceGeminiRequestBody(request)
			},
		)
		return callErr == nil
	}

	if scopeKey != "" && redisLookup != nil {
		if LookupGeminiCachedContentRedis(scopeKey, globalUnmanagedGeminiPromptCache, redisLookup, unmanagedGeminiPromptCacheNow, func(entry PromptCacheResourceEntry, hit bool) {
			if hit {
				if cachedBody, buildErr := BuildGeminiCachedGenerateBody(split, entry.ResourceName); buildErr == nil && len(cachedBody) > 0 {
					_ = replaceGeminiRequestBody(cachedBody)
					_ = proxywasm.ResumeHttpRequest()
					return
				}
			}
			if !dispatchCreate() {
				_ = replaceGeminiRequestBody(request)
				_ = proxywasm.ResumeHttpRequest()
			}
		}) {
			return types.ActionPause, nil
		}
	}

	if !dispatchCreate() {
		return finishSync(request)
	}
	return types.ActionPause, nil
}

func (g *geminiProvider) TransformRequestBodyHeaders(ctx wrapper.HttpContext, apiName ApiName, body []byte, headers http.Header) ([]byte, error) {
	switch apiName {
	case ApiNameChatCompletion:
		return g.onChatCompletionRequestBody(ctx, body, headers)
	case ApiNameEmbeddings:
		return g.onEmbeddingsRequestBody(ctx, body, headers)
	case ApiNameImageGeneration:
		return g.onImageGenerationRequestBody(ctx, body, headers)
	}
	log.Debugf("TransformRequestBodyHeaders apiName:%s", apiName)
	return body, nil
}

func (g *geminiProvider) onImageGenerationRequestBody(ctx wrapper.HttpContext, body []byte, headers http.Header) ([]byte, error) {
	request := &imageGenerationRequest{}
	if err := g.config.parseRequestAndMapModel(ctx, request, body); err != nil {
		return nil, err
	}
	path := g.getRequestPath(ApiNameImageGeneration, request.Model, false)
	log.Debugf("request path:%s", path)
	util.OverwriteRequestPathHeader(headers, path)
	geminiRequest := g.buildGeminiImageGenerationRequest(request)
	return json.Marshal(geminiRequest)
}

func (g *geminiProvider) buildGeminiImageGenerationRequest(request *imageGenerationRequest) *geminiImageGenerationRequest {
	geminiRequest := &geminiImageGenerationRequest{
		Instances: []geminiImageGenerationInstance{{Prompt: request.Prompt}},
		Parameters: &geminiImageGenerationParameters{
			SampleCount: request.N,
		},
	}

	return geminiRequest
}

func (g *geminiProvider) onChatCompletionRequestBody(ctx wrapper.HttpContext, body []byte, headers http.Header) ([]byte, error) {
	request := &chatCompletionRequest{}
	err := g.config.parseRequestAndMapModel(ctx, request, body)
	if err != nil {
		return nil, err
	}
	path := g.getRequestPath(ApiNameChatCompletion, request.Model, request.Stream)
	util.OverwriteRequestPathHeader(headers, path)

	geminiRequest := g.buildGeminiChatRequest(request)
	return json.Marshal(geminiRequest)
}

func (g *geminiProvider) onEmbeddingsRequestBody(ctx wrapper.HttpContext, body []byte, headers http.Header) ([]byte, error) {
	request := &embeddingsRequest{}
	if err := g.config.parseRequestAndMapModel(ctx, request, body); err != nil {
		return nil, err
	}
	path := g.getRequestPath(ApiNameEmbeddings, request.Model, false)
	util.OverwriteRequestPathHeader(headers, path)

	geminiRequest := g.buildBatchEmbeddingRequest(request)
	return json.Marshal(geminiRequest)
}

func (g *geminiProvider) OnStreamingResponseBody(ctx wrapper.HttpContext, name ApiName, chunk []byte, isLastChunk bool) ([]byte, error) {
	log.Debugf("chunk body:%s", string(chunk))
	if isLastChunk || len(chunk) == 0 {
		return nil, nil
	}
	if name != ApiNameChatCompletion {
		return chunk, nil
	}
	// sample end event response:
	// data: {"candidates": [{"content": {"parts": [{"text": "我是 Gemini，一个大型多模态模型，由 Google 训练。我的职责是尽我所能帮助您，并尽力提供全面且信息丰富的答复。"}],"role": "model"},"finishReason": "STOP","index": 0,"safetyRatings": [{"category": "HARM_CATEGORY_SEXUALLY_EXPLICIT","probability": "NEGLIGIBLE"},{"category": "HARM_CATEGORY_HATE_SPEECH","probability": "NEGLIGIBLE"},{"category": "HARM_CATEGORY_HARASSMENT","probability": "NEGLIGIBLE"},{"category": "HARM_CATEGORY_DANGEROUS_CONTENT","probability": "NEGLIGIBLE"}]}],"usageMetadata": {"promptTokenCount": 2,"candidatesTokenCount": 35,"totalTokenCount": 37}}
	responseBuilder := &strings.Builder{}
	lines := strings.Split(string(chunk), "\n")
	for _, data := range lines {
		if len(data) < 6 {
			// ignore blank line or wrong format
			continue
		}
		data = data[6:]
		var geminiResp geminiChatResponse
		if err := json.Unmarshal([]byte(data), &geminiResp); err != nil {
			log.Errorf("unable to unmarshal gemini response: %v", err)
			continue
		}
		response := g.buildChatCompletionStreamResponse(ctx, &geminiResp)
		responseBody, err := json.Marshal(response)
		if err != nil {
			log.Errorf("unable to marshal response: %v", err)
			return nil, err
		}
		g.appendResponse(responseBuilder, string(responseBody))
	}
	modifiedResponseChunk := responseBuilder.String()
	log.Debugf("=== modified response chunk: %s", modifiedResponseChunk)
	return []byte(modifiedResponseChunk), nil
}

func (g *geminiProvider) TransformResponseBody(ctx wrapper.HttpContext, apiName ApiName, body []byte) ([]byte, error) {
	switch apiName {
	case ApiNameChatCompletion:
		return g.onChatCompletionResponseBody(ctx, body)
	case ApiNameEmbeddings:
		return g.onEmbeddingsResponseBody(ctx, body)
	case ApiNameImageGeneration:
		return g.onImageGenerationResponseBody(ctx, body)
	default:
		return body, nil
	}
}

func (g *geminiProvider) onImageGenerationResponseBody(ctx wrapper.HttpContext, body []byte) ([]byte, error) {
	geminiResponse := &geminiImageGenerationResponse{}
	if err := json.Unmarshal(body, geminiResponse); err != nil {
		return nil, fmt.Errorf("unable to unmarshal gemini image generation response: %v", err)
	}
	response := g.buildImageGenerationResponse(ctx, geminiResponse)
	return json.Marshal(response)
}

func (g *geminiProvider) buildImageGenerationResponse(ctx wrapper.HttpContext, geminiResponse *geminiImageGenerationResponse) *imageGenerationResponse {
	data := make([]imageGenerationData, len(geminiResponse.Predictions))
	for i, prediction := range geminiResponse.Predictions {
		data[i] = imageGenerationData{
			B64: prediction.BytesBase64Encoded,
		}
	}
	response := &imageGenerationResponse{
		Created: time.Now().UnixMilli() / 1000,
		Data:    data,
	}
	return response
}

func (g *geminiProvider) onChatCompletionResponseBody(ctx wrapper.HttpContext, body []byte) ([]byte, error) {
	log.Debugf("chat completion response body:%s", string(body))
	geminiResponse := &geminiChatResponse{}
	if err := json.Unmarshal(body, geminiResponse); err != nil {
		return nil, fmt.Errorf("unable to unmarshal gemini chat response: %v", err)
	}
	if geminiResponse.Error != nil {
		return nil, fmt.Errorf("gemini chat completion response error, error_code: %d, error_status:%s, error_message: %s",
			geminiResponse.Error.Code, geminiResponse.Error.Status, geminiResponse.Error.Message)
	}
	response := g.buildChatCompletionResponse(ctx, geminiResponse)
	return json.Marshal(response)
}

func (g *geminiProvider) onEmbeddingsResponseBody(ctx wrapper.HttpContext, body []byte) ([]byte, error) {
	geminiResponse := &geminiEmbeddingResponse{}
	if err := json.Unmarshal(body, geminiResponse); err != nil {
		return nil, fmt.Errorf("unable to unmarshal gemini embeddings response: %v", err)
	}
	if geminiResponse.Error != nil {
		return nil, fmt.Errorf("gemini embeddings response error, error_code: %d, error_status:%s, error_message: %s",
			geminiResponse.Error.Code, geminiResponse.Error.Status, geminiResponse.Error.Message)
	}
	response := g.buildEmbeddingsResponse(ctx, geminiResponse)
	return json.Marshal(response)
}

func (g *geminiProvider) getRequestPath(apiName ApiName, model string, stream bool) string {
	action := ""
	if g.config.apiVersion == "" {
		g.config.apiVersion = geminiDefaultApiVersion
	}
	switch apiName {
	case ApiNameModels:
		return fmt.Sprintf("/%s/%s", g.config.apiVersion, geminiModelsPath)
	case ApiNameEmbeddings:
		action = geminiEmbeddingPath
	case ApiNameChatCompletion:
		if stream {
			action = geminiChatCompletionStreamPath
		} else {
			action = geminiChatCompletionPath
		}
	case ApiNameImageGeneration:
		action = geminiImageGenerationPath
	case ApiNameGeminiGenerateContent:
		action = geminiChatCompletionPath
	case ApiNameGeminiStreamGenerateContent:
		action = geminiChatCompletionStreamPath
	}
	return fmt.Sprintf("/%s/models/%s:%s", g.config.apiVersion, model, action)
}

type geminiGenerationContentRequest struct {
	// Model and Stream are only used when using the gemini original protocol
	Model             string                     `json:"model,omitempty"`
	Stream            bool                       `json:"stream,omitempty"`
	Contents          []geminiChatContent        `json:"contents"`
	SystemInstruction *geminiChatContent         `json:"system_instruction,omitempty"`
	SafetySettings    []geminiChatSafetySetting  `json:"safetySettings,omitempty"`
	GenerationConfig  geminiChatGenerationConfig `json:"generationConfig,omitempty"`
	Tools             []geminiChatTools          `json:"tools,omitempty"`
}

type geminiChatContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiChatSafetySetting struct {
	Category  string `json:"category"`
	Threshold string `json:"threshold"`
}

type geminiThinkingConfig struct {
	IncludeThoughts bool  `json:"includeThoughts,omitempty"`
	ThinkingBudget  int64 `json:"thinkingBudget,omitempty"`
}

type geminiChatGenerationConfig struct {
	Temperature        float64               `json:"temperature,omitempty"`
	TopP               float64               `json:"topP,omitempty"`
	TopK               int64                 `json:"topK,omitempty"`
	Seed               int64                 `json:"seed,omitempty"`
	Logprobs           bool                  `json:"logprobs,omitempty"`
	MaxOutputTokens    int                   `json:"maxOutputTokens,omitempty"`
	CandidateCount     int                   `json:"candidateCount,omitempty"`
	StopSequences      []string              `json:"stopSequences,omitempty"`
	PresencePenalty    int64                 `json:"presencePenalty,omitempty"`
	FrequencyPenalty   int64                 `json:"frequencyPenalty,omitempty"`
	ResponseModalities []string              `json:"responseModalities,omitempty"`
	NegativePrompt     string                `json:"negativePrompt,omitempty"`
	ThinkingConfig     *geminiThinkingConfig `json:"thinkingConfig,omitempty"`
	MediaResolution    string                `json:"mediaResolution,omitempty"`
}

type geminiChatTools struct {
	FunctionDeclarations any `json:"function_declarations,omitempty"`
}

type geminiPart struct {
	Text         string              `json:"text,omitempty"`
	InlineData   *geminiInlineData   `json:"inlineData,omitempty"`
	FunctionCall *geminiFunctionCall `json:"functionCall,omitempty"`
}

type geminiInlineData struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

type geminiFunctionCall struct {
	FunctionName string          `json:"name"`
	Arguments    json.RawMessage `json:"args"`
}

// geminiImageGenerationRequest is the request body for generate image using Imagen 3
type geminiImageGenerationRequest struct {
	Instances  []geminiImageGenerationInstance  `json:"instances"`
	Parameters *geminiImageGenerationParameters `json:"parameters,omitempty"`
}

type geminiImageGenerationInstance struct {
	Prompt string `json:"prompt"`
}

type geminiImageGenerationParameters struct {
	SampleCount int    `json:"sampleCount,omitempty"`
	AspectRatio string `json:"aspectRatio,omitempty"`
}

type geminiImageGenerationPrediction struct {
	BytesBase64Encoded string `json:"bytesBase64Encoded"`
	MimeType           string `json:"mimeType"`
}

type geminiImageGenerationResponse struct {
	Predictions []geminiImageGenerationPrediction `json:"predictions"`
}

func (g *geminiProvider) buildGeminiChatRequest(request *chatCompletionRequest) *geminiGenerationContentRequest {
	var safetySettings []geminiChatSafetySetting
	for category, threshold := range g.config.geminiSafetySetting {
		safetySettings = append(safetySettings, geminiChatSafetySetting{
			Category:  category,
			Threshold: threshold,
		})
	}

	geminiRequest := geminiGenerationContentRequest{
		Contents:       make([]geminiChatContent, 0, len(request.Messages)),
		SafetySettings: safetySettings,
		GenerationConfig: geminiChatGenerationConfig{
			Temperature:        request.Temperature,
			TopP:               request.TopP,
			MaxOutputTokens:    request.MaxTokens,
			PresencePenalty:    int64(request.PresencePenalty),
			FrequencyPenalty:   int64(request.FrequencyPenalty),
			Logprobs:           request.Logprobs,
			ResponseModalities: request.Modalities,
		},
	}

	if geminiThinkingModels[request.Model] {
		geminiRequest.GenerationConfig.ThinkingConfig = &geminiThinkingConfig{
			IncludeThoughts: true,
			ThinkingBudget:  g.config.geminiThinkingBudget,
		}
	}

	if request.Tools != nil {
		functions := make([]function, 0, len(request.Tools))
		for _, tool := range request.Tools {
			functions = append(functions, tool.Function)
		}
		geminiRequest.Tools = []geminiChatTools{
			{
				FunctionDeclarations: functions,
			},
		}
	}
	// shouldAddDummyModelMessage := false
	for _, message := range request.Messages {
		content := geminiChatContent{
			Role:  message.Role,
			Parts: []geminiPart{},
		}

		for _, c := range message.ParseContent() {
			switch c.Type {
			case contentTypeText:
				content.Parts = append(content.Parts, geminiPart{
					Text: c.Text,
				})
			case contentTypeImageUrl:
				content.Parts = append(content.Parts, g.handleContentTypeImageUrl(c.ImageUrl))
			default:
				log.Debugf("currently gemini did not support this type: %s", c.Type)
			}
		}

		// there's no assistant role in gemini and API shall vomit if role is not user or model
		switch content.Role {
		case roleSystem:
			content.Role = ""
			geminiRequest.SystemInstruction = &content
			continue
		case roleAssistant:
			content.Role = "model"
		}
		geminiRequest.Contents = append(geminiRequest.Contents, content)

	}

	return &geminiRequest
}

func (g *geminiProvider) countImageUrl(request *geminiGenerationContentRequest) int {
	totalImages := 0
	for _, c := range request.Contents {
		for _, p := range c.Parts {
			if p.InlineData != nil && g.isUrl(p.InlineData.Data) {
				totalImages += 1
			}
		}
	}
	return totalImages
}

func (g *geminiProvider) processImageURL(ctx wrapper.HttpContext, body []byte) (types.Action, error) {
	request := &geminiGenerationContentRequest{}
	err := json.Unmarshal(body, request)
	if err != nil {
		log.Errorf("failed to unmarshal geminiGenerationRequest while handle multi modal")
		return types.ActionContinue, err
	}
	var totalImages int
	if totalImages = g.countImageUrl(request); totalImages == 0 {
		return g.finalizeGeminiChatRequest(ctx, body, false)
	}

	if err := g.processImageURLWithCallback(ctx, body, totalImages, func(updatedBody []byte, err error) {
		if err != nil {
			log.Errorf("failed to get image while handle multi modal: %v", err)
			util.ErrorHandler("ai-proxy.gemini.fetch_image_failed", err)
			return
		}
		if _, finalizeErr := g.finalizeGeminiChatRequest(ctx, updatedBody, true); finalizeErr != nil {
			util.ErrorHandler("ai-proxy.gemini.replace_request_body_failed", finalizeErr)
		}
	}); err != nil {
		return types.ActionContinue, err
	}

	return types.ActionPause, nil
}

func (g *geminiProvider) processImageURLWithCallback(ctx wrapper.HttpContext, body []byte, totalImages int, callback func([]byte, error)) error {
	request := &geminiGenerationContentRequest{}
	err := json.Unmarshal(body, request)
	if err != nil {
		log.Errorf("failed to unmarshal geminiGenerationRequest while handle multi modal: %v", err)
		return err
	}

	pending := totalImages
	var callbackErr []error

	for ci, c := range request.Contents {
		for pi := range c.Parts {
			p := &request.Contents[ci].Parts[pi]
			if p.InlineData != nil && g.isUrl(p.InlineData.Data) {
				g.getImageInlineDataWithCallback(p.InlineData.Data, func(gid *geminiInlineData, err error) {
					if err != nil {
						log.Errorf("image %s fetch failed: %v", p.InlineData.Data, err)
						callbackErr = append(callbackErr, err)
					} else {
						*p.InlineData = *gid
						log.Debugf("[gemini] fetched external image %d/%d", totalImages-pending+1, totalImages)
					}

					pending -= 1
					if pending == 0 {
						body, err := json.Marshal(request)
						if err != nil {
							log.Errorf("failed to marshal request while processImageURL: %v", err)
							callbackErr = append(callbackErr, err)
						}
						callback(body, errors.Join(callbackErr...))
					}
				})
			}
		}
	}
	return nil
}

func (g *geminiProvider) handleContentTypeImageUrl(c *chatMessageContentImageUrl) (part geminiPart) {
	if g.isUrl(c.Url) {
		part.InlineData = &geminiInlineData{
			Data: c.Url,
		}
		return
	}
	part.InlineData = g.baseStr2InlineData(c.Url)
	return
}

func (g *geminiProvider) isUrl(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https")
}

func (g *geminiProvider) baseStr2InlineData(baseStr string) *geminiInlineData {
	if strings.HasPrefix(baseStr, "data:") {
		p := strings.SplitN(baseStr, ";", 2)
		if len(p) != 2 {
			log.Errorf("invalid base64 string: %s", p)
			return nil
		}

		mime := strings.TrimPrefix(p[0], "data:")
		baseData := strings.TrimPrefix(p[1], "base64,")
		return &geminiInlineData{
			MimeType: mime,
			Data:     baseData,
		}
	}
	log.Errorf("invalid base64 string: %s", baseStr)
	return &geminiInlineData{
		MimeType: "",
		Data:     "",
	}
}

func (g *geminiProvider) getImageInlineDataWithCallback(raw string, callback func(*geminiInlineData, error)) {

	responseCallback := func(statusCode int, responseHeaders http.Header, responseBody []byte) {
		if statusCode != http.StatusOK {
			callback(nil, fmt.Errorf("get %s failed, status: %v", raw, statusCode))
			return
		}
		resReader := bytes.NewReader(responseBody)
		const maxSize = 100 << 20
		data, err := io.ReadAll(io.LimitReader(resReader, maxSize+1))
		if err != nil {
			callback(nil, fmt.Errorf("read %v response data failed: %v", raw, err))
			return
		}
		if len(data) > maxSize {
			callback(nil, fmt.Errorf("%v exceed max image size 100MB", raw))
			return
		}

		mimeType := http.DetectContentType(data)
		base64Data := base64.StdEncoding.EncodeToString(data)

		callback(&geminiInlineData{
			MimeType: mimeType,
			Data:     base64Data,
		}, nil)
	}

	timeout := (time.Second * 30).Milliseconds()

	headers := [][2]string{
		{"Accept", "image/*"},
		{"User-Agent", "Mozilla/5.0 (compatible; AI-Proxy/1.0)"},
		{"Referer", "https://www.google.com/"},
	}
	if g.client == nil {
		log.Error("client is nil")
		return
	}
	err := g.client.Get(raw, headers, responseCallback, uint32(timeout))
	if err != nil {
		log.Errorf("failed to get image %s data", raw)
		callback(nil, fmt.Errorf("failed to get image %s", raw))
		return
	}
}

type geminiBatchEmbeddingRequest struct {
	// Model are only used when using the gemini original protocol
	Model    string                   `json:"model,omitempty"`
	Requests []geminiEmbeddingRequest `json:"requests"`
}

type geminiEmbeddingRequest struct {
	Model                string            `json:"model"`
	Content              geminiChatContent `json:"content"`
	TaskType             string            `json:"taskType,omitempty"`
	Title                string            `json:"title,omitempty"`
	OutputDimensionality int               `json:"outputDimensionality,omitempty"`
}

func (g *geminiProvider) buildBatchEmbeddingRequest(request *embeddingsRequest) *geminiBatchEmbeddingRequest {
	inputs := request.ParseInput()
	requests := make([]geminiEmbeddingRequest, len(inputs))
	model := fmt.Sprintf("models/%s", request.Model)

	for i, input := range inputs {
		requests[i] = geminiEmbeddingRequest{
			Model: model,
			Content: geminiChatContent{
				Parts: []geminiPart{
					{
						Text: input,
					},
				},
			},
		}
	}

	return &geminiBatchEmbeddingRequest{
		Requests: requests,
	}
}

type geminiChatResponse struct {
	Candidates     []geminiChatCandidate    `json:"candidates"`
	PromptFeedback geminiChatPromptFeedback `json:"promptFeedback"`
	UsageMetadata  geminiUsageMetadata      `json:"usageMetadata"`
	Error          *geminiResponseError     `json:"error,omitempty"`
}

type geminiChatCandidate struct {
	Content       geminiChatContent        `json:"content"`
	FinishReason  string                   `json:"finishReason"`
	Index         int64                    `json:"index"`
	SafetyRatings []geminiChatSafetyRating `json:"safetyRatings"`
}

type geminiChatPromptFeedback struct {
	SafetyRatings []geminiChatSafetyRating `json:"safetyRatings"`
}

type geminiUsageMetadata struct {
	PromptTokenCount     int `json:"promptTokenCount,omitempty"`
	CandidatesTokenCount int `json:"candidatesTokenCount,omitempty"`
	TotalTokenCount      int `json:"totalTokenCount,omitempty"`
}

type geminiResponseError struct {
	Code    int    `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
	Status  string `json:"status,omitempty"`
}

type geminiChatSafetyRating struct {
	Category    string `json:"category"`
	Probability string `json:"probability"`
}

func (g *geminiProvider) buildChatCompletionResponse(ctx wrapper.HttpContext, response *geminiChatResponse) *chatCompletionResponse {
	fullTextResponse := chatCompletionResponse{
		Id:      fmt.Sprintf("chatcmpl-%s", uuid.New().String()),
		Object:  objectChatCompletion,
		Created: time.Now().UnixMilli() / 1000,
		Model:   ctx.GetStringContext(ctxKeyFinalRequestModel, ""),
		Usage: &usage{
			PromptTokens:     response.UsageMetadata.PromptTokenCount,
			CompletionTokens: response.UsageMetadata.CandidatesTokenCount,
			TotalTokens:      response.UsageMetadata.TotalTokenCount,
		},
	}
	for _, candidate := range response.Candidates {
		message := g.buildChatMessage(&candidate)
		reason := geminiOpenAIFinishReason(candidate.FinishReason)
		if reason == finishReasonStop && len(message.ToolCalls) != 0 {
			reason = "tool_calls"
		}
		fullTextResponse.Choices = append(fullTextResponse.Choices, chatCompletionChoice{
			Index: int(candidate.Index), Message: message, FinishReason: util.Ptr(reason),
		})
	}
	return &fullTextResponse
}

func (g *geminiProvider) buildChatMessage(candidate *geminiChatCandidate) *chatMessage {
	var text strings.Builder
	for _, part := range candidate.Content.Parts {
		if part.InlineData != nil {
			text.WriteString(part.InlineData.Data)
		} else {
			text.WriteString(part.Text)
		}
	}
	return &chatMessage{Role: roleAssistant, Content: text.String(), ToolCalls: g.buildToolCalls(candidate)}
}

func (g *geminiProvider) buildToolCalls(candidate *geminiChatCandidate) []toolCall {
	var calls []toolCall
	for _, part := range candidate.Content.Parts {
		if part.FunctionCall == nil {
			continue
		}
		arguments := part.FunctionCall.Arguments
		if len(arguments) == 0 {
			arguments = json.RawMessage("{}")
		}
		calls = append(calls, toolCall{
			Index: len(calls), Id: fmt.Sprintf("call_%s", uuid.New().String()), Type: "function",
			Function: functionCall{Arguments: string(arguments), Name: part.FunctionCall.FunctionName},
		})
	}
	return calls
}

type geminiStreamState struct {
	id            string
	nextToolIndex map[int64]int
}

func (g *geminiProvider) buildChatCompletionStreamResponse(ctx wrapper.HttpContext, geminiResp *geminiChatResponse) *chatCompletionResponse {
	// This belongs to the original HTTP request context, not provider/global state.
	state, exists := ctx.GetContext("gemini.response_stream_state").(*geminiStreamState)
	if !exists {
		state = &geminiStreamState{id: fmt.Sprintf("chatcmpl-%s", uuid.New().String()), nextToolIndex: make(map[int64]int)}
		ctx.SetContext("gemini.response_stream_state", state)
	}
	response := &chatCompletionResponse{
		Id: state.id, Object: objectChatCompletionChunk, Created: time.Now().UnixMilli() / 1000,
		Model: ctx.GetStringContext(ctxKeyFinalRequestModel, ""),
		Usage: &usage{PromptTokens: geminiResp.UsageMetadata.PromptTokenCount, CompletionTokens: geminiResp.UsageMetadata.CandidatesTokenCount, TotalTokens: geminiResp.UsageMetadata.TotalTokenCount},
	}
	for _, candidate := range geminiResp.Candidates {
		message := g.buildChatMessage(&candidate)
		prior := state.nextToolIndex[candidate.Index]
		for index := range message.ToolCalls {
			message.ToolCalls[index].Index += prior
		}
		state.nextToolIndex[candidate.Index] += len(message.ToolCalls)
		choice := chatCompletionChoice{Index: int(candidate.Index), Delta: message}
		// Google may send finishReason in a separate frame with no content.parts.
		if candidate.FinishReason != "" {
			reason := geminiOpenAIFinishReason(candidate.FinishReason)
			if reason == finishReasonStop && state.nextToolIndex[candidate.Index] != 0 {
				reason = "tool_calls"
			}
			choice.FinishReason = util.Ptr(reason)
		}
		response.Choices = append(response.Choices, choice)
	}
	return response
}

type geminiEmbeddingResponse struct {
	Embeddings []geminiEmbeddingData `json:"embeddings"`
	Error      *geminiResponseError  `json:"error,omitempty"`
}

type geminiEmbeddingData struct {
	Values []float64 `json:"values"`
}

func (g *geminiProvider) buildEmbeddingsResponse(ctx wrapper.HttpContext, geminiResp *geminiEmbeddingResponse) *embeddingsResponse {
	response := embeddingsResponse{
		Object: "list",
		Data:   make([]embedding, 0, len(geminiResp.Embeddings)),
		Model:  ctx.GetContext(ctxKeyFinalRequestModel).(string),
		Usage: usage{
			TotalTokens: 0,
		},
	}
	for index, item := range geminiResp.Embeddings {
		response.Data = append(response.Data, embedding{
			Object:    `embedding`,
			Index:     index,
			Embedding: item.Values,
		})
	}
	return &response
}

func (g *geminiProvider) appendResponse(responseBuilder *strings.Builder, responseBody string) {
	responseBuilder.WriteString(fmt.Sprintf("%s %s\n\n", streamDataItemKey, responseBody))
}

func (g *geminiProvider) GetApiName(path string) ApiName {
	if strings.Contains(path, geminiChatCompletionPath) || strings.Contains(path, geminiChatCompletionStreamPath) {
		return ApiNameChatCompletion
	}
	if strings.Contains(path, geminiEmbeddingPath) {
		return ApiNameEmbeddings
	}
	if strings.Contains(path, geminiImageGenerationPath) {
		return ApiNameImageGeneration
	}
	return ""
}

// Gemini terminal reasons have different names from the OpenAI wire contract.
func geminiOpenAIFinishReason(reason string) string {
	switch reason {
	case "MAX_TOKENS":
		return "length"
	case "SAFETY", "RECITATION", "LANGUAGE", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "IMAGE_RECITATION":
		return "content_filter"
	default:
		return strings.ToLower(reason)
	}
}
