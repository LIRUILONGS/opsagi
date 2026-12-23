package tools

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"opsagi/pkg/database/knowledge/limits"
	"opsagi/pkg/graph/model"
)

// FileOp is a type alias (not a distinct type) for String: it shares the
// exact same lenient UnmarshalJSON, so every FileOp value - including the
// ReadFile/WriteFile/EditFile constants below - automatically benefits from
// the quote-unwrapping behaviour documented on String, with zero changes
// needed at any existing call site (switches, comparisons, assignments)
// elsewhere in the codebase.
type FileOp = String

const (
	ReadFile  FileOp = "read_file"
	WriteFile FileOp = "write_file"
	EditFile  FileOp = "edit_file"
)

// FileAction's field descriptions are layered on purpose, each one adding
// only what the level above doesn't already say: the tool description (see
// registry.go) gives the read/write/edit decision; Action's enum values name
// which payload field each one consumes; Content/Diff each spec out the
// format of their own payload. Path/Message never vary by action, so they're
// described once, action-agnostically.
type FileAction struct {
	Action  FileOp `json:"action" jsonschema:"required,type=string,enum=read_file,enum=write_file,enum=edit_file" jsonschema_description:"'read_file' reads the file (no other field needed). 'write_file' overwrites it with 'content' (the whole file). 'edit_file' applies the patch in 'diff' (existing content elsewhere is untouched)."`
	Content string `json:"content,omitempty" jsonschema_description:"write_file only: the complete new file content (not a diff, not a partial update)."`
	Diff    String `json:"diff,omitempty" jsonschema:"type=string" jsonschema_description:"edit_file only: unified-diff hunk(s) - '@@ -old +new @@' header, then ' '/'-'/'+' lines. Always keep at least one unchanged context line so the location is unambiguous; context/removed lines must match the file's current content verbatim (read_file first). Header line numbers are only a hint - the line text is what must match."`
	Path    String `json:"path" jsonschema:"required,type=string" jsonschema_description:"Absolute path to the file, taken literally. This field is not run through a shell, so command substitutions, variables and globs would become part of the filename - resolve them with the terminal tool first and pass the result."`
	Message string `json:"message" jsonschema:"required,title=File action message" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary describing what you are reading, writing, or editing and why. Written in the engagement language declared by your system prompt."`
}

// BrowserAction is a type alias for String - see the FileOp comment above.
type BrowserAction = String

const (
	Markdown BrowserAction = "markdown"
	HTML     BrowserAction = "html"
	Links    BrowserAction = "links"
)

type Browser struct {
	Url     string        `json:"url" jsonschema:"required" jsonschema_description:"URL to open in the browser"`
	Action  BrowserAction `json:"action" jsonschema:"required,type=string,enum=markdown,enum=html,enum=links" jsonschema_description:"Action to perform in the browser. 'markdown' - Returns the content of the page in markdown format. 'html' - Returns the content of the page in html format. 'links' - Get the list of all URLs on the page to be used in later calls (e.g., open search results after the initial search lookup)."`
	Message string        `json:"message" jsonschema:"required,title=Browser action message" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary describing what content you are fetching, in which format, and why. Written in the engagement language declared by your system prompt."`
}

type SubtaskInfo struct {
	Title       string `json:"title" jsonschema:"required,title=Subtask title" jsonschema_description:"计划条目——这条子任务要验证哪条假设，一句话动宾结构。用系统提示声明的语言书写。"`
	Description string `json:"description" jsonschema:"required,title=Subtask to complete" jsonschema_description:"计划条目——假设、验证方式、期望信号与排除条件。写清“如果 X 成立，则 Y 处应能观察到 Z”，不要只写动作。"`
	// AssignedTo and ExpectedSignal are what make the plan machine-readable: the
	// record keeps them apart from the prose, so a later reader can group work by
	// specialist and check a finding against what the plan promised to look for.
	Mode           string `json:"mode" jsonschema:"required,type=string" jsonschema_description:"这条子任务属于哪条链路：diagnosis=故障定位，optimization=性能优化。它决定执行者最后用哪个出口收尾，必须选一个，不能留空。"`
	AssignedTo     string `json:"assigned_to" jsonschema:"required,title=Assigned specialist" jsonschema_description:"必填。按证据面指定执行者：commander / triage / log_analyst / metrics_analyst / change_analyst。日志归 log_analyst，指标归 metrics_analyst，变更归 change_analyst，影响面归 triage，跨证据综合归 commander。"`
	ExpectedSignal string `json:"expected_signal,omitempty" jsonschema:"title=Expected signal" jsonschema_description:"如果假设成立，具体应看到什么：一条日志模板、一个指标形态、一个容器状态。写不出期望信号的假设不要提交。"`
}

type SubtaskList struct {
	Subtasks SubtaskInfos `json:"subtasks" jsonschema:"required,title=Subtasks to complete" jsonschema_description:"按信息量排序的假设列表，每条都是可证伪的（见 SubtaskInfo）。用系统提示声明的语言书写。"`
	Message  string       `json:"message" jsonschema:"required,title=Subtask generation result" jsonschema_description:"计划说明——一句话交代这份计划打算先排除什么、为什么这样排序。用系统提示声明的语言书写。"`
}

// FillMissingModes infers the chain for entries that omitted it. The generator
// gets one attempt, and the flow type is already a stronger statement of intent
// than the plan: refusing an otherwise complete plan over one missing enum
// turns a usable answer into no plan at all.
func (sl *SubtaskList) FillMissingModes(defaultMode string) {
	if defaultMode != PlanModeDiagnosis && defaultMode != PlanModeOptimization {
		defaultMode = PlanModeDiagnosis
	}

	mode := defaultMode
	for _, subtask := range sl.Subtasks {
		if subtask.Mode == PlanModeDiagnosis || subtask.Mode == PlanModeOptimization {
			mode = subtask.Mode
			break
		}
	}
	for i := range sl.Subtasks {
		if strings.TrimSpace(sl.Subtasks[i].Mode) == "" {
			sl.Subtasks[i].Mode = mode
		}
	}
}

// SubtaskOperationType defines the type of operation to perform on a subtask.
// It is a type alias for String - see the FileOp comment above.
type SubtaskOperationType = String

const (
	SubtaskOpAdd     SubtaskOperationType = "add"
	SubtaskOpRemove  SubtaskOperationType = "remove"
	SubtaskOpModify  SubtaskOperationType = "modify"
	SubtaskOpReorder SubtaskOperationType = "reorder"
)

// SubtaskOperation defines a single operation on the subtask list for delta-based refinement
type SubtaskOperation struct {
	Op             SubtaskOperationType `json:"op" jsonschema:"required,type=string,enum=add,enum=remove,enum=modify,enum=reorder" jsonschema_description:"操作类型：add 新增、remove 删除、modify 修改标题与描述、reorder 调整顺序"`
	ID             *int64               `json:"id,omitempty" jsonschema:"title=Subtask ID" jsonschema_description:"已存在的子任务 ID（remove/modify/reorder 必填）"`
	AfterID        *int64               `json:"after_id,omitempty" jsonschema:"title=Insert after ID" jsonschema_description:"add/reorder：插到这条子任务之后（null/0 表示插到最前）"`
	Title          string               `json:"title,omitempty" jsonschema:"title=New title" jsonschema_description:"计划条目——新的子任务标题（add 必填，modify 选填）。用系统提示声明的语言书写。"`
	Description    string               `json:"description,omitempty" jsonschema:"title=New description" jsonschema_description:"计划条目——新的子任务描述（add 必填，modify 选填）。用系统提示声明的语言书写。"`
	Mode           string               `json:"mode,omitempty" jsonschema:"type=string" jsonschema_description:"新增子任务属于哪条链路：diagnosis / optimization。与现有计划保持一致。"`
	AssignedTo     string               `json:"assigned_to,omitempty" jsonschema:"title=Assigned specialist" jsonschema_description:"建议由谁执行：commander / triage / log_analyst / metrics_analyst / change_analyst。"`
	ExpectedSignal string               `json:"expected_signal,omitempty" jsonschema:"title=Expected signal" jsonschema_description:"如果假设成立，具体应看到什么。"`
}

type SubtaskInfoPatch struct {
	ID int64 `json:"id,omitempty" jsonschema:"title=Subtask ID" jsonschema_description:"ID of the subtask (populated by the system for existing subtasks)"`
	SubtaskInfo
}

// SubtaskPatch is the delta-based refinement output for modifying subtask lists
type SubtaskPatch struct {
	Operations SubtaskOperations `json:"operations" jsonschema:"required" jsonschema_description:"List of operations to apply to the current subtask list. Empty array means no changes needed. Each operation's title/description, when present, is an engagement-log plan entry (see operations)."`
	Message    string            `json:"message" jsonschema:"required,title=Refinement summary" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary on the changes made and the justification for the modifications. Written in the engagement language declared by your system prompt."`
}

type TaskResult struct {
	// Success is a pointer so an omitted field is distinguishable from false.
	// For report_result it describes delivery of the closing report, not the
	// diagnostic confidence or whether remediation succeeded. A model that
	// leaves it out must be asked again rather than have an outcome assumed.
	Success *Bool  `json:"success" jsonschema:"title=Report delivery status,type=boolean" jsonschema_description:"True when the closing report has been delivered in full and the task can be wrapped up. This is report delivery status, NOT diagnostic confidence or whether a proposed fix was verified or executed. If the root cause is unverified, evidence is incomplete, or remediation was not executed, still set success=true and state that gap in result and message; never encode unverified as success=false. Use false only when no usable closing report can be delivered."`
	Result  string `json:"result" jsonschema:"required,title=Task result description" jsonschema_description:"Engagement-log closing entry — the complete report text the operator will read, including conclusion, evidence, impact, and any unverified or failure semantics. Written in the engagement language declared by your system prompt."`
	Message string `json:"message" jsonschema:"required,title=Task result message" jsonschema_description:"Engagement-log closing summary — a concise 1-2 sentence recap of the delivered report and its diagnostic/unverified outcome. Written in the engagement language declared by your system prompt."`
}

const (
	toolCallFieldEnd     = `</parameter>`
	toolCallMessageStart = `<parameter name="message">`
	toolCallFieldStart   = `<parameter name=`
)

// splitLeakedMessage recovers a message a model wrote inside the result after closing the field as markup.
// The message tag must follow the closing tag with only whitespace between them; anything else is a quotation.
func splitLeakedMessage(result, message string) (string, string) {
	if message != "" {
		return result, message
	}

	end := strings.Index(result, toolCallFieldEnd)
	if end < 0 {
		return result, message
	}

	rest := result[end+len(toolCallFieldEnd):]
	start := strings.Index(rest, toolCallMessageStart)
	if start < 0 || strings.TrimSpace(rest[:start]) != "" {
		return result, message
	}

	return strings.TrimRight(result[:end], " \t\r\n"), strings.TrimSpace(rest[start+len(toolCallMessageStart):])
}

func (t *TaskResult) UnmarshalJSON(data []byte) error {
	type plain TaskResult

	var parsed plain
	if err := json.Unmarshal(data, &parsed); err != nil {
		return err
	}

	*t = TaskResult(parsed)
	t.Result, t.Message = splitLeakedMessage(t.Result, t.Message)

	return nil
}

func (d *Done) UnmarshalJSON(data []byte) error {
	type plain Done

	var parsed plain
	if err := json.Unmarshal(data, &parsed); err != nil {
		return err
	}

	*d = Done(parsed)
	d.Result, d.Message = splitLeakedMessage(d.Result, d.Message)

	return nil
}

