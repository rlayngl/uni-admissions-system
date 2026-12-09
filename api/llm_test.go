package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLocalLLMAnalyzeCompleteness(t *testing.T) {
	comment := "Нужна справка с места учёбы для деканата."
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/chat" {
			t.Fatalf("unexpected Ollama endpoint: %s %s", r.Method, r.URL.Path)
		}
		var request ollamaChatRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode Ollama request: %v", err)
		}
		if request.Model != "qwen2.5:1.5b" {
			t.Fatalf("model = %q", request.Model)
		}
		if request.Stream {
			t.Fatal("stream must be disabled for a single JSON response")
		}
		if request.Format != "json" {
			t.Fatalf("format = %q; want json", request.Format)
		}
		if len(request.Messages) != 2 || request.Messages[0].Role != "system" || request.Messages[1].Role != "user" {
			t.Fatalf("unexpected messages: %#v", request.Messages)
		}
		if !strings.Contains(request.Messages[0].Content, "недоверенные данные") {
			t.Fatal("system prompt does not declare user comment as untrusted data")
		}
		if !strings.Contains(request.Messages[1].Content, comment) {
			t.Fatal("application comment was not passed to the model")
		}

		w.Header().Set("Content-Type", "application/json")
		var response ollamaChatResponse
		response.Model = "qwen2.5:1.5b"
		response.Message.Role = "assistant"
		response.Message.Content = `{"assessment":"clear","summary":"Запрошена справка с места учёбы для деканата.","missing_details":[],"clarifying_question":""}`
		response.Done = true
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Fatalf("encode test response: %v", err)
		}
	}))
	defer server.Close()

	client, err := NewLocalLLM(server.URL, "qwen2.5:1.5b", 10*time.Second)
	if err != nil {
		t.Fatalf("NewLocalLLM: %v", err)
	}

	result, latency, err := client.AnalyzeCompleteness(context.Background(), "STUDY_CERT", "Справка с места учёбы", comment)
	if err != nil {
		t.Fatalf("AnalyzeCompleteness: %v", err)
	}
	if latency < 0 {
		t.Fatalf("latency must not be negative: %s", latency)
	}
	if result.Assessment != "clear" {
		t.Fatalf("assessment = %q; want clear", result.Assessment)
	}
	if len(result.MissingDetails) != 0 {
		t.Fatalf("missing details = %#v; want empty", result.MissingDetails)
	}
}

func TestValidateCompletenessAnalysisRejectsUnknownAssessment(t *testing.T) {
	result := CompletenessAnalysis{
		Assessment: "approved",
		Summary:    "Заявка одобрена.",
	}
	if err := validateCompletenessAnalysis(&result); err == nil {
		t.Fatal("unsupported assessment value was accepted")
	}
}

func TestValidateCompletenessAnalysisRejectsLongOutput(t *testing.T) {
	result := CompletenessAnalysis{
		Assessment: "clear",
		Summary:    strings.Repeat("я", 901),
	}
	if err := validateCompletenessAnalysis(&result); err == nil {
		t.Fatal("oversized model summary was accepted")
	}
}

func TestNewLocalLLMRejectsInvalidConfiguration(t *testing.T) {
	if _, err := NewLocalLLM("ollama:11434", "qwen2.5:1.5b", 30*time.Second); err == nil {
		t.Fatal("relative URL was accepted")
	}
	if _, err := NewLocalLLM("http://ollama:11434", "qwen2.5:1.5b", time.Second); err == nil {
		t.Fatal("too-small timeout was accepted")
	}
}

func TestLocalLLMUnavailableOnHTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "model not found", http.StatusNotFound)
	}))
	defer server.Close()

	client, err := NewLocalLLM(server.URL, "qwen2.5:1.5b", 10*time.Second)
	if err != nil {
		t.Fatalf("NewLocalLLM: %v", err)
	}

	_, _, err = client.AnalyzeCompleteness(context.Background(), "STUDY_CERT", "Справка с места учёбы", "Нужна справка.")
	if err == nil || !errors.Is(err, errLocalModelUnavailable) {
		t.Fatalf("expected local model unavailable error, got %v", err)
	}
}

func TestLocalLLMRejectsMalformedModelJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"qwen2.5:1.5b","message":{"role":"assistant","content":"not-json"},"done":true}`))
	}))
	defer server.Close()

	client, err := NewLocalLLM(server.URL, "qwen2.5:1.5b", 10*time.Second)
	if err != nil {
		t.Fatalf("NewLocalLLM: %v", err)
	}

	_, _, err = client.AnalyzeCompleteness(context.Background(), "STUDY_CERT", "Справка с места учёбы", "Нужна справка.")
	if err == nil || !errors.Is(err, errInvalidModelResponse) {
		t.Fatalf("expected invalid model response error, got %v", err)
	}
}
