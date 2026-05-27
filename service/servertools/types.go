package servertools

import (
	"encoding/json"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
)

const (
	ImageGenerationToolType     = "newapi:image_generation"
	ImageGenerationFunctionName = "newapi_image_generation"
	DefaultMaxCallsPerRequest   = 3
)

type Definition struct {
	Type       string
	Parameters map[string]json.RawMessage
}

type ImageArguments struct {
	Prompt            string          `json:"prompt"`
	Model             string          `json:"model,omitempty"`
	Quality           string          `json:"quality,omitempty"`
	Size              string          `json:"size,omitempty"`
	AspectRatio       string          `json:"aspect_ratio,omitempty"`
	Background        json.RawMessage `json:"background,omitempty"`
	OutputFormat      json.RawMessage `json:"output_format,omitempty"`
	OutputCompression json.RawMessage `json:"output_compression,omitempty"`
	Moderation        json.RawMessage `json:"moderation,omitempty"`
	N                 *uint           `json:"n,omitempty"`
}

type CallLog struct {
	Type      string `json:"type"`
	Model     string `json:"model,omitempty"`
	Quality   string `json:"quality,omitempty"`
	Size      string `json:"size,omitempty"`
	Quota     int    `json:"quota,omitempty"`
	ChannelID int    `json:"channel_id,omitempty"`
	CallID    string `json:"call_id,omitempty"`
}

func NormalizeToolType(toolType string) string {
	return strings.ToLower(strings.TrimSpace(toolType))
}

func IsImageGenerationToolType(toolType string) bool {
	return NormalizeToolType(toolType) == ImageGenerationToolType
}

func IsServerFunctionName(name string) bool {
	return strings.TrimSpace(name) == ImageGenerationFunctionName
}

func PrepareChatTools(tools []dto.ToolCallRequest) ([]dto.ToolCallRequest, *Definition, bool) {
	if len(tools) == 0 {
		return tools, nil, false
	}
	out := make([]dto.ToolCallRequest, 0, len(tools))
	var imageDef *Definition
	for _, tool := range tools {
		if IsImageGenerationToolType(tool.Type) {
			if imageDef == nil {
				imageDef = &Definition{
					Type:       ImageGenerationToolType,
					Parameters: cloneRawMap(tool.Parameters),
				}
			}
			continue
		}
		out = append(out, tool)
	}
	if imageDef == nil {
		return tools, nil, false
	}
	out = append(out, BuildImageGenerationFunctionTool())
	return out, imageDef, true
}

func BuildImageGenerationFunctionTool() dto.ToolCallRequest {
	return dto.ToolCallRequest{
		Type: "function",
		Function: dto.FunctionRequest{
			Name:        ImageGenerationFunctionName,
			Description: "Generate an image from a detailed text prompt.",
			Parameters:  imageGenerationParametersSchema(),
		},
	}
}

func BuildImageGenerationResponsesFunctionTool() map[string]any {
	return map[string]any{
		"type":        "function",
		"name":        ImageGenerationFunctionName,
		"description": "Generate an image from a detailed text prompt.",
		"parameters":  imageGenerationParametersSchema(),
	}
}

func PrepareResponsesTools(rawTools json.RawMessage) (json.RawMessage, *Definition, bool, error) {
	if len(rawTools) == 0 {
		return rawTools, nil, false, nil
	}
	var tools []map[string]json.RawMessage
	if err := common.Unmarshal(rawTools, &tools); err != nil {
		return nil, nil, false, err
	}
	out := make([]map[string]json.RawMessage, 0, len(tools))
	var imageDef *Definition
	for _, tool := range tools {
		toolType := rawString(tool["type"])
		if IsImageGenerationToolType(toolType) {
			if imageDef == nil {
				imageDef = &Definition{
					Type:       ImageGenerationToolType,
					Parameters: rawObjectMap(tool["parameters"]),
				}
			}
			continue
		}
		out = append(out, cloneRawObject(tool))
	}
	if imageDef == nil {
		return rawTools, nil, false, nil
	}
	functionToolBytes, err := common.Marshal(BuildImageGenerationResponsesFunctionTool())
	if err != nil {
		return nil, nil, false, err
	}
	var functionTool map[string]json.RawMessage
	if err := common.Unmarshal(functionToolBytes, &functionTool); err != nil {
		return nil, nil, false, err
	}
	out = append(out, functionTool)
	prepared, err := common.Marshal(out)
	if err != nil {
		return nil, nil, false, err
	}
	return prepared, imageDef, true, nil
}

func ImageRequestFromCall(def *Definition, call dto.ToolCallRequest) (*dto.ImageRequest, ImageArguments, error) {
	var defaults ImageArguments
	if def != nil && len(def.Parameters) > 0 {
		defaultBytes, err := common.Marshal(def.Parameters)
		if err != nil {
			return nil, ImageArguments{}, err
		}
		if err := common.Unmarshal(defaultBytes, &defaults); err != nil {
			return nil, ImageArguments{}, err
		}
	}

	args := defaults
	if strings.TrimSpace(call.Function.Arguments) != "" {
		var callArgs ImageArguments
		if err := common.UnmarshalJsonStr(call.Function.Arguments, &callArgs); err != nil {
			return nil, ImageArguments{}, err
		}
		if strings.TrimSpace(callArgs.Prompt) != "" {
			args.Prompt = callArgs.Prompt
		}
	}

	req := &dto.ImageRequest{
		Model:             strings.TrimSpace(args.Model),
		Prompt:            strings.TrimSpace(args.Prompt),
		Quality:           strings.TrimSpace(args.Quality),
		Size:              strings.TrimSpace(args.Size),
		Background:        args.Background,
		OutputFormat:      args.OutputFormat,
		OutputCompression: args.OutputCompression,
		Moderation:        args.Moderation,
		N:                 args.N,
	}
	if strings.TrimSpace(args.AspectRatio) != "" {
		raw, err := common.Marshal(strings.TrimSpace(args.AspectRatio))
		if err != nil {
			return nil, ImageArguments{}, err
		}
		req.Extra = map[string]json.RawMessage{
			"aspect_ratio": raw,
		}
	}
	return req, args, nil
}

func imageGenerationParametersSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"prompt": map[string]any{
				"type":        "string",
				"description": "A detailed image generation prompt.",
			},
		},
		"required": []string{"prompt"},
	}
}

func cloneRawMap(in map[string]json.RawMessage) map[string]json.RawMessage {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]json.RawMessage, len(in))
	for key, value := range in {
		out[key] = append(json.RawMessage(nil), value...)
	}
	return out
}

func cloneRawObject(in map[string]json.RawMessage) map[string]json.RawMessage {
	return cloneRawMap(in)
}

func rawString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := common.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

func rawObjectMap(raw json.RawMessage) map[string]json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var out map[string]json.RawMessage
	if err := common.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return cloneRawMap(out)
}