func (s *SearchResult) UnmarshalJSON(data []byte) error {
	type plain SearchResult

	var parsed plain
	if err := json.Unmarshal(data, &parsed); err != nil {
		return err
	}

	*s = SearchResult(parsed)
	s.Result, s.Message = splitLeakedMessage(s.Result, s.Message)

	return nil
}

type AskUser struct {
	Message string `json:"message" jsonschema:"required,title=Question for user" jsonschema_description:"Engagement-log entry — clarification question or any other information addressed to the engagement coordinator. Written in the engagement language declared by your system prompt."`
}

// UnattendedAnswer is the ask tool's reply when no operator can answer: the chain
// keeps going on the evidence it already has instead of parking for a reply that
// will never arrive.
const UnattendedAnswer = "无人值守：现在没有人能回答这个问题。请基于已经取到的证据继续推进；必须由人执行的动作写进 record_finding 与报告，把 needs_human 置为 true，并照常用 diagnosis（性能任务用 optimization_result）收口，不要直接结束。"

type Done struct {
	// Success is a pointer for the reason TaskResult.Success is.
	Success *Bool  `json:"success" jsonschema:"title=Execution result,type=boolean" jsonschema_description:"True if the subtask was executed successfully and its objective was reached"`
	Result  string `json:"result" jsonschema:"required,title=Subtask result description" jsonschema_description:"Engagement-log closing entry — fully detailed write-up of the subtask outcome (what was achieved or why it failed). Written in the engagement language declared by your system prompt."`
	Message string `json:"message" jsonschema:"required,title=Subtask result message" jsonschema_description:"Engagement-log closing summary — a concise 1-2 sentence recap of the subtask outcome. Written in the engagement language declared by your system prompt."`
}

type TerminalAction struct {
	Input   string `json:"input" jsonschema:"required" jsonschema_description:"Command to be run in the docker container terminal according to the command-execution rules"`
	Cwd     string `json:"cwd" jsonschema:"required" jsonschema_description:"Custom current working directory to execute the command in, or the default directory if not specified"`
	Detach  Bool   `json:"detach" jsonschema:"required,type=boolean" jsonschema_description:"Set to true for INTERACTIVE or LONG-RUNNING commands: shells (msfconsole, bash, python), listeners (nc -lvnp, socat TCP-LISTEN), servers (python -m http.server, php -S), monitors (tcpdump, tail -f). These commands expect user input or run indefinitely. When true: command runs in background, you get immediate confirmation, no stdout/stderr captured. When false: command must complete within timeout and return output. For quick batch commands (nmap, curl, ls) use false"`
	Timeout Int64  `json:"timeout" jsonschema:"required,type=integer" jsonschema_description:"Execution time limit in seconds. Use 0 value to apply the configured server default timeout. Explicit positive values are accepted up to 10800 seconds (3 hours); any value outside the 1–10800 range or non-positive is replaced by the server default. For batch commands that may run long, use the 'timeout' shell utility INSIDE your command to ensure clean completion with full output: 'timeout 55 nmap -sV target' (set 5-10 seconds less than this parameter). For interactive/long-running commands, use detach=true instead of relying solely on timeout"`
	Message string `json:"message" jsonschema:"required,title=Terminal command message" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary explaining what you intend to achieve by running this command. Written in the engagement language declared by your system prompt."`
}

type SearchAction struct {
	Query      string `json:"query" jsonschema:"required" jsonschema_description:"Technical-channel payload — query for the specific search engine (google, duckduckgo, tavily, traversaal, perplexity, serper, etc.). ALWAYS written in English regardless of the engagement language: internet sources are predominantly indexed in English and non-English queries return poor or empty results. Short and exact queries return better results."`
	MaxResults Int64  `json:"max_results" jsonschema:"required,type=integer" jsonschema_description:"Maximum number of results to return (minimum 1; maximum 10; default 5)"`
	Message    string `json:"message" jsonschema:"required,title=Search query message" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary explaining the expected result and how it advances the goal. Written in the engagement language declared by your system prompt."`
}

type SearchResult struct {
	Result  string `json:"result" jsonschema:"required,title=Search result" jsonschema_description:"Technical-channel payload — fully detailed search report (or error explanation) returned to the calling agent for further reasoning. Always written in English; never translated."`
	Message string `json:"message" jsonschema:"required,title=Search result message" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary with a short summary of the result. Written in the engagement language declared by your system prompt."`
}

type SploitusAction struct {
	Query       string `json:"query" jsonschema:"required" jsonschema_description:"Technical-channel payload — search query for Sploitus (e.g. 'ssh', 'apache 2.4', 'CVE-2021-44228'). ALWAYS written in English; the Sploitus index is English-only. Short and precise queries return the best results."`
	ExploitType String `json:"exploit_type,omitempty" jsonschema:"type=string,enum=exploits,enum=tools" jsonschema_description:"What to search for: 'exploits' (default) for exploit code and PoCs, 'tools' for offensive security tools"`
	Sort        String `json:"sort,omitempty" jsonschema:"type=string,enum=default,enum=date,enum=score" jsonschema_description:"Result ordering: 'default' (relevance), 'date' (newest first), 'score' (highest CVSS first)"`
	MaxResults  Int64  `json:"max_results" jsonschema:"required,type=integer" jsonschema_description:"Maximum number of results to return (minimum 1; maximum 25; default 10)"`
	Message     string `json:"message" jsonschema:"required,title=Search query message" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary explaining the expected result and how it advances the goal. Written in the engagement language declared by your system prompt."`
}

// WebSearchAction is the LLM-facing schema for the unified web_search tool. The agent
// supplies a query and an intent `mode`; web_search selects the concrete engine,
// retries transient failures, and falls back across providers automatically.
type WebSearchAction struct {
	Query       string `json:"query" jsonschema:"required" jsonschema_description:"Technical-channel payload — the search query. ALWAYS written in English regardless of the engagement language: internet sources and the underlying engines are indexed in English and non-English queries return poor or empty results. Keep it short and keyword-focused."`
	Mode        String `json:"mode,omitempty" jsonschema:"type=string,enum=links,enum=answer,enum=research,enum=exploit" jsonschema_description:"What you need back (default 'answer'). 'links' — a list of source links with snippets (fastest/cheapest). 'answer' — a synthesized answer over live sources. 'research' — deep multi-source analysis with reasoning (most thorough). 'exploit' — exploit code, PoCs, and offensive tools. web_search picks the concrete engine for you and falls back automatically; you do NOT name an engine."`
	MaxResults  Int64  `json:"max_results,omitempty" jsonschema:"type=integer" jsonschema_description:"Maximum number of results to return (1–25; default 5). Ignored by answer/research engines that return a single synthesized answer."`
	ExploitType String `json:"exploit_type,omitempty" jsonschema:"type=string,enum=exploits,enum=tools" jsonschema_description:"exploit mode only: 'exploits' (default) for exploit code and PoCs, 'tools' for offensive-security tools."`
	Sort        String `json:"sort,omitempty" jsonschema:"type=string,enum=default,enum=date,enum=score" jsonschema_description:"exploit mode only: result ordering — 'default' (relevance), 'date' (newest first), 'score' (highest CVSS first)."`
	Message     string `json:"message" jsonschema:"required,title=Search query message" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary explaining the expected result and how it advances the goal. Written in the engagement language declared by your system prompt."`
}

type GraphitiSearchAction struct {
	SearchType     String   `json:"search_type" jsonschema:"required,type=string,enum=temporal_window,enum=entity_relationships,enum=diverse_results,enum=episode_context,enum=successful_tools,enum=recent_context,enum=entity_by_label" jsonschema_description:"Type of search to perform: temporal_window (time-bounded search), entity_relationships (graph traversal from an entity), diverse_results (anti-redundancy search), episode_context (full agent reasoning and tool outputs), successful_tools (proven techniques), recent_context (latest findings), entity_by_label (type-specific entity search, REQUIRES node_labels)"`
	Query          string   `json:"query" jsonschema:"required" jsonschema_description:"Technical-channel payload — natural language query against the team's temporal knowledge graph. REQUIRED for EVERY search_type, including entity_relationships/entity_by_label: it re-ranks/filters the graph traversal, it is never optional just because center_node_uuid or node_labels is set. ALWAYS written in English regardless of the engagement language: the graph is indexed in English and shared across all engagements; non-English queries will fail to retrieve stored episodic memory."`
	MaxResults     *Int64   `json:"max_results,omitempty" jsonschema:"title=Maximum Results,type=integer" jsonschema_description:"Maximum number of results to return (default varies by search type)"`
	TimeStart      string   `json:"time_start,omitempty" jsonschema_description:"Start of time window (ISO 8601 format, required for temporal_window)"`
	TimeEnd        string   `json:"time_end,omitempty" jsonschema_description:"End of time window (ISO 8601 format, required for temporal_window)"`
	CenterNodeUUID string   `json:"center_node_uuid,omitempty" jsonschema_description:"REQUIRED for entity_relationships. Copy verbatim from the 'UUID:' field of an entity/community returned by an EARLIER graphiti_search call in this conversation (any search_type). NEVER invent one — not a flow/task ID, hostname, or title; if no prior result yielded a UUID, run recent_context/entity_by_label first"`
	MaxDepth       *Int64   `json:"max_depth,omitempty" jsonschema:"title=Maximum Depth,type=integer" jsonschema_description:"Maximum graph traversal depth (default: 2, max: 3, for entity_relationships)"`
	NodeLabels     []string `json:"node_labels,omitempty" jsonschema_description:"Filter to specific node types — EXACT taxonomy names, PascalCase singular (e.g., ['Host', 'Service', 'Vulnerability']). REQUIRED (non-empty) when search_type is entity_by_label; optional filter otherwise"`
	EdgeTypes      []string `json:"edge_types,omitempty" jsonschema_description:"Filter to specific relationship types — EXACT taxonomy names, UPPER_SNAKE_CASE (e.g., ['HAS_PORT', 'HAS_VULNERABILITY'])"`
	DiversityLevel String   `json:"diversity_level,omitempty" jsonschema:"type=string,enum=low,enum=medium,enum=high" jsonschema_description:"How much diversity to prioritize (default: medium, for diverse_results)"`
	MinMentions    *Int64   `json:"min_mentions,omitempty" jsonschema:"title=Minimum Mentions,type=integer" jsonschema_description:"Minimum episode mentions (default: 2, for successful_tools)"`
	RecencyWindow  String   `json:"recency_window,omitempty" jsonschema:"type=string,enum=1h,enum=6h,enum=24h,enum=7d" jsonschema_description:"How far back to search (default: 24h, for recent_context)"`
	Message        string   `json:"message" jsonschema:"required,title=Search message" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary summarizing the search query and expected results. Written in the engagement language declared by your system prompt."`
}

type SearchInMemoryAction struct {
	Questions Strings `json:"questions" jsonschema:"required,type=array,minItems=1,maxItems=5" jsonschema_description:"Technical-channel payload — 1 to 5 detailed, context-rich semantic queries against the team's long-term vector store. Must be a real JSON array of strings, e.g. [\"query 1\",\"query 2\"] - NOT a JSON-encoded string containing an array. ALWAYS written in English regardless of the engagement language: the store is indexed in English and shared across all engagements, so non-English queries will fail to retrieve relevant stored knowledge. Each query should provide context, intent, and specific details with descriptive phrases, synonyms, and related terms; multiple queries explore different semantic angles. Note: If TaskID or SubtaskID are provided, they will be used as strict filters in the search."`
	TaskID    *Int64  `json:"task_id,omitempty" jsonschema:"title=Task ID" jsonschema_description:"Optional. The Task ID to use as a strict filter, retrieving information specifically related to this task. Used to enhance relevance by narrowing down the search scope. Type: integer."`
	SubtaskID *Int64  `json:"subtask_id,omitempty" jsonschema:"title=Subtask ID" jsonschema_description:"Optional. The Subtask ID to use as a strict filter, retrieving information specifically related to this subtask. Helps in refining search results for increased relevancy. Type: integer."`
	Message   string  `json:"message" jsonschema:"required,title=Search-in-memory message" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary summarizing the queries or the information retrieval process. Written in the engagement language declared by your system prompt."`
}

