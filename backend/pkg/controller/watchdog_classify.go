package controller

import (
	"strings"
)

// resumeVerdict is what the watchdog concludes about a flow that stopped on an
// error. Only the first two are actionable by the watchdog: a transient upstream
// failure can succeed on the next attempt, while a validation refusal will be
// refused identically however many times it is replayed, and replaying it only
// spends model budget and hides the real cause.
type resumeVerdict int

const (
	// resumeNever means the flow is not a watchdog candidate at all: it finished,
	// it is still running, or it is waiting for a human by design.
	resumeNever resumeVerdict = iota

	// resumeRetry means the stop was an upstream failure with no fix in the flow
	// itself, so a later attempt has a real chance of getting further.
	resumeRetry

	// resumeAbandon means the stop is deterministic. Replaying it reproduces it.
	resumeAbandon
)

// transientMarkers match the failure the model gateway and the provider adapter
// produce when the call never reached a decision: a status code that means "try
// again", a dropped connection, or the retry budget the chain spent on them.
//
// The list is matched case-insensitively against the task result, which carries
// the whole chain the error came through.
var transientMarkers = []string{
	// A flow that fails before its task exists carries the flow's own error, not
	// the chain's: the task controller could not start in time.
	"failed to create task",
	"502 bad gateway",
	"503 service unavailable",
	"504 gateway timeout",
	"429 too many requests",
	"unexpected status code: 500",
	"unexpected status code: 502",
	"unexpected status code: 503",
	"unexpected status code: 504",
	"unexpected status code: 429",
	"internal server error",
	"connection error",
	"connection reset",
	"no fallback model group was found",
	"max retries reached",
	"reached max retries",
	"gave up after",
	"timeout",
	"deadline exceeded",
	"i/o timeout",
	"tls handshake timeout",
	"broken pipe",
}

// deterministicMarkers match a refusal the flow will earn again: a validator
// rejecting a tool's arguments, a role whose allow-list does not hold the tool
// the plan asks for, a target that has no image to run, or a name that does not
// resolve against the operator's configuration.
//
// These carry the repository's Chinese refusal text, because that is what the
// handlers under pkg/tools and pkg/controller actually return. The generic ones
// earn their place only because classifyStop falls back to resumeAbandon: they
// pay nothing today and cover a result nothing more specific would match.
var deterministicMarkers = []string{
	"invalid subtask patch",
	"工具白名单没有",
	"缺少 title",
	"未配置任何运维目标主机",
	"未知的目标主机",
	"没有放开拉取",
	"目标场景里也没有可用的镜像",
	"解析 before 失败",
	"本条任务还没有采集过任何采样",
	"本任务还没有采集过任何采样",
	"请先用 ops_baseline 采一次再比对",
	"before 与 after 都是必填",
	"同一条采样",
	"verdict=improved 但 observed_gain 为空",
	"verdict=unverified 但 observed_gain 有内容",
	"没有点名工具",
	"诊断不完整",
	"计划不完整",
	"不在允许的值里",
	"取值",
	"渲染",
}

// classifyStop decides whether replaying a stopped task can get further. The
// deterministic markers are checked first: a refusal often reaches the task
// result wrapped in the same "max retries reached" text a transient failure
// carries, and reading that wrapper as transient is how a validation bug gets
// replayed forever.
func classifyStop(result string) resumeVerdict {
	lower := strings.ToLower(result)
	if strings.TrimSpace(lower) == "" {
		return resumeNever
	}

	for _, marker := range deterministicMarkers {
		if strings.Contains(lower, strings.ToLower(marker)) {
			return resumeAbandon
		}
	}

	for _, marker := range transientMarkers {
		if strings.Contains(lower, marker) {
			return resumeRetry
		}
	}

	// An unrecognised stop is not replayed: the watchdog exists to ride out an
	// upstream outage, not to guess at causes it cannot name.
	return resumeAbandon
}
