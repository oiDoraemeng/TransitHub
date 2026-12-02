package model_proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"transithub/backend/internal/modules/upstream"
)

const (
	memoryReplayLimit                     = 1 << 20
	directMaxAttempts                     = 3
	smartGroupAttempts                    = 2
	smartGroupFirstResponseHeaderTimeout  = 90 * time.Second
	smartGroupSecondResponseHeaderTimeout = 60 * time.Second
	smartGroupStartupBudget               = smartGroupFirstResponseHeaderTimeout + smartGroupSecondResponseHeaderTimeout
	firstSSEEventLimit                    = 1 << 20
)

func (s *Service) PublicHandler() http.Handler {
	return http.HandlerFunc(s.handlePublic)
}

func (s *Service) handlePublic(w http.ResponseWriter, r *http.Request) {
	if !supportedPublicEndpoint(r.Method, r.URL.Path) {
		writeOpenAIError(w, http.StatusNotFound, "unsupported_endpoint", "only /v1/models, /v1/embeddings, /v1/chat/completions, /v1/responses, /v1/responses/compact, /v1/messages and /v1beta/models/* are supported")
		return
	}
	token := publicAPIKey(r.Header)
	if token == "" {
		writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "missing API key")
		return
	}
	target, err := s.ResolvePublicTarget(r.Context(), token)
	if err != nil {
		var reqErr *requestError
		if errors.As(err, &reqErr) {
			writeOpenAIError(w, reqErr.Status, "invalid_api_key", reqErr.Message)
			return
		}
		writeOpenAIError(w, http.StatusInternalServerError, "proxy_error", "failed to resolve proxy key")
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/v1/models" && target.Group != nil {
		if !s.loadPublicGroupModels(w, r, target.Group) {
			return
		}
		s.writeGroupModels(w, target.Group)
		return
	}
	if r.Method == http.MethodGet && r.URL.Path == "/v1beta/models" && target.Group != nil {
		if !s.loadPublicGroupModels(w, r, target.Group) {
			return
		}
		s.writeGroupGeminiModels(w, target.Group)
		return
	}
	if target.Route != nil {
		s.proxyDirect(w, r, *target.Route)
		return
	}
	s.proxySmartGroup(w, r, *target.Group)
}

func (s *Service) loadPublicGroupModels(w http.ResponseWriter, r *http.Request, group *SmartGroup) bool {
	models, err := s.repository.GroupModels(r.Context(), group.ID)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "proxy_error", "failed to load smart group models")
		return false
	}
	group.Models = models
	return true
}

func supportedPublicEndpoint(method, path string) bool {
	if strings.HasPrefix(path, "/v1beta/") {
		return supportedGeminiEndpoint(method, path)
	}
	if method == http.MethodGet {
		return path == "/v1/models"
	}
	if method == http.MethodPost {
		switch path {
		case "/v1/embeddings", "/v1/chat/completions", "/v1/responses", "/v1/responses/compact", "/v1/messages":
			return true
		}
	}
	return false
}

func supportedGeminiEndpoint(method, path string) bool {
	const modelsPath = "/v1beta/models"
	if path == modelsPath {
		return method == http.MethodGet
	}
	if !strings.HasPrefix(path, modelsPath+"/") {
		return false
	}
	modelAction := strings.TrimPrefix(path, modelsPath+"/")
	if modelAction == "" || strings.Contains(modelAction, "/") {
		return false
	}
	if method == http.MethodGet {
		return !strings.Contains(modelAction, ":")
	}
	model, action, ok := strings.Cut(modelAction, ":")
	if method != http.MethodPost || !ok || strings.TrimSpace(model) == "" {
		return false
	}
	return action == "generateContent" || action == "streamGenerateContent"
}

func (s *Service) writeGroupModels(w http.ResponseWriter, group *SmartGroup) {
	data := make([]map[string]any, 0, len(group.Models))
	for _, model := range groupModelsWithMappings(group) {
		raw := make(map[string]any, len(model.Raw)+1)
		for key, value := range model.Raw {
			raw[key] = value
		}
		raw["id"] = model.ID
		if _, ok := raw["object"]; !ok {
			raw["object"] = "model"
		}
		raw["effective_concurrency"] = model.EffectiveConcurrency
		data = append(data, raw)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ModelsResponse{Object: "list", Data: data})
}

func (s *Service) writeGroupGeminiModels(w http.ResponseWriter, group *SmartGroup) {
	models := make([]map[string]any, 0, len(group.Models))
	for _, model := range groupModelsWithMappings(group) {
		id := strings.TrimPrefix(model.ID, "models/")
		models = append(models, map[string]any{
			"name":                       "models/" + id,
			"baseModelId":                id,
			"displayName":                id,
			"supportedGenerationMethods": []string{"generateContent", "streamGenerateContent"},
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"models": models})
}

func groupModelsWithMappings(group *SmartGroup) []Model {
	return group.Models
}

func (s *Service) proxyDirect(w http.ResponseWriter, incoming *http.Request, route Route) {
	if s.serveLocalEmbeddings(w, incoming) {
		return
	}
	source := incoming.Body
	if source == nil {
		source = http.NoBody
	}
	replay, err := newReplayBody(source, s.maxRequestBytes)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			writeOpenAIError(w, http.StatusRequestEntityTooLarge, "request_too_large", fmt.Sprintf("request body exceeds %d bytes", s.maxRequestBytes))
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return
	}
	defer replay.Close()
	modelID, _ := requestModelID(incoming, replay)
	responseMapping, err := newMappedResponseContext(incoming, replay, modelID, nil)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "failed to read request model")
		return
	}
	if payload, parseErr := replay.Object(); parseErr == nil {
		var media requestMedia
		incoming, media = withRequestMedia(incoming, payload, modelID)
		if (media.Audio || media.Video) && !nativeGeminiModel(modelID) {
			writeOpenAIError(w, http.StatusBadRequest, "unsupported_media", "audio and video require a native Gemini model")
			return
		}
	}
	probeSpec := routeProbeSpec{ModelID: modelID, Path: incoming.URL.Path}
	leaseID, _ := randomID("req_")
	lease, ok, err := s.limiter.AcquireForModel(incoming.Context(), route, newLeaseID(leaseID, route.ID), probeSpec)
	if errors.Is(err, errModelPaused) {
		writeModelPaused(w, incoming.URL.Path)
		return
	}
	if errors.Is(err, errRoutePaused) {
		writeRoutePaused(w)
		return
	}
	if err != nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "concurrency_backend_unavailable", "concurrency service is unavailable")
		return
	}
	if !ok {
		w.Header().Set("Retry-After", "1")
		writeOpenAIError(w, http.StatusTooManyRequests, "route_concurrency_exceeded", "proxy route concurrency is full")
		return
	}
	defer lease.Release(context.Background())

	var lastStatus int
	var lastResponse *http.Response
	var lastAttemptErr error
	attempts := 0
	for attempt := 0; attempt < directMaxAttempts; attempt++ {
		if attempt > 0 {
			allowed, err := s.limiter.routeRetryAllowed(incoming.Context(), lease)
			if err != nil || !allowed {
				break
			}
		}
		attempts++
		response, retryable, attemptErr := s.performAttempt(incoming, route, replay.Open, nil, responseMapping, false)
		var mediaErr *mediaInputError
		if errors.As(attemptErr, &mediaErr) {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_media_input", mediaErr.Error())
			return
		}
		lastResponse, lastAttemptErr = response, attemptErr
		if attemptErr == nil && !retryable {
			completed, readErr := s.writeUpstreamResponse(w, response)
			s.recordSuccessfulRouteRequest(incoming.Context(), route.ID, response, completed, readErr)
			if completed || readErr != nil || response.StatusCode >= 300 {
				s.observeRouteRequest(incoming.Context(), lease, probeSpec, response, readErr, route)
			}
			return
		}
		if response != nil {
			lastStatus = response.StatusCode
			response.Body.Close()
			if responseHealth(response).modelMissing {
				break
			}
		}
		if attempt+1 < directMaxAttempts && waitForProxyRetry(incoming.Context(), attempt) {
			continue
		}
		break
	}
	s.observeRouteRequest(incoming.Context(), lease, probeSpec, lastResponse, lastAttemptErr, route)
	message := fmt.Sprintf("upstream remained unavailable after %d automatic attempts", attempts)
	if lastStatus != 0 {
		message += fmt.Sprintf(" (last status %d)", lastStatus)
	}
	writeOpenAIError(w, http.StatusBadGateway, "upstream_unavailable", message)
}

