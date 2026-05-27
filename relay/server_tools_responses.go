package relay

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/servertools"
	"github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

func handleResponsesServerTools(c *gin.Context, info *relaycommon.RelayInfo, adaptor channel.Adaptor, request *dto.OpenAIResponsesRequest) (*dto.Usage, bool, *types.NewAPIError) {
	if request == nil || info == nil || info.RelayMode != relayconstant.RelayModeResponses {
		return nil, false, nil
	}
	preparedTools, imageDef, ok, err := servertools.PrepareResponsesTools(request.Tools)
	if err != nil {
		return nil, true, types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	if !ok {
		return nil, false, nil
	}
	if lo.FromPtrOr(request.Stream, false) {
		return nil, true, types.NewErrorWithStatusCode(fmt.Errorf("newAPI:image_generation does not support stream responses yet"), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}

	workingReq, err := common.DeepCopy(request)
	if err != nil {
		return nil, true, types.NewError(err, types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}
	workingReq.Tools = preparedTools

	accumulatedUsage := &dto.Usage{}
	for callRound := 0; callRound <= servertools.DefaultMaxCallsPerRequest; callRound++ {
		responsesResp, usage, captured, newAPIError := callResponsesCaptured(c, info, adaptor, workingReq)
		if newAPIError != nil {
			return nil, true, newAPIError
		}
		addUsage(accumulatedUsage, usage)

		serverCalls, userCalls := splitResponsesServerToolCalls(responsesResp)
		if len(serverCalls) == 0 {
			finalBody, err := responsesBodyWithUsage(responsesResp, accumulatedUsage)
			if err != nil {
				return nil, true, types.NewError(err, types.ErrorCodeBadResponseBody, types.ErrOptionWithSkipRetry())
			}
			writeCapturedResponse(c, captured, finalBody)
			return accumulatedUsage, true, nil
		}
		if len(userCalls) > 0 {
			c.Set("server_tool_mixed_user_tools_skipped", true)
			writeCapturedResponse(c, captured, captured.body)
			return accumulatedUsage, true, nil
		}
		if callRound >= servertools.DefaultMaxCallsPerRequest {
			return nil, true, types.NewErrorWithStatusCode(fmt.Errorf("newAPI:image_generation exceeded max tool calls per request"), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}

		nextInput := make([]map[string]any, 0, len(serverCalls))
		for _, output := range serverCalls {
			toolCall := responsesOutputToToolCall(output)
			imageResult, toolResult, newAPIError := executeImageGenerationServerTool(c, info, imageDef, toolCall)
			if newAPIError != nil {
				return nil, true, newAPIError
			}
			resultBytes, err := common.Marshal(toolResult)
			if err != nil {
				return nil, true, types.NewError(err, types.ErrorCodeJsonMarshalFailed, types.ErrOptionWithSkipRetry())
			}
			nextInput = append(nextInput, map[string]any{
				"type":    "function_call_output",
				"call_id": toolCall.ID,
				"output":  string(resultBytes),
			})
			if imageResult != nil {
				appendImageServerToolLog(c, imageResult, toolCall.ID)
			}
		}
		inputBytes, err := common.Marshal(nextInput)
		if err != nil {
			return nil, true, types.NewError(err, types.ErrorCodeJsonMarshalFailed, types.ErrOptionWithSkipRetry())
		}
		workingReq.Input = inputBytes
		if strings.TrimSpace(responsesResp.ID) != "" {
			workingReq.PreviousResponseID = responsesResp.ID
		}
	}
	return nil, true, types.NewErrorWithStatusCode(fmt.Errorf("newAPI:image_generation exceeded max tool calls per request"), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
}

func handleChatCompletionsViaResponsesServerTools(c *gin.Context, info *relaycommon.RelayInfo, adaptor channel.Adaptor, request *dto.OpenAIResponsesRequest) (*dto.Usage, bool, *types.NewAPIError) {
	captureCtx, recorder := newCapturedGinContext(c, "/v1/responses")
	usage, handled, newAPIError := handleResponsesServerTools(captureCtx, info, adaptor, request)
	if !handled || newAPIError != nil {
		return usage, handled, newAPIError
	}
	copyServerToolContext(captureCtx, c)

	var responsesResp dto.OpenAIResponsesResponse
	if err := common.Unmarshal(recorder.Body.Bytes(), &responsesResp); err != nil {
		return nil, true, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	chatResp, _, err := service.ResponsesResponseToChatCompletionsResponse(&responsesResp, info.RequestId)
	if err != nil {
		return nil, true, types.NewError(err, types.ErrorCodeBadResponseBody, types.ErrOptionWithSkipRetry())
	}
	if usage != nil {
		chatResp.Usage = *usage
	}
	body, err := common.Marshal(chatResp)
	if err != nil {
		return nil, true, types.NewError(err, types.ErrorCodeJsonMarshalFailed, types.ErrOptionWithSkipRetry())
	}
	writeCapturedResponse(c, capturedRelayResponse{
		body:       recorder.Body.Bytes(),
		statusCode: recorder.Code,
		header:     recorder.Header(),
	}, body)
	return usage, true, nil
}

func callResponsesCaptured(c *gin.Context, info *relaycommon.RelayInfo, adaptor channel.Adaptor, request *dto.OpenAIResponsesRequest) (*dto.OpenAIResponsesResponse, *dto.Usage, capturedRelayResponse, *types.NewAPIError) {
	convertedRequest, err := adaptor.ConvertOpenAIResponsesRequest(c, info, *request)
	if err != nil {
		return nil, nil, capturedRelayResponse{}, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	relaycommon.AppendRequestConversionFromRequest(info, convertedRequest)

	jsonData, err := common.Marshal(convertedRequest)
	if err != nil {
		return nil, nil, capturedRelayResponse{}, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	jsonData, err = relaycommon.RemoveDisabledFields(jsonData, info.ChannelOtherSettings, info.ChannelSetting.PassThroughBodyEnabled)
	if err != nil {
		return nil, nil, capturedRelayResponse{}, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	if len(info.ParamOverride) > 0 {
		jsonData, err = relaycommon.ApplyParamOverrideWithRelayInfo(jsonData, info)
		if err != nil {
			return nil, nil, capturedRelayResponse{}, newAPIErrorFromParamOverride(err)
		}
	}

	logger.LogDebug(c, "server tool responses request body: %s", jsonData)
	body, size, closer, err := relaycommon.NewOutboundJSONBody(jsonData)
	if err != nil {
		return nil, nil, capturedRelayResponse{}, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	defer closer.Close()
	info.UpstreamRequestBodySize = size
	var requestBody io.Reader = body

	captureCtx, recorder := newCapturedGinContext(c, "/v1/responses")
	resp, err := adaptor.DoRequest(captureCtx, info, requestBody)
	if err != nil {
		return nil, nil, capturedRelayResponse{}, types.NewOpenAIError(err, types.ErrorCodeDoRequestFailed, http.StatusInternalServerError)
	}
	statusCodeMappingStr := c.GetString("status_code_mapping")
	httpResp, ok := resp.(*http.Response)
	if !ok || httpResp == nil {
		return nil, nil, capturedRelayResponse{}, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	info.IsStream = info.IsStream || strings.HasPrefix(httpResp.Header.Get("Content-Type"), "text/event-stream")
	if httpResp.StatusCode != http.StatusOK {
		newAPIError := service.RelayErrorHandler(c.Request.Context(), httpResp, false)
		service.ResetStatusCode(newAPIError, statusCodeMappingStr)
		return nil, nil, capturedRelayResponse{}, newAPIError
	}

	usageAny, newAPIError := adaptor.DoResponse(captureCtx, httpResp, info)
	if newAPIError != nil {
		service.ResetStatusCode(newAPIError, statusCodeMappingStr)
		return nil, nil, capturedRelayResponse{}, newAPIError
	}
	usage, _ := usageAny.(*dto.Usage)
	captured := capturedRelayResponse{
		body:       recorder.Body.Bytes(),
		statusCode: recorder.Code,
		header:     recorder.Header(),
	}
	var responsesResp dto.OpenAIResponsesResponse
	if err := common.Unmarshal(captured.body, &responsesResp); err != nil {
		return nil, nil, captured, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	return &responsesResp, usage, captured, nil
}

func splitResponsesServerToolCalls(resp *dto.OpenAIResponsesResponse) ([]dto.ResponsesOutput, []dto.ResponsesOutput) {
	if resp == nil || len(resp.Output) == 0 {
		return nil, nil
	}
	serverCalls := make([]dto.ResponsesOutput, 0)
	userCalls := make([]dto.ResponsesOutput, 0)
	for _, output := range resp.Output {
		if output.Type != "function_call" {
			continue
		}
		if servertools.IsServerFunctionName(output.Name) {
			serverCalls = append(serverCalls, output)
		} else {
			userCalls = append(userCalls, output)
		}
	}
	return serverCalls, userCalls
}

func responsesOutputToToolCall(output dto.ResponsesOutput) dto.ToolCallRequest {
	callID := strings.TrimSpace(output.CallId)
	if callID == "" {
		callID = strings.TrimSpace(output.ID)
	}
	return dto.ToolCallRequest{
		ID:   callID,
		Type: "function",
		Function: dto.FunctionRequest{
			Name:      output.Name,
			Arguments: output.ArgumentsString(),
		},
	}
}

func responsesBodyWithUsage(resp *dto.OpenAIResponsesResponse, usage *dto.Usage) ([]byte, error) {
	if resp == nil {
		return nil, fmt.Errorf("response is nil")
	}
	if usage != nil {
		responseUsage := *usage
		if responseUsage.InputTokens == 0 {
			responseUsage.InputTokens = usage.PromptTokens
		}
		if responseUsage.OutputTokens == 0 {
			responseUsage.OutputTokens = usage.CompletionTokens
		}
		resp.Usage = &responseUsage
	}
	return common.Marshal(resp)
}

func appendImageServerToolLog(c *gin.Context, imageResult *internalImageResult, callID string) {
	if imageResult == nil {
		return
	}
	logItem := map[string]any{
		"type":       "newAPI:image_generation",
		"model":      imageResult.model,
		"quality":    imageResult.quality,
		"size":       imageResult.size,
		"channel_id": imageResult.channelID,
		"call_id":    callID,
	}
	if imageResult.quota > 0 {
		logItem["quota"] = imageResult.quota
	}
	service.AppendServerToolCallLog(c, logItem)
}

func copyServerToolContext(from *gin.Context, to *gin.Context) {
	if from == nil || to == nil {
		return
	}
	if existing, ok := from.Get(service.ContextKeyServerToolCalls); ok {
		to.Set(service.ContextKeyServerToolCalls, existing)
	}
	if mixed := from.GetBool("server_tool_mixed_user_tools_skipped"); mixed {
		to.Set("server_tool_mixed_user_tools_skipped", true)
	}
}
