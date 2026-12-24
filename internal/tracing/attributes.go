package tracing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/smithy-go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// LangSmithKind maps spans to LangSmith operation types.
const LangSmithKind = "langsmith.span.kind"

// DocumentAttributes correlates ingestion acceptance and processing by document.
func DocumentAttributes(id string) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String("quarry.document_id", id),
		attribute.String("langsmith.metadata.document_id", id),
	}
}

func start(ctx context.Context, name, kind string, spanKind trace.SpanKind, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	if kind != "" {
		attrs = append(attrs, attribute.String(LangSmithKind, kind))
	}
	return otel.Tracer("github.com/Victoroide/quarry-rag/internal/tracing").Start(ctx, name, trace.WithSpanKind(spanKind), trace.WithAttributes(attrs...))
}

var (
	errOperationFailed   = errors.New("operation failed")
	errOperationCanceled = errors.New("operation canceled")
	errOperationTimedOut = errors.New("operation timed out")
)

// ErrorForTelemetry returns a bounded error for logs and spans when redaction is enabled.
func ErrorForTelemetry(ctx context.Context, err error) error {
	if err == nil || !RedactIdentifiers(ctx) {
		return err
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return errOperationTimedOut
	case errors.Is(err, context.Canceled):
		return errOperationCanceled
	default:
		return errOperationFailed
	}
}

// spanError returns the error that a span may record. The message of a provider
// can quote the request, so without content capture only its code stays.
func spanError(ctx context.Context, err error) error {
	safe := ErrorForTelemetry(ctx, err)
	if safe == nil || ContentCapture(ctx) {
		return safe
	}
	original := safe.Error()
	text := original
	for _, message := range providerMessages(safe) {
		text = strings.ReplaceAll(text, message, "message omitted")
	}
	if text == original {
		return safe
	}
	return errors.New(text)
}

// providerMessages returns the messages of all AWS API errors that err wraps.
// A message can appear more than once.
func providerMessages(err error) []string {
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) {
		return nil
	}
	var messages []string
	if message := apiErr.ErrorMessage(); message != "" {
		messages = append(messages, message)
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		for _, inner := range multi.Unwrap() {
			messages = append(messages, providerMessages(inner)...)
		}
		return messages
	}
	return append(messages, providerMessages(errors.Unwrap(err))...)
}

// RecordError records an operation failure without changing its returned error.
func RecordError(ctx context.Context, span trace.Span, err error) {
	if safe := spanError(ctx, err); safe != nil {
		span.RecordError(safe)
		span.SetStatus(codes.Error, safe.Error())
	}
}

func modelAttributes(provider, model, operation string) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String("gen_ai.operation.name", operation),
		attribute.String("gen_ai.system", provider),
		attribute.String("gen_ai.provider.name", provider),
		attribute.String("gen_ai.request.model", model),
	}
}

// streamAttributes marks a streamed chat call. The older name stays for the
// readers that know only it.
func streamAttributes() []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.Bool("gen_ai.request.stream", true),
		attribute.Bool("gen_ai.request.streaming", true),
	}
}

// chatMessage is the text of one message of a chat request.
type chatMessage struct{ role, text string }

type textPart struct {
	Type    string `json:"type"`
	Content string `json:"content"`
}

type structuredMessage struct {
	Role  string     `json:"role"`
	Parts []textPart `json:"parts"`
}

// jsonAttribute returns the value of a content attribute as the JSON text that
// backends read. A value that cannot be encoded is left out.
func jsonAttribute(key string, value any) []attribute.KeyValue {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return []attribute.KeyValue{attribute.String(key, string(raw))}
}

// promptAttributes records the text sent to a model, which only a caller that
// enabled content capture may do. The indexed names are the older form; the
// instructions and the messages follow the current OpenTelemetry convention.
func promptAttributes(system string, messages []chatMessage) []attribute.KeyValue {
	attrs := make([]attribute.KeyValue, 0, 2*len(messages)+4)
	index := 0
	if system != "" {
		attrs = append(attrs, attribute.String("gen_ai.prompt.0.role", "system"), attribute.String("gen_ai.prompt.0.content", system))
		attrs = append(attrs, jsonAttribute("gen_ai.system_instructions", []textPart{{"text", system}})...)
		index++
	}
	input := make([]structuredMessage, 0, len(messages))
	for _, message := range messages {
		prefix := fmt.Sprintf("gen_ai.prompt.%d.", index)
		attrs = append(attrs, attribute.String(prefix+"role", message.role), attribute.String(prefix+"content", message.text))
		input = append(input, structuredMessage{message.role, []textPart{{"text", message.text}}})
		index++
	}
	return append(attrs, jsonAttribute("gen_ai.input.messages", input)...)
}

// completionAttributes records the answer of a model under the same rule.
func completionAttributes(text string) []attribute.KeyValue {
	attrs := []attribute.KeyValue{attribute.String("gen_ai.completion.0.role", "assistant"), attribute.String("gen_ai.completion.0.content", text)}
	return append(attrs, jsonAttribute("gen_ai.output.messages", []structuredMessage{{"assistant", []textPart{{"text", text}}}})...)
}
