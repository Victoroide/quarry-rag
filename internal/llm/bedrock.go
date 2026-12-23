package llm

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/Victoroide/quarry-rag/internal/awsconf"
	"github.com/Victoroide/quarry-rag/internal/config"
	"github.com/Victoroide/quarry-rag/internal/evaluation"
	"github.com/Victoroide/quarry-rag/internal/metrics"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
)

const (
	// DefaultMaxTokens bounds responses when no positive token limit is supplied.
	DefaultMaxTokens = 4096

	extractionTopP float32 = 0.9
)

// Converser abstracts the Converse call for testability.
type Converser interface {
	Converse(ctx context.Context, messages []brtypes.Message) (*bedrockruntime.ConverseOutput, error)
}

// ModelConverser extends Converser with per-call model selection.
type ModelConverser interface {
	Converser
	ConverseWithModelAndSystem(ctx context.Context, modelID, systemPrompt string, messages []brtypes.Message, temperature float32, maxTokens int) (*bedrockruntime.ConverseOutput, error)
}

// Client wraps the AWS Bedrock Runtime client.
type Client struct {
	rt      *bedrockruntime.Client
	region  string
	modelID string
	maxToks int32

	primaryModelID string

	guardrailConfig *brtypes.GuardrailConfiguration

	// sampling holds the BEDROCK_*_SAMPLING setting of each configured model,
	// keyed by model identifier. A model without an entry is on auto.
	sampling map[string]string
}

// NewClient creates a Bedrock client from the service configuration.
func NewClient(ctx context.Context, cfg *config.Config) (*Client, error) {
	awsCfg, err := awsconf.Load(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("llm: load aws config: %w", err)
	}
	rt := bedrockruntime.NewFromConfig(awsCfg, func(options *bedrockruntime.Options) {
		options.HTTPClient = evaluation.ObserveBedrockHTTP(options.HTTPClient, evaluation.SynthesisCall)
	})
	if cfg.SynthesisInputProfile == "strict" && rt.Options().BaseEndpoint != nil {
		return nil, fmt.Errorf("%w: custom Bedrock runtime endpoint", ErrUnsupportedProfile)
	}
	region := awsCfg.Region
	if region == "" {
		region = cfg.AWSRegion
	}
	var guardrailConfig *brtypes.GuardrailConfiguration
	if cfg.BedrockGuardrailID != "" {
		guardrailConfig = &brtypes.GuardrailConfiguration{
			GuardrailIdentifier: aws.String(cfg.BedrockGuardrailID),
			GuardrailVersion:    aws.String(cfg.BedrockGuardrailVersion),
		}
	}
	return &Client{
		rt:              rt,
		region:          region,
		modelID:         cfg.BedrockFallbackModel,
		primaryModelID:  cfg.BedrockPrimaryModel,
		maxToks:         DefaultMaxTokens,
		guardrailConfig: guardrailConfig,
		sampling: map[string]string{
			cfg.BedrockPrimaryModel:  cfg.BedrockPrimarySampling,
			cfg.BedrockFallbackModel: cfg.BedrockFallbackSampling,
		},
	}, nil
}

// AWSRegion returns the configured AWS region for capability verification.
func (c *Client) AWSRegion() string {
	if c == nil {
		return ""
	}
	if c.region != "" {
		return c.region
	}
	if c.rt != nil {
		return c.rt.Options().Region
	}
	return ""
}

// startCall begins the count of a call to modelID.
func (c *Client) startCall(ctx context.Context, modelID string) (context.Context, *metrics.ModelCall) {
	model := metrics.ModelConfigured
	switch modelID {
	case c.modelID:
		model = metrics.ModelFallback
	case c.primaryModelID:
		model = metrics.ModelPrimary
	}
	return metrics.StartModelCall(ctx, metrics.PurposeAnswer, model)
}

// countTokens passes the reported usage to the metrics of the call.
func countTokens(call *metrics.ModelCall, usage *brtypes.TokenUsage) {
	if usage != nil {
		call.Tokens(int64(aws.ToInt32(usage.InputTokens)), int64(aws.ToInt32(usage.OutputTokens)))
	}
}

