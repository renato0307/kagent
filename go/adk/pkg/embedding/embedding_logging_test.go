package embedding

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/pkg/logging"
)

func TestGenerateLogsPreserveTraceContext(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "test-key")
	spanContext := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1, 2, 3},
		SpanID:  trace.SpanID{4, 5, 6},
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		vec := make([]float64, TargetDimension+1)
		vec[0] = 1
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"embedding": vec}},
		})
	}))
	t.Cleanup(srv.Close)
	client, err := New(Config{EmbeddingConfig: &configv1.ADKEmbeddingConfig{
		Provider: "openai",
		Model:    "test-model",
		BaseUrl:  srv.URL,
	}})
	require.NoError(t, err)

	var output bytes.Buffer
	logger, err := logging.New(&output, "debug")
	require.NoError(t, err)
	for _, withSpan := range []bool{true, false} {
		t.Run(fmt.Sprintf("Given span=%t, when a provider returns oversized embeddings, assert that all logs retain only the supplied trace identity", withSpan), func(t *testing.T) {
			output.Reset()
			ctx := logging.IntoContext(t.Context(), logger)
			if withSpan {
				ctx = trace.ContextWithSpanContext(ctx, spanContext)
			}

			vectors, err := client.Generate(ctx, []string{"hello"})
			require.NoError(t, err)
			require.Len(t, vectors, 1)
			require.Len(t, vectors[0], TargetDimension)
			require.Equal(t, float32(1), vectors[0][0])

			lines := bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n"))
			require.Len(t, lines, 3)
			for i, message := range []string{"generating embeddings", "truncating embedding", "successfully generated embeddings"} {
				var record struct {
					Message string `json:"msg"`
					TraceID string `json:"trace_id"`
					SpanID  string `json:"span_id"`
				}
				require.NoError(t, json.Unmarshal(lines[i], &record))
				require.Equal(t, message, record.Message)
				if withSpan {
					require.Equal(t, spanContext.TraceID().String(), record.TraceID, message)
					require.Equal(t, spanContext.SpanID().String(), record.SpanID, message)
				} else {
					require.Empty(t, record.TraceID, message)
					require.Empty(t, record.SpanID, message)
				}
			}
		})
	}
}
