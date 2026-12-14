package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// nodeAPIResponse is the panel's standard JSON envelope every node endpoint
// answers with; obj is kept raw so each caller decodes its own shape.
type nodeAPIResponse struct {
	Success bool            `json:"success"`
	Msg     string          `json:"msg"`
	Obj     json.RawMessage `json:"obj"`
}

// NodeApiError is the error a node API call returns when the node answered but
// the call failed (a 4xx/5xx envelope), carrying the node's message when it
// gave one.
type NodeApiError struct {
	What    string
	Status  int
	Message string
}

func (e *NodeApiError) Error() string {
	if e.Message != "" {
		return e.What + ": " + e.Message
	}
	return fmt.Sprintf("%s failed with status %d", e.What, e.Status)
}

// nodeResponseSnippetLimit is the maximum number of bytes kept from a remote
// response body for an error message. A response snippet is diagnostic, not a
// transcript: enough to recognize an HTML proxy page or a plain-text refusal,
// never enough to copy a whole response into the log.
const nodeResponseSnippetLimit = 120

const nodeReasonNonJSONResponse = "non-json-response"

// errNodeNonJSONResponse marks a response that carried no usable JSON
// payload. Callers can recognize it with errors.Is while the concrete error
// still explains what the remote actually answered.
var errNodeNonJSONResponse = errors.New("node answered with a non-JSON response")

// These patterns catch the common response shapes that put a credential beside
// its name. The node token is additionally redacted by its exact value before
// these patterns run. Quoted values may contain spaces, and Authorization
// values may use a Bearer/Basic/Digest scheme.
var nodeResponseSecretPattern = regexp.MustCompile(`(?i)(["']?(?:x-node-token|access[_-]?token|refresh[_-]?token|id[_-]?token|token|password|passwd|secret|client[_-]?secret|api[_-]?key)["']?\s*[:=]\s*)(?:"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s,;&]+)`)
var nodeResponseAuthorizationPattern = regexp.MustCompile(`(?i)(["']?authorization["']?\s*[:=]\s*)(?:"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|(?:bearer|basic|digest)\s+[^\s,;&]+|[^\s,;&]+)`)
var nodeResponseURLCredentialPattern = regexp.MustCompile(`(?i)(://[^/@\s:]+:)[^/@\s]+@`)

// nodeResponseError is a remote response that could not be used as JSON. It
// deliberately does not wrap encoding/json's parse error: those messages (for
// example "invalid character 'i' looking for beginning of value") are noisy,
// do not say whether the node answered at all, and used to be repeated on every
// poll. The stable message plus a short, sanitized body snippet says both.
type nodeResponseError struct {
	snippet string
	reason  string
}

func (e *nodeResponseError) Error() string {
	if e == nil || e.snippet == "" {
		return errNodeNonJSONResponse.Error()
	}
	return fmt.Sprintf("%s (body: %s)", errNodeNonJSONResponse, e.snippet)
}

func (e *nodeResponseError) Unwrap() error {
	return errNodeNonJSONResponse
}

func newNodeResponseError(body []byte, secret string) *nodeResponseError {
	return &nodeResponseError{
		snippet: nodeResponseSnippet(body, secret),
		reason:  nodeReasonNonJSONResponse,
	}
}

// nodeResponseSnippet makes a short, single-line diagnostic from a response
// body. It removes the node token (in both raw and URL-encoded forms), masks
// credential-shaped fields, collapses whitespace, and truncates the result.
func nodeResponseSnippet(body []byte, secret string) string {
	text := strings.TrimSpace(string(body))
	if text == "" {
		return ""
	}

	text = redactNodeResponseSecrets(text, secret)
	text = strings.Join(strings.Fields(text), " ")
	text = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, text)
	return truncateNodeResponseSnippet(text)
}

// redactNodeResponseSecrets removes the known node token and credential-shaped
// fields without otherwise shortening the text. It is used for a node's
// message as well as for response snippets.
func redactNodeResponseSecrets(text, secret string) string {
	if secret != "" {
		text = strings.ReplaceAll(text, secret, "[redacted]")
		for _, escaped := range []string{url.QueryEscape(secret), url.PathEscape(secret)} {
			if escaped == "" || escaped == secret {
				continue
			}
			// Percent escapes are hexadecimal, so the same secret can appear
			// with either upper- or lower-case digits. Match both forms.
			text = regexp.MustCompile("(?i)"+regexp.QuoteMeta(escaped)).ReplaceAllString(text, "[redacted]")
		}
	}
	text = nodeResponseAuthorizationPattern.ReplaceAllString(text, "${1}[redacted]")
	text = nodeResponseSecretPattern.ReplaceAllString(text, "${1}[redacted]")
	text = nodeResponseURLCredentialPattern.ReplaceAllString(text, "${1}[redacted]@")
	return text
}