// Converse sends a synchronous Converse API call to the configured model.
func (c *Client) Converse(ctx context.Context, messages []brtypes.Message) (_ *bedrockruntime.ConverseOutput, callErr error) {
	ctx, call := c.startCall(ctx, c.modelID)
	defer func() { call.End(ctx, callErr) }()
	var temp float32
	maxToks := c.maxToks
	input := &bedrockruntime.ConverseInput{
		GuardrailConfig: c.guardrailConfig,
		ModelId:         aws.String(c.modelID),
		Messages:        messages,
		InferenceConfig: c.inferenceConfig(c.modelID, temp, maxToks),
	}
	output, err := c.rt.Converse(ctx, input, func(o *bedrockruntime.Options) {
		o.HTTPClient = awsconf.GuardEvidenceSends(ctx, call.Sends(o.HTTPClient))
	})
	if err != nil {
		return nil, fmt.Errorf("llm: converse: %w", bedrockError(err))
	}
	countTokens(call, output.Usage)
	return output, nil
}

// ConverseWithModelAndSystem sends a request with per-call settings and a system prompt.
func (c *Client) ConverseWithModelAndSystem(ctx context.Context, modelID, systemPrompt string, messages []brtypes.Message, temperature float32, maxTokens int) (_ *bedrockruntime.ConverseOutput, callErr error) {
	ctx, call := c.startCall(ctx, modelID)
	defer func() { call.End(ctx, callErr) }()
	var maxToks int32
	switch {
	case maxTokens <= 0:
		maxToks = c.maxToks
	case maxTokens > math.MaxInt32:
		return nil, fmt.Errorf("llm: output token limit exceeds %d", math.MaxInt32)
	default:
		maxToks = int32(maxTokens)
	}

	input := &bedrockruntime.ConverseInput{
		GuardrailConfig: c.guardrailConfig,
		ModelId:         aws.String(modelID),
		Messages:        messages,
		InferenceConfig: c.inferenceConfig(modelID, temperature, maxToks),
	}
	if systemPrompt != "" {
		input.System = []brtypes.SystemContentBlock{
			&brtypes.SystemContentBlockMemberText{Value: systemPrompt},
		}
	}
	output, err := c.rt.Converse(ctx, input, func(o *bedrockruntime.Options) {
		o.HTTPClient = awsconf.GuardEvidenceSends(ctx, call.Sends(o.HTTPClient))
	})
	if err != nil {
		return nil, fmt.Errorf("llm: converse (model=%s): %w", modelID, bedrockError(err))
	}
	countTokens(call, output.Usage)
	return output, nil
}

// SamplingReporter reports which sampling parameters a Converse request for a
// model carries.
type SamplingReporter interface {
	Sampling(model string) (temperature, topP bool)
}

// Sampling reports which sampling parameters a Converse request for model
// carries, from the setting configured for that model, or auto when none is.
func (c *Client) Sampling(model string) (temperature, topP bool) {
	return bedrockSampling(model, c.sampling[model])
}

func (c *Client) inferenceConfig(model string, temperature float32, maxTokens int32) *brtypes.InferenceConfiguration {
	inference := &brtypes.InferenceConfiguration{MaxTokens: &maxTokens}
	sendTemperature, sendTopP := c.Sampling(model)
	if sendTemperature {
		inference.Temperature = &temperature
	}
	if sendTopP {
		inference.TopP = aws.Float32(extractionTopP)
	}
	return inference
}

// claudeVersionPattern reads the version that follows "anthropic.claude-", either
// before the family name (claude-3-5-sonnet) or after it (claude-sonnet-4-5). A
// minor version has one or two digits, so a date after the major version is not
// read as one.
var claudeVersionPattern = regexp.MustCompile(`anthropic\.claude-(?:[a-z]+-)?(\d+)(?:-(\d{1,2}))?(?:[-:/]|$)`)

