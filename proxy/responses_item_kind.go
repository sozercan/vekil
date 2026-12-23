package proxy

const (
	responsesToolCall = 1 << iota
	responsesToolOutput
	responsesToolAwaitsOutput
	responsesToolPairsByItemID
)

var responsesToolItemKinds = map[string]int{
	"function_call":           responsesToolCall | responsesToolAwaitsOutput | responsesToolPairsByItemID,
	"computer_call":           responsesToolCall | responsesToolAwaitsOutput | responsesToolPairsByItemID,
	"local_shell_call":        responsesToolCall | responsesToolAwaitsOutput | responsesToolPairsByItemID,
	"mcp_approval_request":    responsesToolCall | responsesToolAwaitsOutput | responsesToolPairsByItemID,
	"custom_tool_call":        responsesToolCall | responsesToolAwaitsOutput,
	"shell_call":              responsesToolCall | responsesToolAwaitsOutput,
	"apply_patch_call":        responsesToolCall | responsesToolAwaitsOutput,
	"tool_search_call":        responsesToolCall | responsesToolAwaitsOutput,
	"mcp_call":                responsesToolCall,
	"mcp_list_tools":          responsesToolCall,
	"code_interpreter_call":   responsesToolCall,
	"file_search_call":        responsesToolCall,
	"image_generation_call":   responsesToolCall,
	"web_search_call":         responsesToolCall,
	"function_call_output":    responsesToolOutput,
	"custom_tool_call_output": responsesToolOutput,
	"computer_call_output":    responsesToolOutput,
	"local_shell_call_output": responsesToolOutput,
	"shell_call_output":       responsesToolOutput,
	"apply_patch_call_output": responsesToolOutput,
	"tool_search_output":      responsesToolOutput,
	"mcp_approval_response":   responsesToolOutput,
}