func truncateNodeResponseSnippet(text string) string {
	if len(text) <= nodeResponseSnippetLimit {
		return text
	}
	cut := nodeResponseSnippetLimit - 3
	for cut > 0 && !utf8.ValidString(text[:cut]) {
		cut--
	}
	return text[:cut] + "..."
}

// decodeNodeJSONObject validates that a response is a non-null JSON object
// and returns its fields. Empty, whitespace-only, null, plain-text, and HTML
// bodies all fail here with one stable, actionable error.
func decodeNodeJSONObject(body []byte, secret string) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, newNodeResponseError(trimmed, secret)
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return nil, newNodeResponseError(trimmed, secret)
	}
	return obj, nil
}

// decodeNodeAPIEnvelope decodes the panel's standard response envelope. It
// does not decide whether the operation succeeded; callers keep the node's
// success flag and message so a legitimate remote refusal remains visible.
func decodeNodeAPIEnvelope(body []byte, secret string) (*nodeAPIResponse, error) {
	trimmed := bytes.TrimSpace(body)
	if _, err := decodeNodeJSONObject(trimmed, secret); err != nil {
		return nil, err
	}

	var env nodeAPIResponse
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, newNodeResponseError(trimmed, secret)
	}
	// A node's error message is remote text too: it can echo a credential, and
	// it is stored in last_error and shown to the operator. Sanitize it with the
	// same secret-aware redaction used for response snippets.
	env.Msg = redactNodeResponseSecrets(env.Msg, secret)
	return &env, nil
}

// decodeNodeAPIEnvelopeObject decodes the envelope's obj into the caller's
// shape. A null obj is not a usable payload, even when the envelope itself
// says success: returning a zero-valued struct or slice would make the hub
// believe the node answered.
func decodeNodeAPIEnvelopeObject(env *nodeAPIResponse, secret string, out any) error {
	if env == nil || out == nil {
		return nil
	}
	payload := bytes.TrimSpace(env.Obj)
	if len(payload) == 0 || bytes.Equal(payload, []byte("null")) {
		return newNodeResponseError(env.Obj, secret)
	}
	if err := json.Unmarshal(payload, out); err != nil {
		return newNodeResponseError(env.Obj, secret)
	}
	return nil
}

// decodeNodeStatusBody decodes either the standard status envelope or the
// bare NodeStatus accepted from older nodes. The envelope's obj is unwrapped
// correctly; a response with no usable status payload is an error rather
// than a zero-valued status that looks healthy.
func decodeNodeStatusBody(body []byte, secret string) (*model.NodeStatus, error) {
	fields, err := decodeNodeJSONObject(body, secret)
	if err != nil {
		return nil, err
	}

	_, hasEnvelope := fields["success"]
	if !hasEnvelope {
		_, hasEnvelope = fields["obj"]
	}
	if !hasEnvelope {
		_, hasEnvelope = fields["msg"]
	}
	if hasEnvelope {
		env, err := decodeNodeAPIEnvelope(body, secret)
		if err != nil {
			return nil, err
		}
		if !env.Success {
			return nil, fmt.Errorf("status endpoint refused: %s", env.Msg)
		}

		payload := bytes.TrimSpace(env.Obj)
		if len(payload) == 0 || bytes.Equal(payload, []byte("null")) {
			return nil, newNodeResponseError(env.Obj, secret)
		}
		var payloadFields map[string]json.RawMessage
		if err := json.Unmarshal(payload, &payloadFields); err != nil || payloadFields == nil || len(payloadFields) == 0 {
			return nil, newNodeResponseError(env.Obj, secret)
		}

		var status model.NodeStatus
		if err := json.Unmarshal(payload, &status); err != nil {
			return nil, fmt.Errorf("decoding status payload: %w", err)
		}
		return &status, nil
	}

	if len(fields) == 0 {
		return nil, newNodeResponseError(body, secret)
	}
	var status model.NodeStatus
	if err := json.Unmarshal(body, &status); err != nil {
		return nil, fmt.Errorf("decoding status: %w", err)
	}
	return &status, nil
}

// nodeHTTPStatusError preserves the status endpoint's established error text
// while giving the warning throttle a stable reason to key on.
type nodeHTTPStatusError struct {
	What   string
	Status int
}

func (e *nodeHTTPStatusError) Error() string {
	return fmt.Sprintf("%s returned %d", e.What, e.Status)
}
