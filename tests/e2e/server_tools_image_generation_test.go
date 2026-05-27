//go:build e2e

package e2e

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/joho/godotenv"
)

type e2eConfig struct {
	baseURL         string
	apiKey          string
	chatModel       string
	imageModel      string
	imageSize       string
	imageQuality    string
	imageModeration string
	imageBackground string
	managedServer   bool
	managed         managedServerConfig
}

type chatCompletionsResponse struct {
	Choices []struct {
		Message struct {
			Content   any `json:"content"`
			ToolCalls any `json:"tool_calls,omitempty"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Error any `json:"error,omitempty"`
}

type responsesAPIResponse struct {
	Output []struct {
		Type    string `json:"type"`
		Name    string `json:"name,omitempty"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content,omitempty"`
	} `json:"output"`
	Error any `json:"error,omitempty"`
}

func TestServerToolImageGenerationChatCompletionsE2E(t *testing.T) {
	cfg := loadE2EConfig(t)
	body := map[string]any{
		"model": cfg.chatModel,
		"messages": []map[string]any{
			{
				"role": "user",
				"content": strings.Join([]string{
					"Use the provided image generation tool exactly once.",
					"Generate a simple image of a small blue ceramic teapot on a white table.",
					"If the tool result status is ok, reply with the exact marker IMAGE_TOOL_DONE and a short sentence.",
					"If the tool result status is error, reply with the exact marker IMAGE_TOOL_FAILED.",
				}, " "),
			},
		},
		"tools": []map[string]any{
			{
				"type":       "newAPI:image_generation",
				"parameters": imageToolParameters(cfg),
			},
		},
	}

	statusCode, responseBody := postJSON(t, cfg, "/v1/chat/completions", body)
	if statusCode != http.StatusOK {
		t.Fatalf("chat completions status = %d, body = %s", statusCode, responseBody)
	}

	var response chatCompletionsResponse
	if err := common.Unmarshal(responseBody, &response); err != nil {
		t.Fatalf("decode chat completions response: %v; body = %s", err, responseBody)
	}
	if response.Error != nil {
		t.Fatalf("chat completions returned error: %v", response.Error)
	}
	if len(response.Choices) == 0 {
		t.Fatalf("chat completions response has no choices: %s", responseBody)
	}
	content := textContent(response.Choices[0].Message.Content)
	if strings.TrimSpace(content) == "" {
		t.Fatalf("chat completions final assistant content is empty: %s", responseBody)
	}
	if !strings.Contains(content, "IMAGE_TOOL_DONE") || strings.Contains(content, "IMAGE_TOOL_FAILED") {
		t.Fatalf("chat completions did not confirm successful image tool execution: content = %q; body = %s", content, responseBody)
	}
	if response.Choices[0].FinishReason == "tool_calls" || response.Choices[0].Message.ToolCalls != nil {
		t.Fatalf("chat completions exposed an intermediate tool call: %s", responseBody)
	}
}

func TestServerToolImageGenerationResponsesE2E(t *testing.T) {
	cfg := loadE2EConfig(t)
	body := map[string]any{
		"model": cfg.chatModel,
		"input": strings.Join([]string{
			"Use the provided image generation tool exactly once.",
			"Generate a simple image of a small green glass vase on a white table.",
			"If the tool result status is ok, reply with the exact marker IMAGE_TOOL_DONE and a short sentence.",
			"If the tool result status is error, reply with the exact marker IMAGE_TOOL_FAILED.",
		}, " "),
		"tools": []map[string]any{
			{
				"type":       "newAPI:image_generation",
				"parameters": imageToolParameters(cfg),
			},
		},
	}

	statusCode, responseBody := postJSON(t, cfg, "/v1/responses", body)
	if statusCode != http.StatusOK {
		t.Fatalf("responses status = %d, body = %s", statusCode, responseBody)
	}

	var response responsesAPIResponse
	if err := common.Unmarshal(responseBody, &response); err != nil {
		t.Fatalf("decode responses response: %v; body = %s", err, responseBody)
	}
	if response.Error != nil {
		t.Fatalf("responses returned error: %v", response.Error)
	}
	outputText := responsesText(response)
	if strings.TrimSpace(outputText) == "" {
		t.Fatalf("responses final output text is empty: %s", responseBody)
	}
	if !strings.Contains(outputText, "IMAGE_TOOL_DONE") || strings.Contains(outputText, "IMAGE_TOOL_FAILED") {
		t.Fatalf("responses did not confirm successful image tool execution: output = %q; body = %s", outputText, responseBody)
	}
	for _, output := range response.Output {
		if output.Type == "function_call" || output.Name == "newapi_image_generation" {
			t.Fatalf("responses exposed an intermediate server tool call: %s", responseBody)
		}
	}
}

func TestServerToolImageGenerationRejectsUnsupportedChatOptionsE2E(t *testing.T) {
	cfg := loadE2EConfig(t)
	body := map[string]any{
		"model":  cfg.chatModel,
		"stream": true,
		"messages": []map[string]any{
			{
				"role":    "user",
				"content": "Try to generate an image.",
			},
		},
		"tools": []map[string]any{
			{
				"type": "newAPI:image_generation",
				"parameters": map[string]any{
					"model": cfg.imageModel,
				},
			},
		},
	}

	statusCode, responseBody := postJSON(t, cfg, "/v1/chat/completions", body)
	if statusCode != http.StatusBadRequest {
		t.Fatalf("stream rejection status = %d, want %d; body = %s", statusCode, http.StatusBadRequest, responseBody)
	}
	if !bytes.Contains(responseBody, []byte("newAPI:image_generation")) || !bytes.Contains(responseBody, []byte("stream")) {
		t.Fatalf("stream rejection body does not mention server tool stream support: %s", responseBody)
	}
}

func loadE2EConfig(t *testing.T) e2eConfig {
	t.Helper()
	loadE2EEnvFile(t)
	managedServer, managedServerSet := envBoolExplicit("NEWAPI_E2E_MANAGED_SERVER")
	if !managedServerSet {
		managedServer = hasManagedE2EEnv()
	}
	cfg := e2eConfig{
		baseURL:         strings.TrimRight(e2eEnv("NEWAPI_E2E_BASE_URL"), "/"),
		apiKey:          e2eEnv("NEWAPI_E2E_API_KEY"),
		chatModel:       e2eEnv("NEWAPI_E2E_CHAT_MODEL"),
		imageModel:      e2eEnv("NEWAPI_E2E_IMAGE_MODEL"),
		imageSize:       e2eEnv("NEWAPI_E2E_IMAGE_SIZE"),
		imageQuality:    e2eEnv("NEWAPI_E2E_IMAGE_QUALITY"),
		imageModeration: e2eEnv("NEWAPI_E2E_IMAGE_MODERATION"),
		imageBackground: e2eEnv("NEWAPI_E2E_IMAGE_BACKGROUND"),
		managedServer:   managedServer,
	}

	if cfg.managedServer {
		cfg.managed = loadManagedServerConfig(t)
		if cfg.apiKey == "" {
			cfg.apiKey = "sk-" + randomHex(t, 16)
		}
		validateManagedE2EConfig(t, cfg)
		cfg.baseURL = startManagedNewAPIServer(t, cfg)
		return cfg
	}

	missing := make([]string, 0)
	if cfg.baseURL == "" {
		missing = append(missing, "NEWAPI_E2E_BASE_URL")
	}
	if cfg.apiKey == "" {
		missing = append(missing, "NEWAPI_E2E_API_KEY")
	}
	if cfg.chatModel == "" {
		missing = append(missing, "NEWAPI_E2E_CHAT_MODEL")
	}
	if cfg.imageModel == "" {
		missing = append(missing, "NEWAPI_E2E_IMAGE_MODEL")
	}
	if len(missing) > 0 {
		t.Skipf("missing E2E environment variables: %s", strings.Join(missing, ", "))
	}
	return cfg
}

func imageToolParameters(cfg e2eConfig) map[string]any {
	params := map[string]any{
		"model": cfg.imageModel,
	}
	if cfg.imageSize != "" {
		params["size"] = cfg.imageSize
	}
	if cfg.imageQuality != "" {
		params["quality"] = cfg.imageQuality
	}
	if cfg.imageModeration != "" {
		params["moderation"] = cfg.imageModeration
	}
	if cfg.imageBackground != "" {
		params["background"] = cfg.imageBackground
	}
	return params
}

func loadE2EEnvFile(t *testing.T) {
	t.Helper()
	if envFile := strings.TrimSpace(os.Getenv("NEWAPI_E2E_ENV_FILE")); envFile != "" {
		if err := godotenv.Load(envFile); err != nil {
			t.Skipf("failed to load NEWAPI_E2E_ENV_FILE %q: %v", envFile, err)
		}
		return
	}

	for _, envFile := range []string{
		"server-tools.env",
		"tests/e2e/server-tools.env",
	} {
		if _, err := os.Stat(envFile); err != nil {
			continue
		}
		if err := godotenv.Load(envFile); err != nil {
			t.Fatalf("failed to load E2E env file %q: %v", envFile, err)
		}
		return
	}
}

func postJSON(t *testing.T, cfg e2eConfig, path string, payload any) (int, []byte) {
	t.Helper()
	requestBody, err := common.Marshal(payload)
	if err != nil {
		t.Fatalf("encode request body: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, cfg.baseURL+path, bytes.NewReader(requestBody))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+cfg.apiKey)
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 3 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("post %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return resp.StatusCode, body
}

func textContent(content any) string {
	switch value := content.(type) {
	case string:
		return value
	case []any:
		var parts []string
		for _, item := range value {
			itemMap, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := itemMap["text"].(string); ok {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "")
	default:
		return fmt.Sprintf("%v", value)
	}
}

func responsesText(response responsesAPIResponse) string {
	var parts []string
	for _, output := range response.Output {
		for _, content := range output.Content {
			if content.Text != "" {
				parts = append(parts, content.Text)
			}
		}
	}
	return strings.Join(parts, "")
}
