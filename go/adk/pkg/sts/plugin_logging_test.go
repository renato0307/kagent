package sts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	"github.com/kagent-dev/kagent/go/adk/pkg/models"
	"github.com/kagent-dev/kagent/go/pkg/logging"
)

func TestRunLogsPreserveTraceContext(t *testing.T) {
	spanContext := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1, 2, 3},
		SpanID:  trace.SpanID{4, 5, 6},
	})
	scenarios := []struct {
		name    string
		message string
		run     func(*testing.T, *TokenPropagationPlugin, *fakeInvocationContext)
	}{
		{
			name:    "actor token retrieval fails",
			message: "failed to fetch actor token dynamically, skipping STS token exchange",
			run: func(t *testing.T, p *TokenPropagationPlugin, ctx *fakeInvocationContext) {
				p.integration = newSTSIntegration(t, func(fetchCtx context.Context) (string, error) {
					require.Equal(t, trace.SpanContextFromContext(ctx), trace.SpanContextFromContext(fetchCtx))
					return "", errors.New("actor token unavailable")
				}, func(*http.Request) map[string]any {
					t.Error("exchange must not run after actor token retrieval fails")
					return nil
				})
				_, err := p.BeforeRunCallback(ctx)
				require.NoError(t, err)
			},
		},
		{
			name:    "STS exchange fails",
			message: "STS token exchange failed, tools may not authenticate",
			run: func(t *testing.T, p *TokenPropagationPlugin, ctx *fakeInvocationContext) {
				p.integration = newSTSIntegrationWithTokenHandler(t, staticActor("actor"), func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, "exchange unavailable", http.StatusBadRequest)
				})
				_, err := p.BeforeRunCallback(ctx)
				require.NoError(t, err)
			},
		},
		{
			name:    "STS exchange succeeds",
			message: "successfully exchanged and cached STS token",
			run: func(t *testing.T, p *TokenPropagationPlugin, ctx *fakeInvocationContext) {
				p.integration = newSTSIntegration(t, staticActor("actor"), func(*http.Request) map[string]any {
					return issued("delegated")
				})
				_, err := p.BeforeRunCallback(ctx)
				require.NoError(t, err)
			},
		},
		{
			name:    "a run caches its subject token",
			message: "cached subject token (no STS exchange)",
			run: func(t *testing.T, p *TokenPropagationPlugin, ctx *fakeInvocationContext) {
				_, err := p.BeforeRunCallback(ctx)
				require.NoError(t, err)
			},
		},
		{
			name:    "a run reuses a cached token",
			message: "using cached STS token",
			run: func(t *testing.T, p *TokenPropagationPlugin, ctx *fakeInvocationContext) {
				p.setCachedToken(t.Context(), ctx.sessionID, subjectKey("subject"), "delegated", 0)
				_, err := p.BeforeRunCallback(ctx)
				require.NoError(t, err)
			},
		},
		{
			name:    "a run has no session ID",
			message: "no session ID available, skipping token propagation",
			run: func(t *testing.T, p *TokenPropagationPlugin, ctx *fakeInvocationContext) {
				ctx.sessionID = ""
				_, err := p.BeforeRunCallback(ctx)
				require.NoError(t, err)
			},
		},
		{
			name:    "a run cleans an expired actor token",
			message: "removing expired actor token from cache",
			run: func(_ *testing.T, p *TokenPropagationPlugin, ctx *fakeInvocationContext) {
				p.actorTokenCache = &TokenCacheEntry{Token: "expired", Expiry: time.Now().Add(-time.Hour).Unix()}
				p.AfterRunCallback(ctx)
			},
		},
	}
	for _, bound := range []string{"session", "cache"} {
		scenarios = append(scenarios, struct {
			name    string
			message string
			run     func(*testing.T, *TokenPropagationPlugin, *fakeInvocationContext)
		}{
			name:    "a run exceeds " + bound + " capacity",
			message: "dropped valid cached tokens to stay within capacity; callers may re-exchange",
			run: func(t *testing.T, p *TokenPropagationPlugin, ctx *fakeInvocationContext) {
				count := maxEntriesPerSession
				if bound == "cache" {
					count = maxCacheEntries
				}
				for i := range count {
					sessionID := ctx.sessionID
					if bound == "cache" {
						sessionID = fmt.Sprintf("other-session-%d", i)
					}
					p.setCachedToken(t.Context(), sessionID, fmt.Sprintf("other-subject-%d", i), "delegated", 0)
				}
				_, err := p.BeforeRunCallback(ctx)
				require.NoError(t, err)
			},
		})
	}
	for _, withSpan := range []bool{true, false} {
		for _, scenario := range scenarios {
			t.Run(fmt.Sprintf("Given span=%t, when %s, assert that logs retain only the supplied trace identity", withSpan, scenario.name), func(t *testing.T) {
				var output bytes.Buffer
				logger, err := logging.New(&output, "debug")
				require.NoError(t, err)
				ctx := context.WithValue(t.Context(), models.BearerTokenKey, "subject")
				if withSpan {
					ctx = trace.ContextWithSpanContext(ctx, spanContext)
				}
				p := NewTokenPropagationPlugin(nil, logger, nil, nil)
				scenario.run(t, p, &fakeInvocationContext{Context: ctx, sessionID: "session"})

				found := false
				for line := range strings.SplitSeq(strings.TrimSpace(output.String()), "\n") {
					var record struct {
						Message string `json:"msg"`
						TraceID string `json:"trace_id"`
						SpanID  string `json:"span_id"`
					}
					require.NoError(t, json.Unmarshal([]byte(line), &record))
					if record.Message != scenario.message {
						continue
					}
					found = true
					if withSpan {
						require.Equal(t, spanContext.TraceID().String(), record.TraceID)
						require.Equal(t, spanContext.SpanID().String(), record.SpanID)
					} else {
						require.Empty(t, record.TraceID)
						require.Empty(t, record.SpanID)
					}
				}
				require.True(t, found, "expected log message %q", scenario.message)
			})
		}
	}
}
