package fingerprint

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	lmfpd "github.com/Ikaleio/lm-detector/sdk/go"
	"github.com/Sh4peshifting/cpa-model-fingerprint-guard/internal/guard"
)

// decodeSample adapts the host's normalized JSON response. The SDK performs the
// numeric parsing, strict validation, feature extraction and ranking.
func decodeSample(protocol string, body []byte) (string, guard.Status) {
	type part struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	var data struct {
		Type       string          `json:"type"`
		Error      json.RawMessage `json:"error"`
		Status     string          `json:"status"`
		StopReason string          `json:"stop_reason"`
		Content    []part          `json:"content"`
		Output     []struct {
			Type    string `json:"type"`
			Content []part `json:"content"`
		} `json:"output"`
		Choices []struct {
			Finish  string `json:"finish_reason"`
			Message struct {
				Content string `json:"content"`
				Refusal string `json:"refusal"`
			} `json:"message"`
		} `json:"choices"`
	}
	if len(body) > 2<<20 || json.Unmarshal(body, &data) != nil {
		return "", guard.Inconclusive
	}
	if data.Type == "error" || len(data.Error) > 0 && string(data.Error) != "null" {
		return "", guard.Transient
	}
	var text strings.Builder
	complete := false
	switch protocol {
	case "openai-response":
		complete = data.Status == "completed"
		for _, item := range data.Output {
			if item.Type != "message" {
				continue
			}
			for _, p := range item.Content {
				if p.Type == "output_text" {
					text.WriteString(p.Text)
				}
			}
		}
	case "claude":
		complete = data.StopReason == "end_turn" || data.StopReason == "stop" || data.StopReason == "completed"
		for _, p := range data.Content {
			if p.Type == "text" {
				text.WriteString(p.Text)
			}
		}
	case "openai":
		if len(data.Choices) == 0 {
			return "", guard.Inconclusive
		}
		c := data.Choices[0]
		if c.Message.Refusal != "" {
			return "", guard.Inconclusive
		}
		complete = c.Finish == "stop" || c.Finish == "completed" || c.Finish == "end_turn"
		text.WriteString(c.Message.Content)
	}
	if !complete || text.Len() == 0 {
		return text.String(), guard.Inconclusive
	}
	return text.String(), ""
}

var numericReply = regexp.MustCompile(`^[0-9,，、;；.\t\r\n \[\](){}` + "`" + `]+$`)
var longNumber = regexp.MustCompile(`[0-9]{4}`)

func auditReply(text string, expected int) (string, bool) {
	if text == "" || len(text) <= 2048 && numericReply.MatchString(text) && !longNumber.MatchString(text) {
		return text, false
	}
	// Only keep challenge-shaped numeric data from mixed prose. Raw errors,
	// arbitrary model text and credential-like tokens aren't audit evidence.
	numbers := lmfpd.ParseNumbers(text)
	if len(numbers) < 80 {
		return "", true
	}
	var reply strings.Builder
	for i, n := range numbers[:min(expected, len(numbers))] {
		if i > 0 {
			reply.WriteString(", ")
		}
		reply.WriteString(strconv.Itoa(n))
	}
	return reply.String(), true
}
