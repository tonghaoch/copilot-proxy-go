package service

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/tonghaoch/copilot-proxy-go/internal/api"
)

var agentHydrationFailure = regexp.MustCompile(`^The encrypted content for item (amsg_[a-zA-Z0-9_-]+) could not be verified\. Reason: encrypted content hydration failed: Encrypted content could not be decrypted or parsed\.$`)

// Accept the two upstream error envelopes handled by api.ForwardError.
func rejectedAgentMessageID(rejection string) string {
	var failure struct {
		api.ErrorDetail
		Error api.ErrorDetail `json:"error"`
	}
	if json.Unmarshal([]byte(rejection), &failure) != nil {
		return ""
	}
	detail := failure.Error
	if detail.Message == "" {
		detail = failure.ErrorDetail
	}
	if detail.Type != "" && detail.Type != "invalid_request_error" {
		return ""
	}
	match := agentHydrationFailure.FindStringSubmatch(strings.TrimSpace(detail.Message))
	if match == nil {
		return ""
	}
	return match[1]
}

// Codex replays agent messages on every turn. Only retry when the upstream
// explicitly identifies an unreadable item in this request's input.
func withoutRejectedAgentContent(body []byte, rejection string) ([]byte, bool) {
	id := rejectedAgentMessageID(rejection)
	if id == "" {
		return nil, false
	}

	var payload map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if decoder.Decode(&payload) != nil {
		return nil, false
	}
	input, _ := payload["input"].([]any)
	index := -1
	for i, raw := range input {
		item, _ := raw.(map[string]any)
		if item["id"] != id {
			continue
		}
		if index >= 0 || item["type"] != "agent_message" {
			return nil, false
		}
		index = i
	}
	if index < 0 {
		return nil, false
	}
	item := input[index].(map[string]any)
	if !removeEncryptedAgentParts(item) {
		return nil, false
	}
	if len(item["content"].([]any)) == 0 {
		if len(input) == 1 {
			return nil, false
		}
		payload["input"] = slices.Delete(input, index, index+1)
	}
	repaired, err := marshalResponsesPayload(payload)
	return repaired, err == nil && len(repaired) <= maxResponsesBodySize
}

// Positional metadata must stay aligned with the retained content parts.
func removeEncryptedAgentParts(item map[string]any) bool {
	content, _ := item["content"].([]any)
	metadata, _ := item["internal_chat_message_metadata_passthrough"].(map[string]any)
	entries, _ := metadata["content_item_metadata"].([]any)
	if entries != nil && len(entries) != len(content) {
		return false
	}

	kept := 0
	for i, raw := range content {
		part, _ := raw.(map[string]any)
		if part["type"] == "encrypted_content" {
			if encrypted, _ := part["encrypted_content"].(string); encrypted == "" {
				return false
			}
			continue
		}
		content[kept] = raw
		if entries != nil {
			entries[kept] = entries[i]
		}
		kept++
	}
	if kept == len(content) {
		return false
	}
	item["content"] = content[:kept]
	if entries != nil {
		metadata["content_item_metadata"] = entries[:kept]
	}
	return true
}
