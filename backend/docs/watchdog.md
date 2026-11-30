# Flow watchdog

A flow whose task stopped on an upstream failure used to park as `waiting`, the same status a flow shows while it waits for a human to answer. Nothing distinguished the two, so a gateway outage left a batch of flows that looked like they were waiting for a question nobody had asked. This watchdog replays the ones that can get further and explains the ones that cannot.

## What it does

A background loop scans every 30 seconds and, for each flow that is `failed` or `waiting` and carries a stop it can read:

1. Classifies the stop from the text that explains it.
2. Replays a transient stop through the worker, after a growing delay.
3. Writes one report row saying what it decided and when the next attempt is.
4. Explains, once, why a deterministic stop is not replayed.

Nothing else is touched. A flow waiting for a human is left alone: waiting is not an outage.

An unrecognised stop is not replayed either. A flow that ended `failed` without reading as a refusal — one that ended "here is the incident report, and the last tool call errored" — is left where it is.

## Which stop is judged

The stop is the one the flow hit after its newest task, not simply its newest failed task, and the two differ in the ways that matter:

| Flow | Newest task | Judged on | Why |
|---|---|---|---|
| `failed` | that task is `failed` | the task's result | the task carried the cause |
| `failed` | that task closed, and the flow row is newer | `the flow failed to create task for the next step` | the flow between two tasks failed, and the row names no cause of its own |
| `waiting` | that task is `failed` | nothing | a flow waiting for an answer may hold an older failure; it is not what the flow is doing now |
| `waiting` | that task is `running` | nothing | the human has not answered yet |

A flow that failed between two tasks is the case that used to be invisible: restore replays it on every boot, but a watchdog that read only failed tasks saw nothing to judge, so the flow sat there. The wording of that one synthetic stop is deliberate — it contains `failed to create task`, a transient marker. `classifyStop` treats an unrecognised stop as a refusal, so a flow-level failure needs a marker of its own or it would be abandoned.

## Classification

The verdict is decided on that text, deterministic markers first.

| Verdict | Markers | What happens |
|---|---|---|
| `resumeRetry` | `failed to create task`, 502 / 503 / 504 / 500, `429`, `connection error`, `no fallback model group`, `max retries reached`, timeouts | Replayed, up to 3 attempts |
| `resumeAbandon` | `invalid subtask patch`, `工具白名单没有`, `缺少 title`, `未知的目标主机`, `没有放开拉取`, `解析 before 失败`, `诊断不完整`, `没有点名工具`, `计划不完整`, and anything unmatched | Parked with an explanation |
| `resumeNever` | empty result, a flow that has not settled, a flow with no stop to read | Not a candidate |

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

That budget lives in the running process, and restore replays every unfinished flow on every boot. Without more, a flow the watchdog had given up on ran again one restart later with three fresh attempts: flow 12 was replayed twenty-one times across a weekend, and none of them could have got further than the refusal the first one hit. `StopWatched` therefore runs before `LoadFlows` and closes every flow this process replayed — the watchdog adds a flow to that set when it takes its first attempt — so the flow is `finished` for the operator to inspect instead of being replayed a fourth time. It writes one report row saying so.

## Reading a replay

Every replay starts a new task whose input is `watchdog: the previous attempt stopped on an upstream failure; continue from where it left off.`, so the transcript separates a replay from a human's answer. Two facts about the stop that triggers it are worth knowing before reading one:

- **The task the report names is the previous stop, not the newest task.** A flow that has been replayed many times keeps naming the original failure, and the newest task is the one the replay just created.
- **A replay the worker took is a replay even if the caller timed out.** `PutInput` separates `ErrInputAccepted` (the worker has the input and is still working) from `ErrInputNotAccepted` (it never took it), and the watchdog reports the first as a resume rather than as a failure it cannot explain.

## Stopping and resuming a flow

Three operations, three different outcomes. Choosing the wrong one is how a pause turns into a lost run.

| Operation | What it does | The task ends as |
|---|---|---|
| `stopFlow` | cancels the run in progress; the worker stays alive on its input channel | `waiting` |
| `finishFlow` | closes the flow: open tasks settle, the sandbox is released | `finished` |
| `putUserInput` | feeds the worker; a `waiting` task is resumed, otherwise a new task is created | continues |

A stop ends the task as `waiting`, not `finished`, and the difference is the whole point: `finished` is closed, so nothing reads the flow as resumable and a later input starts a task from scratch instead of continuing the one that was interrupted. `processInput` looks for a task that is waiting and not completed, and `LoadTaskWorker` restores a `waiting` task as resumable, so both a restart and an operator's next input pick up where the stop landed.

Two paths lead there, and both were wrong before: a creation cut off mid-start (`failCreatedTask`) and a run whose subtasks were drained before the stop arrived (`taskWorker.Run`, which otherwise writes the reporter's empty success up as `finished`).

A third does not depend on a stop. A task whose generator returned no subtasks — because the generator's model call failed, so the flow has a task with an empty plan — reaches `Run` with an empty queue as well, and writing it up asks the reporter to report on no work, which fails the same way and leaves a task that is `failed` with an empty result: unreadable as a cause, and closed against every replay. `Run` parks such a task as `waiting` and returns why, so the next attempt re-runs the generator instead of finding a closed task with nothing in it.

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
| `watchdog_test.go` | Classification, budget, and the verdict on each stop |
| `flows.go` | Wires the watchdog in; gates `LoadFlows` on the verdict; stops the flows the watchdog took |
| `flow.go` | `LoadFlowWorker` accepts `failed` |
| `task.go` | `SetStatus` keeps a closed task from reopening its flow; `Run` parks a task whose generator gave it no subtasks |
| `cmd/opsagi/main.go` | Starts the loop after `LoadFlows`, and stops the watched flows before it |

## Not covered

- **A flow whose whole process forgot it.** If the watchdog finds a failed flow with no registered worker, it can only write a report saying the flow needs a start. Making that automatic means loading the flow on demand, which is a larger change to the load path.
- **Provider-level fallbacks.** A `500` is retried by the watchdog only if the provider's own fallback chain did not already rescue the call. Configuring a fallback model group is still the cheaper fix.
- **The tool defects found while testing.** The role allow-list gap behind `subtask_patch` refusals and the lost `ops_baseline` sample ids are causes the watchdog surfaces rather than fixes.
