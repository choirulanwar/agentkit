package agentkit

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

// TestNormalizeProviderErrorTransport rewrites a string-shaped
// provider error into the object shape openai-go expects, and leaves
// everything else untouched.
func TestNormalizeProviderErrorTransport(t *testing.T) {
	roundTrip := func(t *testing.T, status int, body string) (int, []byte) {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		defer srv.Close()
		tr := normalizeProviderErrorTransport(http.DefaultTransport)
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, out
	}

	t.Run("string error rewritten to object", func(t *testing.T) {
		_, out := roundTrip(t, 429, `{"error": "free lane rate limit"}`)
		var got struct {
			Error struct {
				Message string `json:"message"`
				Type    string `json:"type"`
				Code    string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("rewritten body is not valid error JSON: %v (%s)", err, out)
		}
		if got.Error.Message != "free lane rate limit" || got.Error.Type != "api_error" || got.Error.Code != "429" {
			t.Fatalf("unexpected rewritten body: %s", out)
		}
	})

	t.Run("object error untouched", func(t *testing.T) {
		in := `{"error": {"message": "bad key", "type": "invalid_request_error", "code": "invalid_api_key", "param": null}}`
		_, out := roundTrip(t, 401, in)
		if string(out) != in {
			t.Fatalf("object error was modified: %s", out)
		}
	})

	t.Run("success untouched", func(t *testing.T) {
		in := `{"id": "chatcmpl-1", "choices": []}`
		_, out := roundTrip(t, 200, in)
		if string(out) != in {
			t.Fatalf("success body was modified: %s", out)
		}
	})

	t.Run("non-JSON error untouched", func(t *testing.T) {
		in := `gateway exploded`
		_, out := roundTrip(t, 502, in)
		if string(out) != in {
			t.Fatalf("non-JSON body was modified: %s", out)
		}
	})
}

// TestOpenAIGoSurfacesStringError end-to-end through the SDK: before
// the transport, a provider returning {"error": "<string>"} made the
// client fail with "json: cannot unmarshal string into Go value of
// type apierror.Error" instead of the provider's message.
func TestOpenAIGoSurfacesStringError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error": "free lane rate limit"}`))
	}))
	defer srv.Close()

	client := openai.NewClient(
		option.WithBaseURL(srv.URL),
		option.WithAPIKey("test-key"),
		option.WithHTTPClient(&http.Client{Transport: normalizeProviderErrorTransport(http.DefaultTransport)}),
	)
	_, err := client.Chat.Completions.New(context.Background(), openai.ChatCompletionNewParams{
		Model: "test-model",
		Messages: []openai.ChatCompletionMessageParamUnion{
			openai.UserMessage("hi"),
		},
	})
	if err == nil {
		t.Fatal("expected an error from the 429, got nil")
	}
	if strings.Contains(err.Error(), "cannot unmarshal") {
		t.Fatalf("string-error parse failure still masks the message: %v", err)
	}
	// apierror.Error.Error() deliberately reports only the status
	// summary; the provider message lives on the parsed error value,
	// reachable through its RawJSON. Before the fix the error was a
	// bare json.UnmarshalTypeError with no RawJSON at all.
	var withRaw interface{ RawJSON() string }
	if !errors.As(err, &withRaw) {
		t.Fatalf("error is not a parsed API error; got: %T %v", err, err)
	}
	if !strings.Contains(withRaw.RawJSON(), "free lane rate limit") {
		t.Fatalf("provider message lost from parsed error; raw: %s", withRaw.RawJSON())
	}
}