func waitForProxyRetry(ctx context.Context, attempt int) bool {
	delay := 250 * time.Millisecond * time.Duration(1<<attempt)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (s *Service) proxySmartGroup(w http.ResponseWriter, incoming *http.Request, group SmartGroup) {
	if s.serveLocalEmbeddings(w, incoming) {
		return
	}
	replay, err := newReplayBody(incoming.Body, s.maxRequestBytes)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			writeOpenAIError(w, http.StatusRequestEntityTooLarge, "request_too_large", fmt.Sprintf("request body exceeds %d bytes", s.maxRequestBytes))
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return
	}
	defer replay.Close()
	incoming = s.withUsageCorrection(incoming, replay, group)
	if _, err := replay.Object(); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "request body must contain one JSON object")
		return
	}
	modelID, err := requestModelID(incoming, replay)
	if err != nil || strings.TrimSpace(modelID) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "model is required")
		return
	}
	payload, _ := replay.Object()
	capabilities := inspectRequestCapabilities(payload)
	incoming, media := withRequestMedia(incoming, payload, modelID)
	var keywordStreaming bool
	var keywordInputTokens int
	var keywordInputText string
	if len(group.Keywords) > 0 {
		keywordStreaming, keywordInputTokens, keywordInputText, err = requestPolicyFactsWithText(incoming, replay)
		if err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "failed to parse request body")
			return
		}
	}
	if !capabilities.present() && s.serveGroupFingerprintReply(w, incoming, group, replay, modelID) {
		return
	}
	if !capabilities.present() && s.serveGroupLocalReply(w, incoming, group, replay, modelID) {
		return
	}
	keywordMatches := matchedGroupKeywords(group.Keywords, keywordInputText)
	requestID, _ := randomID("req_")
	keywordIndexes := []int{}
	for index, keyword := range group.Keywords {
		for _, matched := range keywordMatches {
			if strings.EqualFold(strings.TrimSpace(keyword), matched) {
				keywordIndexes = append(keywordIndexes, index)
				break
			}
		}
	}
	decisions := []memberSelectionDecision{}
	logSelection := func() {
		logMemberSelection(requestID, group.ID, modelID, incoming.URL.Path, capabilities, keywordIndexes, decisions)
	}
	candidates, err := s.smartGroupCandidates(incoming.Context(), group, modelID)
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "proxy_error", "failed to load smart group members")
		return
	}
	if len(candidates) == 0 {
		s.refreshGroupModels(incoming.Context(), group.ID)
		candidates, err = s.smartGroupCandidates(incoming.Context(), group, modelID)
	}
	if err != nil || len(candidates) == 0 {
		writeOpenAIError(w, http.StatusNotFound, "model_not_found", "no enabled smart group member supports this model")
		return
	}
	fallbackConfigured := false
	for _, route := range candidates {
		fallbackConfigured = fallbackConfigured || route.RequestMatchMode == RequestMatchModeMatchOrFallback
	}
	if incoming.URL.Path != compactPath {
		filtered := filterRoutesByRequest(capabilities, candidates, modelID)
		decisions = appendSelectionExclusions(decisions, candidates, filtered, func(route Route) string {
			return requestExclusionReason(route, capabilities, modelID)
		})
		candidates = filtered
		if len(candidates) == 0 {
			logSelection()
			writeOpenAIError(w, http.StatusServiceUnavailable, "request_capability_unavailable", "no smart group member matches the request capability policy")
			return
		}
	}
	nativeGate := newNativeCapabilityGate(candidates, capabilities, modelID)
	ordinaryTools := inspectOrdinaryServerTools(payload)
	media.PDF = media.PDF || capabilities.PDF
	mediaFiltered := filterMediaRoutes(candidates, media, incoming)
	decisions = appendSelectionExclusions(decisions, candidates, mediaFiltered, func(Route) string { return "media_protocol_unsupported" })
	candidates = mediaFiltered
	if len(candidates) == 0 {
		logSelection()
		writeOpenAIError(w, http.StatusServiceUnavailable, "media_route_unavailable", "no eligible media input member supports this audio/video request or native file reference")
		return
	}
	compact := incoming.URL.Path == compactPath
	keywordFiltering := false
	// Audio/video already require a media input member. Its keyword rules select
	// text traffic and must not exclude an attachment it is required to handle.
	if !compact && !media.Audio && !media.Video {
		for _, candidate := range candidates {
			if candidate.KeywordMatchMode != KeywordMatchModeDisabled || candidate.RequestMatchMode == RequestMatchModeMatchOrFallback {
				keywordFiltering = true
				break
			}
		}
	}
	var inputText string
	var policyErr error
	var streaming bool
	var inputTokens int
	if keywordFiltering && len(group.Keywords) > 0 {
		streaming, inputTokens, inputText = keywordStreaming, keywordInputTokens, keywordInputText
	} else {
		streaming, inputTokens, policyErr = requestPolicyFacts(incoming, replay)
	}
	if policyErr != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "failed to parse request body")
		return
	}
	eligible := make([]Route, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.SchedulingPaused {
			decisions = append(decisions, memberSelectionDecision{candidate.ID, "scheduling_paused"})
			continue
		}
		// Compact is a non-streaming maintenance request. Search all enabled
		// members supporting this model instead of applying inference policies.
		if !compact && candidate.StreamOnly && !streaming {
			decisions = append(decisions, memberSelectionDecision{candidate.ID, "stream_required"})
			continue
		}
		if !compact && candidate.MinInputTokens > 0 && inputTokens < candidate.MinInputTokens {
			decisions = append(decisions, memberSelectionDecision{candidate.ID, "input_below_minimum"})
			continue
		}
		eligible = append(eligible, candidate)
	}
	if keywordFiltering {
		filtered := filterRoutesByKeywordsAndRequest(inputText, group.Keywords, eligible, capabilities, modelID)
		decisions = appendSelectionExclusions(decisions, eligible, filtered, func(route Route) string {
			if len(keywordMatches) > 0 {
				return "keyword_matched"
			}
			return "keyword_required"
		})
		eligible = filtered
	}
	for _, route := range eligible {
		reason := "eligible"
		if !compact && mappedFallbackOnly(route, capabilities, modelID) {
			reason = "eligible_mapped_fallback"
		}
		decisions = append(decisions, memberSelectionDecision{route.ID, reason})
	}
	logSelection()
	if len(eligible) == 0 {
		writeOpenAIError(w, http.StatusNotFound, "no_eligible_member", "no smart group member matches the request policy")
		return
	}
	remaining := append([]Route(nil), eligible...)
	requestSpec := routeProbeSpec{GroupID: group.ID, ModelID: modelID, Path: incoming.URL.Path}
	var lastErr error
	rateLimited := false
	startupDeadline := time.Now().Add(smartGroupStartupBudget)
	capabilityFailure := false
	for len(remaining) > 0 {
		if time.Until(startupDeadline) <= 0 {
			lastErr = errSmartGroupStartupBudget
			break
		}
		lease, route, selectionStage, acquireErr := s.limiter.acquireWithMappedFallback(incoming.Context(), remaining, requestID, requestSpec, capabilities, len(keywordMatches) > 0, lastErr != nil, fallbackSelectionPolicy{
			configured: fallbackConfigured, capabilityFailure: capabilityFailure, nativeCapabilityReady: nativeGate.ready(), ordinaryFirst: nativeGate.ordinaryFirst,
		})
		if errors.Is(acquireErr, errModelPaused) {
			if lastErr != nil {
				break
			}
			writeModelPaused(w, incoming.URL.Path)
			return
		}
		if errors.Is(acquireErr, errRoutePaused) {
			if lastErr != nil {
				break
			}
			writeRoutePaused(w)
			return
		}
		if acquireErr != nil {
			writeOpenAIError(w, http.StatusServiceUnavailable, "concurrency_backend_unavailable", "concurrency service is unavailable")
			return
		}
		if route == nil {
			break
		}
		log.Printf("[model-proxy] selected request_id=%s group_id=%s route_id=%s stage=%s target_model=%s", requestID, group.ID, route.ID, selectionStage, routeTargetModel(*route, modelID))
		remaining = withoutRoute(remaining, route.ID)
		allowed, rateErr := s.limiter.AllowRequestsPerMinute(incoming.Context(), group.ID, route.ID, route.RequestsPerMinute, requestID)
		if rateErr != nil {
			lease.Release(context.Background())
			writeOpenAIError(w, http.StatusServiceUnavailable, "request_rate_backend_unavailable", "request rate service is unavailable")
			return
		}
		if !allowed {
			rateLimited = true
			lease.Release(context.Background())
			continue
		}
		responseMapping, responseMappingErr := newMappedResponseContext(incoming, replay, modelID, route.ModelMapping)
		if responseMappingErr != nil {
			lastErr = responseMappingErr
			lease.Release(context.Background())
			continue
		}
		// The parsed context is no longer needed during a potentially long
		// upstream stream. Keep only the original replayable request bytes.
		replay.discardObject()
		attempts := 0
		var lastResponse *http.Response
		var lastAttemptErr error
		probeSpec := requestSpec
		policy := smartGroupRetryPolicy{deadline: startupDeadline, hasAlternatives: len(remaining) > 0,
			retryMappedStreamErrors: route.ModelMappingEnabled && strings.HasPrefix(routeTargetModel(*route, modelID), "gpt-")}
		response, attemptErr := attemptSmartGroupMemberWithPolicy(incoming.Context(), policy, func(responseHeaderTimeout time.Duration) (*http.Response, error) {
			if attempts > 0 {
				allowed, err := s.limiter.routeRetryAllowed(incoming.Context(), lease)
				if err != nil {
					return nil, err
				}
				if !allowed {
					return nil, errRoutePaused
				}
			}
			attempts++
			started := time.Now()
			attemptIncoming := incoming
			if !streaming && nativeGate.ordinary[route.ID] && nativeGate.ordinaryFirst && incoming.URL.Path == "/v1/messages" {
				attemptIncoming = withNativeNonStreamCompatibility(incoming)
			}
			response, _, err := s.performAttemptWithResponseHeaderTimeout(attemptIncoming, *route, replay.Open, route.ModelMapping, responseMapping, !streaming, responseHeaderTimeout)
			if err == nil && nativeGate.ordinary[route.ID] && incoming.URL.Path == "/v1/messages" && nativeGate.ordinaryFirst {
				err = ordinaryTools.check(response)
			}
			lastResponse, lastAttemptErr = response, err
			s.observeSmartGroupLatency(incoming.Context(), *route, lease, requestSpec, time.Since(started), responseHeaderTimeout, response, err)
			status := 0
			if response != nil {
				status = response.StatusCode
			}
			log.Printf("[model-proxy] dispatch request_id=%s route=%s model=%s attempt=%d status=%d ready_in=%s failed=%t path=%s stream=%t startup_in=%s failure_kind=%s", requestID, route.Name, modelID, attempts, status, time.Since(started), err != nil || status < 200 || status >= 300 || responseHealth(response).failed, incoming.URL.Path, streaming, responseHealth(response).startupLatency, dispatchFailureKind(incoming.Context(), response, err))
			return response, err
		})
		if attemptErr != nil {
			missingCapability := nativeGate.observe(route.ID, attemptErr)
			capabilityFailure = capabilityFailure || missingCapability
			if fallbackConfigured {
				log.Printf("[model-proxy] native_backup_gate request_id=%s route_id=%s capability_failure=%t ordinary_needs_tool=%t mapping_attempted=%t native_allowed=%t pending_members=%d", requestID, route.ID, missingCapability, nativeGate.ordinaryNeedsTool, nativeGate.mappingAttempted, nativeGate.ready(), len(nativeGate.pending))
			}
			var terminal *terminalUpstreamRequestError
			if errors.As(attemptErr, &terminal) {
				lease.Release(context.Background())
				log.Printf("[model-proxy] fallback_stopped request_id=%s route_id=%s reason=%s", requestID, route.ID, terminal.Kind)
				writeOpenAIError(w, terminal.Status, terminal.Kind, terminal.Error())
				return
			}
			var mediaErr *mediaInputError
			if errors.As(attemptErr, &mediaErr) {
				lease.Release(context.Background())
				writeOpenAIError(w, http.StatusBadRequest, "invalid_media_input", mediaErr.Error())
				return
			}
			// A member's first attempt and retry are one request outcome. Record
			// it once before falling back to another member, which has its own health.
			if attempts > 0 {
				s.observeRouteRequest(incoming.Context(), lease, probeSpec, lastResponse, lastAttemptErr, *route)
			}
			lastErr = fmt.Errorf("member %s failed after %d attempts: %w", route.Name, attempts, attemptErr)
			lease.Release(context.Background())
			if incoming.Context().Err() != nil {
				return
			}
			continue
		}
		completed, readErr := s.writeUpstreamResponse(w, response)
		if s.recordSuccessfulRouteRequest(incoming.Context(), route.ID, response, completed, readErr) {
			s.recordKeywordMatches(incoming.Context(), group.ID, keywordMatches)
		}
		if completed || readErr != nil {
			s.observeRouteRequest(incoming.Context(), lease, probeSpec, response, readErr, *route)
		}
		lease.Release(context.Background())
		return
	}
	if lastErr != nil {
		writeOpenAIError(w, http.StatusBadGateway, "model_upstreams_failed", "upstream routes for the requested model failed: "+lastErr.Error())
		return
	}
	w.Header().Set("Retry-After", "1")
	if rateLimited {
		writeOpenAIError(w, http.StatusTooManyRequests, "smart_group_rate_limit_exceeded", "all eligible smart group members reached their per-minute request limit")
		return
	}
	writeOpenAIError(w, http.StatusTooManyRequests, "smart_group_concurrency_exceeded", "all eligible smart group members are at capacity")
}

