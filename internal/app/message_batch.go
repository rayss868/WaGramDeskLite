package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const maxBatchItems = 10

type batchCall struct {
	Type      string
	Method    string
	Arguments map[string]any
}

type batchItemResult struct {
	Index  int    `json:"index"`
	Type   string `json:"type"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

type batchResult struct {
	Status    string            `json:"status"`
	Submitted int               `json:"submitted"`
	Items     []batchItemResult `json:"items"`
}

// Validate the complete plan before any page operation. Files carry fixed bytes,
// never paths on the machine running the app.
func parseMessageBatch(raw json.RawMessage) ([]batchCall, error) {
	var plan struct {
		Recipient string            `json:"recipient"`
		ContextID string            `json:"context_id"`
		Items     []json.RawMessage `json:"items"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&plan); err != nil {
		return nil, errors.New("invalid batch arguments")
	}
	if strings.TrimSpace(plan.Recipient) == "" || len(plan.Recipient) > 256 || plan.ContextID == "" || len(plan.ContextID) > 128 {
		return nil, errors.New("exact recipient and conversation context required")
	}
	if len(plan.Items) < 1 || len(plan.Items) > maxBatchItems {
		return nil, errors.New("batch must contain 1 to 10 items")
	}
	calls := make([]batchCall, 0, len(plan.Items))
	total := 0
	for _, rawItem := range plan.Items {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(rawItem, &fields); err != nil || fields == nil {
			return nil, errors.New("invalid batch item")
		}
		var kind string
		if err := json.Unmarshal(fields["type"], &kind); err != nil {
			return nil, errors.New("batch item type required")
		}
		delete(fields, "type")
		if _, ok := fields["recipient"]; ok {
			return nil, errors.New("batch items cannot change the recipient")
		}
		if _, ok := fields["context_id"]; ok {
			return nil, errors.New("batch items cannot change the context")
		}
		recipient, _ := json.Marshal(plan.Recipient)
		context, _ := json.Marshal(plan.ContextID)
		fields["recipient"] = recipient
		fields["context_id"] = context
		call := batchCall{Type: kind}
		switch kind {
		case "text":
			data, _ := json.Marshal(fields)
			args, err := parseBoundMessage(data)
			if err != nil {
				return nil, err
			}
			call.Method = "send_bound_message"
			call.Arguments = map[string]any{"recipient": args.Recipient, "context_id": args.ContextID, "text": args.Text}
		case "attachment":
			var expected string
			if err := json.Unmarshal(fields["sha256"], &expected); err != nil || len(expected) != 64 {
				return nil, errors.New("attachment SHA-256 required")
			}
			delete(fields, "sha256")
			data, _ := json.Marshal(fields)
			args, err := parseAttachment(data)
			if err != nil {
				return nil, err
			}
			contents, _ := base64.StdEncoding.Strict().DecodeString(args.Data)
			digest := sha256.Sum256(contents)
			if !strings.EqualFold(expected, hex.EncodeToString(digest[:])) {
				return nil, errors.New("attachment SHA-256 does not match its bytes")
			}
			total += len(contents)
			if total > maxAttachmentSize {
				return nil, errors.New("batch attachments must total at most 25 MiB")
			}
			call.Method = "send_attachment"
			call.Arguments = map[string]any{"recipient": args.Recipient, "context_id": args.ContextID, "data": args.Data, "filename": args.Filename, "mime": args.Mime, "caption": args.Caption, "as": args.As}
		default:
			return nil, errors.New("batch items must be text or attachment")
		}
		calls = append(calls, call)
	}
	return calls, nil
}

// A batch stops at the first refusal or uncertain outcome. Submitted describes
// UI submission; the client must inspect uncertainty before a new approval.
func executeMessageBatch(ctx context.Context, calls []batchCall, send func(string, map[string]any) (json.RawMessage, error)) batchResult {
	result := batchResult{Status: "not_submitted", Items: make([]batchItemResult, len(calls))}
	deadline := time.Now().Add(120 * time.Second)
	stopped := false
	for index, call := range calls {
		item := batchItemResult{Index: index + 1, Type: call.Type, Status: "not_attempted"}
		if !stopped {
			if ctx.Err() != nil {
				item.Error = "batch request cancelled; remaining items stopped"
			} else if !time.Now().Before(deadline) {
				item.Error = "batch deadline reached; remaining items stopped"
			} else {
				limit := 5 * time.Second
				if call.Type == "attachment" {
					limit = 45 * time.Second
				}
				itemDeadline := time.Now().Add(limit)
				if itemDeadline.After(deadline) {
					itemDeadline = deadline
				}
				call.Arguments["deadline"] = itemDeadline.UnixMilli()
				raw, err := send(call.Method, call.Arguments)
				var reply struct {
					Status string `json:"status"`
					Error  string `json:"error"`
				}
				if err != nil || json.Unmarshal(raw, &reply) != nil || (reply.Status != "submitted" && reply.Status != "not_submitted" && reply.Status != "unknown") {
					item.Status = "unknown"
					item.Error = "item outcome unknown; inspect the chat before a new attempt"
				} else {
					item.Status = reply.Status
					item.Error = reply.Error
					if item.Status == "submitted" && item.Error != "" {
						item.Status = "unknown"
					}
				}
			}
			stopped = item.Status != "submitted"
		}
		if item.Status == "submitted" {
			result.Submitted++
		}
		result.Items[index] = item
	}
	if result.Submitted == len(calls) {
		result.Status = "submitted"
	} else if result.Submitted > 0 {
		result.Status = "partial"
	}
	for _, item := range result.Items {
		if item.Status == "unknown" {
			result.Status = "unknown"
			break
		}
	}
	return result
}

func messageBatchTool() map[string]any {
	text := map[string]any{"type": "object", "properties": map[string]any{"type": map[string]any{"const": "text"}, "text": map[string]any{"type": "string", "minLength": 1, "maxLength": 10000}}, "required": []string{"type", "text"}, "additionalProperties": false}
	attachment := map[string]any{"type": "object", "properties": map[string]any{
		"type": map[string]any{"const": "attachment"}, "data": map[string]any{"type": "string", "description": "Base64 file bytes; 25 MiB total per batch."},
		"filename": map[string]any{"type": "string"}, "mime": map[string]any{"type": "string"}, "caption": map[string]any{"type": "string", "maxLength": 1024},
		"as": map[string]any{"type": "string", "enum": []string{"document", "media"}, "default": "document"}, "sha256": map[string]any{"type": "string", "description": "SHA-256 of the approved file bytes.", "pattern": "^[0-9a-fA-F]{64}$"},
	}, "required": []string{"type", "data", "filename", "sha256"}, "additionalProperties": false}
	return map[string]any{"name": "send_batch", "description": "Submit one fixed ordered batch to one exact open recipient/context after client approval of every item. Stop on failure or uncertainty; never retry automatically. This tool does not obtain human approval for the client.", "inputSchema": map[string]any{
		"type": "object", "properties": map[string]any{"recipient": map[string]any{"type": "string"}, "context_id": map[string]any{"type": "string"}, "items": map[string]any{"type": "array", "minItems": 1, "maxItems": maxBatchItems, "items": map[string]any{"oneOf": []any{text, attachment}}}},
		"required": []string{"recipient", "context_id", "items"}, "additionalProperties": false,
	}}
}