type SearchGuideAction struct {
	Questions Strings   `json:"questions" jsonschema:"required,type=array,minItems=1,maxItems=5" jsonschema_description:"Technical-channel payload — 1 to 5 detailed, context-rich semantic queries for the team's guide vector store. Must be a real JSON array of strings, e.g. [\"query 1\",\"query 2\"] - NOT a JSON-encoded string containing an array. ALWAYS written in English regardless of the engagement language: the store is indexed in English and shared across all engagements, so non-English queries will fail to retrieve relevant guides. Each query should include scenario context, objectives, and specific intent. Note: The 'Type' field acts as a strict filter."`
	Type      GuideType `json:"type" jsonschema:"required,type=string,enum=install,enum=configure,enum=use,enum=pentest,enum=development,enum=other" jsonschema_description:"The specific type of guide you need. This required field acts as a strict filter to enhance the relevance of search results by narrowing down the scope to the specified guide type."`
	Message   string    `json:"message" jsonschema:"required,title=Guide search message" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary summarizing the queries and the type of guide needed. Written in the engagement language declared by your system prompt."`
}

type StoreGuideAction struct {
	Guide    string    `json:"guide" jsonschema:"required" jsonschema_description:"Technical-channel payload — ready guide in markdown format that will be stored in the team's vector store for future retrieval. ALWAYS written in English regardless of the engagement language: the store is indexed in English and shared across all engagements; non-English content becomes unreachable to future searches. Anonymize all sensitive data (IPs, domains, credentials, paths) using descriptive placeholders."`
	Question string    `json:"question" jsonschema:"required" jsonschema_description:"Technical-channel payload — question that was used to prepare this guide; co-indexed with the guide. Always written in English; never translated."`
	Type     GuideType `json:"type" jsonschema:"required,type=string,enum=install,enum=configure,enum=use,enum=pentest,enum=development,enum=other" jsonschema_description:"Type of the guide to store; it will be used as a hard filter for search"`
	Message  string    `json:"message" jsonschema:"required,title=Store guide message" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary summarizing the guide. Written in the engagement language declared by your system prompt."`
}

type SearchAnswerAction struct {
	Questions Strings    `json:"questions" jsonschema:"required,type=array,minItems=1,maxItems=5" jsonschema_description:"Technical-channel payload — 1 to 5 detailed, context-rich semantic queries for the team's answer vector store. Must be a real JSON array of strings, e.g. [\"query 1\",\"query 2\"] - NOT a JSON-encoded string containing an array. ALWAYS written in English regardless of the engagement language: the store is indexed in English and shared across all engagements, so non-English queries will fail to retrieve relevant answers. Each query should include the context, what you want to find, what you intend to do with the information, and why you need it. Note: The 'Type' field acts as a strict filter."`
	Type      AnswerType `json:"type" jsonschema:"required,type=string,enum=guide,enum=vulnerability,enum=code,enum=tool,enum=other" jsonschema_description:"The specific type of information or answer you are seeking. This required field acts as a strict filter to enhance the relevance of search results by narrowing down the scope to the specified type."`
	Message   string     `json:"message" jsonschema:"required,title=Answer search message" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary summarizing the queries and the type of answer needed. Written in the engagement language declared by your system prompt."`
}

type StoreAnswerAction struct {
	Answer   string     `json:"answer" jsonschema:"required" jsonschema_description:"Technical-channel payload — ready answer in markdown format that will be stored in the team's vector store for future retrieval. ALWAYS written in English regardless of the engagement language: the store is indexed in English and shared across all engagements; non-English content becomes unreachable to future searches. Anonymize all sensitive data (IPs, domains, credentials) using descriptive placeholders."`
	Question string     `json:"question" jsonschema:"required" jsonschema_description:"Technical-channel payload — question that was used to prepare this answer; co-indexed with the answer. Always written in English; never translated."`
	Type     AnswerType `json:"type" jsonschema:"required,type=string,enum=guide,enum=vulnerability,enum=code,enum=tool,enum=other" jsonschema_description:"Type of the search query and answer to store; it will be used as a hard filter for search"`
	Message  string     `json:"message" jsonschema:"required,title=Store answer message" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary summarizing the answer. Written in the engagement language declared by your system prompt."`
}

type SearchCodeAction struct {
	Questions Strings  `json:"questions" jsonschema:"required,type=array,minItems=1,maxItems=5" jsonschema_description:"Technical-channel payload — 1 to 5 detailed, context-rich semantic queries for the team's code vector store. Must be a real JSON array of strings, e.g. [\"query 1\",\"query 2\"] - NOT a JSON-encoded string containing an array. ALWAYS written in English regardless of the engagement language: the store is indexed in English and shared across all engagements, so non-English queries will fail to retrieve relevant code samples. Each query should include the context, what you intend to achieve with the code, and the functionality or content that should be included."`
	Lang      CodeLang `json:"lang" jsonschema:"required" jsonschema_description:"The programming language of the code samples you need. Use the standard markdown code block language name (e.g., 'python', 'bash', 'golang'). This required field narrows down the search to code samples in the desired language."`
	Message   string   `json:"message" jsonschema:"required,title=Code search message" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary summarizing the queries and the programming language of the code samples. Written in the engagement language declared by your system prompt."`
}

type StoreCodeAction struct {
	Code        string   `json:"code" jsonschema:"required" jsonschema_description:"Ready code sample that will be stored for future retrieval (raw source code, not a localized message). Anonymize all sensitive data (IPs, domains, credentials, API keys) using descriptive placeholders."`
	Question    string   `json:"question" jsonschema:"required" jsonschema_description:"Technical-channel payload — question that was used to prepare or to write this code; co-indexed with the code in the team's vector store. Always written in English; never translated."`
	Lang        CodeLang `json:"lang" jsonschema:"required" jsonschema_description:"Programming language of the code sample; use markdown code block language name like python or bash or golang etc."`
	Explanation string   `json:"explanation" jsonschema:"required" jsonschema_description:"Technical-channel payload — fully detailed explanation of the code sample (what it does, how it works, why it is useful, libraries/tools used). ALWAYS written in English; the explanation is co-indexed with the code in the team's vector store and shared across all engagements; non-English content becomes unreachable to future searches."`
	Description string   `json:"description" jsonschema:"required" jsonschema_description:"Technical-channel payload — short description of the code sample as a summary of the explanation; co-indexed in the team's vector store. Always written in English; never translated."`
	Message     string   `json:"message" jsonschema:"required,title=Store code message" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary summarizing the code sample. Written in the engagement language declared by your system prompt."`
}

// FlowStatusDetail controls the level of detail returned by get_flow_status.
// It is a type alias for String - see the FileOp comment above.
type FlowStatusDetail = String

const (
	FlowStatusDetailSummary  FlowStatusDetail = "summary"
	FlowStatusDetailTasks    FlowStatusDetail = "tasks"
	FlowStatusDetailSubtasks FlowStatusDetail = "subtasks"
	FlowStatusDetailRunning  FlowStatusDetail = "running"
	FlowStatusDetailPlanned  FlowStatusDetail = "planned"
)

// GetFlowStatusAction defines arguments for the get_flow_status tool.
type GetFlowStatusAction struct {
	Detail  FlowStatusDetail `json:"detail" jsonschema:"required,type=string,enum=summary,enum=tasks,enum=subtasks,enum=running,enum=planned" jsonschema_description:"Level of detail: 'summary' - flow health snapshot with status and counts; 'tasks' - all tasks with ID/status/title; 'subtasks' - all subtasks optionally filtered by task_id; 'running' - full Task→Subtask execution chain including task input and recent agent messages; 'planned' - only subtasks with status 'created' (not yet started), optionally filtered by task_id"`
	TaskID  *Int64           `json:"task_id,omitempty" jsonschema:"title=Task ID,type=integer" jsonschema_description:"Optional task ID filter. Applies to detail=subtasks and detail=planned to narrow results to a specific task."`
	Verbose Bool             `json:"verbose,omitempty" jsonschema:"type=boolean" jsonschema_description:"Set to true for deeper investigation: includes descriptions, inputs, results, and execution context per entry; shows up to 50 recent agent messages instead of 10."`
	Message string           `json:"message" jsonschema:"required,title=Status message" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary describing what status information you are requesting. Written in the engagement language declared by your system prompt."`
}

// StopFlowAction defines arguments for the stop_flow tool.
type StopFlowAction struct {
	Reason  string `json:"reason" jsonschema:"required" jsonschema_description:"Engagement-log entry — brief explanation of why the engagement is being halted; surfaced in the engagement record. Written in the engagement language declared by your system prompt."`
	Message string `json:"message" jsonschema:"required,title=Stop message" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary explaining that the automation is being stopped. Written in the engagement language declared by your system prompt."`
}

// SubmitFlowInputAction defines arguments for the submit_flow_input tool.
type SubmitFlowInputAction struct {
	Input   string `json:"input" jsonschema:"required" jsonschema_description:"Engagement-log entry submitted on behalf of the engagement coordinator into the running automation. If a subtask is waiting at an 'ask' checkpoint, this is delivered as the coordinator's answer and execution resumes. If the flow is waiting with no active subtask, this becomes the goal for a new task — include complete context, targets, and constraints because the generator will decompose it into subtasks without further clarification. Written in the engagement language declared by your system prompt so downstream agents and the engagement record stay consistent."`
	Message string `json:"message" jsonschema:"required,title=Input message" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary describing what is being submitted to the automation. Written in the engagement language declared by your system prompt."`
}

// WaitFlowCompletionAction defines arguments for the wait_flow_completion tool.
type WaitFlowCompletionAction struct {
	Timeout Int64  `json:"timeout" jsonschema:"required,type=integer" jsonschema_description:"How long to wait for the running automation task to finish, in seconds. Use 0 or a negative value to apply the default timeout of 60 seconds. Values above 3600 are capped at 3600 seconds (1 hour)."`
	Message string `json:"message" jsonschema:"required,title=Wait message" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary explaining why you are waiting for the automation to finish. Written in the engagement language declared by your system prompt."`
}

// PatchFlowSubtasksAction defines arguments for the patch_flow_subtasks tool.
type PatchFlowSubtasksAction struct {
	TaskID     int64             `json:"task_id" jsonschema:"required,type=integer" jsonschema_description:"ID of the task whose subtask plan to modify. Obtain this from get_flow_status with detail='tasks'."`
	Operations SubtaskOperations `json:"operations" jsonschema:"required" jsonschema_description:"Delta operations to apply: add (insert new subtask at a position), remove (delete by ID), modify (update title/description), reorder (move to different position). Empty array returns the current plan unchanged. Each operation's title/description, when present, is an engagement-log plan entry (see operations)."`
	Message    string            `json:"message" jsonschema:"required,title=Patch summary" jsonschema_description:"Engagement-log entry — a 1-2 short sentence running commentary describing what changes are being made to the plan. Written in the engagement language declared by your system prompt."`
}

// ValidateSubtaskPatch validates the operations in a SubtaskPatch
// Validate reports an omitted success flag. Decoding cannot: a missing JSON
// field leaves the zero value and returns no error, losing the explicit
// delivery outcome. The message names the field so the tool-call fixer can ask
// for it again.
func (tr TaskResult) Validate() error {
	if tr.Success == nil {
		return fmt.Errorf("success is required: state explicitly whether the closing report was delivered")
	}

	return nil
}