// Count only after the entire response has been delivered. HTTP 200 bodies can
// still contain JSON/SSE errors, and a failed member may fall back to another.
func (s *Service) recordSuccessfulRouteRequest(ctx context.Context, routeID string, response *http.Response, completed bool, readErr error) bool {
	success, _ := routeRequestResult(ctx, response, readErr)
	if !completed || !success {
		return false
	}
	if s.statistics != nil {
		key, expiresAt := routeRequestCountKey(time.Now())
		s.statistics.add(key, expiresAt, []string{routeID})
		return true
	}
	if s.limiter == nil {
		return true
	}
	if err := s.limiter.RecordRouteRequest(ctx, routeID); err != nil {
		log.Printf("[model-proxy] record route request route_id=%s err=%v", routeID, err)
	}
	return true
}

var errSmartGroupStartupBudget = errors.New("smart group exhausted its 150-second startup budget")

type smartGroupRetryPolicy struct {
	deadline                time.Time
	hasAlternatives         bool
	retryMappedStreamErrors bool
}

func attemptSmartGroupMember(ctx context.Context, attempt func(time.Duration) (*http.Response, error)) (*http.Response, error) {
	return attemptSmartGroupMemberWithPolicy(ctx, smartGroupRetryPolicy{}, attempt)
}

