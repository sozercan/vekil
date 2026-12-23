package proxy

type responsesToolItemRole uint8

const (
	responsesToolItemNone responsesToolItemRole = iota
	responsesToolItemCall
	responsesToolItemOutput
)

type responsesToolItemKind struct {
	role           responsesToolItemRole
	awaitsOutput   bool
	itemIDPairable bool
}

var responsesToolItemKinds = map[string]responsesToolItemKind{
	"function_call":        {role: responsesToolItemCall, awaitsOutput: true, itemIDPairable: true},
	"custom_tool_call":     {role: responsesToolItemCall, awaitsOutput: true},
	"computer_call":        {role: responsesToolItemCall, awaitsOutput: true, itemIDPairable: true},
	"local_shell_call":     {role: responsesToolItemCall, awaitsOutput: true, itemIDPairable: true},
	"shell_call":           {role: responsesToolItemCall, awaitsOutput: true},
	"apply_patch_call":     {role: responsesToolItemCall, awaitsOutput: true},
	"tool_search_call":     {role: responsesToolItemCall, awaitsOutput: true},
	"mcp_approval_request": {role: responsesToolItemCall, awaitsOutput: true, itemIDPairable: true},

	"mcp_call":              {role: responsesToolItemCall},
	"mcp_list_tools":        {role: responsesToolItemCall},
	"code_interpreter_call": {role: responsesToolItemCall},
	"file_search_call":      {role: responsesToolItemCall},
	"image_generation_call": {role: responsesToolItemCall},
	"web_search_call":       {role: responsesToolItemCall},

	"function_call_output":    {role: responsesToolItemOutput},
	"custom_tool_call_output": {role: responsesToolItemOutput},
	"computer_call_output":    {role: responsesToolItemOutput},
	"local_shell_call_output": {role: responsesToolItemOutput},
	"shell_call_output":       {role: responsesToolItemOutput},
	"apply_patch_call_output": {role: responsesToolItemOutput},
	"tool_search_output":      {role: responsesToolItemOutput},
	"mcp_approval_response":   {role: responsesToolItemOutput},
}
