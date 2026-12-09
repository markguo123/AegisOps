package agent

// OTel GenAI 语义约定观测（V4 P3 D8，借鉴 HolmesGPT holmes/core/otel_tracing.py
// 的属性命名与指标口径，Apache-2.0，见 docs/CREDITS.md）。
// 这里只用 OTel API：未安装全局 TracerProvider/MeterProvider 时全部为 no-op，
// 不引入 SDK 与导出器，生产接入由部署方装配。

import (
	"context"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

const otelScope = "aegisops/agent"

type otelInstruments struct {
	tracer        trace.Tracer
	llmDuration   metric.Float64Histogram
	tokenUsage    metric.Int64Counter
	toolDuration  metric.Float64Histogram
	toolErrors    metric.Int64Counter
}

var (
	otelOnce   sync.Once
	otelInst   *otelInstruments
)

func otelInsts() *otelInstruments {
	otelOnce.Do(func() {
		meter := otel.Meter(otelScope)
		inst := &otelInstruments{tracer: otel.Tracer(otelScope)}
		inst.llmDuration, _ = meter.Float64Histogram("gen_ai.client.operation.duration",
			metric.WithUnit("s"), metric.WithDescription("Duration of individual LLM calls in seconds"))
		inst.tokenUsage, _ = meter.Int64Counter("gen_ai.client.token.usage",
			metric.WithUnit("{token}"), metric.WithDescription("Number of input/output tokens used by LLM calls"))
		inst.toolDuration, _ = meter.Float64Histogram("tool.call.duration",
			metric.WithUnit("s"), metric.WithDescription("Duration of tool calls in seconds"))
		inst.toolErrors, _ = meter.Int64Counter("tool.call.errors",
			metric.WithUnit("{error}"), metric.WithDescription("Number of tool call errors"))
		otelInst = inst
	})
	return otelInst
}

// startModelSpan 开启一次模型调用 span（gen_ai 语义约定：`chat <model>`）。
func startModelSpan(ctx context.Context, model string) (context.Context, trace.Span) {
	return otelInsts().tracer.Start(ctx, "chat "+model,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("gen_ai.system", "openai"),
			attribute.String("gen_ai.request.model", model),
		))
}

// endModelSpan 记录用量属性与耗时指标并结束模型 span。
func endModelSpan(span trace.Span, usage tokenUsageView, err error, elapsed time.Duration) {
	inst := otelInsts()
	attrs := []attribute.KeyValue{
		attribute.Int("gen_ai.usage.input_tokens", usage.prompt),
		attribute.Int("gen_ai.usage.output_tokens", usage.completion),
		attribute.Int("gen_ai.usage.total_tokens", usage.total),
	}
	span.SetAttributes(attrs...)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
	modelAttr := metric.WithAttributes(attribute.String("gen_ai.request.model", usage.model))
	inst.llmDuration.Record(context.Background(), elapsed.Seconds(), modelAttr)
	if usage.prompt > 0 {
		inst.tokenUsage.Add(context.Background(), int64(usage.prompt),
			metric.WithAttributes(attribute.String("gen_ai_token_type", "input")), modelAttr)
	}
	if usage.completion > 0 {
		inst.tokenUsage.Add(context.Background(), int64(usage.completion),
			metric.WithAttributes(attribute.String("gen_ai_token_type", "output")), modelAttr)
	}
}

// tokenUsageView 解耦 llm 包类型，便于测试。
type tokenUsageView struct {
	model      string
	prompt     int
	completion int
	total      int
}

// startToolSpan 开启工具调用 span：span 名即工具名（P3 D8）。
func startToolSpan(ctx context.Context, toolName, params string) (context.Context, trace.Span) {
	return otelInsts().tracer.Start(ctx, toolName,
		trace.WithAttributes(
			attribute.String("tool.name", toolName),
			attribute.String("input", params),
		))
}

// endToolSpan 记录输出/错误/退出码与耗时指标并结束工具 span。
func endToolSpan(span trace.Span, toolName, output, errorCode string, exitCode int, ok bool, elapsed time.Duration) {
	inst := otelInsts()
	span.SetAttributes(
		attribute.String("output", output),
		attribute.Int("return_code", exitCode),
	)
	if !ok {
		span.SetAttributes(attribute.String("error", errorCode))
		span.SetStatus(codes.Error, errorCode)
		inst.toolErrors.Add(context.Background(), 1,
			metric.WithAttributes(attribute.String("tool_name", toolName)))
	}
	span.End()
	inst.toolDuration.Record(context.Background(), elapsed.Seconds(),
		metric.WithAttributes(attribute.String("tool_name", toolName)))
}