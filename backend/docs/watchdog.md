# Flow watchdog

A flow whose task stopped on an upstream failure used to park as `waiting`, the same status a flow shows while it waits for a human to answer. Nothing distinguished the two, so a gateway outage left a batch of flows that looked like they were waiting for a question nobody had asked. This watchdog replays the ones that can get further and explains the ones that cannot.

## What it does

A background loop scans every 30 seconds and, for each flow whose newest task is `failed`:

1. Classifies the stop from the task result.
2. Replays a transient stop through the worker, after a growing delay.
3. Writes one report row saying what it decided and when the next attempt is.
4. Explains, once, why a deterministic stop is not replayed.

Nothing else is touched. A flow with no failed task is left alone: waiting for a human is not an outage.

An unrecognised stop is not replayed either. A flow that ended `failed` without reading as a refusal — one that ended "here is the incident report, and the last tool call errored" — is left where it is.

## Classification

The verdict is decided on the task result text, deterministic markers first.

| Verdict | Markers | What happens |
|---|---|---|
| `resumeRetry` | 502 / 503 / 504 / 500, `429`, `connection error`, `no fallback model group`, `max retries reached`, timeouts | Replayed, up to 3 attempts |
| `resumeAbandon` | `invalid subtask patch`, `工具白名单没有`, `缺少 title`, `未知的目标主机`, `没有放开拉取`, `解析 before 失败`, `诊断不完整`, `没有点名工具`, `计划不完整`, and anything unmatched | Parked with an explanation |
| `resumeNever` | empty result | Not a candidate |

The order matters. A refusal from a handler reaches the task result wrapped in the same `max retries reached` text a transient failure carries, because both spent the chain's retry budget. Checking the transient markers first would read every validation bug as an outage and replay it forever.

The generic markers (`不在允许的值里`, `取值`) pay nothing today: an unmatched result is abandoned anyway, so they only name the refusal in the report. Keep the table in mind when a refusal starts being replayed — a marker the report does not name is the one that fired.

## Backoff and budget

| Attempt | Delay before it |
|---|---|
| 1st | 1 minute |
| 2nd | 2 minutes |
| 3rd | 4 minutes |
| 4th | never |

Each flow has its own budget. Once the budget is spent the flow stays `failed` and keeps its explanation, so a reader can see why it stopped rather than finding a flow that quietly stopped trying.

## Reading a replay

Every replay starts a new task whose input is `watchdog: the previous attempt stopped on an upstream failure; continue from where it left off.`, so the transcript separates a replay from a human's answer. Two facts about the stop that triggers it are worth knowing before reading one:

- **The task the report names is the previous stop, not the newest task.** A flow that has been replayed many times keeps naming the original failure, and the newest task is the one the replay just created.
- **A replay the worker took is a replay even if the caller timed out.** `PutInput` separates `ErrInputAccepted` (the worker has the input and is still working) from `ErrInputNotAccepted` (it never took it), and the watchdog reports the first as a resume rather than as a failure it cannot explain.

## The flow is not reopened by a closed task

A subtask's status change back-propagates into its task, and from there into the flow. Once the task has finished, a late change from one of its own subtasks would move the flow back to `running` and the flow would re-run a task that is already written up. `taskWorker.SetStatus` stops the back-propagation at a task that has already closed, so the flow's status goes on following only the task that is actually doing the work.

## Loading a failed flow

`LoadFlowWorker` accepts a `failed` flow so the watchdog has a worker to feed. The worker parks on its input channel without touching a task whose `IsCompleted` is true, so a failed flow nobody replays keeps the state it was loaded in.

A failed flow is only loaded when its stop classifies as retryable. A flow that stopped on a refusal would otherwise hold a sandbox and a worker goroutine for something nothing will ever push.

## Files

| File | Contents |
|---|---|
| `watchdog_classify.go` | `resumeVerdict` and `classifyStop` |
| `watchdog.go` | `flowWatchdog`, the scan loop, backoff, and report writes |
| `watchdog_test.go` | Classification, budget, and loading tests |
| `flows.go` | Wires the watchdog in; gates `LoadFlows` on the verdict |
| `flow.go` | `LoadFlowWorker` accepts `failed` |
| `task.go` | `SetStatus` keeps a closed task from reopening its flow |
| `cmd/opsagi/main.go` | Starts the loop after `LoadFlows` |

## Not covered

- **A flow whose whole process forgot it.** If the watchdog finds a failed flow with no registered worker, it can only write a report saying the flow needs a start. Making that automatic means loading the flow on demand, which is a larger change to the load path.
- **Provider-level fallbacks.** A `500` is retried by the watchdog only if the provider's own fallback chain did not already rescue the call. Configuring a fallback model group is still the cheaper fix.
- **The tool defects found while testing.** The role allow-list gap behind `subtask_patch` refusals and the lost `ops_baseline` sample ids are causes the watchdog surfaces rather than fixes.