// Retry transient failures once. Permanent request/credential failures and
// quota errors should move to another member immediately. When alternatives
// exist, a timed-out member must not consume another 60 seconds before failover.
func attemptSmartGroupMemberWithPolicy(ctx context.Context, policy smartGroupRetryPolicy, attempt func(time.Duration) (*http.Response, error)) (*http.Response, error) {
	var lastErr error
	for attemptIndex := 0; attemptIndex < smartGroupAttempts; attemptIndex++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		timeout := smartGroupResponseHeaderTimeout(attemptIndex)
		if !policy.deadline.IsZero() {
			remaining := time.Until(policy.deadline)
			if remaining <= 0 {
				return nil, errSmartGroupStartupBudget
			}
			if remaining < timeout {
				timeout = remaining
			}
		}
		response, err := attempt(timeout)
		var mediaErr *mediaInputError
		if errors.As(err, &mediaErr) {
			return nil, err
		}
		var toolErr *mappedToolUnavailableError
		var formatErr *structuredOutputError
		if errors.As(err, &toolErr) || errors.As(err, &formatErr) {
			if response != nil && response.Body != nil {
				response.Body.Close()
			}
			return nil, err // The format adapter already tried its one correction.
		}
		if err == nil && response != nil && response.StatusCode >= 200 && response.StatusCode < 300 && !responseHealth(response).failed {
			return response, nil
		}
		if response != nil {
			if terminal := responseHealth(response).terminalRequestError(); terminal != nil {
				if response.Body != nil {
					response.Body.Close()
				}
				return nil, terminal
			}
			if capabilityErr := explicitCapabilityFailure(response); capabilityErr != nil {
				if response.Body != nil {
					response.Body.Close()
				}
				return nil, capabilityErr
			}
			switch {
			case err != nil:
				lastErr = err
			case responseHealth(response).failed:
				lastErr = errors.New("upstream stream reported an error")
			default:
				lastErr = fmt.Errorf("upstream returned %d", response.StatusCode)
			}
			if response.Body != nil {
				response.Body.Close()
			}
			retryStream := policy.retryMappedStreamErrors && response.StatusCode == http.StatusForbidden && responseHealth(response).retryableStreamFailure
			if responseHealth(response).modelMissing || responseHealth(response).credentialError ||
				response.StatusCode >= 400 && response.StatusCode < 500 && response.StatusCode != http.StatusRequestTimeout && !retryStream {
				return nil, lastErr
			}
		} else if err != nil {
			lastErr = err
		} else {
			lastErr = errors.New("upstream returned no response")
		}
		if errors.Is(err, errRoutePaused) {
			return nil, err
		}
		if policy.hasAlternatives && startupTimeout(err) {
			return nil, lastErr
		}
		if !policy.deadline.IsZero() && time.Until(policy.deadline) <= 250*time.Millisecond {
			return nil, errSmartGroupStartupBudget
		}
		if attemptIndex+1 < smartGroupAttempts && !waitForProxyRetry(ctx, attemptIndex) {
			return nil, ctx.Err()
		}
	}
	return nil, lastErr
}

func startupTimeout(err error) bool {
	if err == nil {
		return false
	}
	var timeout interface{ Timeout() bool }
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout()
}

func dispatchFailureKind(ctx context.Context, response *http.Response, err error) string {
	switch {
	case ctx.Err() != nil:
		return "client_canceled"
	case responseHealth(response).failed:
		if kind := responseHealth(response).requestErrorKind; kind != "" {
			return kind
		}
		return "upstream_error_event"
	case startupTimeout(err):
		return "startup_timeout"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "truncated_response"
	case err != nil:
		return "transport_or_protocol_error"
	case response == nil:
		return "missing_response"
	case response.StatusCode < 200 || response.StatusCode >= 300:
		return "http_error"
	default:
		return "none"
	}
}

func smartGroupResponseHeaderTimeout(attemptIndex int) time.Duration {
	if attemptIndex == 0 {
		return smartGroupFirstResponseHeaderTimeout
	}
	return smartGroupSecondResponseHeaderTimeout
}

func (s *Service) observeSmartGroupLatency(ctx context.Context, route Route, lease *Lease, spec routeProbeSpec, elapsed, failurePenalty time.Duration, response *http.Response, attemptErr error) {
	if s.limiter == nil || s.latencySamples == nil || ctx.Err() != nil {
		return
	}
	if startup := responseHealth(response).startupLatency; startup > 0 {
		elapsed = startup
	}
	if attemptErr != nil || response == nil || response.StatusCode < 200 || response.StatusCode >= 300 || responseHealth(response).failed {
		if elapsed < failurePenalty {
			elapsed = failurePenalty
		}
	}
	select {
	case s.latencySamples <- routeLatencyObservation{routeID: route.ID, modelHealthID: modelHealthID(route, spec), routeEpoch: lease.epoch, modelEpoch: lease.modelEpoch, latency: elapsed}:
	default:
	}
}

