# Next steps: business plan

Written after the stop/resume fix landed, against the live stand on `localhost:8444` (21 flows, 106 tasks). The numbers below are from that stand, not estimates.

## Where the product stands

The diagnosis loop works: a flow takes an SRE question, `commander` decomposes it, the four analysts probe `10.96.1.203` through read-only `ops_*` tools, and a `reporter` writes an incident report. The watchdog now replays the flows a gateway outage kills, and a stopped flow stays stopped and can continue.

### The measured problem

| Fact | Count | Meaning |
|---|---|---|
| Flows | 21 | 4 finished, 10 waiting, 5 failed, 2 running |
| Tasks with no result | 31 of 106 | a third of all work leaves no artefact |
| Failed tasks with an empty result | 13 | closed without saying why |
| Failed tasks: `failed to generate subtasks` | 14 | one cause, repeated |

Three of four flows are not finished. A third of the tasks leave nothing behind. That is the business problem, and it is not the watchdog's: the watchdog replays what it can classify, but it cannot invent a diagnosis that never ran.

## The plan

### 1. A stop that survives a restart, and a resume the operator can find

**Why.** The fix parks an interrupted task as `waiting`. `LoadTaskWorker` restores it as resumable, so a restart holds it. What is missing is the operator's side: nothing in the UI distinguishes "stopped by hand" from "waiting for my answer", and both read `waiting` in the API.

**Done so far.** The task carries the reason it waits in `tasks.waiting_reason`, set from the path that parked it: `operator_stop` for a run the operator stopped or a process that went down under it, `retryable_stop` for a run worth another attempt (the generator giving it no subtasks, the subtask list failing to refine), `user_input` for a run that asked the operator something and for one whose report could not be written. Any other status clears it. The watchdog reads a paused run as no stop to replay whatever failure sits under it, which closes the hole where a stop that walked over a failed task was put back on at the next scan. `20261130200000_task_waiting_reason.sql` adds the column; it is served on the REST task payload and, like the rest of the enum, absent from GraphQL. Measured on the stand after the deploy: goose at `20261130200000`, the watchdog reads every flow's tasks without a scan error, and a waiting task answers with the field present.

**What is still open.**

- The pause is not yet a flow status of its own, so a client still reads `waiting` and has to consult the task to tell a pause from a question. A `paused` flow status would need the enum rebuilt, the GraphQL `StatusType` extended and the frontend regenerated.
- The resume action is still "send an input", which the UI does not label as a resume of the paused task.

**Done when.** An operator stops a flow, restarts the process, and finds the same flow paused with its task intact, resumable in one action. The half that holds today: the flow comes back waiting with its task intact and the task says the operator stopped it. One action is not built.

### 2. Make a task say why it produced nothing

**Done.** `writeResult` no longer stores a blank: a write-up the reporter calls failed and returns empty closes the task through `closeWithoutWriteUp`, which puts the reason in the result and in a report row, and a write-up it calls successful but returns blank is replaced by a sentence pointing the reader at the task's subtasks and message log. The historical rows are filled by the `20261130120000_fill_in_empty_task_results` migration: the fourteen that stopped on an error take that error from their own report row, and the rest say what is known and how many subtasks hold the evidence. No `finished` or `failed` task carries an empty result on the stand.

**What is still open.**

- A task that closes successfully with no work at all — the reporter finding nothing to say about a plan that never ran — is not distinguished from one whose work happened but was not described. Telling those apart needs the subtask summary the reporter already receives to decide, not a string check.

### 3. Fix the one generator failure that keeps repeating

**Why.** Fourteen failed tasks are `failed to generate subtasks`, and every one of them is the flow's first real step. A flow whose plan never generates is a flow that never tests anything, which makes this the cheapest large win on the stand.

Reading all fourteen found them to be one class with two different causes, neither of them a refusal: the gateway answers `502 Bad Gateway` for a while (nine of them inside one thirteen-minute window, then three more in a burst the next day), and a model call is cut off at ten minutes by `HTTP_CLIENT_TIMEOUT`, which the doors apply to the whole request. The watchdog classifies an outage as retryable, so these are replays the stand failed to complete, not plans the product refuses.

**What to build.**

- The client cap on a model call is already dropped in the doors (`system.WithoutWholeRequestTimeout`); what is left is a real budget on the agent chain, so a generation that is going nowhere ends in minutes rather than in ten and is retried from a task that is still open.
- A gateway that answers `502` for a burst should back off in the task, not spend the chain's three retries five seconds apart and then the reflector's three.
- Re-read the class after a week of work: what remains is the actual generator bug, if there is one.

