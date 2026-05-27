package servertools

import (
	"encoding/json"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestPrepareChatToolsRewritesImageGenerationTool(t *testing.T) {
	modelRaw, err := common.Marshal("gpt-image-1")
	require.NoError(t, err)
	tools := []dto.ToolCallRequest{
		{
			Type: "function",
			Function: dto.FunctionRequest{
				Name: "user_function",
			},
		},
		{
			Type: "newAPI:image_generation",
			Parameters: rawMap{
				"model": modelRaw,
			}.toRawMessageMap(),
		},
	}

	prepared, def, ok := PrepareChatTools(tools)
	require.True(t, ok)
	require.NotNil(t, def)
	require.Len(t, prepared, 2)
	require.Equal(t, "function", prepared[1].Type)
	require.Equal(t, ImageGenerationFunctionName, prepared[1].Function.Name)
	require.JSONEq(t, `"gpt-image-1"`, string(def.Parameters["model"]))
}

func TestPrepareResponsesToolsRewritesImageGenerationTool(t *testing.T) {
	rawTools := []byte(`[
		{"type":"file_search","vector_store_ids":["vs_123"]},
		{"type":"newAPI:image_generation","parameters":{"model":"gpt-image-1","size":"1024x1024"}}
	]`)

	prepared, def, ok, err := PrepareResponsesTools(rawTools)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotNil(t, def)
	require.JSONEq(t, `"gpt-image-1"`, string(def.Parameters["model"]))
	require.Equal(t, "file_search", gjson.GetBytes(prepared, "0.type").String())
	require.Equal(t, "function", gjson.GetBytes(prepared, "1.type").String())
	require.Equal(t, ImageGenerationFunctionName, gjson.GetBytes(prepared, "1.name").String())
}

func TestImageRequestFromCallMergesDefaultsAndArguments(t *testing.T) {
	modelRaw, err := common.Marshal("gpt-image-1")
	require.NoError(t, err)
	qualityRaw, err := common.Marshal("auto")
	require.NoError(t, err)
	sizeRaw, err := common.Marshal("1024x1024")
	require.NoError(t, err)
	def := &Definition{
		Type: ImageGenerationToolType,
		Parameters: rawMap{
			"model":   modelRaw,
			"quality": qualityRaw,
			"size":    sizeRaw,
		}.toRawMessageMap(),
	}

	req, args, err := ImageRequestFromCall(def, dto.ToolCallRequest{
		ID:   "call_1",
		Type: "function",
		Function: dto.FunctionRequest{
			Name:      ImageGenerationFunctionName,
			Arguments: `{"prompt":"a calm glass teapot","model":"realistic","quality":"standard","size":"512x512","output_compression":1}`,
		},
	})

	require.NoError(t, err)
	require.Equal(t, "gpt-image-1", req.Model)
	require.Equal(t, "a calm glass teapot", req.Prompt)
	require.Equal(t, "auto", req.Quality)
	require.Equal(t, "1024x1024", req.Size)
	require.Nil(t, req.N)
	require.Equal(t, "gpt-image-1", args.Model)
}

func TestImageGenerationFunctionSchemaOnlyExposesPrompt(t *testing.T) {
	tool := BuildImageGenerationFunctionTool()
	params, ok := tool.Function.Parameters.(map[string]any)
	require.True(t, ok)

	properties, ok := params["properties"].(map[string]any)
	require.True(t, ok)
	require.Contains(t, properties, "prompt")
	require.NotContains(t, properties, "model")
	require.NotContains(t, properties, "quality")
	require.NotContains(t, properties, "output_compression")
}

type jsonRaw []byte
type rawMap map[string]jsonRaw

func (m rawMap) toRawMessageMap() map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(m))
	for key, value := range m {
		out[key] = json.RawMessage(value)
	}
	return out
}