func (s *Service) smartGroupCandidates(ctx context.Context, group SmartGroup, modelID string) ([]Route, error) {
	// Paused members cannot run (eligibility and the limiter enforce this), but their presence
	// must not be mistaken for an unsupported capability and trigger enterprise.
	return s.repository.listGroupRoutes(ctx, group.ID, true, modelID, true)
}

func requestModelID(incoming *http.Request, replay *replayBody) (string, error) {
	const geminiModelsPrefix = "/v1beta/models/"
	if strings.HasPrefix(incoming.URL.Path, geminiModelsPrefix) {
		modelAction := strings.TrimPrefix(incoming.URL.Path, geminiModelsPrefix)
		if separator := strings.IndexByte(modelAction, ':'); separator >= 0 {
			modelAction = modelAction[:separator]
		}
		if modelID := strings.TrimSpace(strings.Trim(modelAction, "/")); modelID != "" {
			return modelID, nil
		}
	}
	return replay.ModelID()
}

func applyModelMapping(incoming *http.Request, body io.ReadCloser, enabled bool, mapping map[string]string) (*http.Request, io.ReadCloser, error) {
	if !enabled || len(mapping) == 0 {
		return incoming, body, nil
	}
	if source, action, ok := nativeGeminiModelAction(incoming.URL.Path); ok {
		if target := strings.TrimSpace(mapping[source]); target != "" && target != source {
			mapped := incoming.Clone(incoming.Context())
			mapped.URL.Path = "/v1beta/models/" + target + ":" + action
			mapped.URL.RawPath = ""
			return mapped, body, nil
		}
		return incoming, body, nil
	}
	raw, err := io.ReadAll(body)
	closeErr := body.Close()
	if err != nil {
		return nil, nil, err
	}
	if closeErr != nil {
		return nil, nil, closeErr
	}
	if !gjson.ValidBytes(raw) {
		return incoming, io.NopCloser(bytes.NewReader(raw)), nil
	}
	raw, err = canonicalPatchObject(raw)
	if err != nil {
		return nil, nil, err
	}
	sourceField := gjson.GetBytes(raw, "model")
	if sourceField.Type != gjson.String {
		return incoming, io.NopCloser(bytes.NewReader(raw)), nil
	}
	source := sourceField.String()
	target := strings.TrimSpace(mapping[strings.TrimSpace(source)])
	if target == "" || target == source {
		return incoming, io.NopCloser(bytes.NewReader(raw)), nil
	}
	encoded, err := sjson.SetBytesOptions(raw, "model", target, &sjson.Options{Optimistic: true, ReplaceInPlace: true})
	if err != nil {
		return nil, nil, err
	}
	return incoming, io.NopCloser(bytes.NewReader(encoded)), nil
}

func nativeGeminiModelAction(path string) (string, string, bool) {
	const prefix = "/v1beta/models/"
	if !strings.HasPrefix(path, prefix) {
		return "", "", false
	}
	modelAction := strings.TrimPrefix(path, prefix)
	separator := strings.LastIndexByte(modelAction, ':')
	if separator <= 0 || separator == len(modelAction)-1 {
		return "", "", false
	}
	model, action := modelAction[:separator], modelAction[separator+1:]
	if strings.Contains(model, "/") || (action != "generateContent" && action != "streamGenerateContent") {
		return "", "", false
	}
	return model, action, true
}

func (s *Service) performAttempt(incoming *http.Request, route Route, bodyFactory func() (io.ReadCloser, error), modelMapping map[string]string, responseMapping mappedResponseContext, synchronousRequest bool) (*http.Response, bool, error) {
	return s.performAttemptWithResponseHeaderTimeout(incoming, route, bodyFactory, modelMapping, responseMapping, synchronousRequest, 0)
}

func (s *Service) performAttemptWithResponseHeaderTimeout(incoming *http.Request, route Route, bodyFactory func() (io.ReadCloser, error), modelMapping map[string]string, responseMapping mappedResponseContext, synchronousRequest bool, responseHeaderTimeout time.Duration) (*http.Response, bool, error) {
	response, retryable, err := s.performSingleAttemptWithResponseHeaderTimeout(incoming, route, bodyFactory, modelMapping, responseMapping, synchronousRequest, responseHeaderTimeout)
	var formatErr *structuredOutputError
	if errors.As(err, &formatErr) && incoming.Context().Err() == nil {
		// One bounded same-member correction; generic 429/503/transport failures
		// do not enter this path. A second format failure yields to the existing
		// mapped backup policy, without qualifying for enterprise tool fallback.
		log.Printf("[model-proxy] structured_output_repair route_id=%s attempt=2", route.ID)
		return s.performSingleAttemptWithResponseHeaderTimeout(withStructuredRepair(incoming), route, bodyFactory, modelMapping, responseMapping, synchronousRequest, responseHeaderTimeout)
	}
	return response, retryable, err
}

func (s *Service) performSingleAttemptWithResponseHeaderTimeout(incoming *http.Request, route Route, bodyFactory func() (io.ReadCloser, error), modelMapping map[string]string, responseMapping mappedResponseContext, synchronousRequest bool, responseHeaderTimeout time.Duration) (*http.Response, bool, error) {
	if responseHeaderTimeout <= 0 {
		return s.performPreparedAttempt(incoming, route, bodyFactory, modelMapping, responseMapping, synchronousRequest, responseHeaderTimeout, nil)
	}
	// Include key creation, protocol preparation and first useful SSE output in
	// the startup deadline. Stop the timer before returning an accepted stream;
	// the stream itself retains the downstream request's lifetime.
	ctx, cancel := context.WithCancel(incoming.Context())
	guard := newUpstreamStartupGuard(responseHeaderTimeout, cancel)
	response, retryable, err := s.performPreparedAttempt(incoming.WithContext(ctx), route, bodyFactory, modelMapping, responseMapping, synchronousRequest, responseHeaderTimeout, guard.accept)
	guard.accept()
	if guard.state.Load() == 2 && incoming.Context().Err() == nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		cancel()
		return response, true, fmt.Errorf("upstream startup timeout after %s: %w", responseHeaderTimeout, context.DeadlineExceeded)
	}
	if err != nil || response == nil || response.Body == nil {
		cancel()
		return response, retryable, err
	}
	responseHealth(response).startupLatency = guard.elapsed
	if health, ok := response.Body.(*healthResponseBody); ok {
		health.ReadCloser = &cancelOnCloseBody{ReadCloser: health.ReadCloser, cancel: cancel}
	} else {
		response.Body = &cancelOnCloseBody{ReadCloser: response.Body, cancel: cancel}
	}
	return response, retryable, nil
}

