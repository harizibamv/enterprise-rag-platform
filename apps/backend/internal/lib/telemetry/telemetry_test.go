package telemetry

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"enterprise-rag-platform/backend/internal/config"
)

func TestSpansReachTheCollectorPath(t *testing.T) {
	path := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { path <- r.URL.Path }))
	defer srv.Close()
	stop, err := StartTracing(t.Context(), config.Telemetry{ServiceName: "x", SampleRatio: 1, OTLPEndpoint: srv.URL})
	require.NoError(t, err)
	ctx, span := Start(t.Context(), "op")
	require.Len(t, TraceID(ctx), 32)
	require.Equal(t, TraceID(ctx), TraceID(Extract(t.Context(), Inject(ctx))), "the trace survives the queue")
	span.End()
	require.NoError(t, stop(t.Context()))
	require.Equal(t, "/v1/traces", <-path)
}
