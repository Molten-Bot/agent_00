# Draft #1648 continuation investigation

On December 3, 2026, the `Implement issues` workflow owned issue #1641
and draft #1648. The claim journal, its local runtime identity, and GitHub's
annotated tags `agent00-issue-1641-claim-1` and `agent00-issue-1641-claim-2`
agree on runtime `2f815ca5221007805302f5525925300c`. Both claims reference
PR #1648 and share request `issue-601c9068c94ffb6d3cbc19a9f1de16cc`.
The saved claim policy specifies eight review cycles. The available workflow
definition enables automatic squash merge without human approval.

| UTC | Evidence |
| --- | --- |
| 19:00 | All four checks had passed on head `32112900b4ce`. Native review `6176469508` recorded two Medium findings on pass 4 of 8. |
| 19:08 | Attempt 1 stopped in the review repair worker. The Codex failure reported a mobile navigation test timeout. The task's saved workflow outcome recorded `failed` with PR #1648, and the claim journal recorded `retry_wait` with the next retry due at 19:09:27. |
| 19:30 | The issue report's dashboard snapshot fell between the failed worker and its successor. A durable claim and outcome already existed. The snapshot alone cannot establish why the dashboard omitted the task or explain the delay past the scheduled retry time. |
| 19:42–20:30 | Attempt 2 started on the same PR and request ID. Its journal records a GitHub rate limit publishing pass 4 with retry due at 20:26:10. Native review `6177941913` appeared at 20:30 on `36e22bdb7085`. |
| 21:09 | GitHub recorded ready at 21:09:22 and merge at 21:09:25 on final PR head `9a31196c6b24`. Issue #1641 closed three seconds later. |

The second claim observed the merge and retained `merged_unverified` with
no draft verification timestamp. The inspected workflow journal retains
the initial activation start but has no matching active run or app merge
receipt. The merge is confirmed by GitHub. The available evidence does not
establish that the app completed its gated merge path. The historical PR
is already merged, so the same-PR review, verification, and app merge path
is exercised by the offline handoff fixture.

[Issue report](https://github.com/Molten-Bot/agent_00/issues/1652) ·
[PR timeline](https://github.com/Molten-Bot/agent_00/pull/1648)

## Live verification on December 4, 2026

PR #1663 was an open draft linked to open issue #1651. All four checks
passed on head `bd73cae593fdbd44c85bb9eb5b9611c0e1ad0487`, and six review
threads remained unresolved. A local server running the draft inspection
handler against GitHub and the live journals returned HTTP 200. It matched
attempt 1 to runtime `2f815ca5221007805302f5525925300c` and request
`issue-09dfd783d075db6c4eef0a63c516467b`. It showed the merge-enabled
`Implement issues` workflow in `check_verification_pending` with the
recorded hold “Waiting for GitHub quota” and retry time 00:27:18 UTC.
That retry time had already passed at inspection. The read-only
inspection left the draft and its workflow intact.

A later read-only inspection found #1663 still open as a draft at
`8a6e22bd09b04618b281be602989839cbeaa8d63`. It matched attempt 2 on
the same runtime and request. The claim was blocked with the saved
reason “issue journal ran out of space; free space, then select Retry”.

At 02:13 UTC, the draft inspection endpoint returned HTTP 200 for issue
#1651 while #1663 was still a green draft on head
`8a6e22bd09b04618b281be602989839cbeaa8d63`. It identified the original
claim owner and attempt 2, and showed that claim blocked with the saved
disk-space reason. In the same response, it showed an independent,
merge-enabled PR workflow, `Verify notification drawer`, running as
`local-1796350391-000001`. Its saved reason was “Trigger and filters match”.
The operator started this scoped continuation on #1663 after the original
claim blocked; it continued that same draft and head.

The same workflow published clean review `6182018057` at 02:14:19 UTC on
that head. Its receipt identifies the inspected head and all six verified
thread IDs. The app retried a timeout during thread resolution, verified
current-head checks, and marked the draft ready at 02:15:34. GitHub showed
all six threads resolved and all four checks passing, including Web and
browser tests. After waiting for GitHub's write budget, the same workflow
journaled `status=merged reason=merged` for request
`local-1796350391-000001` at 02:16:08 UTC. GitHub recorded the squash merge
of #1663 to main at that time with commit `7efdab3a5e18`.

[PR timeline](https://github.com/Molten-Bot/agent_00/pull/1663) ·
[Clean review](https://github.com/Molten-Bot/agent_00/pull/1663#pullrequestreview-6182018057)

PR #1664 was a green draft linked to open issue #1650. For that same PR,
inspection of GitHub tag `agent00-issue-1650-claim-1` and the local claim
journal identifies attempt 1 on runtime `2f815ca5221007805302f5525925300c`
and request `issue-d5a20a88f74e76f859f73ab61df3e3cb`. The runtime's
workflow transition log records the pre-merge hold for that request.
The captured `Implement issues` workflow used eight review cycles, a
Standard reviewer, automatic squash merge, and no human approval.
The saved live pre-merge HTTP response covers #1663.

| UTC | Evidence |
| --- | --- |
| 00:18:16 | Native review `6181029856` recorded a clean verdict on final head `62c7efad91d2edcf085f257dd44e30189875bcd6`. All four checks passed on that head. |
| 00:19:46–00:27:40 | The workflow recorded `awaiting_review` with reason `github_rate_limit`. The same request resumed review when the GitHub wait ended. |
| 00:29:37 | The claim journal recorded completed draft verification and its verification timestamp. |
| 00:33:28 | GitHub recorded the PR moving to ready for review. All three review threads were resolved by the final inspection. |
| 00:34:56 | GitHub recorded the merge. The same claim reached `merged` and recorded `prMergedByApp: true` with the matching merge timestamp. Issue #1650 closed one second later. |

The offline `TestClaimedIssueReviewRecoveryVisibility` fixture checks the
HTTP owner and hold while a draft is open, then verifies that the same
task and PR reach the app's merge receipt.

[PR timeline](https://github.com/Molten-Bot/agent_00/pull/1664) ·
[Clean review](https://github.com/Molten-Bot/agent_00/pull/1664#pullrequestreview-6181029856)