func (d Done) Validate() error {
	if d.Success == nil {
		return fmt.Errorf("success is required: state explicitly whether the objective was reached")
	}

	return nil
}

// PlanDescription is what the executing agent reads. The hypothesis fields are
// appended rather than folded into the prose so the model that writes the
// description cannot drop the signal the plan will be judged against.
func (i SubtaskInfo) PlanDescription(lang string) string {
	l := PlanLabelsFor(lang)
	description, existingSignal, existingOwner := splitTrailingPlanHints(i.Description, l)

	expectedSignal := strings.TrimSpace(i.ExpectedSignal)
	if expectedSignal == "" {
		expectedSignal = existingSignal
	}
	expectedSignal = ResolveExpectedSignal(expectedSignal, description, i.AssignedTo, i.Mode, lang)
	assignedTo := strings.TrimSpace(i.AssignedTo)
	if assignedTo == "" {
		assignedTo = existingOwner
	}

	lines := make([]string, 0, 3)
	if description != "" {
		lines = append(lines, description)
	}
	if expectedSignal != "" {
		lines = append(lines, l.ExpectedSignal+l.Sep+expectedSignal)
	}
	if assignedTo != "" {
		lines = append(lines, l.AssignedTo+l.Sep+assignedTo)
	}

	return strings.Join(lines, "\n\n")
}

// splitTrailingPlanHints removes the hint blocks that PlanDescription appends.
// Refiner prompts receive persisted descriptions and models echo them back when
// modifying an entry; without this, every refinement round appended another
// signal/owner block and the description grew without bound.
func splitTrailingPlanHints(description string, l planLabels) (string, string, string) {
	body := strings.TrimRight(description, " \t\r\n")
	var signal, owner string

	for {
		idx := strings.LastIndex(body, "\n\n")
		if idx < 0 {
			break
		}
		prefix, value, ok := matchPlanHintBlock(strings.TrimSpace(body[idx+2:]), l)
		if !ok {
			break
		}
		if prefix == l.ExpectedSignal+l.Sep && signal == "" {
			signal = value
		}
		if prefix == l.AssignedTo+l.Sep && owner == "" {
			owner = value
		}
		body = strings.TrimRight(body[:idx], " \t\r\n")
	}

	if prefix, value, ok := matchPlanHintBlock(strings.TrimSpace(body), l); ok {
		if prefix == l.ExpectedSignal+l.Sep && signal == "" {
			signal = value
		}
		if prefix == l.AssignedTo+l.Sep && owner == "" {
			owner = value
		}
		body = ""
	}

	return body, signal, owner
}

func matchPlanHintBlock(block string, l planLabels) (string, string, bool) {
	prefixes := []string{l.ExpectedSignal + l.Sep, l.AssignedTo + l.Sep}
	for _, prefix := range prefixes {
		if strings.HasPrefix(block, prefix) {
			return prefix, strings.TrimSpace(strings.TrimPrefix(block, prefix)), true
		}
	}

	return "", "", false
}

// ExpectedSignalHint recovers the expected-signal hint PlanDescription appends
// to a persisted description. Callers that do not know the engagement language
// still get the signal back: both label sets are recognised, and the hint block
// is only matched at the tail so prose mentioning the label is left alone.
func ExpectedSignalHint(description string) string {
	for _, l := range []planLabels{chinesePlanLabels, englishPlanLabels} {
		if _, signal, _ := splitTrailingPlanHints(description, l); signal != "" {
			return signal
		}
	}

	return ""
}

// InlineExpectedSignalHint recovers an expected-signal label the model wrote
// inside the description prose instead of the structured field. Only a label
// followed by a colon counts, so prose that merely mentions "期望信号" is left
// alone.
func InlineExpectedSignalHint(description string) string {
	lines := strings.Split(description, "\n")
	for i, rawLine := range lines {
		value, matched := inlineExpectedSignalFromLine(rawLine)
		if !matched {
			continue
		}
		if value != "" {
			return value
		}

		var parts []string
		for _, next := range lines[i+1:] {
			next = strings.TrimSpace(next)
			if next == "" {
				break
			}
			parts = append(parts, next)
		}
		if len(parts) > 0 {
			return strings.Join(parts, " ")
		}
	}

	return ""
}

func inlineExpectedSignalFromLine(line string) (string, bool) {
	text := trimInlinePlanLinePrefix(line)
	lower := strings.ToLower(text)

	bestIdx, bestLen := -1, 0
	for _, label := range []string{"期望信号", "expected_signal", "expected signal"} {
		idx := strings.Index(lower, label)
		if idx < 0 {
			continue
		}
		if bestIdx < 0 || idx < bestIdx {
			bestIdx, bestLen = idx, len(label)
		}
	}
	if bestIdx < 0 {
		return "", false
	}

	rest := strings.TrimSpace(trimPlanEmphasisSuffix(text[bestIdx+bestLen:]))
	rest = trimPlanEmphasisPrefix(rest)
	switch {
	case strings.HasPrefix(rest, "："):
		rest = rest[len("："):]
	case strings.HasPrefix(rest, ":"):
		rest = rest[1:]
	default:
		return "", false
	}
	rest = strings.TrimSpace(rest)
	rest = trimPlanEmphasisPrefix(rest)
	rest = trimPlanEmphasisSuffix(rest)

	return rest, true
}

func trimInlinePlanLinePrefix(line string) string {
	text := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
	for {
		switch {
		case strings.HasPrefix(text, "#"):
			text = strings.TrimSpace(strings.TrimLeft(text, "#"))
		case strings.HasPrefix(text, ">"):
			text = strings.TrimSpace(strings.TrimPrefix(text, ">"))
		case strings.HasPrefix(text, "- "), strings.HasPrefix(text, "* "), strings.HasPrefix(text, "+ "):
			text = strings.TrimSpace(text[2:])
		default:
			return text
		}
	}
}

func trimPlanEmphasisPrefix(text string) string {
	text = strings.TrimSpace(text)
	for {
		switch {
		case strings.HasPrefix(text, "**"):
			text = strings.TrimSpace(text[2:])
		case strings.HasPrefix(text, "__"):
			text = strings.TrimSpace(text[2:])
		default:
			return text
		}
	}
}

func trimPlanEmphasisSuffix(text string) string {
	text = strings.TrimSpace(text)
	for {
		switch {
		case strings.HasSuffix(text, "**"):
			text = strings.TrimSpace(text[:len(text)-2])
		case strings.HasSuffix(text, "__"):
			text = strings.TrimSpace(text[:len(text)-2])
		default:
			return text
		}
	}
}

// RecoverExpectedSignal returns the first signal carried by the entry itself:
// the structured field, a trailing persisted hint, or an inline labelled hint
// in the description. It never invents a fallback.
func RecoverExpectedSignal(signal, description string) string {
	if signal = strings.TrimSpace(signal); signal != "" {
		return signal
	}
	if hint := ExpectedSignalHint(description); hint != "" {
		return hint
	}

	return InlineExpectedSignalHint(description)
}

// ResolveExpectedSignal picks the signal to persist for a plan entry. A
// non-empty model-provided signal is always preserved; otherwise it recovers a
// hint from the description, then falls back to the structured-exit signal for
// a commander closer or a generic evidence-collection signal for any other
// subtask. The fallbacks never assert a technical root cause.
func ResolveExpectedSignal(signal, description, assignedTo, mode, lang string) string {
	if resolved := RecoverExpectedSignal(signal, description); resolved != "" {
		return resolved
	}
	if strings.EqualFold(strings.TrimSpace(assignedTo), CommanderRoleName) {
		return ClosingExpectedSignalHint(mode, lang)
	}

	return GenericExpectedSignalHint(lang)
}

// ClosingExpectedSignalHint describes the structured conclusion and
// verification a commander closing subtask must deliver through its exit tool.
func ClosingExpectedSignalHint(mode, lang string) string {
	if mode == PlanModeOptimization {
		if fallbackSignalInChinese(lang) {
			return "调用 optimization_result 输出结构化优化结论，明确瓶颈、基线、建议改动、预期收益与验证/复测结果。"
		}
		return "Call optimization_result to close with a structured conclusion: bottleneck, baseline, proposed change, expected gain, and measured verification."
	}

	if fallbackSignalInChinese(lang) {
		return "调用 diagnosis 输出结构化诊断结论，明确根因、置信度、影响面、证据与未验证缺口。"
	}

	return "Call diagnosis to close with a structured conclusion: root cause, confidence, blast radius, evidence, and any unverified gaps."
}

// GenericExpectedSignalHint is the evidence-collection fallback for a plan
// entry whose model output omitted both expected_signal and any recoverable
// hint. It asks only for evidence and a verdict on the hypothesis, not for a
// technical conclusion the evidence has not established.
func GenericExpectedSignalHint(lang string) string {
	if fallbackSignalInChinese(lang) {
		return "采集与该假设直接相关的可复核证据，明确证实、证伪或证据不足，并记录支撑结论的证据与缺口。"
	}

	return "Collect verifiable evidence directly relevant to this hypothesis, state clearly whether it is confirmed, refuted, or not established by the evidence, and record the supporting evidence or gaps."
}

func fallbackSignalInChinese(lang string) bool {
	return isChinese(lang)
}

// AnalystQuestion is the payload of every delegation: the commander says what
// to check and why, the analyst runs its own chain and answers with a finding.
type AnalystQuestion struct {
	Question string `json:"question" jsonschema:"required,title=Question for the analyst" jsonschema_description:"要它验什么：告警原文、已知现象、时间窗、受影响的负载。写得越具体，回来的报告越短。用系统提示声明的语言书写。"`
	Context  string `json:"context,omitempty" jsonschema:"title=Additional context" jsonschema_description:"可选：已经确认的事实（已排除的方向、已知的时间点），避免它重复取证。"`
}

// The two chains a plan entry can belong to. Each has its own exit in the
// commander's tool table, so the mode is a permission boundary and not a hint.
const (
	PlanModeDiagnosis    = "diagnosis"
	PlanModeOptimization = "optimization"
	// FlowTypeAuto leaves the choice to the plan, which is what every flow
	// created before the flow type existed gets.
	FlowTypeAuto = "auto"
)

// aiopsSpecialists is the set of subtask owners the planner may name. It is a
// closed set rather than free text so a typo reaches the model as a refusal
// instead of becoming a specialist that does not exist. The set is derived from
// the role matrix so adding a role does not require a second edit here.
var aiopsSpecialists = func() map[string]struct{} {
	roles := make(map[string]struct{}, len(roleOrder))
	for _, role := range roleOrder {
		roles[role] = struct{}{}
	}

	return roles
}()

// planModePrefix used to open every plan description; the mode now lives in the
// subtasks.plan_mode column and this prefix survives only in rows written before
// that column existed.
const planModePrefix = "【目标类型："

// AutoReassignNotePrefix marks a description that was rewritten by
// autoReassignSubtask. Plan normalization uses it to distinguish a real
// commander closing subtask from an analyst task that merely fell back to the
// commander toolset.
const AutoReassignNotePrefix = "已自动改派："