func (s *Service) performPreparedAttempt(incoming *http.Request, route Route, bodyFactory func() (io.ReadCloser, error), modelMapping map[string]string, responseMapping mappedResponseContext, synchronousRequest bool, responseHeaderTimeout time.Duration, onStarted func()) (*http.Response, bool, error) {
	client, err := s.dataClientForRoute(incoming.Context(), route)
	if err != nil {
		return nil, true, err
	}
	secret, cleanupJob, needsCleanup, err := s.acquireRouteSecret(incoming.Context(), route)
	if err != nil {
		return nil, true, err
	}
	cleanup := func() {
		if needsCleanup {
			s.beginDelete(cleanupJob)
		}
	}
	body, err := bodyFactory()
	if err != nil {
		cleanup()
		return nil, true, err
	}
	protocolIncoming, protocolBody, err := applyModelMapping(incoming, body, route.ModelMappingEnabled, modelMapping)
	if err != nil {
		cleanup()
		return nil, true, err
	}
	toolCodec := newMappedToolCodec(route.ID, secret)
	toolCodec.context = incoming.Context()
	toolCodec.sourceExcerpt = fetchPublicSearchExcerpt
	protocolRequest, err := adaptMemberUpstreamProtocol(protocolIncoming, protocolBody, route, toolCodec)
	if err != nil {
		cleanup()
		return nil, true, err
	}
	if protocolRequest.release != nil {
		defer protocolRequest.release()
	}
	body = protocolRequest.body
	baseURL := s.mustSiteBaseURL(incoming.Context(), route.SiteID)
	if baseURL == "" {
		body.Close()
		cleanup()
		return nil, true, errors.New("upstream site is unavailable")
	}
	// Apply the member's effort after alias/protocol conversion. With no override,
	// preserve the Dora Luna max default, including converted Gemini aliases.
	if !route.ModelMappingEnabled {
		// Disable only alias-specific behavior. The incoming protocol still
		// determines response compatibility for ordinary and native members.
		responseMapping.CompatibilityFields = false
		responseMapping.TargetModel = ""
		responseMapping.ReasoningMode = ""
		responseMapping.ReasoningEffort = ""
		responseMapping.ClientEffort = nil
	}
	body, responseMapping, err = applyUpstreamReasoning(baseURL, protocolRequest.requestURI, body, responseMapping, route.ReasoningEffort)
	if err != nil {
		cleanup()
		return nil, true, err
	}
	if protocolRequest.bufferResponse {
		responseMapping.BufferedStream = true
	}
	request, err := http.NewRequestWithContext(incoming.Context(), incoming.Method, strings.TrimRight(baseURL, "/")+protocolRequest.requestURI, body)
	if err != nil {
		body.Close()
		cleanup()
		return nil, true, err
	}
	copyRequestHeaders(request.Header, incoming.Header)
	if incoming.URL.Path == "/v1/messages" && protocolRequest.requestURI == "/v1/responses" {
		// These headers describe the incoming Anthropic protocol, not Responses.
		request.Header.Del("Anthropic-Version")
		request.Header.Del("Anthropic-Beta")
		request.Header.Del("Anthropic-Dangerous-Direct-Browser-Access")
	}
	if responseMapping.BufferedStream || protocolRequest.bufferMessagesStream {
		request.Header.Set("Accept", "text/event-stream")
	}
	request.Header.Set("Authorization", "Bearer "+secret)
	request.Header.Set("User-Agent", upstream.BrowserUserAgent)
	var deadlineCleanup *headerDeadlineCleanup
	if synchronousRequest && route.SyncKeyDeleteEnabled && needsCleanup {
		delayMS := route.SyncKeyDeleteDelayMS
		if delayMS <= 0 {
			delayMS = defaultSyncKeyDeleteDelayMS
		}
		deadlineCleanup = newHeaderDeadlineCleanup(time.Duration(delayMS)*time.Millisecond, func() error {
			return s.deleteCleanupJobNow(cleanupJob)
		})
	}
	responseStarted := time.Now()
	response, err := doWithResponseHeaderTimeout(client, request, responseHeaderTimeout)
	if deadlineCleanup != nil {
		if err != nil {
			deadlineCleanup.continueAfterFailure()
		} else if cleanupErr := deadlineCleanup.finishAtHeaders(); cleanupErr != nil {
			log.Printf("[model-proxy] synchronous key cleanup job_id=%s err=%v", cleanupJob.ID, cleanupErr)
		}
	}
	if err != nil {
		if deadlineCleanup == nil {
			cleanup()
		}
		return nil, true, err
	}
	retryable := response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500
	if protocolRequest.maxResponseBytes > 0 {
		response.Body = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(response.Body, protocolRequest.maxResponseBytes+1), response.Body}
	}
	if policy, ok := incoming.Context().Value(usageCorrectionContextKey{}).(inputUsagePolicy); ok && response.StatusCode >= 200 && response.StatusCode < 300 {
		// Select per attempt: a member may map a public alias to another model
		// family. Never infer tokenization from the public name or endpoint.
		model := policy.Model
		if route.ModelMappingEnabled {
			if target := strings.TrimSpace(modelMapping[model]); target != "" {
				model = target
			}
		}
		policy = policy.forModel(model)
		if err := correctResponseUsage(response, policy, strings.Split(protocolRequest.requestURI, "?")[0], route.ID); err != nil {
			response.Body.Close()
			if deadlineCleanup == nil {
				cleanup()
			}
			return nil, false, err
		}
	}
	cleanupHandled := false
	if (responseMapping.BufferedStream || protocolRequest.bufferMessagesStream) && response.StatusCode >= 200 && response.StatusCode < 300 && isEventStream(response.Header) {
		if needsCleanup && deadlineCleanup == nil {
			response.Body = newCleanupGateBody(response.Body, func() error { return s.deleteCleanupJobNow(cleanupJob) })
		} else if deadlineCleanup == nil {
			cleanup()
		}
		cleanupHandled = true
		trackResponseHealth(response)
		if responseHeaderTimeout > 0 {
			remaining := responseHeaderTimeout - time.Since(responseStarted)
			if remaining <= 0 {
				remaining = time.Nanosecond
			}
			if err := prepareStreamStart(incoming.Context(), response, remaining); err != nil {
				response.Body.Close()
				return response, true, err
			}
			if responseHealth(response).failed {
				return response, true, nil
			}
			if onStarted != nil {
				onStarted()
			}
		}
		var bufferErr error
		if protocolRequest.bufferMessagesStream {
			bufferErr = bufferNativeMessagesStream(response)
		} else {
			bufferErr = bufferDoraStream(response, strings.Split(protocolRequest.requestURI, "?")[0] == "/v1/responses")
		}
		if bufferErr != nil {
			response.Body.Close()
			return response, true, bufferErr
		}
		if protocolRequest.bufferMessagesStream && responseHealth(response).failed {
			return response, true, nil
		}
	}
	if !retryable && protocolRequest.responseAdapter != nil {
		if err := protocolRequest.responseAdapter(response); err != nil {
			response.Body.Close()
			if !cleanupHandled && deadlineCleanup == nil {
				cleanup()
			}
			return nil, true, err
		}
	}
	// Restore the public model after protocol conversion, independently of
	// whether this member remapped the request or the upstream renamed it.
	if !retryable && response.StatusCode >= 200 && response.StatusCode < 300 && responseMapping.Enabled {
		if err := rewriteMappedResponse(response, responseMapping); err != nil {
			response.Body.Close()
			if !cleanupHandled && deadlineCleanup == nil {
				cleanup()
			}
			return nil, true, err
		}
	}
	// http.Client.Do returns after response headers are available. For a successful
	// SSE response, defer cleanup until the first complete event has arrived, then
	// delete synchronously before the event is exposed to the downstream client.
	// This removes the timing dependency on downstream/TCP buffering when testing
	// an in-flight streaming request. Non-streaming smart-group members may use
	// the separate header-deadline cleanup configured above.
	if !cleanupHandled && !retryable && isEventStream(response.Header) && needsCleanup && deadlineCleanup == nil {
		response.Body = newCleanupGateBody(response.Body, func() error {
			return s.deleteCleanupJobNow(cleanupJob)
		})
	} else if !cleanupHandled && deadlineCleanup == nil {
		cleanup()
	}
	trackResponseHealth(response)
	if responseHeaderTimeout > 0 && response.StatusCode >= 200 && response.StatusCode < 300 && isEventStream(response.Header) {
		remaining := responseHeaderTimeout - time.Since(responseStarted)
		if remaining <= 0 {
			_ = response.Body.Close()
			return response, true, fmt.Errorf("upstream stream start timeout after %s", responseHeaderTimeout)
		}
		if err := prepareStreamStart(incoming.Context(), response, remaining); err != nil {
			_ = response.Body.Close()
			return response, true, err
		}
	}
	return response, retryable, nil
}

