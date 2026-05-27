package relay

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/servertools"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

type capturedRelayResponse struct {
	body       []byte
	statusCode int
	header     http.Header
}

type internalImageResult struct {
	response  *dto.ImageResponse
	usage     *dto.Usage
	quota     int
	channelID int
	model     string
	quality   string
	size      string
}

func handleChatCompletionsServerTools(c *gin.Context, info *relaycommon.RelayInfo, adaptor channel.Adaptor, request *dto.GeneralOpenAIRequest) (*dto.Usage, bool, *types.NewAPIError) {
	if request == nil || info == nil || info.RelayMode != relayconstant.RelayModeChatCompletions {
		return nil, false, nil
	}
	preparedTools, imageDef, ok := servertools.PrepareChatTools(request.Tools)
	if !ok {
		return nil, false, nil
	}
	if lo.FromPtrOr(request.Stream, false) {
		return nil, true, types.NewErrorWithStatusCode(fmt.Errorf("newAPI:image_generation does not support stream requests yet"), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	if lo.FromPtrOr(request.N, 1) > 1 {
		return nil, true, types.NewErrorWithStatusCode(fmt.Errorf("newAPI:image_generation does not support n>1"), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}

	workingReq, err := common.DeepCopy(request)
	if err != nil {
		return nil, true, types.NewError(err, types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}
	workingReq.Tools = preparedTools
	applySystemPromptIfNeeded(c, info, workingReq)

	accumulatedUsage := &dto.Usage{}
	for callRound := 0; callRound <= servertools.DefaultMaxCallsPerRequest; callRound++ {
		chatResp, usage, captured, newAPIError := callChatCompletionsCaptured(c, info, adaptor, workingReq)
		if newAPIError != nil {
			return nil, true, newAPIError
		}
		addUsage(accumulatedUsage, usage)

		serverCalls, userCalls := splitServerToolCalls(chatResp)
		if len(serverCalls) == 0 {
			finalBody, err := responseBodyWithUsage(chatResp, accumulatedUsage)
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

		assistantMsg := chatResp.Choices[0].Message
		workingReq.Messages = append(workingReq.Messages, assistantMsg)
		for _, toolCall := range serverCalls {
			imageResult, toolResult, newAPIError := executeImageGenerationServerTool(c, info, imageDef, toolCall)
			if newAPIError != nil {
				return nil, true, newAPIError
			}
			resultBytes, err := common.Marshal(toolResult)
			if err != nil {
				return nil, true, types.NewError(err, types.ErrorCodeJsonMarshalFailed, types.ErrOptionWithSkipRetry())
			}
			workingReq.Messages = append(workingReq.Messages, dto.Message{
				Role:       "tool",
				ToolCallId: toolCall.ID,
				Content:    string(resultBytes),
			})
			if imageResult != nil {
				appendImageServerToolLog(c, imageResult, toolCall.ID)
			}
		}
	}
	return nil, true, types.NewErrorWithStatusCode(fmt.Errorf("newAPI:image_generation exceeded max tool calls per request"), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
}

func callChatCompletionsCaptured(c *gin.Context, info *relaycommon.RelayInfo, adaptor channel.Adaptor, request *dto.GeneralOpenAIRequest) (*dto.OpenAITextResponse, *dto.Usage, capturedRelayResponse, *types.NewAPIError) {
	convertedRequest, err := adaptor.ConvertOpenAIRequest(c, info, request)
	if err != nil {
		return nil, nil, capturedRelayResponse{}, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	relaycommon.AppendRequestConversionFromRequest(info, convertedRequest)

	jsonData, err := common.Marshal(convertedRequest)
	if err != nil {
		return nil, nil, capturedRelayResponse{}, types.NewError(err, types.ErrorCodeJsonMarshalFailed, types.ErrOptionWithSkipRetry())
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
	logger.LogDebug(c, "server tool chat request body: %s", jsonData)
	body, size, closer, err := relaycommon.NewOutboundJSONBody(jsonData)
	if err != nil {
		return nil, nil, capturedRelayResponse{}, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	defer closer.Close()
	info.UpstreamRequestBodySize = size

	captureCtx, recorder := newCapturedGinContext(c, c.Request.URL.Path)
	resp, err := adaptor.DoRequest(captureCtx, info, body)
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
	var chatResp dto.OpenAITextResponse
	if err := common.Unmarshal(captured.body, &chatResp); err != nil {
		return nil, nil, captured, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	return &chatResp, usage, captured, nil
}

func executeImageGenerationServerTool(c *gin.Context, parent *relaycommon.RelayInfo, def *servertools.Definition, call dto.ToolCallRequest) (*internalImageResult, map[string]any, *types.NewAPIError) {
	imageReq, args, err := servertools.ImageRequestFromCall(def, call)
	if err != nil {
		return nil, nil, types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	if imageReq.Model == "" {
		return nil, nil, types.NewErrorWithStatusCode(fmt.Errorf("newAPI:image_generation requires parameters.model"), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	if imageReq.Prompt == "" {
		return nil, nil, types.NewErrorWithStatusCode(fmt.Errorf("newAPI:image_generation requires prompt"), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	if imageReq.N != nil && *imageReq.N > 1 {
		return nil, nil, types.NewErrorWithStatusCode(fmt.Errorf("newAPI:image_generation supports only n=1"), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	if setting.ShouldCheckPromptSensitive() {
		contains, words := service.CheckSensitiveText(imageReq.Prompt)
		if contains {
			return nil, nil, types.NewErrorWithStatusCode(fmt.Errorf("newAPI:image_generation prompt contains sensitive words: %s", strings.Join(words, ", ")), types.ErrorCodeSensitiveWordsDetected, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}
	}

	result, newAPIError := runInternalImageGeneration(c, parent, imageReq, call.ID)
	if newAPIError != nil {
		if isFatalServerToolImageError(newAPIError) {
			return nil, nil, newAPIError
		}
		return nil, map[string]any{
			"status": "error",
			"error":  newAPIError.Error(),
		}, nil
	}
	imageURL, err := imageURLFromResponse(result.response, args)
	if err != nil {
		return nil, nil, types.NewErrorWithStatusCode(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
	}
	return result, map[string]any{
		"status":   "ok",
		"imageUrl": imageURL,
		"model":    imageReq.Model,
		"quality":  imageReq.Quality,
		"size":     imageReq.Size,
	}, nil
}

func runInternalImageGeneration(parentCtx *gin.Context, parent *relaycommon.RelayInfo, imageReq *dto.ImageRequest, callID string) (*internalImageResult, *types.NewAPIError) {
	baseCtx, _ := newCapturedGinContext(parentCtx, "/v1/images/generations")
	baseCtx.Request.Method = http.MethodPost
	baseCtx.Request.Header.Set("Content-Type", "application/json")
	delete(baseCtx.Keys, service.ContextKeyServerToolCalls)
	common.SetContextKey(baseCtx, constant.ContextKeyOriginalModel, imageReq.Model)
	baseCtx.Set(service.ContextKeyServerToolParentRequestID, parent.RequestId)
	baseCtx.Set(service.ContextKeyServerToolType, "newAPI:image_generation")
	baseCtx.Set(service.ContextKeyServerToolCallID, callID)

	info := relaycommon.GenRelayInfoImage(baseCtx, imageReq)
	meta := imageReq.GetTokenCountMeta()
	tokens, err := service.EstimateRequestToken(baseCtx, meta, info)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeCountTokenFailed, types.ErrOptionWithSkipRetry())
	}
	info.SetEstimatePromptTokens(tokens)
	priceData, err := helper.ModelPriceHelper(baseCtx, info, tokens, meta)
	if err != nil {
		return nil, types.NewErrorWithStatusCode(err, types.ErrorCodeModelPriceError, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	if !priceData.FreeModel {
		if newAPIError := service.PreConsumeBilling(baseCtx, priceData.QuotaToPreConsume, info); newAPIError != nil {
			return nil, newAPIError
		}
	}

	retryParam := &service.RetryParam{
		Ctx:        baseCtx,
		TokenGroup: info.TokenGroup,
		ModelName:  info.OriginModelName,
		Retry:      common.GetPointer(0),
	}
	var lastError *types.NewAPIError
	for ; retryParam.GetRetry() <= common.RetryTimes; retryParam.IncreaseRetry() {
		attemptCtx, recorder := newCapturedGinContext(baseCtx, "/v1/images/generations")
		retryParam.Ctx = attemptCtx
		info.RetryIndex = retryParam.GetRetry()
		channelModel, channelErr := selectInternalChannel(attemptCtx, info, retryParam)
		if channelErr != nil {
			lastError = channelErr
			break
		}
		addServerToolUsedChannel(attemptCtx, channelModel.Id)
		imageResp, usage, newAPIError := runInternalImageOnce(attemptCtx, recorder, info, imageReq)
		if newAPIError == nil {
			return &internalImageResult{
				response:  imageResp,
				usage:     usage,
				quota:     quotaFromUsageAndRelayInfo(attemptCtx, info, usage),
				channelID: channelModel.Id,
				model:     imageReq.Model,
				quality:   imageReq.Quality,
				size:      imageReq.Size,
			}, nil
		}
		newAPIError = service.NormalizeViolationFeeError(newAPIError)
		lastError = newAPIError
		processInternalChannelError(attemptCtx, *types.NewChannelError(channelModel.Id, channelModel.Type, channelModel.Name, channelModel.ChannelInfo.IsMultiKey, common.GetContextKeyString(attemptCtx, constant.ContextKeyChannelKey), channelModel.GetAutoBan()), newAPIError)
		if !shouldRetryServerTool(attemptCtx, newAPIError, common.RetryTimes-retryParam.GetRetry()) {
			break
		}
	}
	if info.Billing != nil {
		info.Billing.Refund(baseCtx)
	}
	if lastError == nil {
		lastError = types.NewError(fmt.Errorf("newAPI:image_generation failed"), types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
	}
	return nil, lastError
}

func runInternalImageOnce(c *gin.Context, recorder *httptest.ResponseRecorder, info *relaycommon.RelayInfo, imageReq *dto.ImageRequest) (*dto.ImageResponse, *dto.Usage, *types.NewAPIError) {
	info.InitChannelMeta(c)
	request, err := common.DeepCopy(imageReq)
	if err != nil {
		return nil, nil, types.NewError(err, types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}
	if err := helper.ModelMappedHelper(c, info, request); err != nil {
		return nil, nil, types.NewError(err, types.ErrorCodeChannelModelMappedError, types.ErrOptionWithSkipRetry())
	}
	adaptor := GetAdaptor(info.ApiType)
	if adaptor == nil {
		return nil, nil, types.NewError(fmt.Errorf("invalid api type: %d", info.ApiType), types.ErrorCodeInvalidApiType, types.ErrOptionWithSkipRetry())
	}
	adaptor.Init(info)
	convertedRequest, err := adaptor.ConvertImageRequest(c, info, *request)
	if err != nil {
		return nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	relaycommon.AppendRequestConversionFromRequest(info, convertedRequest)

	var requestBody io.Reader
	switch body := convertedRequest.(type) {
	case *bytes.Buffer:
		requestBody = body
	default:
		jsonData, err := common.Marshal(convertedRequest)
		if err != nil {
			return nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}
		if len(info.ParamOverride) > 0 {
			jsonData, err = relaycommon.ApplyParamOverrideWithRelayInfo(jsonData, info)
			if err != nil {
				return nil, nil, newAPIErrorFromParamOverride(err)
			}
		}
		logger.LogDebug(c, "server tool image request body: %s", jsonData)
		bodyReader, size, closer, err := relaycommon.NewOutboundJSONBody(jsonData)
		if err != nil {
			return nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}
		defer closer.Close()
		info.UpstreamRequestBodySize = size
		requestBody = bodyReader
	}

	resp, err := adaptor.DoRequest(c, info, requestBody)
	if err != nil {
		return nil, nil, types.NewOpenAIError(err, types.ErrorCodeDoRequestFailed, http.StatusInternalServerError)
	}
	httpResp, ok := resp.(*http.Response)
	if !ok || httpResp == nil {
		return nil, nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	statusCodeMappingStr := c.GetString("status_code_mapping")
	if httpResp.StatusCode != http.StatusOK {
		newAPIError := service.RelayErrorHandler(c.Request.Context(), httpResp, false)
		service.ResetStatusCode(newAPIError, statusCodeMappingStr)
		return nil, nil, newAPIError
	}
	usageAny, newAPIError := adaptor.DoResponse(c, httpResp, info)
	if newAPIError != nil {
		service.ResetStatusCode(newAPIError, statusCodeMappingStr)
		return nil, nil, newAPIError
	}
	usage, _ := usageAny.(*dto.Usage)
	if usage == nil {
		usage = &dto.Usage{}
	}
	finalizeInternalImageBilling(c, info, request, usage)

	var imageResp dto.ImageResponse
	if err := common.Unmarshal(recorder.Body.Bytes(), &imageResp); err != nil {
		return nil, nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	return &imageResp, usage, nil
}

func finalizeInternalImageBilling(c *gin.Context, info *relaycommon.RelayInfo, request *dto.ImageRequest, usage *dto.Usage) {
	if usage == nil {
		usage = &dto.Usage{}
	}
	imageN := uint(1)
	if request.N != nil {
		imageN = *request.N
	}
	if info.PriceData.UsePrice {
		if _, hasN := info.PriceData.OtherRatios["n"]; !hasN {
			info.PriceData.AddOtherRatio("n", float64(imageN))
		}
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = 1
	}
	if usage.PromptTokens == 0 {
		usage.PromptTokens = 1
	}
	quality := request.Quality
	if quality == "" {
		quality = "standard"
	}
	logContent := make([]string, 0, 3)
	if request.Size != "" {
		logContent = append(logContent, fmt.Sprintf("大小 %s", request.Size))
	}
	if quality != "" {
		logContent = append(logContent, fmt.Sprintf("品质 %s", quality))
	}
	if imageN > 0 {
		logContent = append(logContent, fmt.Sprintf("生成数量 %d", imageN))
	}
	service.PostTextConsumeQuota(c, info, usage, logContent)
}

func selectInternalChannel(c *gin.Context, info *relaycommon.RelayInfo, retryParam *service.RetryParam) (*model.Channel, *types.NewAPIError) {
	channelModel, selectGroup, err := service.CacheGetRandomSatisfiedChannel(retryParam)
	info.PriceData.GroupRatioInfo = helper.HandleGroupRatio(c, info)
	if err != nil {
		return nil, types.NewError(fmt.Errorf("获取分组 %s 下模型 %s 的可用渠道失败（server tool retry）: %s", selectGroup, info.OriginModelName, err.Error()), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
	}
	if channelModel == nil {
		return nil, types.NewError(fmt.Errorf("分组 %s 下模型 %s 的可用渠道不存在（server tool retry）", selectGroup, info.OriginModelName), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
	}
	if newAPIError := middleware.SetupContextForSelectedChannel(c, channelModel, info.OriginModelName); newAPIError != nil {
		return nil, newAPIError
	}
	return channelModel, nil
}

func processInternalChannelError(c *gin.Context, channelError types.ChannelError, err *types.NewAPIError) {
	logger.LogError(c, fmt.Sprintf("server tool channel error (channel #%d, status code: %d): %s", channelError.ChannelId, err.StatusCode, common.LocalLogPreview(err.Error())))
	if service.ShouldDisableChannel(err) && channelError.AutoBan {
		service.DisableChannel(channelError, err.ErrorWithStatusCode())
	}
}

func isFatalServerToolImageError(err *types.NewAPIError) bool {
	if err == nil {
		return false
	}
	if types.IsChannelError(err) {
		return true
	}
	switch err.GetErrorCode() {
	case types.ErrorCodeInsufficientUserQuota,
		types.ErrorCodePreConsumeTokenQuotaFailed,
		types.ErrorCodeGetChannelFailed,
		types.ErrorCodeChannelNoAvailableKey,
		types.ErrorCodeInvalidApiType,
		types.ErrorCodeModelPriceError:
		return true
	default:
		return false
	}
}

func addServerToolUsedChannel(c *gin.Context, channelId int) {
	useChannel := c.GetStringSlice("use_channel")
	useChannel = append(useChannel, fmt.Sprintf("%d", channelId))
	c.Set("use_channel", useChannel)
}

func shouldRetryServerTool(c *gin.Context, openaiErr *types.NewAPIError, retryTimes int) bool {
	if openaiErr == nil {
		return false
	}
	if service.ShouldSkipRetryAfterChannelAffinityFailure(c) {
		return false
	}
	if types.IsChannelError(openaiErr) {
		return true
	}
	if types.IsSkipRetryError(openaiErr) {
		return false
	}
	if retryTimes <= 0 {
		return false
	}
	if _, ok := c.Get("specific_channel_id"); ok {
		return false
	}
	code := openaiErr.StatusCode
	if code >= 200 && code < 300 {
		return false
	}
	if code < 100 || code > 599 {
		return true
	}
	if operation_setting.IsAlwaysSkipRetryCode(openaiErr.GetErrorCode()) {
		return false
	}
	return operation_setting.ShouldRetryByStatusCode(code)
}

func splitServerToolCalls(resp *dto.OpenAITextResponse) ([]dto.ToolCallRequest, []dto.ToolCallRequest) {
	if resp == nil || len(resp.Choices) == 0 {
		return nil, nil
	}
	toolCalls := resp.Choices[0].Message.ParseToolCalls()
	serverCalls := make([]dto.ToolCallRequest, 0, len(toolCalls))
	userCalls := make([]dto.ToolCallRequest, 0, len(toolCalls))
	for _, call := range toolCalls {
		if servertools.IsServerFunctionName(call.Function.Name) {
			serverCalls = append(serverCalls, call)
		} else {
			userCalls = append(userCalls, call)
		}
	}
	return serverCalls, userCalls
}

func addUsage(dst *dto.Usage, src *dto.Usage) {
	if dst == nil || src == nil {
		return
	}
	dst.PromptTokens += src.PromptTokens
	dst.CompletionTokens += src.CompletionTokens
	dst.TotalTokens += src.TotalTokens
	dst.PromptTokensDetails.CachedTokens += src.PromptTokensDetails.CachedTokens
	dst.PromptTokensDetails.CachedCreationTokens += src.PromptTokensDetails.CachedCreationTokens
	dst.PromptTokensDetails.TextTokens += src.PromptTokensDetails.TextTokens
	dst.PromptTokensDetails.AudioTokens += src.PromptTokensDetails.AudioTokens
	dst.PromptTokensDetails.ImageTokens += src.PromptTokensDetails.ImageTokens
	dst.CompletionTokenDetails.TextTokens += src.CompletionTokenDetails.TextTokens
	dst.CompletionTokenDetails.AudioTokens += src.CompletionTokenDetails.AudioTokens
	dst.CompletionTokenDetails.ImageTokens += src.CompletionTokenDetails.ImageTokens
	dst.CompletionTokenDetails.ReasoningTokens += src.CompletionTokenDetails.ReasoningTokens
	dst.InputTokens += src.InputTokens
	dst.OutputTokens += src.OutputTokens
	if src.InputTokensDetails != nil {
		if dst.InputTokensDetails == nil {
			dst.InputTokensDetails = &dto.InputTokenDetails{}
		}
		dst.InputTokensDetails.CachedTokens += src.InputTokensDetails.CachedTokens
		dst.InputTokensDetails.CachedCreationTokens += src.InputTokensDetails.CachedCreationTokens
		dst.InputTokensDetails.TextTokens += src.InputTokensDetails.TextTokens
		dst.InputTokensDetails.AudioTokens += src.InputTokensDetails.AudioTokens
		dst.InputTokensDetails.ImageTokens += src.InputTokensDetails.ImageTokens
	}
	if src.UsageSemantic != "" {
		dst.UsageSemantic = src.UsageSemantic
	}
	if src.UsageSource != "" {
		dst.UsageSource = src.UsageSource
	}
}

func responseBodyWithUsage(resp *dto.OpenAITextResponse, usage *dto.Usage) ([]byte, error) {
	if resp == nil {
		return nil, fmt.Errorf("response is nil")
	}
	if usage != nil {
		resp.Usage = *usage
	}
	return common.Marshal(resp)
}

func writeCapturedResponse(c *gin.Context, captured capturedRelayResponse, body []byte) {
	statusCode := captured.statusCode
	if statusCode == 0 {
		statusCode = http.StatusOK
	}
	contentType := captured.header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json"
	}
	c.Data(statusCode, contentType, body)
}

func newCapturedGinContext(parent *gin.Context, path string) (*gin.Context, *httptest.ResponseRecorder) {
	recorder := httptest.NewRecorder()
	child, _ := gin.CreateTestContext(recorder)
	if parent != nil && parent.Request != nil {
		child.Request = parent.Request.Clone(parent.Request.Context())
		child.Keys = cloneGinKeys(parent.Keys)
		child.Params = parent.Params
	} else if parent != nil {
		child.Keys = cloneGinKeys(parent.Keys)
		child.Params = parent.Params
	}
	if child.Request == nil {
		child.Request = &http.Request{Header: make(http.Header)}
	}
	if child.Request.Header == nil {
		child.Request.Header = make(http.Header)
	}
	if path != "" {
		child.Request.URL = &url.URL{Path: path}
	}
	return child, recorder
}

func cloneGinKeys(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for key, value := range in {
		switch typed := value.(type) {
		case []string:
			out[key] = append([]string(nil), typed...)
		default:
			out[key] = value
		}
	}
	return out
}

func imageURLFromResponse(resp *dto.ImageResponse, args servertools.ImageArguments) (string, error) {
	if resp == nil || len(resp.Data) == 0 {
		return "", fmt.Errorf("image generation response has no image data")
	}
	first := resp.Data[0]
	if strings.TrimSpace(first.Url) != "" {
		return strings.TrimSpace(first.Url), nil
	}
	if strings.TrimSpace(first.B64Json) == "" {
		return "", fmt.Errorf("image generation response has no url or b64_json")
	}
	format := "png"
	if len(args.OutputFormat) > 0 {
		var requested string
		if err := common.Unmarshal(args.OutputFormat, &requested); err == nil && strings.TrimSpace(requested) != "" {
			format = strings.TrimSpace(requested)
		}
	}
	return fmt.Sprintf("data:image/%s;base64,%s", format, strings.TrimSpace(first.B64Json)), nil
}

func quotaFromUsageAndRelayInfo(c *gin.Context, info *relaycommon.RelayInfo, usage *dto.Usage) int {
	if info == nil || usage == nil {
		return 0
	}
	if info.Billing != nil {
		return info.Billing.GetPreConsumedQuota()
	}
	return info.FinalPreConsumedQuota
}