**Done when.** A fresh flow on `10.96.1.203` generates its plan on the first call, and a gateway that refuses the generator leaves a task that is open and names the refusal rather than a task that is failed with nothing in it.

### 4. Diagnosis evidence that names its tool

**Why.** A diagnosis is only worth the evidence behind it. The validator already refuses a diagnosis whose evidence names no tool (`没有点名工具`), and the watchdog classifies that as an abandon — so a flow that skips this is parked, not replayed.

**Done.** On the stand, task 110 died after 3h24m on `failed to exec function 'diagnosis': reached max retries to call function: … evidence[7].query 没有点名工具`, and the offending text was recoverable nowhere: the tool-call row of a refused call ends `failed` and is not served to any agent, and the conclusion that finally passes carries only the arguments that passed. Two things followed.

The refusal now quotes the value it refused (`原文：…`, cut at 120 runes) and says to change only that item, so one bad item no longer reads as a whole-object rejection: without it the correction pass answers in its own words, prose for a field that wants a tool id reads as a different complaint, and each round spends the retries of the whole call again until the last one ends the chain. The commander's prompt states that this check is code-enforced, that one miss rejects the entire call, and that a quoted analyst query keeps its tool id when it is rewritten.

`fixToolCallArgs` now appends every refusal and the arguments it corrected them into — the agent's own chain, where the model reads it. Before, the only record of a refusal was the failed tool-call row, which no agent ever sees; the model that repeated the mistake could not see its own mistake. A chain that is already long reads the appended message as a fresh instruction rather than as a tail that summarization is about to drop.

**What is still open.** Every evidence item still names only a tool and its parameters; the target address is there only when the query carries it. Renders of reports that predate the change cite whatever the model wrote.

**Done when.** An operator reading a finished report can trace each claim to a probe and an address without asking the agent, and a diagnosis that cites one bad item is corrected in the same call rather than after three.

### 5. `ops_sandbox` against the 203 host

**Why.** The sandbox probe needs the account to be in the `docker` group on `10.96.1.203`, and that is an operator decision on that machine, not a code change. It is the one open item that blocks a whole tool rather than one cause.

**What to build.** Nothing here beyond the error message: the denial should name the group and the host, so the operator knows what to grant instead of guessing from a failure.

**Done when.** The operator grants it and the probe answers, or the product states plainly that this host cannot run it.

### 6. Close the tool-call row a worker abandoned

**Why.** A tool-call row was created `running` and closed only by the branch of `executor.wrapHandler` that handled the handler's return, so a call the worker abandoned never closed. Eight rows were stranded on the stand, the oldest three days old, and every one of them belonged to a subtask that had since finished: the row still said the tool was running under a subtask that was closed. Because the triage and analyst barrier tools were the ones left open, the shape is a subtask whose model call gave up while its barrier tool call was still in flight.

**Done.** The row closes once on the way out of `Execute`, whatever ends the call: the return branches write the specific reason first and mark the row closed, and the deferred close records "the call did not finish: the run it belonged to was stopped while the tool was still working" for a call that unwound through the handler, or the panic's own value for a tool that panicked, then re-raises it. `20261130190000_close_stranded_toolcalls.sql` closes the rows opened before it did, taking each duration from the subtask that owned it and leaving a row whose subtask is still open alone. Measured on the stand after the deploy: 0 `running` rows, 8 closed with durations of 10 to 55 minutes, goose at `20261130190000`. No sweep runs at startup — a row whose subtask is open is the run in flight, and the migration is the history's only edit.

## Order

1 and 2 come first: they are the stop/resume contract, and a third of the work artefacts depend on 2. 3 is the largest measured win per hour. 4 and 5 are the diagnosis quality the product exists for.

Item 2 is done, and so is 6. After them, 1 carries the stop/resume contract, 3 the failure that keeps repeating, and 4 the evidence quality the product exists for.

Item 4 is done apart from the target address travelling with the evidence. What is left of 1 is a flow status that distinguishes a paused run from a waiting one, and a resume the operator can find.

## What is deliberately out of scope

- **Automatic model-budget management.** It is a cost control, not a diagnosis feature, and the numbers here do not justify the complexity yet.
- **A second target host.** One host is enough to prove the chain; a second multiplies the surface before the first is trusted.
- **Anything against the operator's cluster.** The probes are read-only by policy and the plan does not change that.
