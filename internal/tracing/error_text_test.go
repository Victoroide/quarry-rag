package tracing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Victoroide/quarry-rag/internal/extractor"
	"github.com/Victoroide/quarry-rag/internal/llm"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// The error text of a span quotes a request or a document only with content capture.

type bedrockConverser struct{ client *bedrockruntime.Client }

func (c bedrockConverser) Converse(ctx context.Context, messages []brtypes.Message) (*bedrockruntime.ConverseOutput, error) {
	output, err := c.client.Converse(ctx, &bedrockruntime.ConverseInput{ModelId: aws.String("fixture-model"), Messages: messages})
	if err != nil {
		return nil, fmt.Errorf("llm: converse: %w", llm.BedrockCallError(err))
	}
	return output, nil
}

func spanText(span sdktrace.ReadOnlySpan) string {
	text := span.Name() + " " + span.Status().Description
	for _, attr := range span.Attributes() {
		text += " " + attr.Value.String()
	}
	for _, event := range span.Events() {
		for _, attr := range event.Attributes {
			text += " " + attr.Value.String()
		}
	}
	return text
}

func TestSpanOmitsTheMessageOfAFailedModelCall(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Amzn-ErrorType", "ValidationException")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"string [fixture-question] is not allowed"}`))
	}))
	t.Cleanup(server.Close)
	client := bedrockruntime.New(bedrockruntime.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(server.URL), HTTPClient: server.Client(),
		Credentials: credentials.NewStaticCredentialsProvider("fixture", "fixture", ""),
	})
	messages := []brtypes.Message{{Role: brtypes.ConversationRoleUser, Content: []brtypes.ContentBlock{&brtypes.ContentBlockMemberText{Value: "fixture-question"}}}}
	for _, capture := range []bool{false, true} {
		t.Run(fmt.Sprintf("capture=%t", capture), func(t *testing.T) {
			recorder := recordSpans(t)
			ctx := WithContentCapture(t.Context(), capture)
			_, err := WrapConverser(bedrockConverser{client}, "aws.bedrock", "fixture-model").Converse(ctx, messages)
			require.ErrorContains(t, err, "fixture-question", "the caller keeps the whole error")
			// The stage above the call records the same error, joined with others.
			_, stage := start(ctx, "query.synthesis", "chain", trace.SpanKindInternal)
			RecordError(ctx, stage, errors.Join(errors.New("synthesis_stage"), err))
			stage.End()
			require.Len(t, recorder.Ended(), 2)
			for _, span := range recorder.Ended() {
				require.Contains(t, span.Status().Description, "StatusCode: 400")
				require.Contains(t, span.Status().Description, "ValidationException")
				if capture {
					require.Contains(t, span.Status().Description, "fixture-question")
				} else {
					require.NotContains(t, spanText(span), "fixture-question")
				}
			}
		})
	}
}

func pdfFixture(content string) []byte {
	var file bytes.Buffer
	var offsets []int
	file.WriteString("%PDF-1.4\n")
	for i, object := range []string{
		"<</Type/Catalog/Pages 2 0 R>>",
		"<</Type/Pages/Kids[3 0 R]/Count 1>>",
		"<</Type/Page/Parent 2 0 R/MediaBox[0 0 612 792]/Contents 4 0 R/Resources<</Font<</F1 5 0 R>>>>>>",
		fmt.Sprintf("<</Length %d>>\nstream\n%s\nendstream", len(content), content),
		"<</Type/Font/Subtype/Type1/BaseFont/Helvetica/Encoding/WinAnsiEncoding>>",
	} {
		offsets = append(offsets, file.Len())
		fmt.Fprintf(&file, "%d 0 obj\n%s\nendobj\n", i+1, object)
	}
	xref := file.Len()
	fmt.Fprintf(&file, "xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&file, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&file, "trailer\n<</Size %d/Root 1 0 R>>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, xref)
	return file.Bytes()
}

func TestSpanOmitsTheDocumentTextOfAParserError(t *testing.T) {
	extract := WrapExtract(func(ctx context.Context, ft extractor.FileType, data []byte) (string, error) {
		return extractor.New(ft).Extract(ctx, bytes.NewReader(data))
	})
	damaged := pdfFixture("BT /F1 12 Tf 72 700 Td <zz> Tj (fixture-excerpt) Tj ET")
	for _, capture := range []bool{false, true} {
		t.Run(fmt.Sprintf("capture=%t", capture), func(t *testing.T) {
			recorder := recordSpans(t)
			_, err := extract(WithContentCapture(t.Context(), capture), extractor.FileTypePDF, damaged)
			require.ErrorContains(t, err, "fixture-excerpt", "the parser quotes the document")
			span := recorder.Ended()[0]
			if capture {
				require.Contains(t, span.Status().Description, "fixture-excerpt")
				return
			}
			require.Equal(t, extractor.ErrExtractionFailed.Error(), span.Status().Description)
			require.NotContains(t, spanText(span), "fixture-excerpt")
		})
	}
}

func TestSpanNamesTheKindOfAFailedExtraction(t *testing.T) {
	for _, kind := range []error{extractor.ErrNoText, extractor.ErrContentTooLarge, extractor.ErrExtractionTimeout, context.Canceled} {
		// One error keeps its identity, the other arrives as text from the extraction process.
		for _, err := range []error{fmt.Errorf("fixture-excerpt: %w", kind), errors.New("fixture-excerpt: " + kind.Error())} {
			require.Equal(t, kind, extractionError(t.Context(), err))
		}
	}
	require.NoError(t, extractionError(t.Context(), nil))
}

func TestSpanShortensTheErrorOfAnExtraction(t *testing.T) {
	recorder := recordSpans(t)
	long := errors.New("extractor: pdf: " + strings.Repeat("detail ", 300) + "cause")
	_, err := WrapExtract(func(context.Context, extractor.FileType, []byte) (string, error) { return "", long })(WithContentCapture(t.Context(), true), extractor.FileTypePDF, nil)
	require.Equal(t, long, err)
	span := recorder.Ended()[0]
	require.Equal(t, ShortError(long).Error(), span.Status().Description)
	require.Less(t, len(spanText(span)), 3*maxErrorBytes)
}

func TestShortErrorKeepsBothEnds(t *testing.T) {
	short := errors.New(strings.Repeat("a", maxErrorBytes))
	require.Equal(t, short, ShortError(short))
	for shift := range 3 {
		got := ShortError(errors.New("start" + strings.Repeat("a", shift) + strings.Repeat("世", 400) + "end")).Error()
		require.LessOrEqual(t, len(got), maxErrorBytes)
		require.True(t, utf8.ValidString(got) && !strings.ContainsRune(got, utf8.RuneError), got)
		require.True(t, strings.HasPrefix(got, "start") && strings.Contains(got, "世 … 世") && strings.HasSuffix(got, "end"), got)
	}
}

func TestSpanErrorOmitsEveryProviderMessage(t *testing.T) {
	err := fmt.Errorf("stage: %w", fmt.Errorf("both: %w: %w", &smithy.GenericAPIError{Code: "First", Message: "fixture-question"},
		errors.Join(errors.New("cause"), &smithy.GenericAPIError{Code: "Second", Message: "fixture-excerpt"})))
	text := spanError(t.Context(), err).Error()
	require.Contains(t, text, "First")
	require.Contains(t, text, "Second")
	require.NotContains(t, text, "fixture")
	plain := errors.New("openai: HTTP status 500")
	require.Equal(t, plain, spanError(t.Context(), plain))
}