// evidenceTools names the tool that reads each data source a plan can cite. A
// subtask delegated to a specialist whose table does not hold that tool cannot
// be carried out: the analyst reads what it does have, finds nothing there, and
// reports the hypothesis as excluded.
var evidenceTools = []struct {
	tool    string
	markers []string
}{
	{OpsExecToolName, []string{"ops_exec", "pg_locks", "pg_stat_activity", "pg_stat_statements", "pg_explain", "pg_stat_user_tables"}},
	{PromQueryToolName, []string{"prom_query"}},
	{OpsSystemToolName, []string{"ops_system", "runqlat", "biolatency", "vmstat", "iostat"}},
	{OpsLogsToolName, []string{"ops_logs", "journalctl", "docker logs"}},
	{K8sGetToolName, []string{"kubectl", "k8s_get"}},
	{OpsBaselineToolName, []string{"ops_baseline"}},
	{OpsDiffToolName, []string{"ops_diff"}},
	{OpsWatchToolName, []string{"ops_watch"}},
	{OpsSandboxToolName, []string{"ops_sandbox"}},
	{OpsTraceToolName, []string{"ops_trace"}},
}

var (
	chineseInstructionVerbs = []string{"使用", "调用", "执行", "运行", "查询", "采集", "读取"}
	englishInstructionVerbs = []string{"use", "run", "call", "invoke", "execute", "query", "collect", "read"}

	evidenceClauseNegations = []string{
		"不要", "不得", "不能", "不应", "不可", "禁止", "避免", "请勿", "切勿", "勿用",
		"无需", "不用", "不必", "不需要", "无须", "排除", "而非", "而不是", "不是", "除外",
		"不使用", "不调用", "不执行", "不运行", "不查询", "不采集", "不读取",
		"do not", "don't", "must not", "cannot", "never", "avoid", "exclude", "excluding",
		"without", "not use", "not required", "not needed", "instead of", "rather than", "no need",
		"仅作背景", "仅供背景", "只作背景", "仅作为背景", "只作为背景", "仅供参考", "仅作参考",
		"background only", "for reference only",
	}
	evidenceClauseDelegations = []string{
		"转由", "改由", "交给", "交由", "转交", "移交给", "建议由", "建议交给", "其他角色",
		"delegate", "hand off", "assign to", "assigning to",
	}
	evidenceClauseBranches = []string{
		"否则", "若未", "未命中", "不成立", "失败时", "otherwise", "on failure", "if not",
	}
	evidenceClauseContextPrefixes = []string{
		"背景", "证据", "现象", "参考", "例如", "假设", "如果", "若", "可能", "预期", "期望",
		"background", "evidence", "for example", "e.g.", "hypothesis", "if ", "when ",
		"may ", "might ", "should ", "because", "since",
	}
	structuredToolFields = []string{
		"required_tools", "required tools", "required tool", "required_tool",
		"必须使用的工具", "需要使用的工具", "执行工具", "所需工具", "工具列表", "工具",
		"tools", "tool",
	}
	roleMentionAliases = []struct {
		alias string
		role  string
	}{
		{"commander", CommanderRoleName},
		{"指挥官", CommanderRoleName},
		{"triage", TriageToolName},
		{"分流", TriageToolName},
		{"log_analyst", LogAnalystToolName},
		{"日志分析员", LogAnalystToolName},
		{"metrics_analyst", MetricsAnalystToolName},
		{"指标分析员", MetricsAnalystToolName},
		{"change_analyst", ChangeAnalystToolName},
		{"变更分析员", ChangeAnalystToolName},
	}
)

// evidenceToolsNamedIn returns the evidence tools a subtask text asks for, in
// catalogue order. Only explicit execution instructions or structured
// required-tools fields count: mentioning a tool as background evidence, an
// exclusion, or another role's suggestion is not a requirement for this owner.
// A role mismatch is about the whole set: moving a subtask to a role that can
// read one of its tools but not another just moves the failure.
func evidenceToolsNamedIn(info SubtaskInfo) []string {
	found := make(map[string]struct{})
	for _, tool := range structuredEvidenceTools(info.Description) {
		found[tool] = struct{}{}
	}
	for _, tool := range instructedEvidenceTools(info.Description, info.AssignedTo) {
		found[tool] = struct{}{}
	}

	tools := make([]string, 0, len(found))
	for _, entry := range evidenceTools {
		if _, ok := found[entry.tool]; ok {
			tools = append(tools, entry.tool)
		}
	}

	return tools
}

func structuredEvidenceTools(text string) []string {
	var found []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, AutoReassignNotePrefix) {
			continue
		}
		for _, segment := range strings.FieldsFunc(line, func(r rune) bool { return r == ';' || r == '；' }) {
			rhs, ok := structuredToolFieldValue(segment)
			if !ok {
				continue
			}
			if containsAnyPhrase(strings.ToLower(rhs), evidenceClauseNegations) {
				continue
			}
			found = append(found, toolsNamedInText(rhs)...)
		}
	}

	return found
}

func structuredToolFieldValue(segment string) (string, bool) {
	text := strings.ReplaceAll(strings.ReplaceAll(strings.TrimLeft(strings.TrimSpace(segment), "-*• \t"), "`", ""), "**", "")
	text = strings.ToLower(strings.TrimSpace(text))
	for _, field := range structuredToolFields {
		if !strings.HasPrefix(text, field) {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(text, field))
		sepLen := 0
		switch {
		case strings.HasPrefix(rest, "："):
			sepLen = len("：")
		case strings.HasPrefix(rest, ":"), strings.HasPrefix(rest, "="):
			sepLen = 1
		default:
			continue
		}
		rhs := strings.TrimSpace(rest[sepLen:])
		if rhs != "" {
			return rhs, true
		}
	}

	return "", false
}

func instructedEvidenceTools(text, assignedTo string) []string {
	var found []string
	for _, clause := range splitInstructionClauses(text) {
		low := strings.ToLower(strings.TrimSpace(clause))
		if low == "" || strings.HasPrefix(low, AutoReassignNotePrefix) {
			continue
		}
		if containsAnyPhrase(low, evidenceClauseNegations) ||
			containsAnyPhrase(low, evidenceClauseDelegations) ||
			containsAnyPhrase(low, evidenceClauseBranches) {
			continue
		}
		verbIdx := instructionVerbIndex(low)
		if verbIdx < 0 {
			continue
		}
		if startsWithAnyPhrase(low[:verbIdx], evidenceClauseContextPrefixes) {
			continue
		}
		if otherRoleMentionedBefore(low, assignedTo, verbIdx) {
			continue
		}
		// The tool mention must follow the instruction verb: "检查 ops_exec
		// 调用记录" cites a tool, while "使用 ops_exec 查询" asks to run it.
		found = append(found, toolsNamedInText(low[verbIdx:])...)
	}

	return found
}

func splitInstructionClauses(text string) []string {
	clauses := make([]string, 0, 4)
	var current strings.Builder
	flush := func() {
		if clause := strings.TrimSpace(current.String()); clause != "" {
			clauses = append(clauses, clause)
		}
		current.Reset()
	}

	for i, r := range text {
		delimiter := false
		switch r {
		case '\n', '\r', ',', '，', ';', '；', '。', '！', '!', '？', '?':
			delimiter = true
		case '.':
			rest := text[i+1:]
			if rest == "" || rest[0] == ' ' || rest[0] == '\t' || rest[0] == '\n' || rest[0] == '\r' {
				prefix := strings.ToLower(strings.TrimSpace(current.String()))
				delimiter = !strings.HasSuffix(prefix, "e.g") && !strings.HasSuffix(prefix, "i.e")
			}
		}
		if delimiter {
			flush()
			continue
		}
		current.WriteRune(r)
	}
	flush()

	return clauses
}

func instructionVerbIndex(text string) int {
	best := -1
	setBest := func(index int) {
		if index >= 0 && (best < 0 || index < best) {
			best = index
		}
	}
	for _, verb := range chineseInstructionVerbs {
		setBest(strings.Index(text, verb))
	}
	for _, verb := range englishInstructionVerbs {
		setBest(indexToolMarker(text, verb))
	}
	for offset := 0; offset < len(text); {
		index := strings.Index(text[offset:], "用")
		if index < 0 {
			break
		}
		index += offset
		allowed := true
		if index > 0 {
			prev, _ := utf8.DecodeLastRuneInString(text[:index])
			allowed = !strings.ContainsRune("可作利费重借通不无勿禁别常专复套应启试", prev)
		}
		if allowed {
			next, _ := utf8.DecodeRuneInString(text[index+len("用"):])
			allowed = !strings.ContainsRune("于来途法量品户时处", next)
		}
		if allowed {
			setBest(index)
		}
		offset = index + len("用")
	}

	return best
}

func otherRoleMentionedBefore(text, assignedTo string, verbIdx int) bool {
	for _, mention := range roleMentionAliases {
		if mention.role == assignedTo {
			continue
		}
		index := indexToolMarker(text, mention.alias)
		if index >= 0 && index < verbIdx {
			return true
		}
	}

	return false
}

func toolsNamedInText(text string) []string {
	low := strings.ToLower(text)
	var found []string
	for _, entry := range evidenceTools {
		for _, marker := range entry.markers {
			if indexToolMarker(low, marker) >= 0 {
				found = append(found, entry.tool)
				break
			}
		}
	}

	return found
}

func indexToolMarker(text, marker string) int {
	for offset := 0; offset <= len(text)-len(marker); {
		index := strings.Index(text[offset:], marker)
		if index < 0 {
			return -1
		}
		index += offset
		if hasASCIIWordBoundaries(text, index, index+len(marker)) {
			return index
		}
		offset = index + 1
	}

	return -1
}

func hasASCIIWordBoundaries(text string, start, end int) bool {
	if start > 0 && isASCIIWordByte(text[start-1]) {
		return false
	}
	if end < len(text) && isASCIIWordByte(text[end]) {
		return false
	}

	return true
}

func isASCIIWordByte(value byte) bool {
	return value == '_' ||
		(value >= 'a' && value <= 'z') ||
		(value >= 'A' && value <= 'Z') ||
		(value >= '0' && value <= '9')
}

func containsAnyPhrase(text string, phrases []string) bool {
	for _, phrase := range phrases {
		if strings.Contains(text, phrase) {
			return true
		}
	}

	return false
}

func startsWithAnyPhrase(text string, phrases []string) bool {
	text = strings.TrimSpace(text)
	text = strings.TrimLeft(text, "-*•>#`\"' \t\r\n（(")
	for _, phrase := range phrases {
		if strings.HasPrefix(text, phrase) {
			return true
		}
	}

	return false
}

func roleCanRunAll(role string, tools []string) bool {
	toolset := RoleToolset(role)
	for _, tool := range tools {
		if !slices.Contains(toolset, tool) {
			return false
		}
	}

	return true
}

// missingEvidenceTool reports the first evidence tool a delegated subtask needs
// and its assigned role cannot use, together with roles that cover the whole
// set. Specialists are considered first; commander is only a candidate when no
// analyst covers every required tool. Partial coverage never reassigns a task
// to a role that would still lack one of its tools.
func missingEvidenceTool(info SubtaskInfo) (tool string, canDo []string, ok bool) {
	if info.AssignedTo == "" || info.AssignedTo == CommanderRoleName {
		return "", nil, false
	}
	roleTools := RoleToolset(info.AssignedTo)
	if len(roleTools) == 0 {
		return "", nil, false
	}

	required := evidenceToolsNamedIn(info)
	var missing []string
	for _, candidate := range required {
		if !slices.Contains(roleTools, candidate) {
			missing = append(missing, candidate)
		}
	}
	if len(missing) == 0 {
		return "", nil, false
	}

	candidates := make([]string, 0, 4)
	addCandidate := func(role string) {
		if role == "" || role == info.AssignedTo || role == CommanderRoleName || slices.Contains(candidates, role) {
			return
		}
		candidates = append(candidates, role)
	}
	for _, role := range RoleFallbacks(info.AssignedTo) {
		addCandidate(role)
	}
	for _, role := range []string{TriageToolName, LogAnalystToolName, MetricsAnalystToolName, ChangeAnalystToolName} {
		addCandidate(role)
	}
	for _, role := range candidates {
		if roleCanRunAll(role, required) {
			canDo = append(canDo, role)
		}
	}
	if len(canDo) == 0 && roleCanRunAll(CommanderRoleName, required) {
		canDo = append(canDo, CommanderRoleName)
	}

	return missing[0], canDo, true
}

