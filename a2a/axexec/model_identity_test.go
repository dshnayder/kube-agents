package axexec

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRenderModelIdentity(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		wantSub  []string
		wantZero bool
	}{
		{
			name: "vertex_ai gemini",
			raw:  "vertex_ai/gemini-3.1-pro-preview",
			wantSub: []string{
				"[RUNTIME MODEL IDENTITY]",
				"Backing model: gemini-3.1-pro-preview (Gemini 3.1 Pro Preview)",
				"Provider: Google Cloud Vertex AI (vertex_ai)",
				"state this backing model and provider directly",
			},
		},
		{
			name: "anthropic claude",
			raw:  "anthropic/claude-sonnet-4-6",
			wantSub: []string{
				"Backing model: claude-sonnet-4-6 (Claude Sonnet 4.6)",
				"Provider: Anthropic (anthropic)",
			},
		},
		{
			name: "self-hosted omits provider",
			raw:  "hosted_vllm/Qwen/Qwen2.5-72B",
			wantSub: []string{
				"Backing model: Qwen/Qwen2.5-72B",
				"provider details are not exposed",
			},
		},
		{
			name: "vertex resource path trimmed",
			raw:  "vertex_ai/projects/my-secret-proj/locations/us-central1/publishers/google/models/gemini-2.5-pro",
			wantSub: []string{
				"Backing model: gemini-2.5-pro (Gemini 2.5 Pro)",
				"Provider: Google Cloud Vertex AI (vertex_ai)",
			},
		},
		{
			name:     "bare project resource rejected",
			raw:      "projects/my-secret-proj/locations/us-central1/publishers/google/models/gemini-2.5-pro",
			wantZero: true,
		},
		{
			name:     "router alias rejected",
			raw:      "custom/model-default",
			wantZero: true,
		},
		{
			name:     "hermes-agent alias rejected",
			raw:      "hermes-agent",
			wantZero: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := RenderModelIdentity(tc.raw)
			if tc.wantZero {
				if got != "" {
					t.Fatalf("RenderModelIdentity(%q) = %q, want empty", tc.raw, got)
				}
				return
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(got, sub) {
					t.Errorf("RenderModelIdentity(%q) missing %q in:\n%s", tc.raw, sub, got)
				}
			}
			if strings.Contains(got, "my-secret-proj") {
				t.Errorf("RenderModelIdentity(%q) leaked project ID:\n%s", tc.raw, got)
			}
		})
	}
}

func TestModelIdentityResolverProbeCacheAndAuth(t *testing.T) {
	var hits atomic.Int32
	var gotAuth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/model/info" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		gotAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"model_name":"model-default","litellm_params":{"model":"vertex_ai/gemini-3.1-pro-preview"},"model_info":{"litellm_provider":"vertex_ai"}}]}`))
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 4, 17, 0, 0, 0, time.UTC)
	r := NewModelIdentityResolver(ModelIdentityConfig{
		BaseURL:         srv.URL,
		APIKey:          "secret-gateway-key",
		ConfiguredModel: "model-default",
		Now:             func() time.Time { return now },
	})

	block := r.ResolveBlock(context.Background())
	if !strings.Contains(block, "gemini-3.1-pro-preview") {
		t.Fatalf("ResolveBlock = %q, want gemini-3.1-pro-preview", block)
	}
	if !strings.Contains(block, "Google Cloud Vertex AI (vertex_ai)") {
		t.Fatalf("ResolveBlock = %q, want Vertex AI provider", block)
	}
	if got, _ := gotAuth.Load().(string); got != "Bearer secret-gateway-key" {
		t.Fatalf("Authorization header = %q, want Bearer secret-gateway-key", got)
	}

	// Second call within TTL hits cache without probing again.
	now = now.Add(time.Minute)
	_ = r.ResolveBlock(context.Background())
	if hits.Load() != 1 {
		t.Fatalf("hits within TTL = %d, want 1", hits.Load())
	}

	// Call after TTL probes again.
	now = now.Add(5 * time.Minute)
	_ = r.ResolveBlock(context.Background())
	if hits.Load() != 2 {
		t.Fatalf("hits after TTL = %d, want 2", hits.Load())
	}
}

func TestModelIdentityResolverFallbackAndRedirectRefusal(t *testing.T) {
	var redirectTargetHit atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectTargetHit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirector.Close()

	// Alias model must not leak when gateway redirects / fails.
	rAlias := NewModelIdentityResolver(ModelIdentityConfig{
		BaseURL:         redirector.URL,
		APIKey:          "secret-key",
		ConfiguredModel: "model-default",
	})
	if got := rAlias.ResolveBlock(context.Background()); got != "" {
		t.Fatalf("alias fallback = %q, want empty", got)
	}
	if redirectTargetHit.Load() {
		t.Fatalf("resolver followed HTTP redirect")
	}

	// Explicit non-alias model falls back to configured model when probe fails.
	rExplicit := NewModelIdentityResolver(ModelIdentityConfig{
		BaseURL:         redirector.URL,
		ConfiguredModel: "gemini-3.1-pro-preview",
	})
	if got := rExplicit.ResolveBlock(context.Background()); !strings.Contains(got, "gemini-3.1-pro-preview") {
		t.Fatalf("explicit fallback = %q, want gemini-3.1-pro-preview", got)
	}
}

func TestAppendModelIdentity(t *testing.T) {
	if got := AppendModelIdentity("hello", ""); got != "hello" {
		t.Fatalf("empty block = %q, want hello", got)
	}
	got := AppendModelIdentity("hello", "[RUNTIME MODEL IDENTITY]\nBacking model: gemini-3.1-pro-preview")
	want := "hello\n\n[RUNTIME MODEL IDENTITY]\nBacking model: gemini-3.1-pro-preview"
	if got != want {
		t.Fatalf("AppendModelIdentity = %q, want %q", got, want)
	}
}
