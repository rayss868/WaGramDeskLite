package app

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxAttachmentSize = 25 << 20

type attachmentArgs struct {
	Recipient string `json:"recipient"`
	ContextID string `json:"context_id"`
	Data      string `json:"data"`
	Filename  string `json:"filename"`
	Mime      string `json:"mime"`
	Caption   string `json:"caption"`
	As        string `json:"as"`
}

// Attachments carry bytes rather than a server-side path, so an MCP client
// cannot ask the server to read an arbitrary local file.
func parseAttachment(raw json.RawMessage) (attachmentArgs, error) {
	var args attachmentArgs
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&args); err != nil {
		return args, errors.New("invalid attachment arguments")
	}
	if strings.TrimSpace(args.Recipient) == "" || len(args.Recipient) > 256 {
		return args, errors.New("exact recipient required")
	}
	if len(args.ContextID) > 128 {
		return args, errors.New("invalid conversation context")
	}
	if args.Filename == "" || len(args.Filename) > 255 || strings.ContainsAny(args.Filename, "/\\") || strings.IndexFunc(args.Filename, unicode.IsControl) >= 0 || args.Filename == "." || args.Filename == ".." {
		return args, errors.New("filename must be a plain file name")
	}
	if len(args.Data) == 0 || len(args.Data) > base64.StdEncoding.EncodedLen(maxAttachmentSize) {
		return args, errors.New("file must contain 1 to 25 MiB of data")
	}
	data, err := base64.StdEncoding.Strict().DecodeString(args.Data)
	if err != nil || len(data) == 0 || len(data) > maxAttachmentSize {
		return args, errors.New("invalid or oversized base64 file data")
	}
	if utf8.RuneCountInString(args.Caption) > 1024 {
		return args, errors.New("caption must not exceed 1024 characters")
	}
	if args.Mime == "" {
		args.Mime = sniffMime(args.Filename)
	}
	if args.As == "" {
		args.As = "document"
	}
	if args.As != "document" && args.As != "media" {
		return args, errors.New("as must be document or media")
	}
	if args.As == "media" && args.Mime != "image/jpeg" && args.Mime != "image/png" && args.Mime != "video/mp4" {
		return args, errors.New("media mode supports JPEG, PNG and MP4; use document for other files")
	}
	return args, nil
}