// bedrockSampling reports which sampling parameters a Converse request for model
// carries under a BEDROCK_*_SAMPLING setting. auto, or an empty setting, sends
// both to an identifier that names no Anthropic Claude model, temperature alone
// to a Claude model before 4.7, and neither to Claude 4.7 and later or to a
// Claude identifier without a readable version. Claude Sonnet 4.5, Haiku 4.5
// and Opus 4.1 accept temperature or top_p but not both, and from Claude Opus
// 4.7 on the models reject non-default sampling values.
func bedrockSampling(model, setting string) (temperature, topP bool) {
	switch setting {
	case config.BedrockSamplingTemperatureTopP:
		return true, true
	case config.BedrockSamplingTemperature:
		return true, false
	case config.BedrockSamplingNone:
		return false, false
	}
	major, minor, claude, readable := claudeModelVersion(model)
	switch {
	case !claude:
		return true, true
	case readable && (major < 4 || major == 4 && minor < 7):
		return true, false
	default:
		return false, false
	}
}

// claudeModelVersion reads the Claude version that a Bedrock model identifier
// gives after "anthropic.claude-", as model IDs, inference profile IDs and their
// ARNs do. It reads the version before the family name (claude-3-5-sonnet) and
// after it (claude-sonnet-4-5). A missing minor version is 0. claude is false
// when the identifier names no Claude model; readable is false when it names one
// without a version in either form.
func claudeModelVersion(model string) (major, minor int, claude, readable bool) {
	if !strings.Contains(model, "anthropic.claude-") {
		return 0, 0, false, false
	}
	match := claudeVersionPattern.FindStringSubmatch(model)
	if match == nil {
		return 0, 0, true, false
	}
	major, err := strconv.Atoi(match[1])
	if err != nil {
		return 0, 0, true, false
	}
	if match[2] != "" {
		// The pattern allows at most two digits, so the conversion cannot fail.
		minor, _ = strconv.Atoi(match[2])
	}
	return major, minor, true, true
}

// LogSynthesisSampling logs the sampling parameters that Converse requests carry
// for each Bedrock synthesis model the configuration can route to, and warns
// when auto sends both to an ARN, which may not name its model.
func LogSynthesisSampling(ctx context.Context, logger *slog.Logger, cfg *config.Config) {
	for _, model := range synthesisBedrockModels(cfg) {
		variable, setting := "BEDROCK_PRIMARY_SAMPLING", cfg.BedrockPrimarySampling
		if model == cfg.BedrockFallbackModel {
			variable, setting = "BEDROCK_FALLBACK_SAMPLING", cfg.BedrockFallbackSampling
		}
		temperature, topP := bedrockSampling(model, setting)
		attrs := []any{"model_id", model, "variable", variable, "setting", setting, "temperature", temperature, "top_p", topP}
		if (setting == config.BedrockSamplingAuto || setting == "") && topP && strings.HasPrefix(model, "arn:") {
			logger.WarnContext(ctx, "bedrock synthesis sampling may not match the model", attrs...)
			continue
		}
		logger.InfoContext(ctx, "bedrock synthesis sampling", attrs...)
	}
}

// BlockText returns the text carried by a text block or a guarded text block.
func BlockText(block brtypes.ContentBlock) (string, bool) {
	switch b := block.(type) {
	case *brtypes.ContentBlockMemberText:
		return b.Value, true
	case *brtypes.ContentBlockMemberGuardContent:
		if guarded, ok := b.Value.(*brtypes.GuardrailConverseContentBlockMemberText); ok {
			return aws.ToString(guarded.Value.Text), true
		}
	}
	return "", false
}

// ExtractText pulls text from a ConverseOutput.
func ExtractText(output *bedrockruntime.ConverseOutput) string {
	if output == nil || output.Output == nil {
		return ""
	}
	msg, ok := output.Output.(*brtypes.ConverseOutputMemberMessage)
	if !ok {
		return ""
	}
	var b strings.Builder
	for _, block := range msg.Value.Content {
		if text, ok := block.(*brtypes.ContentBlockMemberText); ok {
			b.WriteString(text.Value)
		}
	}
	return b.String()
}
