package model_proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestMapped403RetryUsesExplicitErrorCodeOnly(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		mapped     bool
		wantCalls  int
		terminal   bool
	}{
		{"policy", `{"error":{"type":"invalid_request_error","code":"content_policy_rejection","message":"hidden"}}`, true, 1, true},
		{"upstream policy code", `{"error":{"code":"content_policy_violation"}}`, true, 1, true},
		{"relay policy code", `{"error":{"code":"content_policy"}}`, true, 1, true},
		{"filter policy code", `{"error":{"code":"content_filter"}}`, true, 1, true},
		{"policy word is not a code", `{"error":{"message":"content_policy_violation"}}`, true, 1, false},
		{"request echo is not a code", `{"error":{"message":"failed","request":{"code":"content_policy_violation"}}}`, true, 1, false},
		{"account denial takes precedence", `{"error":{"type":"account_suspended","code":"content_policy_rejection"}}`, true, 1, false},
		{"account denial does not retry", `{"error":{"type":"account_suspended","code":"upstream_stream_incomplete"}}`, true, 1, false},
		{"transient mapping", `{"error":{"code":"upstream_stream_incomplete"}}`, true, 2, false},
		{"original transient code", `{"error":{"code":"smart_route_stream_commit_failure"}}`, true, 2, false},
		{"non-mapped route", `{"error":{"code":"upstream_stream_incomplete"}}`, false, 1, false},
		{"unknown 403", `{"error":{"message":"stream disconnected before completion: Upstream request failed"}}`, true, 1, false},
		{"message is not a code", `{"error":{"message":"smart_route_stream_commit_failure"}}`, true, 1, false},
		{"credentials", `{"error":{"code":"upstream_stream_incomplete","type":"authentication_error"}}`, true, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			response, err := attemptSmartGroupMemberWithPolicy(context.Background(), smartGroupRetryPolicy{deadline: time.Now().Add(3 * time.Second), hasAlternatives: true, retryMappedStreamErrors: tc.mapped}, func(time.Duration) (*http.Response, error) {
				calls++
				status, body := http.StatusForbidden, tc.body
				if calls == 2 {
					status, body = 200, `{"ok":true}`
				}
				r := &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
				trackResponseHealth(r)
				return r, nil
			})
			if response != nil {
				defer response.Body.Close()
			}
			var terminal *terminalUpstreamRequestError
			if calls != tc.wantCalls || errors.As(err, &terminal) != tc.terminal || (tc.wantCalls == 2 && err != nil) {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
		})
	}
}

func TestPolicyClassificationDoesNotChange503Or429(t *testing.T) {
	for _, status := range []int{503, 429} {
		r := &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"content_policy_rejection"}}`))}
		trackResponseHealth(r)
		if terminal := responseHealth(r).terminalRequestError(); terminal != nil {
			t.Fatalf("status %d changed: %v", status, terminal)
		}
		r.Body.Close()
	}
}

func TestContentPolicySSEStopsBeforeAnyBackup(t *testing.T) {
	r := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"content_policy_rejection\",\"message\":\"hidden\"}}\n\n"))}
	trackResponseHealth(r)
	if err := prepareStreamStart(context.Background(), r, time.Second); err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if terminal := responseHealth(r).terminalRequestError(); terminal == nil || terminal.Status != 403 {
		t.Fatalf("terminal=%v", terminal)
	}
}
