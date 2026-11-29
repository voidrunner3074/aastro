package aastro

import (
	"errors"
	"net/http"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"github.com/voidrunner3074/aastro/internal/metric"
	"github.com/voidrunner3074/aastro/internal/tracing"
)

type scatter interface {
	scatter(f *flow, original *http.Request) []upstreamResponse
	call(f *flow, original *http.Request) (upstreamResponse, bool)
}

type defaultScatter struct {
	log     *zap.Logger
	metrics *metric.Metrics
}

// scatter reads the original request body once, then fans out to all upstreams concurrently.
// Returns nil when the body is unreadable or exceeds the flow's request_body.max_size -
// the caller treats nil as a signal to respond with 413.
func (d *defaultScatter) scatter(f *flow, original *http.Request) []upstreamResponse {
	log := d.log.With(zap.String("request_id", requestIDFromContext(original.Context())))

	tracer := otel.Tracer(tracing.TracerName)
	ctx, span := tracer.Start(original.Context(), "aastro.scatter",
		trace.WithAttributes(
			attribute.Int("aastro.upstream.count", len(f.upstreams)),
			attribute.String("aastro.aggregation.strategy", f.aggregation.strategy.String()),
		),
	)
	defer span.End()

	original = original.WithContext(ctx)

	body, ok := d.readBody(f, original, log)
	if !ok {
		span.SetStatus(codes.Error, "body too large")
		return nil
	}
	defer closeBody(body, log)

	results := make([]upstreamResponse, len(f.upstreams))

	var wg sync.WaitGroup
	wg.Add(len(f.upstreams))

	for i, u := range f.upstreams {
		go func() {
			defer wg.Done()
			results[i] = d.callUpstream(f, u, original, body, log)
		}()
	}

	wg.Wait()

	return results
}

// call reads the request body once, then invokes the flow's single upstream
// directly - no goroutine, no result slice. It backs single-upstream flows,
// which bypass the aggregator entirely (see Router.buildProxyResponse).
// Returns (response, true) on success, or (zero value, false) when the body
// is unreadable or exceeds the flow's request_body.max_size - the caller
// treats false as a signal to respond with 413.
func (d *defaultScatter) call(f *flow, original *http.Request) (upstreamResponse, bool) {
	log := d.log.With(zap.String("request_id", requestIDFromContext(original.Context())))

	tracer := otel.Tracer(tracing.TracerName)
	ctx, span := tracer.Start(original.Context(), "aastro.scatter",
		trace.WithAttributes(
			attribute.Int("aastro.upstream.count", 1),
		),
	)
	defer span.End()

	original = original.WithContext(ctx)

	body, ok := d.readBody(f, original, log)
	if !ok {
		span.SetStatus(codes.Error, "body too large")
		return upstreamResponse{}, false
	}
	defer closeBody(body, log)

	return d.callUpstream(f, f.upstreams[0], original, body, log), true
}

// readBody consumes and closes original.Body, enforcing the flow's
// request_body.max_size. Returns (body, true) on success or (nil, false) on
// read error or oversized body. The caller must close the returned body.
func (d *defaultScatter) readBody(f *flow, req *http.Request, log *zap.Logger) (requestBody, bool) {
	body, err := readRequestBody(req.Body, req.ContentLength, f.requestBody)

	if req.Body != nil {
		if closeErr := req.Body.Close(); closeErr != nil {
			log.Warn("cannot close original request body", zap.Error(closeErr))
		}
	}

	switch {
	case errors.Is(err, errBodyTooLarge):
		d.metrics.IncFailedRequestsTotal(metric.FailReasonBodyTooLarge)
		return nil, false
	case err != nil:
		log.Error("cannot read body", zap.Error(err))
		return nil, false
	}

	return body, true
}

func closeBody(body requestBody, log *zap.Logger) {
	if err := body.Close(); err != nil {
		log.Warn("cannot release request body", zap.Error(err))
	}
}

// callUpstream acquires the semaphore, calls the upstream, records metrics,
// and returns the response. Policy validation is handled by the upstream itself.
func (d *defaultScatter) callUpstream(
	f *flow,
	u upstream,
	original *http.Request,
	body requestBody,
	log *zap.Logger,
) upstreamResponse {
	start := time.Now()

	tracer := otel.Tracer(tracing.TracerName)
	ctx, span := tracer.Start(original.Context(), "aastro.upstream",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("aastro.upstream.name", u.name()),
			attribute.String("aastro.flow.path", f.path),
		),
	)
	defer span.End()

	d.metrics.IncUpstreamRequestsTotal(f.path, u.name())

	resp := u.call(ctx, original, body)
	if resp.err != nil {
		d.metrics.IncUpstreamErrorsTotal(f.path, u.name(), string(resp.err.kind))

		span.RecordError(resp.err.Unwrap())
		span.SetAttributes(attribute.String("aastro.upstream.error_kind", resp.err.Error()))
		span.SetStatus(codes.Error, "upstream call failed")

		log.Error("upstream call failed",
			zap.String("name", u.name()),
			zap.Error(resp.err.Unwrap()),
		)
	}

	d.metrics.UpdateUpstreamLatency(f.path, u.name(), start)

	return *resp
}
