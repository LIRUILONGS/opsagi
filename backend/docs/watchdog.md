# Flow watchdog

A flow whose task stopped on an upstream failure used to park as `waiting`, the same status a flow shows while it waits for a human to answer. Nothing distinguished the two, so a gateway outage left a batch of flows that looked like they were waiting for a question nobody had asked. This watchdog replays the ones that can get further and explains the ones that cannot.

## What it does

A background loop scans every 30 seconds and, for each flow whose newest task is `failed`:

1. Classifies the stop from the task result.
2. Replays a transient stop through the worker, after a growing delay.
3. Writes one report row saying what it decided and when the next attempt is.
4. Explains, once, why a deterministic stop is not replayed.

Nothing else is touched. A flow with no failed task is left alone: waiting for a human is not an outage.

## Classification

The verdict is decided on the task result text, deterministic markers first.

| Verdict | Markers | What happens |
|---|---|---|
| `resumeRetry` | 502 / 503 / 504 / 500, `429`, `connection error`, `no fallback model group`, `max retries reached`, timeouts | Replayed, up to 3 attempts |
| `resumeAbandon` | `invalid subtask patch`, `工具白名单没有`, `缺少 title`, `没有放开拉取`, `解析 before 失败`, and anything unmatched | Parked with an explanation |
| `resumeNever` | empty result | Not a candidate |

The order matters. A refusal from a handler reaches the task result wrapped in the same `max retries reached` text a transient failure carries, because both spent the chain's retry budget. Checking the transient markers first would read every validation bug as an outage and replay it forever.

## Backoff and budget

| Attempt | Delay before it |
|---|---|
| 1st | 1 minute |
| 2nd | 2 minutes |
| 3rd | 4 minutes |
| 4th | never |

Each flow has its own budget. Once the budget is spent the flow stays `failed` and keeps its explanation, so a reader can see why it stopped rather than finding a flow that quietly stopped trying.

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
| `cmd/opsagi/main.go` | Starts the loop after `LoadFlows` |

## Not covered

- **A flow whose whole process forgot it.** If the watchdog finds a failed flow with no registered worker, it can only write a report saying the flow needs a start. Making that automatic means loading the flow on demand, which is a larger change to the load path.
- **Provider-level fallbacks.** A `500` is retried by the watchdog only if the provider's own fallback chain did not already rescue the call. Configuring a fallback model group is still the cheaper fix.
- **The tool defects found while testing.** The role allow-list gap behind `subtask_patch` refusals and the lost `ops_baseline` sample ids are causes the watchdog surfaces rather than fixes.