// headerDeadlineCleanup starts at the configured deadline unless response
// headers arrive first. finishAtHeaders also waits for the single cleanup call,
// so a fast synchronous response is not exposed before deletion completes.
type headerDeadlineCleanup struct {
	once    sync.Once
	timer   *time.Timer
	done    chan error
	cleanup func() error
}

func newHeaderDeadlineCleanup(delay time.Duration, cleanup func() error) *headerDeadlineCleanup {
	result := &headerDeadlineCleanup{done: make(chan error, 1), cleanup: cleanup}
	result.timer = time.AfterFunc(delay, result.start)
	return result
}

func (c *headerDeadlineCleanup) start() {
	c.once.Do(func() {
		go func() { c.done <- c.cleanup() }()
	})
}

func (c *headerDeadlineCleanup) finishAtHeaders() error {
	c.timer.Stop()
	c.start()
	return <-c.done
}

func (c *headerDeadlineCleanup) continueAfterFailure() {
	c.timer.Stop()
	c.start()
}

func isEventStream(header http.Header) bool {
	return strings.Contains(strings.ToLower(header.Get("Content-Type")), "text/event-stream")
}

var errSSEEventTooLarge = errors.New("first SSE event exceeds limit")

// cleanupGateBody holds the first complete SSE event in the proxy until the
// cleanup callback succeeds. The response headers may already be visible to
// the client, but no response body bytes are written before the callback.
type cleanupGateBody struct {
	source      *bufio.Reader
	close       io.Closer
	onGate      func() error
	once        sync.Once
	gateErr     error
	pending     []byte
	terminalErr error
}

func newCleanupGateBody(source io.ReadCloser, onGate func() error) io.ReadCloser {
	return &cleanupGateBody{
		source: bufio.NewReaderSize(source, 32*1024),
		close:  source,
		onGate: onGate,
	}
}

func (b *cleanupGateBody) Read(p []byte) (int, error) {
	b.once.Do(func() {
		cleanupDone := make(chan error, 1)
		go func() { cleanupDone <- b.onGate() }()
		b.pending, b.terminalErr = readFirstSSEEvent(b.source)
		b.gateErr = <-cleanupDone
	})
	if b.gateErr != nil {
		return 0, b.gateErr
	}
	if b.terminalErr != nil && !errors.Is(b.terminalErr, io.EOF) {
		return 0, b.terminalErr
	}
	if len(b.pending) > 0 {
		n := copy(p, b.pending)
		b.pending = b.pending[n:]
		return n, nil
	}
	if b.terminalErr != nil {
		err := b.terminalErr
		b.terminalErr = nil
		return 0, err
	}
	return b.source.Read(p)
}

func (b *cleanupGateBody) Close() error {
	return b.close.Close()
}

func readFirstSSEEvent(source *bufio.Reader) ([]byte, error) {
	var event []byte
	for len(event) < firstSSEEventLimit {
		line, err := source.ReadBytes('\n')
		event = append(event, line...)
		if bytes.HasSuffix(event, []byte("\n\n")) || bytes.HasSuffix(event, []byte("\r\n\r\n")) {
			return event, nil
		}
		if err != nil {
			return event, err
		}
	}
	return event, errSSEEventTooLarge
}

func (s *Service) writeUpstreamResponse(w http.ResponseWriter, response *http.Response) (bool, error) {
	defer response.Body.Close()
	copyResponseHeaders(w.Header(), response.Header)
	w.WriteHeader(response.StatusCode)
	buffer := make([]byte, 32*1024)
	flusher, canFlush := w.(http.Flusher)
	for {
		n, err := response.Body.Read(buffer)
		if n > 0 {
			if _, writeErr := w.Write(buffer[:n]); writeErr != nil {
				return false, nil // A downstream disconnect is not an upstream failure.
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return true, nil
			}
			return false, err
		}
	}
}

func withoutRoute(routes []Route, id string) []Route {
	result := routes[:0]
	for _, route := range routes {
		if route.ID != id {
			result = append(result, route)
		}
	}
	return result
}

var hopHeaders = map[string]struct{}{
	"Connection": {}, "Proxy-Connection": {}, "Keep-Alive": {}, "Proxy-Authenticate": {},
	"Proxy-Authorization": {}, "Te": {}, "Trailer": {}, "Transfer-Encoding": {}, "Upgrade": {},
}

func copyRequestHeaders(destination, source http.Header) {
	for key, values := range source {
		if _, skip := hopHeaders[http.CanonicalHeaderKey(key)]; skip || isCredentialHeader(key) || strings.EqualFold(key, "Host") || strings.EqualFold(key, "Accept-Encoding") {
			continue
		}
		for _, value := range values {
			destination.Add(key, value)
		}
	}
}

func isCredentialHeader(key string) bool {
	return strings.EqualFold(key, "Authorization") ||
		strings.EqualFold(key, "x-api-key") ||
		strings.EqualFold(key, "x-goog-api-key")
}

func copyResponseHeaders(destination, source http.Header) {
	for key, values := range source {
		if _, skip := hopHeaders[http.CanonicalHeaderKey(key)]; skip {
			continue
		}
		for _, value := range values {
			destination.Add(key, value)
		}
	}
}

func bearerToken(header string) string {
	parts := strings.Fields(header)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return ""
	}
	return parts[1]
}

func publicAPIKey(header http.Header) string {
	if token := bearerToken(header.Get("Authorization")); token != "" {
		return token
	}
	if token := strings.TrimSpace(header.Get("x-api-key")); token != "" {
		return token
	}
	return strings.TrimSpace(header.Get("x-goog-api-key"))
}

func writeOpenAIError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": message, "type": code, "code": code}})
}

var errBodyTooLarge = errors.New("request body too large")

type replayBody struct {
	memory     []byte
	file       *os.File
	size       int64
	object     map[string]any
	objectRead bool
	objectErr  error
}

