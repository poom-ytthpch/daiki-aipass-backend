package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestModelRequestRecoversUnsupportedModelOptions(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var payload map[string]any
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if _, has := payload["model_options"]; has {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":{"message":"litellm.BadRequestError: OpenAIException - property 'model_options' is unsupported."}}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"OK"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()
	a := &app{inferenceHTTP: srv.Client()}
	body := []byte(`{"model":"groq-openai-gpt-oss-120b","model_options":{"reasoning":{"enabled":true,"effort":"high"},"additional_native_setting":"unsupported"},"messages":[{"role":"user","content":"hello"}]}`)
	resp, _, _, meta, err := a.doModelRequestWithRecovery(context.Background(), body, "groq-openai-gpt-oss-120b", "user", func(b []byte) (*http.Request, error) {
		return http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(string(b)))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || calls != 2 {
		t.Fatalf("status=%d calls=%d", resp.StatusCode, calls)
	}
	if meta.NativeReasoning {
		t.Fatal("native reasoning must not be reported for compatibility retry")
	}
}
