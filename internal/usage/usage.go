// Package usage extracts token accounting from provider responses, including the
// prompt-cache numbers that decide whether folding actually helps or hurts.
package usage

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"
)

// Report is the token accounting of one request.
type Report struct {
	PromptTokens int
	CachedTokens int
	OutputTokens int
	TotalTokens  int
	Found        bool
}

// HitRatio is the share of prompt tokens served from the provider's prompt cache.
func (r Report) HitRatio() float64 {
	if r.PromptTokens <= 0 {
		return 0
	}
	ratio := float64(r.CachedTokens) / float64(r.PromptTokens)
	if ratio > 1 {
		return 1
	}
	return ratio
}

type rawUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	InputTokens         int `json:"input_tokens"`
	OutputTokens        int `json:"output_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	InputTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	CacheReadInputTokens int `json:"cache_read_input_tokens"`
}

func fromRaw(u rawUsage) Report {
	prompt := u.PromptTokens
	if prompt == 0 {
		prompt = u.InputTokens
	}
	output := u.CompletionTokens
	if output == 0 {
		output = u.OutputTokens
	}
	cached := u.PromptTokensDetails.CachedTokens
	if cached == 0 {
		cached = u.InputTokensDetails.CachedTokens
	}
	if cached == 0 {
		cached = u.CacheReadInputTokens
	}
	total := u.TotalTokens
	if total == 0 {
		total = prompt + output
	}
	// Some gateways omit the prompt counter and send only details + totals.
	if prompt == 0 && total > 0 && output > 0 {
		prompt = total - output
	}
	return Report{
		PromptTokens: prompt, CachedTokens: cached, OutputTokens: output, TotalTokens: total,
		Found: prompt > 0 || output > 0 || cached > 0,
	}
}

// FromJSON parses a non-streaming response body.
func FromJSON(body []byte) Report {
	var envelope struct {
		Usage rawUsage `json:"usage"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil {
		if report := fromRaw(envelope.Usage); report.Found {
			return report
		}
	}
	var nested struct {
		Response struct {
			Usage rawUsage `json:"usage"`
		} `json:"response"`
	}
	if err := json.Unmarshal(body, &nested); err == nil {
		if report := fromRaw(nested.Response.Usage); report.Found {
			return report
		}
	}
	return Report{}
}

var (
	rePrompt = regexp.MustCompile(`"prompt_tokens"\s*:\s*(\d+)`)
	reInput  = regexp.MustCompile(`"input_tokens"\s*:\s*(\d+)`)
	reCached = regexp.MustCompile(`"(?:cached_tokens|cache_read_input_tokens)"\s*:\s*(\d+)`)
	reOutput = regexp.MustCompile(`"(?:output_tokens|completion_tokens)"\s*:\s*(\d+)`)
)

// FromSSE reads the usage block of a completed response out of a stream tail.
// JSON is parsed rather than pattern-matched, because providers disagree on which
// counters they send (some omit the prompt counter entirely).
func FromSSE(tail []byte) Report {
	if !bytes.Contains(tail, []byte("usage")) {
		return Report{}
	}
	var last rawUsage
	found := false
	for _, line := range bytes.Split(tail, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		if len(payload) == 0 || !bytes.Contains(payload, []byte("usage")) {
			continue
		}
		var envelope struct {
			Usage    *rawUsage `json:"usage"`
			Response struct {
				Usage *rawUsage `json:"usage"`
			} `json:"response"`
		}
		if err := json.Unmarshal(payload, &envelope); err != nil {
			continue
		}
		if envelope.Usage != nil {
			last, found = *envelope.Usage, true
		}
		if envelope.Response.Usage != nil {
			last, found = *envelope.Response.Usage, true
		}
	}
	if found {
		if report := fromRaw(last); report.Found {
			return report
		}
	}
	// Fallback for providers whose stream we could not parse as whole JSON lines.
	lastMatch := func(re *regexp.Regexp) int {
		matches := re.FindAllSubmatch(tail, -1)
		if len(matches) == 0 {
			return 0
		}
		value, _ := strconv.Atoi(string(matches[len(matches)-1][1]))
		return value
	}
	report := Report{
		PromptTokens: lastMatch(rePrompt),
		CachedTokens: lastMatch(reCached),
		OutputTokens: lastMatch(reOutput),
	}
	if report.PromptTokens == 0 {
		report.PromptTokens = lastMatch(reInput)
	}
	report.TotalTokens = report.PromptTokens + report.OutputTokens
	report.Found = report.PromptTokens > 0 || report.CachedTokens > 0 || report.OutputTokens > 0
	return report
}