// Request-scoped only: never cache policies, credentials or mutable route
// state across requests. The original bytes remain intact for forwarding.
func (r *replayBody) Object() (map[string]any, error) {
	if r.objectRead {
		return r.object, r.objectErr
	}
	r.objectRead = true
	reader, err := r.Open()
	if err != nil {
		r.objectErr = err
		return nil, err
	}
	defer reader.Close()
	decoder := json.NewDecoder(reader)
	err = decoder.Decode(&r.object)
	if err == nil && r.object == nil {
		err = errors.New("request body must be a JSON object")
	}
	if err == nil && decoder.Decode(new(any)) != io.EOF {
		err = errors.New("request body must contain one JSON object")
	}
	r.objectErr = err
	return r.object, err
}

func (r *replayBody) discardObject() {
	r.object, r.objectRead, r.objectErr = nil, false, nil
}

func newReplayBody(source io.ReadCloser, maxBytes int64) (*replayBody, error) {
	defer source.Close()
	result := &replayBody{}
	var memory bytes.Buffer
	buffer := make([]byte, 32*1024)
	for {
		n, err := source.Read(buffer)
		if n > 0 {
			result.size += int64(n)
			if result.size > maxBytes {
				result.Close()
				return nil, errBodyTooLarge
			}
			if result.file == nil && result.size <= memoryReplayLimit {
				_, _ = memory.Write(buffer[:n])
			} else {
				if result.file == nil {
					result.file, err = os.CreateTemp("", "transithub-proxy-body-*")
					if err != nil {
						return nil, err
					}
					if _, err = result.file.Write(memory.Bytes()); err != nil {
						result.Close()
						return nil, err
					}
					memory.Reset()
				}
				if _, err = result.file.Write(buffer[:n]); err != nil {
					result.Close()
					return nil, err
				}
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			result.Close()
			return nil, err
		}
	}
	if result.file == nil {
		// The buffer is no longer mutated; transfer its backing storage instead
		// of copying the complete request for every concurrent invocation.
		result.memory = memory.Bytes()
	}
	return result, nil
}

func (r *replayBody) Open() (io.ReadCloser, error) {
	if r.file == nil {
		return io.NopCloser(bytes.NewReader(r.memory)), nil
	}
	return os.Open(r.file.Name())
}

func (r *replayBody) ModelID() (string, error) {
	if r.objectRead {
		model, _ := r.object["model"].(string)
		return strings.TrimSpace(model), r.objectErr
	}
	reader, err := r.Open()
	if err != nil {
		return "", err
	}
	defer reader.Close()
	var value struct {
		Model string `json:"model"`
	}
	if err := json.NewDecoder(reader).Decode(&value); err != nil {
		return "", err
	}
	return strings.TrimSpace(value.Model), nil
}

func requestPolicyFacts(incoming *http.Request, replay *replayBody) (bool, int, error) {
	if isNativeGeminiStreamingRequest(incoming) {
		return true, 0, nil
	}
	streaming, inputTokens, _, err := requestPolicyFactsBody(incoming, replay, false)
	return streaming, inputTokens, err
}

func requestPolicyFactsWithText(incoming *http.Request, replay *replayBody) (bool, int, string, error) {
	return requestPolicyFactsBody(incoming, replay, true)
}

func requestPolicyFactsBody(incoming *http.Request, replay *replayBody, collectText bool) (bool, int, string, error) {
	nativeStreaming := isNativeGeminiStreamingRequest(incoming)
	payload, err := replay.Object()
	if err != nil {
		return false, 0, "", err
	}
	streaming, _ := payload["stream"].(bool)
	if nativeStreaming {
		streaming = true
	}
	characters := 0
	var inputText *strings.Builder
	var textBuilder strings.Builder
	if collectText {
		inputText = &textBuilder
	}
	collectInputText(payload, "", &characters, inputText)
	return streaming, (characters + 3) / 4, textBuilder.String(), nil
}

func isNativeGeminiStreamingRequest(incoming *http.Request) bool {
	return strings.HasSuffix(strings.TrimSpace(incoming.URL.Path), ":streamGenerateContent") || incoming.URL.Query().Get("alt") == "sse"
}

func collectInputText(value any, key string, characters *int, inputText *strings.Builder) {
	switch current := value.(type) {
	case string:
		if isInputTextKey(key) {
			*characters += utf8.RuneCountInString(current)
			if inputText != nil {
				inputText.WriteString(current)
				inputText.WriteByte('\n')
			}
		}
	case []any:
		for _, item := range current {
			collectInputText(item, key, characters, inputText)
		}
	case map[string]any:
		for childKey, child := range current {
			collectInputText(child, childKey, characters, inputText)
		}
	}
}

func matchesAnyKeyword(input string, keywords []string) bool {
	input = strings.ToLower(input)
	for _, keyword := range keywords {
		keyword = strings.ToLower(strings.TrimSpace(keyword))
		if keyword != "" && strings.Contains(input, keyword) {
			return true
		}
	}
	return false
}

func filterRoutesByKeywords(input string, keywords []string, routes []Route) []Route {
	return filterRoutesByKeywordsAndRequest(input, keywords, routes, requestCapabilities{})
}

func filterRoutesByKeywordsAndRequest(input string, keywords []string, routes []Route, facts requestCapabilities, model ...string) []Route {
	matched := matchesAnyKeyword(input, keywords)
	filtered := make([]Route, 0, len(routes))
	for _, route := range routes {
		effective, simulated := effectiveRequestCapabilities(route, facts, model...)
		modelID := ""
		if len(model) > 0 {
			modelID = model[0]
		}
		if route.KeywordMatchMode == KeywordMatchModeSkipOnMatch && matched || !nativeCapabilityBackup(route, modelID) && route.KeywordMatchMode == KeywordMatchModeRequireMatch && !matched {
			continue
		}
		if route.RequestMatchMode == RequestMatchModeMatchOrFallback {
			if nativeCapabilityBackup(route, modelID) {
				// A native backup explicitly covers these capabilities. Ordinary
				// text still needs its keyword; capability traffic reaches it only
				// after ordinary tool inability and a failed mapped tool attempt.
				if requestPolicyAllows(route, facts, model...) && (matched || effective.matches(route.RequestMatchCapabilities)) {
					filtered = append(filtered, route)
				}
				continue
			}
			if requestPolicyAllows(route, facts, model...) && (effective.matches(route.RequestMatchCapabilities) || simulated || !matched) {
				filtered = append(filtered, route)
			}
			continue
		}
		if route.RequestMatchMode == KeywordMatchModeRequireMatch && requestPolicyAllows(route, facts, model...) && (effective.matches(route.RequestMatchCapabilities) || simulated) {
			filtered = append(filtered, route)
			continue
		}
		switch route.KeywordMatchMode {
		case KeywordMatchModeRequireMatch:
			if !matched {
				continue
			}
		case KeywordMatchModeSkipOnMatch:
			if matched {
				continue
			}
		}
		filtered = append(filtered, route)
	}
	return filtered
}

func isInputTextKey(key string) bool {
	switch strings.ToLower(key) {
	case "content", "text", "input", "prompt", "parts", "messages", "systeminstruction", "system", "instructions":
		return true
	default:
		return false
	}
}

func (r *replayBody) Close() error {
	if r == nil || r.file == nil {
		return nil
	}
	name := r.file.Name()
	_ = r.file.Close()
	r.file = nil
	return os.Remove(name)
}