// PlanModeOf reads the legacy label. An unrecognised description is an incident
// by default: that exit at worst wastes a probe, while the performance exit
// would accept a conclusion nobody measured.
func PlanModeOf(description string) string {
	if strings.HasPrefix(description, planModePrefix+"性能优化】") {
		return PlanModeOptimization
	}
	return PlanModeDiagnosis
}

// autoReassignSubtask moves a subtask to the first role that can gather the
// evidence it needs. The reason is appended to the plan text so the operator
// can see why the planner's owner changed.
func autoReassignSubtask(info *SubtaskInfo) bool {
	tool, canDo, missing := missingEvidenceTool(*info)
	if !missing || len(canDo) == 0 {
		return false
	}
	if canDo[0] == info.AssignedTo {
		return false
	}

	previous := info.AssignedTo
	info.AssignedTo = canDo[0]
	info.Description = strings.TrimSpace(info.Description) + "\n\n" +
		AutoReassignNotePrefix + fmt.Sprintf("%s 的工具表里没有 %s，改由 %s 执行（角色能力矩阵）。", previous, tool, info.AssignedTo)

	return true
}

func normalizeSubtaskRoles(items []SubtaskInfo) {
	for i := range items {
		autoReassignSubtask(&items[i])
	}
}

func normalizeSubtaskOperationRoles(operations []SubtaskOperation) {
	for i := range operations {
		operation := &operations[i]
		if operation.Op != SubtaskOpAdd && operation.Op != SubtaskOpModify {
			continue
		}
		info := SubtaskInfo{
			Title:          operation.Title,
			Description:    operation.Description,
			Mode:           operation.Mode,
			AssignedTo:     operation.AssignedTo,
			ExpectedSignal: operation.ExpectedSignal,
		}
		if !autoReassignSubtask(&info) {
			continue
		}
		operation.AssignedTo = info.AssignedTo
		operation.Description = info.Description
	}
}

func validateSubtaskInfo(info *SubtaskInfo, where string, requireMode bool) error {
	info.Mode = strings.TrimSpace(info.Mode)
	if info.Mode == "" {
		if requireMode {
			return fmt.Errorf("%s: 缺少 mode：必须声明它属于 diagnosis（故障定位）还是 optimization（性能优化）", where)
		}
	} else if err := validateEnum("mode", info.Mode, []string{PlanModeDiagnosis, PlanModeOptimization}); err != nil {
		return fmt.Errorf("%s: %w", where, err)
	}
	if info.Title == "" {
		return fmt.Errorf("%s: 缺少 title", where)
	}
	if info.Description == "" {
		return fmt.Errorf("%s: 缺少 description", where)
	}
	info.AssignedTo = strings.TrimSpace(info.AssignedTo)
	if err := requireAssignedRole(info.AssignedTo, where); err != nil {
		return err
	}
	autoReassignSubtask(info)
	return nil
}

// requireAssignedRole enforces the planner contract: every subtask must name
// an executor that exists in the role matrix. An empty value is not "let the
// system decide" -- the controller fills it with commander, which is exactly
// the silent collapse into an all-commander chain this check prevents.
func requireAssignedRole(value, where string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return fmt.Errorf(
			"%s: 缺少 assigned_to：必须显式指定执行者（%s），不能留空或依赖默认 commander",
			where, strings.Join(RoleNames(), " / "),
		)
	}

	return validateAssignedRole(value, where)
}

// validateAssignedRole accepts an empty value for patch operations that only
// modify other fields; an omitted assigned_to there means "keep the current
// owner".
func validateAssignedRole(value, where string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	if _, ok := aiopsSpecialists[value]; !ok {
		return fmt.Errorf(
			"%s: assigned_to=%q 不是可用的执行者，只能是 %s",
			where, value, strings.Join(RoleNames(), " / "),
		)
	}

	return nil
}

// maxSubtasksPerPlan bounds a plan at the length a person would keep in their
// head. Subtasks run one at a time, so the list length is wall-clock time rather
// than thoroughness: four coarse steps answer the same question as eight narrow
// ones and finish in half the time.
const maxSubtasksPerPlan = 5

// Validate refuses a plan whose entries cannot be executed: an empty hypothesis
// is not a subtask, an unknown owner has no agent behind it, and a plan too long
// to run is a queue of work nobody asked for.
func (sl SubtaskList) Validate() error {
	if len(sl.Subtasks) > maxSubtasksPerPlan {
		return fmt.Errorf(
			"计划有 %d 条子任务，上限 %d：子任务是一条一条跑的，计划越长越慢。把同一台主机、同一类证据的合并成一条——一条子任务里可以做多次取证；先给能定位问题的 3–5 条，剩下的交给 refiner 在每条完成后按证据补",
			len(sl.Subtasks), maxSubtasksPerPlan)
	}

	for i := range sl.Subtasks {
		if err := validateSubtaskInfo(&sl.Subtasks[i], fmt.Sprintf("第 %d 条子任务", i+1), true); err != nil {
			return err
		}
	}
	return nil
}

func (sp SubtaskPatch) Validate() error {
	for i := range sp.Operations {
		op := &sp.Operations[i]
		switch op.Op {
		case SubtaskOpAdd:
			info := SubtaskInfo{
				Title:          op.Title,
				Description:    op.Description,
				Mode:           op.Mode,
				AssignedTo:     op.AssignedTo,
				ExpectedSignal: op.ExpectedSignal,
			}
			if err := validateSubtaskInfo(&info, fmt.Sprintf("operation %d", i), false); err != nil {
				return err
			}
			op.AssignedTo = info.AssignedTo
			op.Description = info.Description
		case SubtaskOpRemove:
			if op.ID == nil {
				return fmt.Errorf("operation %d: remove requires id", i)
			}
		case SubtaskOpModify:
			if op.ID == nil {
				return fmt.Errorf("operation %d: modify requires id", i)
			}
			op.AssignedTo = strings.TrimSpace(op.AssignedTo)
			if op.Title == "" && op.Description == "" && op.Mode == "" && op.AssignedTo == "" && op.ExpectedSignal == "" {
				return fmt.Errorf("operation %d: modify requires at least one of title, description, mode, assigned_to or expected_signal", i)
			}
			if op.Mode != "" {
				if err := validateEnum("mode", op.Mode, []string{PlanModeDiagnosis, PlanModeOptimization}); err != nil {
					return fmt.Errorf("operation %d: %w", i, err)
				}
			}
			if err := validateAssignedRole(op.AssignedTo, fmt.Sprintf("operation %d", i)); err != nil {
				return err
			}
			if op.Description != "" || op.AssignedTo != "" {
				info := SubtaskInfo{
					Title:          op.Title,
					Description:    op.Description,
					Mode:           op.Mode,
					AssignedTo:     op.AssignedTo,
					ExpectedSignal: op.ExpectedSignal,
				}
				autoReassignSubtask(&info)
				op.AssignedTo = info.AssignedTo
				op.Description = info.Description
			}
		case SubtaskOpReorder:
			if op.ID == nil {
				return fmt.Errorf("operation %d: reorder requires id", i)
			}
		default:
			return fmt.Errorf("operation %d: unknown operation type %q", i, op.Op)
		}
	}
	return nil
}

// DoubleEncodedListError is a list argument the model sent as a JSON STRING
// containing JSON, whose contents then failed to parse.
//
// Typed so a caller can tell this apart from a schema violation: the outer
// document conforms, the field really is a string, and what is wrong is one
// level of nesting. Nothing branches on the type today -- the fixer receives
// only the message -- so it is the message that has to carry that.
type DoubleEncodedListError struct {
	// Field is the argument that arrived wrapped, so the refusal can name it.
	Field string
	// Cause is what the unwrapped text failed on, kept for the log.
	Cause error
}

func (e *DoubleEncodedListError) Error() string {
	return fmt.Sprintf(
		"%s arrived as a string containing JSON, and that JSON does not parse: %s",
		e.Field, e.Cause,
	)
}

func (e *DoubleEncodedListError) Unwrap() error { return e.Cause }

// SubtaskInfos is []SubtaskInfo that also accepts the array as a JSON string,
// for the same reason Bool accepts a quoted boolean: models send it that way
// often enough to matter.
//
// The generator gets ONE attempt -- its chain is not a turn loop -- so a plan
// refused on its quotation marks is a task that never exists. A plan wrapped in
// a string is a serialisation slip, not a wrong plan.
type SubtaskInfos []SubtaskInfo

func (l *SubtaskInfos) UnmarshalJSON(data []byte) error {
	// A bare JSON "null" unmarshals into a nil slice with no error by default,
	// which would silently mask a required field being omitted - treat it as
	// invalid instead, consistent with Strings above.
	if trimmed := strings.TrimSpace(string(data)); trimmed == "null" {
		return fmt.Errorf("invalid subtasks value: expected a JSON array, got: null")
	}

	var direct []SubtaskInfo

	// The error from the ordinary path is what the caller needs when the payload
	// is an array whose CONTENTS are wrong: it names the offending element and
	// field. Reporting "must be a list" for those would contradict the arguments
	// logged beside it, and that text is what the tool-call fixer is given.
	directErr := json.Unmarshal(data, &direct)
	if directErr == nil {
		*l = direct
		repairSubtaskInfoText(*l)
		normalizeSubtaskRoles(*l)

		return nil
	}

	if err := unwrapStringEncodedList(data, "subtasks", directErr, (*[]SubtaskInfo)(l)); err != nil {
		return err
	}
	repairSubtaskInfoText(*l)
	normalizeSubtaskRoles(*l)

	return nil
}

// SubtaskOperations is the same leniency for the refiner's operation list.
type SubtaskOperations []SubtaskOperation

func (o *SubtaskOperations) UnmarshalJSON(data []byte) error {
	// A bare JSON "null" unmarshals into a nil slice with no error by default,
	// which would silently mask a required field being omitted - treat it as
	// invalid instead, consistent with Strings above.
	if trimmed := strings.TrimSpace(string(data)); trimmed == "null" {
		return fmt.Errorf("invalid operations value: expected a JSON array, got: null")
	}

	var direct []SubtaskOperation

	// The error from the ordinary path is what the caller needs when the payload
	// is an array whose CONTENTS are wrong: it names the offending element and
	// field. Reporting "must be a list" for those would contradict the arguments
	// logged beside it, and that text is what the tool-call fixer is given.
	directErr := json.Unmarshal(data, &direct)
	if directErr == nil {
		*o = direct
		repairSubtaskOperationText(*o)
		normalizeSubtaskOperationRoles(*o)

		return nil
	}

	// Models routinely quote numeric ids ("id":"42"). JSON keeps that distinct
	// from 42, so the struct decoder rejects the whole list. Coercing only the
	// two id fields preserves every other validation rule; it is still a number
	// after this pass, or the original error is returned.
	if coerced, changed := coerceSubtaskOperationIDs(data); changed {
		if err := json.Unmarshal(coerced, &direct); err == nil {
			*o = direct
			repairSubtaskOperationText(*o)
			normalizeSubtaskOperationRoles(*o)

			return nil
		}
	}

	if err := unwrapStringEncodedList(data, "operations", directErr, (*[]SubtaskOperation)(o)); err != nil {
		return err
	}
	repairSubtaskOperationText(*o)
	normalizeSubtaskOperationRoles(*o)

	return nil
}

