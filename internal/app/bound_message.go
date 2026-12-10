package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"
)

type boundMessageArgs struct {
	Recipient string `json:"recipient"`
	ContextID string `json:"context_id"`
	Text      string `json:"text"`
}

func parseBoundMessage(raw json.RawMessage) (boundMessageArgs, error) {
	var args boundMessageArgs
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&args); err != nil {
		return args, errors.New("invalid bound message arguments")
	}
	if strings.TrimSpace(args.Recipient) == "" || len(args.Recipient) > 256 || args.ContextID == "" || len(args.ContextID) > 128 {
		return args, errors.New("exact recipient and conversation context required")
	}
	if strings.TrimSpace(args.Text) == "" || utf8.RuneCountInString(args.Text) > 10000 {
		return args, errors.New("text must contain 1 to 10000 characters")
	}
	return args, nil
}
