package llm

import "encoding/json"

// ReportedTokens is a token count in a provider's reply. Servers differ in this
// field and the answer does not need it, so another form reads as no report.
type ReportedTokens int64

// UnmarshalJSON never fails.
func (t *ReportedTokens) UnmarshalJSON(data []byte) error {
	var count int64
	if json.Unmarshal(data, &count) != nil {
		count = 0
	}
	*t = ReportedTokens(count)
	return nil
}

// InputUsage is the usage in a reply to a request without generated text.
type InputUsage struct{ prompt, total ReportedTokens }

// UnmarshalJSON never fails, for the same reason.
func (u *InputUsage) UnmarshalJSON(data []byte) error {
	var usage struct {
		Prompt ReportedTokens `json:"prompt_tokens"`
		Total  ReportedTokens `json:"total_tokens"`
	}
	if json.Unmarshal(data, &usage) == nil {
		u.prompt, u.total = usage.Prompt, usage.Total
	}
	return nil
}

// Tokens returns the input tokens, which some servers report only as a total.
func (u InputUsage) Tokens() int64 {
	if u.prompt > 0 {
		return int64(u.prompt)
	}
	return int64(u.total)
}