// coerceSubtaskOperationIDs turns a quoted decimal id into the JSON number the
// schema declares. It touches nothing else: a non-numeric string, a float, a
// null or an already numeric id is left exactly as the model sent it. A list
// packed into one quoted id ("918440,918439") is split into one operation per
// id for remove/modify; other operations keep the first valid id.
func coerceSubtaskOperationIDs(data []byte) ([]byte, bool) {
	var raw []map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return data, false
	}

	changed := false
	out := make([]map[string]json.RawMessage, 0, len(raw))
	for _, item := range raw {
		updated := item
		if afterID, ok := coerceSubtaskSingleID(item["after_id"]); ok {
			updated = cloneSubtaskOperationRaw(item)
			updated["after_id"] = json.RawMessage(strconv.FormatInt(afterID, 10))
			changed = true
		}

		ids, idChanged := coerceSubtaskIDList(updated["id"])
		if !idChanged {
			out = append(out, updated)
			continue
		}
		changed = true
		if len(ids) > 1 && fanOutSubtaskOperationIDs(updated) {
			for _, id := range ids {
				clone := cloneSubtaskOperationRaw(updated)
				clone["id"] = json.RawMessage(strconv.FormatInt(id, 10))
				out = append(out, clone)
			}
			continue
		}
		updated = cloneSubtaskOperationRaw(updated)
		updated["id"] = json.RawMessage(strconv.FormatInt(ids[0], 10))
		out = append(out, updated)
	}
	if !changed {
		return data, false
	}

	coerced, err := json.Marshal(out)
	if err != nil {
		return data, false
	}

	return coerced, true
}

func cloneSubtaskOperationRaw(item map[string]json.RawMessage) map[string]json.RawMessage {
	clone := make(map[string]json.RawMessage, len(item))
	for key, value := range item {
		clone[key] = value
	}

	return clone
}

// fanOutSubtaskOperationIDs reports whether one operation naming several ids
// can be applied once per id. remove and modify each target one subtask, and
// the model sometimes packs several targets into a single id field.
func fanOutSubtaskOperationIDs(item map[string]json.RawMessage) bool {
	var op string
	if err := json.Unmarshal(item["op"], &op); err != nil {
		return false
	}
	op = strings.TrimSpace(op)

	return op == string(SubtaskOpRemove) || op == string(SubtaskOpModify)
}

func coerceSubtaskSingleID(value json.RawMessage) (int64, bool) {
	ids, ok := coerceSubtaskIDList(value)
	if !ok || len(ids) != 1 {
		return 0, false
	}

	return ids[0], true
}

func coerceSubtaskIDList(value json.RawMessage) ([]int64, bool) {
	if len(value) == 0 {
		return nil, false
	}
	var text string
	if err := json.Unmarshal(value, &text); err != nil {
		return nil, false
	}
	parts := strings.FieldsFunc(text, func(r rune) bool {
		switch r {
		case ',', '，', '、', ';', '；', '|':
			return true
		default:
			return unicode.IsSpace(r)
		}
	})
	ids := make([]int64, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(strings.Trim(part, "'\""))
		if part == "" {
			continue
		}
		number, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, false
		}
		ids = append(ids, number)
	}
	if len(ids) == 0 {
		return nil, false
	}

	return ids, true
}

// repairSubtaskInfoText fixes a second encoding layer that is valid JSON but
// whose text was decoded as Latin-1: the JSON parser succeeds because the
// mojibake characters are legal inside strings, so syntax-level repair never
// runs. Doing it after decode is the only place the actual text is visible.
func repairSubtaskInfoText(list []SubtaskInfo) {
	for i := range list {
		list[i].Title = repairLatin1Mojibake(list[i].Title)
		list[i].Description = repairLatin1Mojibake(list[i].Description)
		list[i].ExpectedSignal = repairLatin1Mojibake(list[i].ExpectedSignal)
	}
}

func repairSubtaskOperationText(list []SubtaskOperation) {
	for i := range list {
		list[i].Title = repairLatin1Mojibake(list[i].Title)
		list[i].Description = repairLatin1Mojibake(list[i].Description)
		list[i].ExpectedSignal = repairLatin1Mojibake(list[i].ExpectedSignal)
	}
}

// unwrapStringEncodedList is the tail both lenient list unmarshallers share: the
// payload is known not to parse as an array, so the remaining possibilities are
// a list wrapped in a JSON string, leaked tool-call markup, or a genuinely wrong
// argument. directErr is what to report when the value is not a string at all.
func unwrapStringEncodedList[T any](data []byte, field string, directErr error, out *[]T) error {
	var wrapped string
	if err := json.Unmarshal(data, &wrapped); err != nil {
		// The value may already be an object that repeats the field name
		// instead of the array itself. Unwrap that shape too: it needs no
		// string decoding and is otherwise just as harmless.
		var envelope map[string]json.RawMessage
		if envelopeErr := decodeLenientJSON(data, &envelope); envelopeErr == nil {
			if raw, ok := envelope[field]; ok {
				if rawErr := decodeLenientJSON(raw, out); rawErr == nil {
					return nil
				}
			}
		}

		return directErr
	}

	wrapped = strings.TrimSpace(wrapped)
	if wrapped == "null" {
		return fmt.Errorf("invalid %s value: expected a JSON array, got: null", field)
	}
	if strings.Contains(wrapped, toolCallFieldStart) {
		return &LeakedMarkupListError{Field: field}
	}

	var direct []T
	if err := decodeLenientJSON([]byte(wrapped), &direct); err == nil {
		*out = direct

		return nil
	} else {
		// Some models wrap the array in an object that repeats the field name.
		// Recover that shape before spending the one generator attempt.
		var envelope map[string]json.RawMessage
		if envelopeErr := decodeLenientJSON([]byte(wrapped), &envelope); envelopeErr == nil {
			if raw, ok := envelope[field]; ok {
				if rawErr := decodeLenientJSON(raw, &direct); rawErr == nil {
					*out = direct

					return nil
				}
			}
		}

		return &DoubleEncodedListError{Field: field, Cause: err}
	}
}

// decodeNestedObject accepts an object or a JSON string that contains one.
func decodeNestedObject(data []byte, out any) error {
	trimmed := strings.TrimSpace(string(data))
	if strings.HasPrefix(trimmed, `"`) {
		var inner string
		if err := json.Unmarshal([]byte(trimmed), &inner); err != nil {
			return err
		}

		return decodeLenientJSON([]byte(inner), out)
	}

	return decodeLenientJSON(data, out)
}

// decodeLenientJSON walks up to three string-encoding layers and a handful of
// common repair shapes before giving up. Every candidate is parsed with a real
// decoder, so unknown fields stay allowed and the error that finally surfaces
// is still the one that names the deepest offending field.
func decodeLenientJSON(data []byte, out any) error {
	start := strings.TrimSpace(string(data))
	if start == "" {
		return fmt.Errorf("empty JSON value")
	}

	queue := []string{start}
	seen := make(map[string]struct{})
	var lastErr error

	for len(queue) > 0 && len(seen) < 32 {
		candidate := queue[0]
		queue = queue[1:]
		if candidate == "" {
			continue
		}
		if _, ok := seen[candidate]; ok {
			continue
		}
		seen[candidate] = struct{}{}

		if err := decodeJSONValue(candidate, out); err == nil {
			return nil
		} else {
			lastErr = err
		}

		var nested string
		if json.Unmarshal([]byte(candidate), &nested) == nil {
			if nested = strings.TrimSpace(nested); nested != candidate {
				queue = append(queue, nested)
			}
		}

		for _, repaired := range []string{
			repairJSONStringEscapes(candidate),
			repairUnescapedInnerQuotes(candidate),
			repairMissingFieldDelimiter(candidate),
			escapeJSONControlChars(candidate),
			repairLatin1Mojibake(candidate),
			extractJSONContainer(candidate),
		} {
			if repaired != "" && repaired != candidate {
				queue = append(queue, repaired)
			}
		}
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("no JSON value found")
	}

	return lastErr
}

// DecodeLenientJSON exposes the same repair pipeline to provider-side decoders
// that sit outside this package, so a generator payload wrapped in one more
// string layer follows exactly the same rules as a tool argument.
func DecodeLenientJSON(data []byte, out any) error {
	return decodeLenientJSON(data, out)
}

func decodeJSONValue(candidate string, out any) error {
	decoder := json.NewDecoder(strings.NewReader(candidate))
	if err := decoder.Decode(out); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("unexpected trailing JSON value")
		}

		return err
	}

	return nil
}

// escapeJSONControlChars turns raw newlines/tabs/control bytes inside strings
// into their JSON escape forms. Models that already decoded one layer often
// leave these literal, and the decoder rejects them as invalid characters.
func escapeJSONControlChars(s string) string {
	var builder strings.Builder
	builder.Grow(len(s) + 8)
	inString := false
	escaped := false

	for _, r := range s {
		if inString {
			if escaped {
				escaped = false
				builder.WriteRune(r)

				continue
			}
			switch r {
			case '\\':
				escaped = true
				builder.WriteRune(r)
			case '"':
				inString = false
				builder.WriteRune(r)
			case '\n':
				builder.WriteString(`\n`)
			case '\r':
				builder.WriteString(`\r`)
			case '\t':
				builder.WriteString(`\t`)
			default:
				if r < 0x20 {
					builder.WriteString(fmt.Sprintf(`\u%04x`, r))
				} else {
					builder.WriteRune(r)
				}
			}
			continue
		}
		if r == '"' {
			inString = true
		}
		builder.WriteRune(r)
	}

	return builder.String()
}

// repairLatin1Mojibake turns "å..." back into the UTF-8 bytes it started as.
// It only fires when every rune fits a byte and the result is valid UTF-8.
func repairLatin1Mojibake(s string) string {
	raw := make([]byte, 0, len(s))
	for _, r := range s {
		if r > 0xFF {
			return s
		}
		raw = append(raw, byte(r))
	}
	if !utf8.Valid(raw) || string(raw) == s {
		return s
	}

	return string(raw)
}

// extractJSONContainer pulls the outermost array or object out of prose that
// surrounds it. The first opening bracket and the last matching close are the
// boundaries a model reading its own output expects.
func extractJSONContainer(s string) string {
	for _, pair := range [][2]byte{{'[', ']'}, {'{', '}'}} {
		start := strings.IndexByte(s, pair[0])
		end := strings.LastIndexByte(s, pair[1])
		if start >= 0 && end > start {
			return strings.TrimSpace(s[start : end+1])
		}
	}

	return s
}

// repairJSONStringEscapes doubles a backslash that begins no legal JSON escape.
// A model that escaped for one nesting level instead of two sends a literal
// `FLAG\{...\}`, `\xff` or `C:\users`; JSON rejects all three, and the
// backslash is text the model meant to keep. A trailing `\` before the closing
// quote is the same slip and is what turns the next quote into "invalid
// character '\"' after object key:value pair".
//
// Only run this on text a first parse has already rejected: doubling inside a
// payload that was correct would corrupt it.
func repairJSONStringEscapes(s string) string {
	var b strings.Builder
	b.Grow(len(s) + len(s)/8)

	inString := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inString {
			if c == '"' {
				inString = true
			}
			b.WriteByte(c)

			continue
		}
		if c == '"' {
			inString = false
			b.WriteByte(c)

			continue
		}
		if c != '\\' {
			b.WriteByte(c)

			continue
		}
		if i+1 >= len(s) {
			b.WriteString(`\\`)

			continue
		}

		switch next := s[i+1]; next {
		case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			b.WriteByte(c)
			b.WriteByte(next)
			i++
		case 'u':
			if i+6 <= len(s) && isHex4(s[i+2:i+6]) {
				b.WriteString(s[i : i+6])
				i += 5

				continue
			}
			b.WriteString(`\\`)
		default:
			b.WriteString(`\\`)
		}
	}

	return b.String()
}

