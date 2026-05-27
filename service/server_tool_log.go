package service

import "github.com/gin-gonic/gin"

const (
	ContextKeyServerToolCalls           = "server_tool_calls"
	ContextKeyServerToolParentRequestID = "server_tool_parent_request_id"
	ContextKeyServerToolType            = "server_tool_type"
	ContextKeyServerToolCallID          = "server_tool_call_id"
)

func AppendServerToolCallLog(ctx *gin.Context, item map[string]any) {
	if ctx == nil || item == nil {
		return
	}
	var calls []map[string]any
	if existing, ok := ctx.Get(ContextKeyServerToolCalls); ok {
		if typed, ok := existing.([]map[string]any); ok {
			calls = typed
		}
	}
	calls = append(calls, item)
	ctx.Set(ContextKeyServerToolCalls, calls)
}

func InjectServerToolLogInfo(ctx *gin.Context, other map[string]interface{}) {
	if ctx == nil || other == nil {
		return
	}
	if existing, ok := ctx.Get(ContextKeyServerToolCalls); ok {
		if calls, ok := existing.([]map[string]any); ok && len(calls) > 0 {
			other["server_tool_calls"] = calls
			use := make(map[string]int)
			for _, call := range calls {
				toolType, _ := call["type"].(string)
				if toolType == "" {
					continue
				}
				if toolType == "newAPI:image_generation" {
					use["image_generation_requests"]++
					continue
				}
				use[toolType]++
			}
			other["server_tool_use"] = use
		}
	}
	if parentRequestID := ctx.GetString(ContextKeyServerToolParentRequestID); parentRequestID != "" {
		other["server_tool_parent_request_id"] = parentRequestID
	}
	if toolType := ctx.GetString(ContextKeyServerToolType); toolType != "" {
		other["server_tool_type"] = toolType
	}
	if callID := ctx.GetString(ContextKeyServerToolCallID); callID != "" {
		other["server_tool_call_id"] = callID
	}
}
