package service

import (
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestDecodeNodeStatusBodyUnwrapsTheStandardEnvelope(t *testing.T) {
	body := []byte(`{"success":true,"msg":"","obj":{"version":"v2.8.6","inboundCount":2,"accountCount":3,"onlineCount":1,"xrayApiPort":2097}}`)

	status, err := decodeNodeStatusBody(body, "node-token")
	if err != nil {
		t.Fatalf("decodeNodeStatusBody: %v", err)
	}
	if status.Version != "v2.8.6" || status.InboundCount != 2 || status.AccountCount != 3 || status.OnlineCount != 1 || status.XrayApiPort != 2097 {
		t.Fatalf("decoded status = %#v, want the envelope's obj", status)
	}
}

func TestDecodeNodeStatusBodyStillAcceptsABareStatus(t *testing.T) {
	body := []byte(`{"version":"legacy","inboundCount":4,"accountCount":5,"onlineCount":2}`)

	status, err := decodeNodeStatusBody(body, "")
	if err != nil {
		t.Fatalf("decodeNodeStatusBody: %v", err)
	}
	if status.Version != "legacy" || status.InboundCount != 4 || status.AccountCount != 5 || status.OnlineCount != 2 {
		t.Fatalf("decoded status = %#v, want the bare status", status)
	}
}

func TestDecodeNodeStatusBodyRejectsBodiesWithoutAUsablePayload(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "empty", body: ""},
		{name: "whitespace", body: " \r\n\t "},
		{name: "json null", body: "null"},
		{name: "plain text", body: "not found"},
		{name: "html error page", body: "<html><body>502 Bad Gateway</body></html>"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, err := decodeNodeStatusBody([]byte(tt.body), "")
			if err == nil {
				t.Fatalf("decodeNodeStatusBody(%q) = %#v, want an error", tt.body, status)
			}
			if !errors.Is(err, errNodeNonJSONResponse) {
				t.Fatalf("error = %v, want errNodeNonJSONResponse", err)
			}
			if !strings.Contains(err.Error(), "node answered with a non-JSON response") {
				t.Fatalf("error = %q, want the clear non-JSON response message", err)
			}
		})
	}
}

func TestDecodeNodeAPIEnvelopeRejectsBodiesWithoutAUsablePayload(t *testing.T) {
	for _, body := range []string{"", " \n\t", "null", "n/a", "invalid character 'i' looking for beginning of value"} {
		env, err := decodeNodeAPIEnvelope([]byte(body), "")
		if err == nil {
			t.Fatalf("decodeNodeAPIEnvelope(%q) = %#v, want an error", body, env)
		}
		if !errors.Is(err, errNodeNonJSONResponse) {
			t.Fatalf("decodeNodeAPIEnvelope(%q) error = %v, want errNodeNonJSONResponse", body, err)
		}
	}
}

func TestDecodeNodeAPIEnvelopeKeepsTheNodeErrorMessage(t *testing.T) {
	env, err := decodeNodeAPIEnvelope([]byte(`{"success":false,"msg":"Something went wrong","obj":null}`), "")
	if err != nil {
		t.Fatalf("decodeNodeAPIEnvelope: %v", err)
	}
	if env.Success {
		t.Fatal("a failed node envelope was decoded as successful")
	}
	if env.Msg != "Something went wrong" {
		t.Fatalf("message = %q, want the node's own message", env.Msg)
	}
}

func TestDecodeNodeAPIEnvelopeRedactsTheNodeTokenFromTheMessage(t *testing.T) {
	env, err := decodeNodeAPIEnvelope([]byte(`{"success":false,"msg":"token node-token was rejected"}`), "node-token")
	if err != nil {
		t.Fatalf("decodeNodeAPIEnvelope: %v", err)
	}
	if strings.Contains(env.Msg, "node-token") {
		t.Fatalf("node message leaked the token: %q", env.Msg)
	}
	if !strings.Contains(env.Msg, "[redacted]") {
		t.Fatalf("node message = %q, want a redaction marker", env.Msg)
	}
}

func TestDecodeNodeAPIEnvelopeObjectRejectsANullPayload(t *testing.T) {
	env, err := decodeNodeAPIEnvelope([]byte(`{"success":true,"msg":"","obj":null}`), "")
	if err != nil {
		t.Fatalf("decodeNodeAPIEnvelope: %v", err)
	}

	var out struct {
		Status string `json:"status"`
	}
	if err := decodeNodeAPIEnvelopeObject(env, "", &out); !errors.Is(err, errNodeNonJSONResponse) {
		t.Fatalf("decodeNodeAPIEnvelopeObject error = %v, want errNodeNonJSONResponse", err)
	}
}

func TestDecodeNodeAPIEnvelopeObjectDecodesObjectsAndArrays(t *testing.T) {
	t.Run("object", func(t *testing.T) {
		env, err := decodeNodeAPIEnvelope([]byte(`{"success":true,"msg":"","obj":{"status":"removed"}}`), "")
		if err != nil {
			t.Fatalf("decodeNodeAPIEnvelope: %v", err)
		}
		var out struct {
			Status string `json:"status"`
		}
		if err := decodeNodeAPIEnvelopeObject(env, "", &out); err != nil {
			t.Fatalf("decodeNodeAPIEnvelopeObject: %v", err)
		}
		if out.Status != "removed" {
			t.Fatalf("status = %q, want removed", out.Status)
		}
	})

	t.Run("array", func(t *testing.T) {
		env, err := decodeNodeAPIEnvelope([]byte(`{"success":true,"msg":"","obj":[{"id":7}]}`), "")
		if err != nil {
			t.Fatalf("decodeNodeAPIEnvelope: %v", err)
		}
		var out []model.Inbound
		if err := decodeNodeAPIEnvelopeObject(env, "", &out); err != nil {
			t.Fatalf("decodeNodeAPIEnvelopeObject: %v", err)
		}
		if len(out) != 1 || out[0].Id != 7 {
			t.Fatalf("decoded inbounds = %#v, want one inbound with id 7", out)
		}
	})
}

func TestNodeResponseSnippetRedactsSecretsAndIsShort(t *testing.T) {
	body := []byte("upstream said token=node-token password=hunter2 and kept talking for a very long time")

	snippet := nodeResponseSnippet(body, "node-token")
	if strings.Contains(snippet, "node-token") || strings.Contains(snippet, "hunter2") {
		t.Fatalf("snippet leaked a secret: %q", snippet)
	}
	if !strings.Contains(snippet, "[redacted]") {
		t.Fatalf("snippet = %q, want a redaction marker", snippet)
	}
	if len([]rune(snippet)) > nodeResponseSnippetLimit {
		t.Fatalf("snippet has %d runes, want at most %d", len([]rune(snippet)), nodeResponseSnippetLimit)
	}
}

func TestNodeResponseSnippetRedactsAuthorizationURLCredentialsAndEncodedTokens(t *testing.T) {
	secret := "node/token"
	encoded := strings.ToLower(url.QueryEscape(secret))
	body := []byte("Authorization: Bearer bearer-secret https://user:url-password@example.test token=\"" + secret + "\" callback=" + encoded)

	snippet := nodeResponseSnippet(body, secret)
	for _, leaked := range []string{"bearer-secret", "url-password", secret, encoded} {
		if strings.Contains(snippet, leaked) {
			t.Fatalf("snippet leaked %q: %q", leaked, snippet)
		}
	}
	if !strings.Contains(snippet, "[redacted]") {
		t.Fatalf("snippet = %q, want a redaction marker", snippet)
	}
}