// repairUnescapedInnerQuotes escapes quotation marks that a model left inside a
// JSON string value when it wrapped the document in a second string layer. The
// outer layer escapes them, so after one decode they appear as raw quotes
// inside values and make the inner document invalid:
//
//	"title": "鉴别是否为指标采集被"中断"而非采集失败"
//
// A quote that closes a string is followed by JSON punctuation (colon, comma,
// closing brace or bracket) or the end of the document; any other quote is
// text and gets escaped. Like repairJSONStringEscapes, this only runs on a
// candidate a real decoder already rejected.
func repairUnescapedInnerQuotes(s string) string {
	var b strings.Builder
	b.Grow(len(s) + len(s)/16)

	inString := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inString {
			if c == '"' {
				inString = true
			}
			b.WriteByte(c)

			continue
		}
		if escaped {
			escaped = false
			b.WriteByte(c)

			continue
		}
		if c == '\\' {
			escaped = true
			b.WriteByte(c)

			continue
		}
		if c != '"' {
			b.WriteByte(c)

			continue
		}

		next := i + 1
		for next < len(s) && (s[next] == ' ' || s[next] == '\t' || s[next] == '\r' || s[next] == '\n') {
			next++
		}
		if next >= len(s) || s[next] == ':' || s[next] == ',' || s[next] == '}' || s[next] == ']' {
			inString = false
			b.WriteByte(c)

			continue
		}

		b.WriteString(`\"`)
	}

	return b.String()
}

// repairMissingFieldDelimiter recovers the other shape a model produces when it
// wraps a plan in a string and forgets to close one field: the next key is
// glued to the end of the previous string value, with no closing quote or
// comma. After one decode the inner document contains, for example,
//
//	...排除条件：...。\nmode": "optimization"
//
// A real JSON parser rejects that at the colon. Insert the missing quote and
// comma before a known plan key. The replacement keeps the original quote
// after the key, so `mode` still becomes a normal JSON key. Only candidates a
// decoder already rejected reach this function.
func repairMissingFieldDelimiter(s string) string {
	replacer := strings.NewReplacer(
		`\nmode":`, `\n", "mode":`,
		`\nassigned_to":`, `\n", "assigned_to":`,
		`\nexpected_signal":`, `\n", "expected_signal":`,
		`\ntitle":`, `\n", "title":`,
		`\ndescription":`, `\n", "description":`,
		`\nop":`, `\n", "op":`,
		`\nid":`, `\n", "id":`,
		`\nafter_id":`, `\n", "after_id":`,
	)
	return replacer.Replace(s)
}

func isHex4(s string) bool {
	if len(s) != 4 {
		return false
	}
	for i := 0; i < 4; i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}

	return true
}

// LeakedMarkupListError is a list argument whose value is the model's own
// tool-call markup rather than data -- Anthropic's `<parameter name="...">`
// emitted inside the JSON string. Nothing in it is a recoverable list, so the
// message has to tell the fixer what shape to send instead of what failed to
// parse.
type LeakedMarkupListError struct {
	// Field is the argument that arrived as markup, so the refusal can name it.
	Field string
}

func (e *LeakedMarkupListError) Error() string {
	return fmt.Sprintf(
		"%s contains tool-call markup instead of data: send %s as a JSON array of objects, "+
			"not as text containing <parameter name=\"...\"> tags",
		e.Field, e.Field,
	)
}

type Bool bool

func (b *Bool) UnmarshalJSON(data []byte) error {
	sdata := strings.Trim(strings.ToLower(string(data)), "' \"\n\r\t")
	switch sdata {
	case "true", "1", "yes":
		*b = true
	case "", "null", "false", "0", "no":
		*b = false
	default:
		return fmt.Errorf("invalid bool value %q: use true or false (an empty value is treated as false)", sdata)
	}
	return nil
}

func (b *Bool) MarshalJSON() ([]byte, error) {
	if b == nil || !*b {
		return []byte("false"), nil
	}
	return []byte("true"), nil
}

func (b *Bool) Bool() bool {
	if b == nil {
		return false
	}
	return bool(*b)
}

func (b *Bool) String() string {
	if b == nil {
		return ""
	}
	return strconv.FormatBool(bool(*b))
}

type Int64 int64

func (i *Int64) UnmarshalJSON(data []byte) error {
	sdata := strings.Trim(strings.ToLower(string(data)), "' \"\n\r\t")
	if sdata == "" {
		*i = 0
		return nil
	}
	num, err := strconv.ParseInt(sdata, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid int value: %s", sdata)
	}
	*i = Int64(num)
	return nil
}

func (i *Int64) MarshalJSON() ([]byte, error) {
	if i == nil {
		return []byte("0"), nil
	}
	return []byte(strconv.FormatInt(int64(*i), 10)), nil
}

func (i *Int64) Int() int {
	if i == nil {
		return 0
	}
	return int(*i)
}

func (i *Int64) Int64() int64 {
	if i == nil {
		return 0
	}
	return int64(*i)
}

func (i *Int64) PtrInt64() *int64 {
	if i == nil {
		return nil
	}
	v := int64(*i)
	return &v
}

func (i *Int64) String() string {
	if i == nil {
		return ""
	}
	return strconv.FormatInt(int64(*i), 10)
}

// String is a lenient string for LLM-generated tool-call arguments, in
// particular enum-like fields (action/type/search_type/... - anywhere a
// value is compared or switched on rather than read as free text). Models
// occasionally wrap the value in an extra, literal pair of quote characters
// - e.g. the JSON string "\"write_file\"" decodes via a plain string
// UnmarshalJSON into the 12-character Go string `"write_file"` (quotes
// included), which then matches no known enum value, fails validation, and
// forces an unnecessary tool-call-fixer round-trip. UnmarshalJSON unwraps
// that redundant quoting instead of failing outright.
//
// FileOp, BrowserAction, SubtaskOperationType, and FlowStatusDetail are type
// aliases for String (not distinct types), so every field declared with one
// of those names gets this leniency automatically, with zero changes needed
// at any existing call site: switches, `==` comparisons, and assignments
// against their constants all keep working exactly as before, because the
// alias makes them the exact same type as String, not merely a similar one.
type String string

func (s *String) UnmarshalJSON(data []byte) error {
	// A bare JSON "null" unmarshals into an empty string with no error by
	// default, which would silently mask a required field being omitted -
	// treat it as invalid instead, consistent with Bool/Int64/Strings above.
	if trimmed := strings.TrimSpace(string(data)); trimmed == "null" {
		return fmt.Errorf("invalid string value: got null")
	}

	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*s = String(unwrapRedundantQuotes(raw))
	return nil
}

func (s String) MarshalJSON() ([]byte, error) {
	return json.Marshal(string(s))
}

// String implements fmt.Stringer, so %s/%v formatting and logrus fields show
// the unwrapped value, and callers that need a plain string (map keys,
// strings.* helpers, external struct fields, typed casts) can call it explicitly.
func (s String) String() string {
	return string(s)
}

// unwrapRedundantQuotes strips at most a few layers of a matching leading+
// trailing '"' pair from a decoded JSON string value. Bounded to guard
// against pathological input; the observed corruption is a single extra
// layer, but a small bound costs nothing and covers repeated wrapping too.
func unwrapRedundantQuotes(s string) string {
	for range 3 {
		trimmed := strings.TrimSpace(s)
		if len(trimmed) < 2 || trimmed[0] != '"' || trimmed[len(trimmed)-1] != '"' {
			return s
		}
		s = trimmed[1 : len(trimmed)-1]
	}
	return s
}

// Strings is a lenient []string for LLM-generated tool-call arguments (e.g.
// the "questions" field of vector-store search tools). Models occasionally
// double-encode the array as a JSON string containing the array literal
// (e.g. "[\"a\", \"b\"]" instead of a real ["a","b"]), which fails a plain
// []string unmarshal with "cannot unmarshal string into ... []string" and
// forces an unnecessary tool-call-fixer round-trip. UnmarshalJSON recovers
// from that case instead of failing outright.
type Strings []string

func (s *Strings) UnmarshalJSON(data []byte) error {
	// A bare JSON "null" unmarshals into a nil slice with no error by default,
	// which would silently mask a required field being omitted - treat it as
	// invalid instead, consistent with Bool/Int64 above.
	if trimmed := strings.TrimSpace(string(data)); trimmed == "null" {
		return fmt.Errorf("invalid strings value: expected a JSON array of strings, got: null")
	}

	// Primary path: a real JSON array of strings - the common, schema-conforming case.
	var arr []string
	if err := json.Unmarshal(data, &arr); err == nil {
		*s = arr
		return nil
	}

	// Recovery path: the array was sent as a JSON string. Try to decode its
	// content as a JSON array of strings first (the double-encoding case seen
	// in production), then fall back to treating the whole string as a single
	// element so one plain question doesn't fail either.
	var encoded string
	if err := json.Unmarshal(data, &encoded); err == nil {
		var nested []string
		if err := json.Unmarshal([]byte(encoded), &nested); err == nil {
			*s = nested
			return nil
		}
		if trimmed := strings.TrimSpace(encoded); trimmed != "" {
			*s = []string{trimmed}
			return nil
		}
	}

	return fmt.Errorf(
		"invalid strings value: expected a JSON array of strings, e.g. [\"question 1\",\"question 2\"], got: %s",
		strings.TrimSpace(string(data)),
	)
}

func (s *Strings) MarshalJSON() ([]byte, error) {
	if s == nil || *s == nil {
		return []byte("[]"), nil
	}
	return json.Marshal([]string(*s))
}

// GuideType is a KnowledgeGuideType decoded from LLM-generated tool-call arguments.
type GuideType model.KnowledgeGuideType

func (t *GuideType) UnmarshalJSON(data []byte) error {
	var raw String
	if err := raw.UnmarshalJSON(data); err != nil {
		return err
	}
	gt := model.KnowledgeGuideType(strings.ToLower(strings.TrimSpace(raw.String())))
	if !gt.IsValid() {
		gt = model.KnowledgeGuideTypeOther
	}
	*t = GuideType(gt)
	return nil
}

type CodeLang string

func (l *CodeLang) UnmarshalJSON(data []byte) error {
	var raw String
	if err := raw.UnmarshalJSON(data); err != nil {
		return err
	}
	*l = CodeLang(limits.CanonicalCodeLang(raw.String()))

	return nil
}

func (l CodeLang) MarshalJSON() ([]byte, error) { return json.Marshal(string(l)) }

func (l CodeLang) String() string { return string(l) }

func (t GuideType) MarshalJSON() ([]byte, error) { return json.Marshal(string(t)) }

func (t GuideType) String() string { return string(t) }

// AnswerType is the KnowledgeAnswerType counterpart of GuideType.
type AnswerType model.KnowledgeAnswerType

func (t *AnswerType) UnmarshalJSON(data []byte) error {
	var raw String
	if err := raw.UnmarshalJSON(data); err != nil {
		return err
	}
	at := model.KnowledgeAnswerType(strings.ToLower(strings.TrimSpace(raw.String())))
	if !at.IsValid() {
		at = model.KnowledgeAnswerTypeOther
	}
	*t = AnswerType(at)
	return nil
}

func (t AnswerType) MarshalJSON() ([]byte, error) { return json.Marshal(string(t)) }

func (t AnswerType) String() string { return string(t) }
